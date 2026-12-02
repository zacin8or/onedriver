package fs

// Head prefetching. When a file manager lists a folder, GIO reads the first
// few KB of every file whose type isn't certain from its name (for example
// every .png, since *.png also matches image/apng). Each of those reads is a
// separate ~1-2 s round trip to OneDrive, done one after another while the
// folder is being listed. To hide that latency, the first block of such files
// is fetched in parallel as soon as the folder is opened.

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

const (
	headPrefetchWorkers = 8
	headPrefetchMax     = 200 // files per folder
)

var (
	sniffOnce sync.Once
	// extension (lowercase, with dot) -> GIO can tell the type from the name
	certainExt map[string]bool
)

// loadMimeGlobs reads shared-mime-info glob files the way GIO does, keeping
// "*.ext" globs. An extension is certain when exactly one type has the
// highest weight for it.
func loadMimeGlobs() {
	type match struct {
		weight int
		types  map[string]bool
	}
	best := map[string]*match{}

	dirs := []string{}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		dirs = append(dirs, d)
	} else if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "share"))
	}
	sys := os.Getenv("XDG_DATA_DIRS")
	if sys == "" {
		sys = "/usr/local/share:/usr/share"
	}
	dirs = append(dirs, strings.Split(sys, ":")...)

	for _, dir := range dirs {
		fd, err := os.Open(filepath.Join(dir, "mime", "globs2"))
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(fd)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "#") {
				continue
			}
			parts := strings.SplitN(line, ":", 4)
			if len(parts) < 3 {
				continue
			}
			weight, err := strconv.Atoi(parts[0])
			if err != nil {
				continue
			}
			glob := parts[2]
			if !strings.HasPrefix(glob, "*.") || strings.ContainsAny(glob[2:], "*?[") {
				continue
			}
			ext := strings.ToLower(glob[1:])
			m := best[ext]
			switch {
			case m == nil || weight > m.weight:
				best[ext] = &match{weight, map[string]bool{parts[1]: true}}
			case weight == m.weight:
				m.types[parts[1]] = true
			}
		}
		fd.Close()
	}

	certainExt = make(map[string]bool, len(best))
	for ext, m := range best {
		certainExt[ext] = len(m.types) == 1
	}
	log.Debug().Int("extensions", len(certainExt)).Msg("Loaded MIME globs for sniff prefetching.")
}

// gioSniffs reports whether GIO will read a file's content to determine its
// type (its name doesn't identify the type with certainty).
func gioSniffs(name string) bool {
	sniffOnce.Do(loadMimeGlobs)
	ext := strings.ToLower(filepath.Ext(name))
	if ext == "" || len(certainExt) == 0 {
		return true
	}
	return !certainExt[ext]
}

func remoteHashOf(inode *Inode) string {
	inode.RLock()
	defer inode.RUnlock()
	if inode.DriveItem.File != nil {
		return inode.DriveItem.File.Hashes.QuickXorHash
	}
	return ""
}

// prefetchHeadsAsync fetches the first block of cloud-only files in a folder
// that GIO will sniff.
func (f *Filesystem) prefetchHeadsAsync(children map[string]*Inode) {
	if f.IsOffline() {
		return
	}
	var jobs []*Inode
	for _, child := range children {
		if len(jobs) >= headPrefetchMax {
			break
		}
		if child.IsDir() || isLocalID(child.ID()) || child.Size() == 0 ||
			!gioSniffs(child.Name()) || f.hasLocalContent(child) {
			continue
		}
		jobs = append(jobs, child)
	}
	if len(jobs) == 0 {
		return
	}
	go func() {
		sem := make(chan struct{}, headPrefetchWorkers)
		var wg sync.WaitGroup
		for _, inode := range jobs {
			inode := inode
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer func() { <-sem; wg.Done() }()
				f.prefetchHead(inode)
			}()
		}
		wg.Wait()
	}()
}

func (f *Filesystem) prefetchHead(inode *Inode) {
	id := inode.ID()
	version := remoteHashOf(inode)
	size := inode.Size()

	lazyJanitorOnce.Do(func() { go f.lazyJanitor() })
	fresh := &lazyContent{version: version, size: size, blocks: make(map[uint64][]byte), used: time.Now()}
	v, loaded := f.lazy.LoadOrStore(id, fresh)
	lz := v.(*lazyContent)
	lz.mu.Lock()
	defer lz.mu.Unlock()
	if loaded && (lz.version != version || lz.size != size) {
		return // stale entry; Open will replace it
	}
	if _, ok := lz.blocks[0]; ok {
		return
	}
	if _, err := f.lazyFetch(id, lz, 0, 0); err != nil {
		log.Debug().Err(err).Str("id", id).Msg("Head prefetch failed.")
	}
}

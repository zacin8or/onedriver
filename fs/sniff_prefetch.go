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

	"github.com/jstaf/onedriver/fs/graph"
	"github.com/rs/zerolog/log"
)

const (
	headPrefetchWorkers = 12
	headPrefetchMax     = 200 // files per folder
)

// headSem bounds head fetches across all folders.
var headSem = make(chan struct{}, headPrefetchWorkers)

var (
	sniffOnce sync.Once
	// extension (lowercase, with dot) -> GIO can tell the type from the name
	certainExt map[string]bool
)

// loadMimeGlobs reads shared-mime-info glob files, keeping "*.ext" globs.
// Like GIO (xdgmime), a name is only certain when exactly one type matches
// it; weights don't matter (*.png matches image/png and image/apng, so GIO
// sniffs every PNG).
func loadMimeGlobs() {
	types := map[string]map[string]bool{}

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
			if _, err := strconv.Atoi(parts[0]); err != nil {
				continue
			}
			glob := parts[2]
			if !strings.HasPrefix(glob, "*.") || strings.ContainsAny(glob[2:], "*?[") {
				continue
			}
			ext := strings.ToLower(glob[1:])
			if types[ext] == nil {
				types[ext] = map[string]bool{}
			}
			types[ext][parts[1]] = true
		}
		fd.Close()
	}

	certainExt = make(map[string]bool, len(types))
	for ext, t := range types {
		certainExt[ext] = len(t) == 1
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
	if f.IsOffline() || graph.Throttled() {
		return
	}
	var jobs []*Inode
	for _, child := range children {
		if len(jobs) >= headPrefetchMax {
			break
		}
		if child.IsDir() || isLocalID(child.ID()) || child.Size() == 0 ||
			f.hasLocalContent(child) {
			continue
		}
		jobs = append(jobs, child)
	}
	if len(jobs) == 0 {
		return
	}
	for _, inode := range jobs {
		inode := inode
		go func() {
			headSem <- struct{}{}
			defer func() { <-headSem }()
			f.prefetchHead(inode)
		}()
	}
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
	if graph.Throttled() {
		return
	}
	t0 := time.Now()
	if _, ok := lz.blocks[0]; !ok {
		if _, err := f.lazyFetch(id, lz, 0, 0); err != nil {
			log.Debug().Err(err).Str("id", id).Msg("Head prefetch failed.")
			return
		}
	}
	// file manager plugins and image readers also read the end of files
	if last := (size - 1) / lazyBlockSize; last > 0 {
		if _, ok := lz.blocks[last]; !ok {
			if _, err := f.lazyFetch(id, lz, last, last); err != nil {
				log.Debug().Err(err).Str("id", id).Msg("Tail prefetch failed.")
			}
		}
	}
	log.Debug().Str("id", id).Dur("took", time.Since(t0)).Msg("Head prefetched.")
}

// folderViewSeen debounces folderViewed per folder.
var (
	folderViewM    sync.Mutex
	folderViewSeen = map[string]time.Time{}
)

const folderViewDebounce = time.Minute

// FolderViewed is called when a folder is shown in a file manager (not
// merely listed: file managers list every subfolder to count its items). It
// prefetches the heads of files GIO will sniff and seeds thumbnails.
func (f *Filesystem) FolderViewed(dirID string) {
	folderViewM.Lock()
	if time.Since(folderViewSeen[dirID]) < folderViewDebounce {
		folderViewM.Unlock()
		return
	}
	folderViewSeen[dirID] = time.Now()
	folderViewM.Unlock()

	dir := f.GetID(dirID)
	if dir == nil || !dir.IsDir() {
		return
	}
	go func() {
		children, err := f.GetChildrenID(dirID, f.auth)
		log.Debug().Str("path", dir.Path()).Int("children", len(children)).Err(err).
			Msg("Folder viewed, preparing thumbnails and previews.")
		if err != nil {
			return
		}
		f.loadDownloadURLs(dirID)
		f.prefetchHeadsAsync(children)
		f.prefetchSubfolders(children)
		f.seedDirAsync(dir)
	}()
}

// listSem bounds parallel folder listings started by prefetchSubfolders.
var listSem = make(chan struct{}, 6)

// prefetchSubfolders lists subfolders that haven't been listed yet, in
// parallel. File managers count each subfolder's items (one listing each,
// done one after another) before showing it properly.
func (f *Filesystem) prefetchSubfolders(children map[string]*Inode) {
	if f.IsOffline() || graph.Throttled() {
		return
	}
	for _, child := range children {
		if !child.IsDir() {
			continue
		}
		child.RLock()
		listed := child.children != nil
		child.RUnlock()
		if listed {
			continue
		}
		id := child.ID()
		log.Debug().Str("path", child.Path()).Msg("Listing subfolder in the background.")
		go func() {
			listSem <- struct{}{}
			defer func() { <-listSem }()
			f.GetChildrenID(id, f.auth)
		}()
	}
}

// FolderViewedPath is FolderViewed for a mount-relative path.
func (f *Filesystem) FolderViewedPath(path string) {
	if dir := f.GetCachedPath(path); dir != nil {
		f.FolderViewed(dir.ID())
	}
}

// isImageName reports whether a file name looks like an image (file
// managers read both ends of these while listing a folder).
func isImageName(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".tif", ".tiff",
		".heic", ".heif", ".avif", ".jxl", ".svg", ".ico":
		return true
	}
	return false
}

// --- pre-authenticated download URLs ---

const downloadURLTTL = 45 * time.Minute

type cachedURL struct {
	url     string
	fetched time.Time
}

var downloadURLs sync.Map // id -> cachedURL

func (f *Filesystem) downloadURL(id string) string {
	if v, ok := downloadURLs.Load(id); ok {
		c := v.(cachedURL)
		if time.Since(c.fetched) < downloadURLTTL {
			return c.url
		}
		downloadURLs.Delete(id)
	}
	return ""
}

func (f *Filesystem) forgetDownloadURL(id string) {
	downloadURLs.Delete(id)
}

// loadDownloadURLs caches download URLs for a folder's files with one
// listing request, so range reads skip a Graph round trip each.
func (f *Filesystem) loadDownloadURLs(dirID string) {
	if f.IsOffline() || graph.Throttled() {
		return
	}
	urls, err := graph.GetChildrenDownloadURLs(dirID, f.auth)
	if err != nil {
		log.Debug().Err(err).Str("dirID", dirID).Msg("Could not list download URLs.")
	}
	now := time.Now()
	for id, u := range urls {
		downloadURLs.Store(id, cachedURL{u, now})
	}
}

// File managers count the items of every subfolder of the folder they show,
// one listing after another. Opening a folder therefore lists its unlisted
// subfolders in parallel right away. Counting itself opens each subfolder,
// which must not cascade down the tree: a folder opened right after its
// parent is only treated as navigated into if none of its siblings were
// opened around the same time (counting opens siblings in a burst).
const (
	countWindow = 10 * time.Second
	burstWindow = time.Second
)

var (
	openDirM    sync.Mutex
	openDirSeen = map[string]time.Time{}
)

func (f *Filesystem) prefetchSubfoldersOnOpen(dir *Inode, children map[string]*Inode) {
	id, parent := dir.ID(), dir.ParentID()
	now := time.Now()
	openDirM.Lock()
	parentOpened := openDirSeen[parent]
	openDirSeen[id] = now
	if len(openDirSeen) > 10000 {
		for k, t := range openDirSeen {
			if now.Sub(t) > countWindow {
				delete(openDirSeen, k)
			}
		}
	}
	openDirM.Unlock()
	if now.Sub(parentOpened) >= countWindow {
		f.prefetchSubfolders(children)
		return
	}
	// opened soon after its parent: navigation or counting? decide once the
	// burst (if any) has happened
	time.AfterFunc(burstWindow, func() {
		p := f.GetID(parent)
		if p == nil {
			return
		}
		p.RLock()
		siblings := append([]string(nil), p.children...)
		p.RUnlock()
		openDirM.Lock()
		defer openDirM.Unlock()
		for _, sib := range siblings {
			if sib == id {
				continue
			}
			if t, ok := openDirSeen[sib]; ok && t.Sub(now) < burstWindow && now.Sub(t) < burstWindow {
				return // siblings opened together: being counted
			}
		}
		go f.prefetchSubfolders(children)
	})
}

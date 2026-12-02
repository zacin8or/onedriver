package fs

// Lazy content: files opened read-only aren't downloaded at open time.
//
// Lots of software opens files only to peek at the start: GIO sniffs the
// first 4 KB to work out a file's type (it does for every .png, since the
// name alone is ambiguous), file manager plugins read headers, and so on.
// onedriver used to download the whole file on every open, so just browsing
// a folder downloaded everything in it.
//
// Now Read() serves small reads with HTTP range requests (cached per file in
// 128 KB blocks), and downloads the whole file once a program has read more
// than lazyRangeBudget that way, i.e. it's actually using the file.

import (
	"errors"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
	"github.com/jstaf/onedriver/fs/graph"
	"github.com/rs/zerolog/log"
)

const (
	lazyBlockSize   = 128 << 10 // FUSE readahead size, so one sniff = one request
	lazyRangeBudget = 1 << 20   // ranged bytes per file before a full download
	lazyIdle        = 10 * time.Minute
)

type lazyContent struct {
	mu      sync.Mutex
	version string // remote hash at open time
	size    uint64
	blocks  map[uint64][]byte // block index -> data
	ranged  uint64            // bytes fetched by range so far
	lastEnd uint64            // end offset of the previous read
	used    time.Time
}

var lazyJanitorOnce sync.Once

// lazyOpen registers inode as opened without its content. Caller holds the
// inode lock.
func (f *Filesystem) lazyOpen(inode *Inode, version string) {
	lazyJanitorOnce.Do(func() { go f.lazyJanitor() })
	id := inode.DriveItem.ID
	if v, ok := f.lazy.Load(id); ok {
		lz := v.(*lazyContent)
		lz.mu.Lock()
		same := lz.version == version && lz.size == inode.DriveItem.Size
		lz.used = time.Now()
		lz.mu.Unlock()
		if same {
			return
		}
	}
	f.lazy.Store(id, &lazyContent{
		version: version,
		size:    inode.DriveItem.Size,
		blocks:  make(map[uint64][]byte),
		used:    time.Now(),
	})
}

// lazyDone forgets ranged data once the full content is downloaded.
func (f *Filesystem) lazyDone(id string) {
	f.lazy.Delete(id)
}

func (f *Filesystem) lazyJanitor() {
	for range time.Tick(time.Minute) {
		f.lazy.Range(func(k, v interface{}) bool {
			lz := v.(*lazyContent)
			lz.mu.Lock()
			idle := time.Since(lz.used) > lazyIdle
			lz.mu.Unlock()
			if idle {
				f.lazy.Delete(k)
			}
			return true
		})
	}
}

// lazyRead serves a read of a file that was opened without downloading.
// handled is false when the file isn't lazy (or has just been downloaded),
// in which case the normal read path applies.
func (f *Filesystem) lazyRead(inode *Inode, in *fuse.ReadIn, cancel <-chan struct{}) (fuse.ReadResult, fuse.Status, bool) {
	id := inode.ID()
	v, ok := f.lazy.Load(id)
	if !ok {
		return nil, fuse.OK, false
	}
	lz := v.(*lazyContent)

	log.Trace().Str("id", id).Uint64("offset", in.Offset).Uint32("size", in.Size).Msg("Lazy read.")
	if in.Offset == 0 {
		// content sniffing happens when a folder is displayed: get the
		// rest of the folder's heads and thumbnails going in parallel
		f.FolderViewed(inode.ParentID())
	}
	lz.mu.Lock()
	lz.used = time.Now()
	off, n := in.Offset, uint64(in.Size)
	if off >= lz.size {
		lz.mu.Unlock()
		return fuse.ReadResultData(nil), fuse.OK, true
	}
	if off+n > lz.size {
		n = lz.size - off
	}
	first, last := off/lazyBlockSize, (off+n-1)/lazyBlockSize
	var missing uint64
	for b := first; b <= last; b++ {
		if _, ok := lz.blocks[b]; !ok {
			missing++
		}
	}
	// a read continuing where the last one ended, past the first block, means
	// the program is reading the file through: download it all right away
	sequential := missing > 0 && off >= lazyBlockSize && off == lz.lastEnd
	lz.lastEnd = off + n
	if !sequential && lz.ranged+missing*lazyBlockSize <= lazyRangeBudget && !f.IsOffline() {
		t0 := time.Now()
		data, err := f.lazyFetch(id, lz, first, last)
		lz.mu.Unlock()
		log.Debug().Str("id", id).Uint64("offset", off).Uint64("missing", missing).
			Str("comm", callerComm(in.Caller.Pid)).
			Dur("took", time.Since(t0)).Msg("Lazy read served.")
		if err != nil {
			log.Warn().Err(err).Str("path", inode.Path()).Msg("Range read failed.")
			return fuse.ReadResultData(nil), fuse.EREMOTEIO, true
		}
		start := off - first*lazyBlockSize
		end := start + n
		if end > uint64(len(data)) {
			end = uint64(len(data))
		}
		if start > end {
			start = end
		}
		return fuse.ReadResultData(data[start:end]), fuse.OK, true
	}
	lz.mu.Unlock()

	// the program is reading the file for real: download all of it
	path := inode.Path() // before locking: Path() takes the read lock
	inode.Lock()
	defer inode.Unlock()
	if _, still := f.lazy.Load(id); !still {
		return nil, fuse.OK, false // someone else finished the download
	}
	fd, err := f.content.Open(id)
	if err != nil {
		return fuse.ReadResultData(nil), fuse.EIO, true
	}
	log.Info().Str("path", path).Msg("Program is reading the whole file, downloading it.")
	if err := f.downloadLocked(inode, path, fd, in.Caller.Pid, cancel); err != nil {
		if errors.Is(err, errCancelledByUser) {
			return fuse.ReadResultData(nil), fuse.Status(syscall.ECANCELED), true
		}
		log.Error().Err(err).Str("path", path).Msg("Failed to fetch remote content.")
		return fuse.ReadResultData(nil), fuse.EREMOTEIO, true
	}
	return fuse.ReadResultFd(fd.Fd(), int64(in.Offset), int(in.Size)), fuse.OK, true
}

// lazyFetch returns blocks first..last concatenated, fetching missing runs of
// blocks with one range request each. Caller holds lz.mu.
func (f *Filesystem) lazyFetch(id string, lz *lazyContent, first, last uint64) ([]byte, error) {
	for b := first; b <= last; {
		if _, ok := lz.blocks[b]; ok {
			b++
			continue
		}
		runEnd := b
		for runEnd+1 <= last {
			if _, ok := lz.blocks[runEnd+1]; ok {
				break
			}
			runEnd++
		}
		start := b * lazyBlockSize
		end := (runEnd + 1) * lazyBlockSize
		if end > lz.size {
			end = lz.size
		}
		var data []byte
		var err error
		if u := f.downloadURL(id); u != "" {
			data, err = graph.GetRangePreauthenticated(u, start, end-start)
			if err != nil && !graph.IsThrottled(err) {
				f.forgetDownloadURL(id) // probably expired; fall back to Graph
				data, err = graph.GetItemContentRange(id, f.auth, start, end-start)
			}
		} else {
			data, err = graph.GetItemContentRange(id, f.auth, start, end-start)
		}
		if err != nil {
			return nil, err
		}
		lz.ranged += uint64(len(data))
		for k := b; k <= runEnd; k++ {
			lo := (k - b) * lazyBlockSize
			hi := lo + lazyBlockSize
			if lo > uint64(len(data)) {
				lo = uint64(len(data))
			}
			if hi > uint64(len(data)) {
				hi = uint64(len(data))
			}
			lz.blocks[k] = data[lo:hi]
		}
		b = runEnd + 1
	}
	out := make([]byte, 0, (last-first+1)*lazyBlockSize)
	for b := first; b <= last; b++ {
		out = append(out, lz.blocks[b]...)
	}
	return out, nil
}

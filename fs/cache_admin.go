package fs

// Cache management for the settings window: how much space onedriver's
// caches use, and clearing them.

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

// CacheUsage is what onedriver keeps on disk.
type CacheUsage struct {
	Downloaded      uint64 // downloaded files that can be freed
	DownloadedFiles uint64
	Kept            uint64 // files kept on this device (pinned)
	KeptFiles       uint64
	Thumbnails      uint64 // thumbnails onedriver wrote
	ThumbnailFiles  uint64
}

// contentIDs lists the item IDs with a file in the content cache.
func (f *Filesystem) contentIDs() []string {
	entries, err := os.ReadDir(f.content.directory)
	if err != nil {
		return nil
	}
	ids := make([]string, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, "temp-") || strings.HasPrefix(name, "lazy-") {
			continue
		}
		ids = append(ids, name)
	}
	return ids
}

// CacheUsage measures the caches.
func (f *Filesystem) CacheUsage() CacheUsage {
	var u CacheUsage
	for _, id := range f.contentIDs() {
		st, err := os.Stat(f.content.contentPath(id))
		if err != nil {
			continue
		}
		size := uint64(st.Size())
		if inode := f.GetID(id); inode != nil && f.isPinned(inode) {
			u.Kept += size
			u.KeptFiles++
		} else {
			u.Downloaded += size
			u.DownloadedFiles++
		}
	}
	forEachOwnThumbnail(func(path string, size int64) {
		u.Thumbnails += uint64(size)
		u.ThumbnailFiles++
	})
	return u
}

// freeFile deletes a file's downloaded content if that's safe (no pending
// changes, not uploading/downloading, not open). Returns bytes freed.
func (f *Filesystem) freeFile(i *Inode) uint64 {
	if i.IsDir() {
		return 0
	}
	id := i.ID()
	f.sync.mu.Lock()
	_, uploading := f.sync.uploads[id]
	_, downloading := f.sync.downloads[id]
	f.sync.mu.Unlock()
	if isLocalID(id) || uploading || downloading || i.HasChanges() {
		return 0
	}
	var freed uint64
	i.Lock()
	if !f.content.IsOpen(id) {
		if st, err := os.Stat(f.content.contentPath(id)); err == nil {
			if os.Remove(f.content.contentPath(id)) == nil {
				freed = uint64(st.Size())
				f.forgetVerified(id)
			}
		}
	}
	i.Unlock()
	f.lazyDone(id)
	f.markChanged(id)
	return freed
}

// ClearDownloads frees every downloaded file except those kept on this
// device. Returns bytes freed.
func (f *Filesystem) ClearDownloads() uint64 {
	var freed uint64
	for _, id := range f.contentIDs() {
		inode := f.GetID(id)
		if inode == nil {
			// content for an item onedriver no longer knows: always safe
			if !f.content.IsOpen(id) && !isLocalID(id) {
				if st, err := os.Stat(f.content.contentPath(id)); err == nil &&
					os.Remove(f.content.contentPath(id)) == nil {
					freed += uint64(st.Size())
				}
			}
			continue
		}
		if f.isPinned(inode) {
			continue
		}
		freed += f.freeFile(inode)
	}
	f.lazy.Range(func(k, _ interface{}) bool {
		f.lazy.Delete(k)
		return true
	})
	f.addActivity(Activity{ID: f.root, Path: "/", Kind: "freed"})
	log.Info().Uint64("bytes", freed).Msg("Cleared downloaded files (kept files left alone).")
	return freed
}

// forEachOwnThumbnail visits thumbnails onedriver wrote to the freedesktop
// thumbnail cache.
func forEachOwnThumbnail(fn func(path string, size int64)) {
	cache := thumbCacheDir()
	marker := []byte("Software\x00onedriver")
	head := make([]byte, 256)
	for _, dir := range []string{"normal", "large", "x-large", "xx-large"} {
		entries, err := os.ReadDir(filepath.Join(cache, dir))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".png") {
				continue
			}
			p := filepath.Join(cache, dir, e.Name())
			fd, err := os.Open(p)
			if err != nil {
				continue
			}
			n, _ := fd.Read(head)
			fd.Close()
			if bytes.Contains(head[:n], marker) {
				if info, err := e.Info(); err == nil {
					fn(p, info.Size())
				}
			}
		}
	}
}

// ClearThumbnails deletes the thumbnails onedriver wrote. They are written
// again as folders are viewed. Returns bytes freed.
func (f *Filesystem) ClearThumbnails() uint64 {
	var freed uint64
	forEachOwnThumbnail(func(path string, size int64) {
		if os.Remove(path) == nil {
			freed += uint64(size)
		}
	})
	f.thumbs.mu.Lock()
	f.thumbs.none = make(map[string]uint64)
	f.thumbs.mu.Unlock()
	folderViewM.Lock()
	folderViewSeen = map[string]time.Time{}
	folderViewM.Unlock()
	log.Info().Uint64("bytes", freed).Msg("Cleared thumbnails.")
	return freed
}

// ClearListings forgets cached folder listings; folders are listed from the
// server again when next opened.
func (f *Filesystem) ClearListings() {
	f.forgetListings()
	log.Info().Msg("Cleared folder listings.")
}

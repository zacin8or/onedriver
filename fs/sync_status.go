package fs

// Sync status tracking for desktop integration (file manager emblems, tray
// indicator). Everything here is answered from in-memory state so it is cheap
// enough to call for every file a file manager displays.

import (
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jstaf/onedriver/fs/graph"
	"github.com/rs/zerolog/log"
	bolt "go.etcd.io/bbolt"
)

// SyncStatus is the user-facing sync state of a file or folder.
type SyncStatus string

const (
	StatusUnknown SyncStatus = ""        // not in the metadata cache
	StatusCloud   SyncStatus = "cloud"   // content only on the server
	StatusLocal   SyncStatus = "local"   // content cached locally and current
	StatusPinned  SyncStatus = "pinned"  // "always keep on this device"
	StatusSyncing SyncStatus = "syncing" // uploading, downloading or pending
	StatusError   SyncStatus = "error"   // last transfer failed
)

// Activity is a sync event shown in the tray indicator.
type Activity struct {
	ID     string
	Path   string
	Kind   string // upload, download, freed, error
	Detail string
	Time   time.Time
}

const (
	maxRecentActivity = 50
	maxStatusWalk     = 5000 // max nodes visited when aggregating a folder
	pinSweepInterval  = 5 * time.Minute
)

var bucketPinned = []byte("pinned")

// syncTracker holds in-flight transfers, failures, recent activity and pins.
type syncTracker struct {
	mu        sync.Mutex
	uploads   map[string]string // id -> path at queue time
	downloads map[string]string
	failed    map[string]Activity
	recent    []Activity
	pinned    map[string]bool

	pending  map[string]struct{} // ids whose status changed since last flush
	listener func(paths []string)
	kick     chan struct{} // wakes the pin sweeper
}

func newSyncTracker() *syncTracker {
	return &syncTracker{
		uploads:   make(map[string]string),
		downloads: make(map[string]string),
		failed:    make(map[string]Activity),
		pinned:    make(map[string]bool),
		pending:   make(map[string]struct{}),
		kick:      make(chan struct{}, 1),
	}
}

// SetSyncListener registers a callback receiving mount-relative paths whose
// status changed (including ancestors, since folder status is aggregated).
// Called at most twice a second.
func (f *Filesystem) SetSyncListener(fn func(paths []string)) {
	f.sync.mu.Lock()
	f.sync.listener = fn
	f.sync.mu.Unlock()
}

func (f *Filesystem) markChanged(id string) {
	f.sync.mu.Lock()
	f.sync.pending[id] = struct{}{}
	f.sync.mu.Unlock()
}

func (f *Filesystem) addActivity(a Activity) {
	a.Time = time.Now()
	f.sync.mu.Lock()
	f.sync.recent = append(f.sync.recent, a)
	if len(f.sync.recent) > maxRecentActivity {
		f.sync.recent = f.sync.recent[len(f.sync.recent)-maxRecentActivity:]
	}
	f.sync.pending[a.ID] = struct{}{}
	f.sync.mu.Unlock()
}

// notifyLoop batches status change notifications.
func (f *Filesystem) notifyLoop() {
	for range time.Tick(500 * time.Millisecond) {
		f.sync.mu.Lock()
		if len(f.sync.pending) == 0 || f.sync.listener == nil {
			f.sync.mu.Unlock()
			continue
		}
		ids := f.sync.pending
		f.sync.pending = make(map[string]struct{})
		listener := f.sync.listener
		f.sync.mu.Unlock()

		paths := make(map[string]struct{})
		for id := range ids {
			for inode := f.GetID(id); inode != nil; {
				p := inode.Path()
				if _, seen := paths[p]; seen {
					break
				}
				paths[p] = struct{}{}
				parentID := inode.ParentID()
				if parentID == "" {
					break
				}
				inode = f.GetID(parentID)
			}
		}
		out := make([]string, 0, len(paths))
		for p := range paths {
			out = append(out, p)
		}
		listener(out)
	}
}

// --- transfer hooks ---

func (f *Filesystem) trackUploadQueued(id, path string) {
	f.sync.mu.Lock()
	f.sync.uploads[id] = path
	delete(f.sync.failed, id)
	f.sync.pending[id] = struct{}{}
	f.sync.mu.Unlock()
}

func (f *Filesystem) trackUploadDone(oldID, newID, path string, err error) {
	f.sync.mu.Lock()
	delete(f.sync.uploads, oldID)
	f.sync.pending[oldID] = struct{}{}
	f.sync.pending[newID] = struct{}{}
	f.sync.mu.Unlock()
	if err != nil {
		f.trackFailure(newID, path, "upload failed: "+err.Error())
		return
	}
	f.addActivity(Activity{ID: newID, Path: path, Kind: "upload"})
}

func (f *Filesystem) trackUploadCancelled(id string) {
	f.sync.mu.Lock()
	delete(f.sync.uploads, id)
	f.sync.pending[id] = struct{}{}
	f.sync.mu.Unlock()
}

func (f *Filesystem) trackDownloadStart(id, path string) {
	f.sync.mu.Lock()
	f.sync.downloads[id] = path
	f.sync.pending[id] = struct{}{}
	f.sync.mu.Unlock()
}

func (f *Filesystem) trackDownloadDone(id, path string, err error) {
	f.sync.mu.Lock()
	delete(f.sync.downloads, id)
	if err == nil {
		delete(f.sync.failed, id)
	}
	f.sync.mu.Unlock()
	if err != nil {
		f.trackFailure(id, path, "download failed: "+err.Error())
		return
	}
	f.addActivity(Activity{ID: id, Path: path, Kind: "download"})
}

func (f *Filesystem) trackFailure(id, path, detail string) {
	a := Activity{ID: id, Path: path, Kind: "error", Detail: detail, Time: time.Now()}
	f.sync.mu.Lock()
	f.sync.failed[id] = a
	f.sync.mu.Unlock()
	f.addActivity(a)
}

// --- status computation ---

// hasLocalContent reports whether current content for a file is on disk.
// Uses a size comparison rather than hashing so it stays cheap.
func (f *Filesystem) hasLocalContent(inode *Inode) bool {
	inode.RLock()
	id := inode.DriveItem.ID
	size := inode.DriveItem.Size
	inode.RUnlock()
	if isLocalID(id) {
		return true
	}
	st, err := os.Stat(f.content.contentPath(id))
	return err == nil && uint64(st.Size()) == size
}

// isPinned reports whether the item or any ancestor is pinned.
func (f *Filesystem) isPinned(inode *Inode) bool {
	// never hold sync.mu while taking an inode lock (fetchContent takes them
	// in the opposite order)
	f.sync.mu.Lock()
	none := len(f.sync.pinned) == 0
	f.sync.mu.Unlock()
	if none {
		return false
	}
	for depth := 0; inode != nil && depth < 256; depth++ {
		id := inode.ID()
		f.sync.mu.Lock()
		pinned := f.sync.pinned[id]
		f.sync.mu.Unlock()
		if pinned {
			return true
		}
		parentID := inode.ParentID()
		if parentID == "" {
			return false
		}
		inode = f.GetID(parentID)
	}
	return false
}

func (f *Filesystem) fileStatus(inode *Inode, pinned bool) SyncStatus {
	id := inode.ID()
	f.sync.mu.Lock()
	_, failed := f.sync.failed[id]
	_, up := f.sync.uploads[id]
	_, down := f.sync.downloads[id]
	f.sync.mu.Unlock()
	switch {
	case failed:
		return StatusError
	case up || down || inode.HasChanges():
		return StatusSyncing
	case f.hasLocalContent(inode):
		if pinned {
			return StatusPinned
		}
		return StatusLocal
	case pinned:
		return StatusSyncing // waiting for the pin sweeper to download it
	default:
		return StatusCloud
	}
}

// Status returns the sync status of an item. Folders aggregate the status of
// their already-cached descendants; never touches the network.
func (f *Filesystem) Status(inode *Inode) SyncStatus {
	pinned := f.isPinned(inode)
	if !inode.IsDir() {
		return f.fileStatus(inode, pinned)
	}

	var (
		visited                        int
		anyError, anySyncing, anyCloud bool
	)
	var walk func(dir *Inode)
	walk = func(dir *Inode) {
		dir.RLock()
		children := dir.children
		if children == nil {
			// never listed, so we know nothing is downloaded
			anyCloud = true
		}
		children = append([]string(nil), children...)
		dir.RUnlock()
		for _, childID := range children {
			if visited++; visited > maxStatusWalk || anyError {
				return
			}
			child := f.GetID(childID)
			if child == nil {
				continue
			}
			if child.IsDir() {
				walk(child)
				continue
			}
			switch f.fileStatus(child, pinned) {
			case StatusError:
				anyError = true
			case StatusSyncing:
				anySyncing = true
			case StatusCloud:
				anyCloud = true
			}
		}
	}
	walk(inode)

	switch {
	case anyError:
		return StatusError
	case anySyncing:
		return StatusSyncing
	case pinned:
		if anyCloud {
			return StatusSyncing
		}
		return StatusPinned
	case anyCloud || visited > maxStatusWalk:
		return StatusCloud
	default:
		return StatusLocal
	}
}

// GetCachedPath resolves a mount-relative path using only cached metadata.
func (f *Filesystem) GetCachedPath(path string) *Inode {
	inode := f.GetID(f.root)
	path = strings.Trim(path, "/")
	if path == "" {
		return inode
	}
	for _, name := range strings.Split(path, "/") {
		if inode == nil {
			return nil
		}
		inode.RLock()
		children := append([]string(nil), inode.children...)
		inode.RUnlock()
		var next *Inode
		for _, childID := range children {
			if child := f.GetID(childID); child != nil && strings.EqualFold(child.Name(), name) {
				next = child
				break
			}
		}
		inode = next
	}
	return inode
}

// StatusPath is Status for a mount-relative path.
func (f *Filesystem) StatusPath(path string) SyncStatus {
	inode := f.GetCachedPath(path)
	if inode == nil {
		return StatusUnknown
	}
	return f.Status(inode)
}

// ChildrenStatus returns the status of every cached child of a folder, keyed
// by name. ok is false if the folder isn't cached or was never listed.
func (f *Filesystem) ChildrenStatus(path string) (map[string]SyncStatus, bool) {
	dir := f.GetCachedPath(path)
	if dir == nil || !dir.IsDir() {
		return nil, false
	}
	dir.RLock()
	if dir.children == nil {
		dir.RUnlock()
		return nil, false
	}
	children := append([]string(nil), dir.children...)
	dir.RUnlock()
	out := make(map[string]SyncStatus, len(children))
	for _, id := range children {
		if child := f.GetID(id); child != nil {
			out[child.Name()] = f.Status(child)
		}
	}
	return out, true
}

// IsPinnedPath reports whether a path is itself pinned (not via an ancestor)
// and whether it is pinned via any ancestor.
func (f *Filesystem) IsPinnedPath(path string) (direct bool, inherited bool) {
	inode := f.GetCachedPath(path)
	if inode == nil {
		return false, false
	}
	f.sync.mu.Lock()
	direct = f.sync.pinned[inode.ID()]
	f.sync.mu.Unlock()
	return direct, f.isPinned(inode)
}

// SyncActivity returns in-flight transfers and recent events (newest first).
func (f *Filesystem) SyncActivity() (active []Activity, recent []Activity) {
	f.sync.mu.Lock()
	defer f.sync.mu.Unlock()
	for id, p := range f.sync.uploads {
		active = append(active, Activity{ID: id, Path: p, Kind: "upload"})
	}
	for id, p := range f.sync.downloads {
		active = append(active, Activity{ID: id, Path: p, Kind: "download"})
	}
	for i := len(f.sync.recent) - 1; i >= 0; i-- {
		recent = append(recent, f.sync.recent[i])
	}
	return active, recent
}

// --- pinning ("always keep on this device") ---

func (f *Filesystem) loadPins() {
	f.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketPinned)
		if err != nil {
			return err
		}
		return b.ForEach(func(k, _ []byte) error {
			f.sync.pinned[string(k)] = true
			return nil
		})
	})
}

func (f *Filesystem) setPinned(id string, pinned bool) {
	f.sync.mu.Lock()
	if pinned {
		f.sync.pinned[id] = true
	} else {
		delete(f.sync.pinned, id)
	}
	f.sync.mu.Unlock()
	f.db.Batch(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketPinned)
		if err != nil {
			return err
		}
		if pinned {
			return b.Put([]byte(id), []byte{1})
		}
		return b.Delete([]byte(id))
	})
}

// Pin marks an item to always be kept locally and starts downloading it.
func (f *Filesystem) Pin(path string) error {
	inode, err := f.GetPath(path, f.auth)
	if err != nil || inode == nil {
		return errors.New("no such item: " + path)
	}
	f.setPinned(inode.ID(), true)
	f.markSubtreeChanged(inode)
	select {
	case f.sync.kick <- struct{}{}:
	default:
	}
	return nil
}

// Unpin removes the "always keep" mark from an item and its descendants.
// Content already downloaded stays cached.
func (f *Filesystem) Unpin(path string) error {
	inode := f.GetCachedPath(path)
	if inode == nil {
		return errors.New("no such item: " + path)
	}
	f.forEachCached(inode, func(i *Inode) {
		f.sync.mu.Lock()
		pinned := f.sync.pinned[i.ID()]
		f.sync.mu.Unlock()
		if pinned {
			f.setPinned(i.ID(), false)
		}
		f.markChanged(i.ID())
	})
	return nil
}

// FreeSpace unpins an item and deletes cached content that is safe to drop
// (no pending local changes, not open). Returns bytes freed.
func (f *Filesystem) FreeSpace(path string) (uint64, error) {
	inode := f.GetCachedPath(path)
	if inode == nil {
		return 0, errors.New("no such item: " + path)
	}
	if f.isPinned(inode) {
		// pinned via an ancestor: freeing would just be re-downloaded
		if direct, _ := f.IsPinnedPath(path); !direct {
			return 0, errors.New("a parent folder is set to always keep on this device")
		}
	}
	f.Unpin(path)

	var freed uint64
	f.forEachCached(inode, func(i *Inode) {
		if i.IsDir() {
			return
		}
		id := i.ID()
		f.sync.mu.Lock()
		_, uploading := f.sync.uploads[id]
		_, downloading := f.sync.downloads[id]
		f.sync.mu.Unlock()
		if isLocalID(id) || uploading || downloading || i.HasChanges() {
			return
		}
		i.Lock()
		if !f.content.IsOpen(id) {
			if st, err := os.Stat(f.content.contentPath(id)); err == nil {
				if os.Remove(f.content.contentPath(id)) == nil {
					freed += uint64(st.Size())
					f.forgetVerified(id)
				}
			}
		}
		i.Unlock()
		f.markChanged(id)
	})
	f.addActivity(Activity{ID: inode.ID(), Path: inode.Path(), Kind: "freed"})
	log.Info().Str("path", path).Uint64("bytes", freed).Msg("Freed up space.")
	return freed, nil
}

func (f *Filesystem) markSubtreeChanged(inode *Inode) {
	f.forEachCached(inode, func(i *Inode) { f.markChanged(i.ID()) })
}

// forEachCached visits an item and all cached descendants.
func (f *Filesystem) forEachCached(inode *Inode, fn func(*Inode)) {
	fn(inode)
	if !inode.IsDir() {
		return
	}
	inode.RLock()
	children := append([]string(nil), inode.children...)
	inode.RUnlock()
	for _, childID := range children {
		if child := f.GetID(childID); child != nil {
			f.forEachCached(child, fn)
		}
	}
}

// pinLoop downloads everything under pinned items, on demand and periodically
// (to pick up new remote files).
func (f *Filesystem) pinLoop() {
	timer := time.NewTicker(pinSweepInterval)
	for {
		select {
		case <-f.sync.kick:
		case <-timer.C:
		}
		if f.IsOffline() {
			continue
		}
		f.sync.mu.Lock()
		ids := make([]string, 0, len(f.sync.pinned))
		for id := range f.sync.pinned {
			ids = append(ids, id)
		}
		f.sync.mu.Unlock()
		for _, id := range ids {
			if inode := f.GetID(id); inode != nil {
				f.downloadTree(inode)
			}
		}
	}
}

func (f *Filesystem) downloadTree(inode *Inode) {
	if inode.IsDir() {
		children, err := f.GetChildrenID(inode.ID(), f.auth)
		if err != nil {
			return
		}
		for _, child := range children {
			f.downloadTree(child)
		}
		return
	}
	if f.hasLocalContent(inode) || f.IsOffline() {
		return
	}
	f.fetchContent(inode)
}

// fetchContent downloads a file's content into the cache without leaving it
// open. Mirrors the download path of Open().
func (f *Filesystem) fetchContent(inode *Inode) error {
	path := inode.Path()
	inode.Lock()
	defer inode.Unlock()
	id := inode.DriveItem.ID
	if isLocalID(id) || f.content.IsOpen(id) {
		return nil
	}

	f.trackDownloadStart(id, path)
	tempID := "temp-" + id
	temp, err := f.content.Open(tempID)
	if err != nil {
		f.trackDownloadDone(id, path, err)
		return err
	}
	defer f.content.Delete(tempID)

	size, err := graph.GetItemContentStream(id, f.auth, temp)
	if err == nil && !inode.VerifyChecksum(graph.QuickXORHashStream(temp)) {
		err = errors.New("checksum mismatch")
	}
	if err != nil {
		f.trackDownloadDone(id, path, err)
		return err
	}
	fd, err := f.content.Open(id)
	if err != nil {
		f.trackDownloadDone(id, path, err)
		return err
	}
	temp.Seek(0, 0)
	fd.Seek(0, 0)
	fd.Truncate(0)
	io.Copy(fd, temp)
	if inode.DriveItem.File != nil {
		f.markVerified(id, fd, inode.DriveItem.File.Hashes.QuickXorHash)
	}
	f.content.Close(id)
	inode.DriveItem.Size = size
	f.trackDownloadDone(id, path, nil)
	return nil
}

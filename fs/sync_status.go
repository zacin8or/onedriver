package fs

// Sync status tracking for desktop integration (file manager emblems, tray
// indicator). Everything here is answered from in-memory state so it is cheap
// enough to call for every file a file manager displays.

import (
	"context"
	"errors"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	StatusQueued  SyncStatus = "queued"  // kept on this device, waiting to download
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
	maxQueueListed    = 500  // queue entries returned to UIs
)

var bucketPinned = []byte("pinned")

// syncTracker holds in-flight transfers, failures, recent activity and pins.
type syncTracker struct {
	mu        sync.Mutex
	uploads   map[string]string // id -> path at queue time
	downloads map[string]*download
	failed    map[string]Activity
	recent    []Activity
	pinned    map[string]bool
	queue     []queuedItem    // kept files waiting to download, in order
	queued    map[string]bool // ids in queue

	pending     map[string]struct{} // ids whose status changed since last flush
	listener    func(paths []string)
	onTransfers func()        // called right away when a transfer starts or ends
	kick        chan struct{} // wakes the pin sweeper
	queueReady  chan struct{} // wakes the queue worker
}

func newSyncTracker() *syncTracker {
	return &syncTracker{
		uploads:    make(map[string]string),
		downloads:  make(map[string]*download),
		failed:     make(map[string]Activity),
		pinned:     make(map[string]bool),
		queued:     make(map[string]bool),
		pending:    make(map[string]struct{}),
		kick:       make(chan struct{}, 1),
		queueReady: make(chan struct{}, 1),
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

// SetTransferListener registers a callback run (unbatched) whenever a
// download starts or finishes, so a progress UI can appear promptly.
func (f *Filesystem) SetTransferListener(fn func()) {
	f.sync.mu.Lock()
	f.sync.onTransfers = fn
	f.sync.mu.Unlock()
}

func (f *Filesystem) transfersChanged() {
	f.sync.mu.Lock()
	fn := f.sync.onTransfers
	f.sync.mu.Unlock()
	if fn != nil {
		go fn()
	}
}

// errCancelledByUser is returned when a download was cancelled from the UI.
var errCancelledByUser = errors.New("cancelled by user")

// download is an in-flight content download.
type download struct {
	id, path   string
	pid        uint32
	program    string
	foreground bool // a program is blocked in open() waiting for it
	started    time.Time
	done       uint64 // atomic
	total      uint64 // atomic
	cancel     context.CancelFunc
	byUser     int32 // atomic, 1 if cancelled from the UI
}

func (d *download) progress(done, total uint64) {
	atomic.StoreUint64(&d.done, done)
	atomic.StoreUint64(&d.total, total)
}

// startDownload registers a download. The returned context is cancelled when
// the user cancels it, or when fuseCancel fires (the opening program gave up).
func (f *Filesystem) startDownload(id, path string, pid uint32, foreground bool,
	fuseCancel <-chan struct{}) (*download, context.Context) {
	ctx, cancel := context.WithCancel(context.Background())
	pid, program := callerProcess(pid)
	d := &download{
		id: id, path: path, pid: pid, program: program,
		foreground: foreground, started: time.Now(), cancel: cancel,
	}
	if fuseCancel != nil {
		go func() {
			select {
			case <-fuseCancel:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	f.sync.mu.Lock()
	f.sync.downloads[id] = d
	f.sync.pending[id] = struct{}{}
	f.sync.mu.Unlock()
	f.transfersChanged()
	return d, ctx
}

// finishDownload unregisters a download and records the outcome. It returns
// errCancelledByUser in place of the context error if the user cancelled it.
func (f *Filesystem) finishDownload(d *download, err error) error {
	d.cancel()
	f.sync.mu.Lock()
	if f.sync.downloads[d.id] == d {
		delete(f.sync.downloads, d.id)
	}
	f.sync.pending[d.id] = struct{}{}
	if err == nil {
		delete(f.sync.failed, d.id)
	}
	f.sync.mu.Unlock()
	f.transfersChanged()

	switch {
	case err == nil:
		f.addActivity(Activity{ID: d.id, Path: d.path, Kind: "download"})
	case atomic.LoadInt32(&d.byUser) == 1:
		f.addActivity(Activity{ID: d.id, Path: d.path, Kind: "cancelled"})
		return errCancelledByUser
	case errors.Is(err, context.Canceled):
		// the opening program went away; not worth reporting
	default:
		f.trackFailure(d.id, d.path, "download failed: "+err.Error())
	}
	return err
}

// CancelDownload cancels an in-flight download of the file at path.
func (f *Filesystem) CancelDownload(path string) bool {
	f.sync.mu.Lock()
	defer f.sync.mu.Unlock()
	for _, d := range f.sync.downloads {
		if d.path == path {
			atomic.StoreInt32(&d.byUser, 1)
			d.cancel()
			return true
		}
	}
	return false
}

// Transfer describes an in-flight upload or download for progress UIs.
type Transfer struct {
	Path       string
	Kind       string // download, upload, queued
	Program    string // process name of the program that opened the file
	Pid        uint32
	Done       uint64 // bytes so far (0 for uploads: not tracked)
	Total      uint64 // expected bytes, 0 if unknown
	Elapsed    time.Duration
	Foreground bool // a program is waiting for this download
}

// Transfers lists in-flight transfers (oldest first), then uploads, then up
// to maxQueueListed queued downloads in queue order. queued is the full
// queue length.
func (f *Filesystem) Transfers() (out []Transfer, queued int) {
	f.sync.mu.Lock()
	defer f.sync.mu.Unlock()
	out = make([]Transfer, 0, len(f.sync.downloads)+len(f.sync.uploads))
	now := time.Now()
	for _, d := range f.sync.downloads {
		out = append(out, Transfer{
			Path: d.path, Kind: "download", Program: d.program, Pid: d.pid,
			Done: atomic.LoadUint64(&d.done), Total: atomic.LoadUint64(&d.total),
			Elapsed: now.Sub(d.started), Foreground: d.foreground,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Elapsed > out[j].Elapsed })
	for _, p := range f.sync.uploads {
		out = append(out, Transfer{Path: p, Kind: "upload"})
	}
	for i, item := range f.sync.queue {
		if i >= maxQueueListed {
			break
		}
		out = append(out, Transfer{Path: item.path, Kind: "queued", Total: item.size})
	}
	return out, len(f.sync.queue)
}

// callerProcess maps a FUSE caller (a thread id) to its process id and
// process name.
func callerProcess(tid uint32) (uint32, string) {
	if tid == 0 {
		return 0, ""
	}
	pid := tid
	if status, err := os.ReadFile("/proc/" + strconv.FormatUint(uint64(tid), 10) + "/status"); err == nil {
		for _, line := range strings.Split(string(status), "\n") {
			if strings.HasPrefix(line, "Tgid:") {
				if v, err := strconv.ParseUint(strings.TrimSpace(line[5:]), 10, 32); err == nil {
					pid = uint32(v)
				}
				break
			}
		}
	}
	comm, err := os.ReadFile("/proc/" + strconv.FormatUint(uint64(pid), 10) + "/comm")
	if err != nil {
		return pid, ""
	}
	return pid, strings.TrimSpace(string(comm))
}

// callerComm returns the process name of a FUSE caller, for logging.
func callerComm(tid uint32) string {
	_, comm := callerProcess(tid)
	return comm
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
	queued := f.sync.queued[id]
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
	case pinned || queued:
		return StatusQueued // waiting for the pin sweeper to download it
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
		visited                                   int
		anyError, anySyncing, anyQueued, anyCloud bool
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
			case StatusQueued:
				anyQueued = true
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
	case anyQueued:
		return StatusQueued
	case pinned:
		if anyCloud {
			return StatusQueued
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
	for id, d := range f.sync.downloads {
		active = append(active, Activity{ID: id, Path: d.path, Kind: "download"})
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
	go f.enqueueFirst(inode)
	return nil
}

// Unpin removes the "always keep" mark from an item and its descendants.
// Content already downloaded stays cached.
func (f *Filesystem) Unpin(path string) error {
	inode := f.GetCachedPath(path)
	if inode == nil {
		inode, _ = f.GetPath(path, f.auth)
	}
	if inode == nil {
		return errors.New("no such item: " + path)
	}
	f.dropQueued(path)
	f.forEachItem(inode, func(i *Inode) {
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
		inode, _ = f.GetPath(path, f.auth)
	}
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
	f.forEachItem(inode, func(i *Inode) {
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

// forEachItem is forEachCached, but loads folder contents that aren't known
// yet (from the database or server). For explicit user actions on a folder
// that hasn't been opened since onedriver started.
func (f *Filesystem) forEachItem(inode *Inode, fn func(*Inode)) {
	fn(inode)
	if !inode.IsDir() {
		return
	}
	children, err := f.GetChildrenID(inode.ID(), f.auth)
	if err != nil {
		f.forEachCached(inode, func(i *Inode) {
			if i != inode {
				fn(i)
			}
		})
		return
	}
	for _, child := range children {
		f.forEachItem(child, fn)
	}
}

// pinLoop downloads everything under pinned items, on demand and periodically
// (to pick up new remote files).
type queuedItem struct {
	id, path string
	size     uint64
}

// pinLoop keeps pinned items downloaded. One goroutine finds pinned files
// that aren't downloaded (when kicked by a pin, a delta or a settings change,
// and every check interval) and queues them; another downloads the queue one
// file at a time as soon as anything is queued.
func (f *Filesystem) pinLoop() {
	go f.queueWorker()
	for {
		f.enqueuePinned()
		select {
		case <-f.sync.kick:
		case <-time.After(f.Settings().pinInterval()):
		}
	}
}

// queueWorker downloads queued files in order.
func (f *Filesystem) queueWorker() {
	for {
		if f.IsOffline() {
			f.clearQueue()
		}
		if wait := graph.ThrottleRemaining(); wait > 0 {
			time.Sleep(wait)
			continue
		}
		item, ok := f.popQueue()
		if !ok {
			select {
			case <-f.sync.queueReady:
			case <-time.After(30 * time.Second):
			}
			continue
		}
		inode := f.GetID(item.id)
		if inode != nil && f.isPinned(inode) && !f.hasLocalContent(inode) {
			f.fetchContent(inode)
		}
		f.markChanged(item.id)
	}
}

// enqueuePinned walks every pinned item and queues files not yet downloaded.
func (f *Filesystem) enqueuePinned() {
	if f.IsOffline() || graph.Throttled() {
		return
	}
	f.sync.mu.Lock()
	ids := make([]string, 0, len(f.sync.pinned))
	for id := range f.sync.pinned {
		ids = append(ids, id)
	}
	f.sync.mu.Unlock()
	for _, id := range ids {
		if inode := f.GetID(id); inode != nil {
			f.enqueueTree(inode)
		}
	}
}

// enqueueFirst queues a newly pinned item's files ahead of everything else.
func (f *Filesystem) enqueueFirst(inode *Inode) {
	var items []queuedItem
	f.collectMissing(inode, &items)
	f.sync.mu.Lock()
	front := items[:0]
	for _, item := range items {
		if f.sync.queued[item.id] {
			// already queued further back: move it forward
			for k, q := range f.sync.queue {
				if q.id == item.id {
					f.sync.queue = append(f.sync.queue[:k], f.sync.queue[k+1:]...)
					break
				}
			}
		}
		f.sync.queued[item.id] = true
		f.sync.pending[item.id] = struct{}{}
		front = append(front, item)
	}
	f.sync.queue = append(append([]queuedItem(nil), front...), f.sync.queue...)
	f.sync.mu.Unlock()
	f.queueChanged()
}

// collectMissing lists files under inode that aren't downloaded.
func (f *Filesystem) collectMissing(inode *Inode, out *[]queuedItem) {
	if inode.IsDir() {
		children, err := f.GetChildrenID(inode.ID(), f.auth)
		if err != nil {
			return
		}
		for _, child := range children {
			f.collectMissing(child, out)
		}
		return
	}
	id := inode.ID()
	if isLocalID(id) || f.hasLocalContent(inode) {
		return
	}
	*out = append(*out, queuedItem{id: id, path: inode.Path(), size: inode.Size()})
}

func (f *Filesystem) queueChanged() {
	select {
	case f.sync.queueReady <- struct{}{}:
	default:
	}
	f.transfersChanged()
}

func (f *Filesystem) enqueueTree(inode *Inode) {
	if inode.IsDir() {
		children, err := f.GetChildrenID(inode.ID(), f.auth)
		if err != nil {
			return
		}
		for _, child := range children {
			f.enqueueTree(child)
		}
		return
	}
	id := inode.ID()
	if isLocalID(id) || f.hasLocalContent(inode) {
		return
	}
	item := queuedItem{id: id, path: inode.Path(), size: inode.Size()}
	f.sync.mu.Lock()
	added := !f.sync.queued[id]
	if added {
		f.sync.queued[id] = true
		f.sync.queue = append(f.sync.queue, item)
		f.sync.pending[id] = struct{}{}
	}
	f.sync.mu.Unlock()
	if added {
		f.queueChanged()
	}
}

func (f *Filesystem) popQueue() (queuedItem, bool) {
	f.sync.mu.Lock()
	defer f.sync.mu.Unlock()
	if len(f.sync.queue) == 0 {
		return queuedItem{}, false
	}
	item := f.sync.queue[0]
	f.sync.queue[0] = queuedItem{}
	f.sync.queue = f.sync.queue[1:]
	delete(f.sync.queued, item.id)
	return item, true
}

// dropQueued removes queued files at or under path (mount-relative).
func (f *Filesystem) dropQueued(path string) {
	f.sync.mu.Lock()
	kept := f.sync.queue[:0]
	for _, item := range f.sync.queue {
		if item.path == path || strings.HasPrefix(item.path, strings.TrimSuffix(path, "/")+"/") {
			delete(f.sync.queued, item.id)
			f.sync.pending[item.id] = struct{}{}
			continue
		}
		kept = append(kept, item)
	}
	f.sync.queue = kept
	f.sync.mu.Unlock()
	f.transfersChanged()
}

func (f *Filesystem) clearQueue() {
	f.sync.mu.Lock()
	for _, item := range f.sync.queue {
		f.sync.pending[item.id] = struct{}{}
	}
	f.sync.queue = nil
	f.sync.queued = make(map[string]bool)
	f.sync.mu.Unlock()
	f.transfersChanged()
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

	d, ctx := f.startDownload(id, path, 0, false, nil)
	tempID := "temp-" + id
	temp, err := f.content.Open(tempID)
	if err != nil {
		return f.finishDownload(d, err)
	}
	defer f.content.Delete(tempID)

	size, err := graph.GetItemContentStreamContext(ctx, id, f.auth, temp, inode.DriveItem.Size, d.progress)
	if err == nil && !inode.VerifyChecksum(graph.QuickXORHashStream(temp)) {
		err = errors.New("checksum mismatch")
	}
	if err != nil {
		return f.finishDownload(d, err)
	}
	fd, err := f.content.Open(id)
	if err != nil {
		return f.finishDownload(d, err)
	}
	temp.Seek(0, 0)
	fd.Seek(0, 0)
	fd.Truncate(0)
	io.Copy(fd, temp)
	if inode.DriveItem.File != nil {
		f.markVerified(id, fd, inode.DriveItem.File.Hashes.QuickXorHash)
	}
	f.content.Close(id)
	f.lazyDone(id)
	inode.DriveItem.Size = size
	f.finishDownload(d, nil)
	return nil
}

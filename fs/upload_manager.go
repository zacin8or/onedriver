package fs

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/jstaf/onedriver/fs/graph"
	"github.com/rs/zerolog/log"
	bolt "go.etcd.io/bbolt"
)

const maxUploadsInFlight = 5

var (
	bucketUploads = []byte("uploads")
	// IDs of uploaded items whose server copy still carries the name or parent
	// they had when their upload started (they were renamed mid-upload).
	bucketRenames = []byte("renames")
)

// UploadManager is used to manage and retry uploads.
type UploadManager struct {
	queue         chan *UploadSession
	deletionQueue chan string
	wake          chan struct{} // an upload finished, process it now
	sessions      map[string]*UploadSession
	// Newer content for an item whose upload is still running, keyed like
	// sessions. Starting it alongside the running one would race it for the
	// same path, so it starts once that one is done.
	waiting  map[string]*UploadSession
	inFlight uint8 // number of sessions in flight
	auth     *graph.Auth
	fs       *Filesystem
	db       *bolt.DB

	renamesMu sync.Mutex
	renames   map[string]bool // pending remote renames; true while one is running
}

// NewUploadManager creates a new queue/thread for uploads
func NewUploadManager(duration time.Duration, db *bolt.DB, fs *Filesystem, auth *graph.Auth) *UploadManager {
	manager := UploadManager{
		queue:         make(chan *UploadSession),
		deletionQueue: make(chan string, 1000), // FIXME - why does this chan need to be buffered now???
		wake:          make(chan struct{}, 1),
		sessions:      make(map[string]*UploadSession),
		waiting:       make(map[string]*UploadSession),
		renames:       make(map[string]bool),
		auth:          auth,
		db:            db,
		fs:            fs,
	}
	db.View(func(tx *bolt.Tx) error {
		if b := tx.Bucket(bucketRenames); b != nil {
			b.ForEach(func(key []byte, _ []byte) error {
				manager.renames[string(key)] = false
				return nil
			})
		}
		return nil
	})
	db.View(func(tx *bolt.Tx) error {
		// Add any incomplete sessions from disk - any sessions here were never
		// finished. The most likely cause of this is that the user shut off
		// their computer or closed the program after starting the upload.
		b := tx.Bucket(bucketUploads)
		if b == nil {
			// bucket does not exist yet, bail out early
			return nil
		}
		return b.ForEach(func(key []byte, val []byte) error {
			session := &UploadSession{}
			err := json.Unmarshal(val, session)
			if err != nil {
				log.Error().Err(err).Msg("Failure restoring upload sessions from disk.")
				return err
			}
			if session.getState() != uploadNotStarted {
				manager.inFlight++
			}
			session.cancel(auth) // uploads are currently non-resumable
			manager.sessions[session.ID] = session
			path := "/" + session.Name
			if inode := fs.GetID(session.ID); inode != nil {
				path = inode.Path()
			}
			fs.trackUploadQueued(session.ID, path)
			return nil
		})
	})
	go manager.uploadLoop(duration)
	return &manager
}

// uploadLoop manages the deduplication and tracking of uploads
func (u *UploadManager) uploadLoop(duration time.Duration) {
	ticker := time.NewTicker(duration)
	for {
		select {
		case session := <-u.queue: // new sessions
			// deduplicate sessions for the same item
			if old, exists := u.sessions[session.ID]; exists {
				if old.getState() == uploadStarted {
					// can't stop it mid-request; start this one after it
					u.waiting[session.ID] = session
					u.persist(session.ID, session)
					continue
				}
				old.cancel(u.auth)
			}
			u.persist(session.ID, session)
			u.sessions[session.ID] = session

		case cancelID := <-u.deletionQueue: // remove uploads for deleted items
			delete(u.waiting, cancelID)
			u.finishUpload(cancelID)

		case <-u.wake:
			u.process()

		case <-ticker.C: // periodically start uploads, or remove them if done/failed
			u.process()
		}
	}
}

// process starts queued uploads, retries failed ones, finishes completed ones
// and pushes renames that happened during an upload to the server.
func (u *UploadManager) process() {
	for key, session := range u.sessions {
		switch session.getState() {
		case uploadNotStarted:
			// max active upload sessions are capped at this limit for faster
			// uploads of individual files and also to prevent possible server-
			// side throttling that can cause errors.
			if u.inFlight < maxUploadsInFlight {
				u.inFlight++
				u.refreshTarget(session)
				go func(s *UploadSession) {
					s.Upload(u.auth)
					select {
					case u.wake <- struct{}{}:
					default:
					}
				}(session)
			}

		case uploadErrored:
			if u.inFlight > 0 {
				u.inFlight--
			}
			if next, ok := u.waiting[key]; ok {
				// newer content superseded the failed upload; retry with that
				delete(u.waiting, key)
				session.cancel(u.auth)
				u.sessions[key] = next
				continue
			}
			session.retries++
			if session.retries > 5 {
				log.Error().
					Str("id", session.ID).
					Str("name", session.Name).
					Err(session).
					Int("retries", session.retries).
					Msg("Upload session failed too many times, cancelling session.")
				path := "/" + session.Name
				if inode := u.fs.GetID(session.ID); inode != nil {
					path = inode.Path()
				}
				session.cancel(u.auth)
				session.setState(uploadNotStarted, session.error) // inFlight already released
				u.finishUpload(key)
				u.fs.trackUploadDone(session.OldID, session.ID, path, session)
				continue
			}

			log.Warn().
				Str("id", session.ID).
				Str("name", session.Name).
				Err(session).
				Msg("Upload session failed, will retry from beginning.")
			session.cancel(u.auth) // cancel large sessions
			session.setState(uploadNotStarted, nil)

		case uploadComplete:
			u.complete(key, session)
		}
	}
	u.processRenames()
}

// refreshTarget points a not-yet-started upload of a new file at the file's
// current name and folder, so a file renamed while queued is created under
// its final name.
func (u *UploadManager) refreshTarget(session *UploadSession) {
	if !isLocalID(session.ID) {
		return // existing items are uploaded by ID, name doesn't matter
	}
	inode := u.fs.GetID(session.ID)
	if inode == nil {
		return
	}
	name, parentID := inode.Name(), inode.ParentID()
	session.Lock()
	if session.Name != name || session.ParentID != parentID {
		log.Info().
			Str("id", session.ID).
			Str("oldName", session.Name).
			Str("name", name).
			Msg("Item was renamed before its upload started, uploading under its new name.")
		session.Name = name
		session.ParentID = parentID
	}
	session.Unlock()
}

// complete finishes a successful upload.
func (u *UploadManager) complete(key string, session *UploadSession) {
	log.Info().
		Str("id", session.ID).
		Str("oldID", session.OldID).
		Str("name", session.Name).
		Msg("Upload completed!")

	// ID changed during upload, move to new ID
	if session.OldID != session.ID {
		err := u.fs.MoveID(session.OldID, session.ID)
		if err != nil {
			log.Error().
				Str("id", session.ID).
				Str("oldID", session.OldID).
				Str("name", session.Name).
				Err(err).
				Msg("Could not move inode to new ID!")
		}
	}

	// inode will exist at the new ID now, but we check if inode
	// is nil to see if the item has been deleted since upload start
	if inode := u.fs.GetID(session.ID); inode != nil {
		inode.Lock()
		inode.DriveItem.ETag = session.ETag
		inode.Unlock()

		// a new file renamed or moved while its upload ran: the server copy
		// has the old name, fix that before a delta reverts the local name
		// (renames of items that already had an ID went to the server directly)
		if isLocalID(session.OldID) &&
			(inode.Name() != session.Name || inode.ParentID() != session.ParentID) {
			log.Info().
				Str("id", session.ID).
				Str("uploadedAs", session.Name).
				Str("name", inode.Name()).
				Msg("Item was renamed during its upload, renaming server copy.")
			u.addRename(session.ID)
		}
	}

	// the old ID is the one that was used to add it to the queue.
	// cleanup the session.
	u.finishUpload(key)
	path := "/" + session.Name
	if inode := u.fs.GetID(session.ID); inode != nil {
		path = inode.Path()
	}
	u.fs.trackUploadDone(session.OldID, session.ID, path, nil)

	// content written while this upload ran goes up now, as an update of
	// the item it just created
	if next, ok := u.waiting[key]; ok {
		delete(u.waiting, key)
		next.Lock()
		next.ID = session.ID
		next.OldID = session.ID
		next.Unlock()
		if old, exists := u.sessions[session.ID]; exists {
			// something newer was queued under the new ID already
			old.cancel(u.auth)
		}
		u.persist(session.ID, next)
		u.sessions[session.ID] = next
		u.fs.trackUploadQueued(session.ID, path)
	}
}

// persist writes a session to disk in case the user shuts off their computer
// or kills onedriver prematurely.
func (u *UploadManager) persist(key string, session *UploadSession) {
	contents, _ := json.Marshal(session)
	u.db.Batch(func(tx *bolt.Tx) error {
		b, _ := tx.CreateBucketIfNotExists(bucketUploads)
		return b.Put([]byte(key), contents)
	})
}

// addRename records that an item's server copy needs renaming to match the
// local one.
func (u *UploadManager) addRename(id string) {
	u.renamesMu.Lock()
	if _, exists := u.renames[id]; !exists {
		u.renames[id] = false
	}
	u.renamesMu.Unlock()
	u.db.Batch(func(tx *bolt.Tx) error {
		b, _ := tx.CreateBucketIfNotExists(bucketRenames)
		return b.Put([]byte(id), []byte{})
	})
}

func (u *UploadManager) dropRename(id string) {
	u.renamesMu.Lock()
	delete(u.renames, id)
	u.renamesMu.Unlock()
	u.db.Batch(func(tx *bolt.Tx) error {
		if b := tx.Bucket(bucketRenames); b != nil {
			return b.Delete([]byte(id))
		}
		return nil
	})
}

// RenamePending reports whether an item's server-side name is known to be
// stale. Deltas for it would revert the local name, so they are skipped.
func (u *UploadManager) RenamePending(id string) bool {
	u.renamesMu.Lock()
	defer u.renamesMu.Unlock()
	_, pending := u.renames[id]
	return pending
}

// processRenames starts any pending remote renames that are not running.
func (u *UploadManager) processRenames() {
	if u.fs.IsOffline() {
		return
	}
	u.renamesMu.Lock()
	defer u.renamesMu.Unlock()
	for id, running := range u.renames {
		if !running {
			u.renames[id] = true
			go u.applyRename(id)
		}
	}
}

// applyRename gives the server copy of an item the item's current local name
// and folder.
func (u *UploadManager) applyRename(id string) {
	inode := u.fs.GetID(id)
	if inode == nil {
		u.dropRename(id) // deleted locally since
		return
	}
	name, parentID := inode.Name(), inode.ParentID()
	err := graph.Rename(id, name, parentID, u.auth)
	if err != nil && !strings.Contains(err.Error(), "itemNotFound") {
		log.Warn().Err(err).
			Str("id", id).
			Str("name", name).
			Msg("Could not rename server copy of uploaded item, will retry.")
		u.renamesMu.Lock()
		if _, exists := u.renames[id]; exists {
			u.renames[id] = false
		}
		u.renamesMu.Unlock()
		return
	}
	if err != nil {
		log.Warn().Err(err).Str("id", id).
			Msg("Uploaded item is gone from the server, nothing to rename.")
	} else {
		log.Info().Str("id", id).Str("name", name).Msg("Renamed server copy of uploaded item.")
	}
	u.dropRename(id)
}

// QueueUpload queues an item for upload.
func (u *UploadManager) QueueUpload(inode *Inode) error {
	data := u.fs.getInodeContent(inode)
	session, err := NewUploadSession(inode, data)
	if err == nil {
		u.fs.trackUploadQueued(inode.ID(), inode.Path())
		u.queue <- session
	}
	return err
}

// CancelUpload is used to kill any pending uploads for a session
func (u *UploadManager) CancelUpload(id string) {
	u.fs.trackUploadCancelled(id)
	u.deletionQueue <- id
}

// finishUpload is an internal method that gets called when a session is
// completed. It cancels the session if one was in progress, and then deletes
// it from both memory and disk.
func (u *UploadManager) finishUpload(id string) {
	session, exists := u.sessions[id]
	if exists {
		session.cancel(u.auth)
	}
	u.db.Batch(func(tx *bolt.Tx) error {
		if b := tx.Bucket(bucketUploads); b != nil {
			b.Delete([]byte(id))
		}
		return nil
	})
	// only sessions that were started hold an in-flight slot (failed ones
	// give theirs back when they fail)
	if exists && u.inFlight > 0 {
		switch session.getState() {
		case uploadStarted, uploadComplete:
			u.inFlight--
		}
	}
	delete(u.sessions, id)
}

package fs

// Remembers which cached content files have already been verified against
// the server's QuickXorHash, so Open() doesn't re-hash the whole file every
// time. File managers open files repeatedly (e.g. MIME sniffing), and hashing
// a large video took seconds while holding the inode lock, which also blocked
// stat() on that file.

import (
	"encoding/json"
	"os"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

var bucketVerified = []byte("verified")

type verifiedContent struct {
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
	Hash  string    `json:"hash"`
}

// isVerified reports whether the cache file behind fd was previously verified
// to match hash, and hasn't been modified since.
func (f *Filesystem) isVerified(id string, fd *os.File, hash string) bool {
	if hash == "" {
		return false
	}
	v, ok := f.verified.Load(id)
	if !ok {
		return false
	}
	st, err := fd.Stat()
	if err != nil {
		return false
	}
	vc := v.(verifiedContent)
	return vc.Size == st.Size() && vc.MTime.Equal(st.ModTime()) && strings.EqualFold(vc.Hash, hash)
}

// markVerified records that the cache file behind fd matches hash.
func (f *Filesystem) markVerified(id string, fd *os.File, hash string) {
	st, err := fd.Stat()
	if err != nil || hash == "" {
		return
	}
	vc := verifiedContent{Size: st.Size(), MTime: st.ModTime(), Hash: hash}
	f.verified.Store(id, vc)
	data, _ := json.Marshal(vc)
	f.db.Batch(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketVerified)
		if err != nil {
			return err
		}
		return b.Put([]byte(id), data)
	})
}

func (f *Filesystem) forgetVerified(id string) {
	if _, ok := f.verified.LoadAndDelete(id); !ok {
		return
	}
	f.db.Batch(func(tx *bolt.Tx) error {
		if b := tx.Bucket(bucketVerified); b != nil {
			return b.Delete([]byte(id))
		}
		return nil
	})
}

func (f *Filesystem) loadVerified() {
	f.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketVerified)
		if b == nil {
			return nil
		}
		return b.ForEach(func(k, v []byte) error {
			var vc verifiedContent
			if json.Unmarshal(v, &vc) == nil {
				f.verified.Store(string(k), vc)
			}
			return nil
		})
	})
}

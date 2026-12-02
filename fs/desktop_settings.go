package fs

// User-adjustable desktop integration settings, stored in onedriver's
// database and changed through D-Bus (the GNOME extension's settings window).

import (
	"encoding/json"
	"time"

	bolt "go.etcd.io/bbolt"
)

// DesktopSettings are the options shown in the desktop settings window.
type DesktopSettings struct {
	// CloudThumbnails fills GNOME's thumbnail cache with OneDrive's own
	// thumbnails for files that aren't downloaded.
	CloudThumbnails bool `json:"cloudThumbnails"`
	// BlockThumbnailers stops thumbnail generators from downloading files
	// that aren't on this device.
	BlockThumbnailers bool `json:"blockThumbnailers"`
	// EmbeddedPreviews reads the preview image stored inside Clip Studio and
	// Blender files (downloading only that part of cloud-only files).
	EmbeddedPreviews bool `json:"embeddedPreviews"`
	// PinCheckMinutes is how often kept folders are checked for new files.
	PinCheckMinutes int `json:"pinCheckMinutes"`
}

var (
	bucketSettings     = []byte("settings")
	settingsKeyDesktop = []byte("desktop")
)

func defaultDesktopSettings() DesktopSettings {
	return DesktopSettings{
		CloudThumbnails:   true,
		BlockThumbnailers: true,
		EmbeddedPreviews:  true,
		PinCheckMinutes:   5,
	}
}

func (s *DesktopSettings) normalize() {
	if s.PinCheckMinutes < 1 {
		s.PinCheckMinutes = 1
	}
	if s.PinCheckMinutes > 24*60 {
		s.PinCheckMinutes = 24 * 60
	}
}

func (s DesktopSettings) pinInterval() time.Duration {
	return time.Duration(s.PinCheckMinutes) * time.Minute
}

func (f *Filesystem) loadSettings() {
	s := defaultDesktopSettings()
	f.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketSettings)
		if err != nil {
			return err
		}
		if raw := b.Get(settingsKeyDesktop); raw != nil {
			json.Unmarshal(raw, &s) // unknown/missing keys keep defaults
		}
		return nil
	})
	s.normalize()
	f.settingsM.Lock()
	f.settings = s
	f.settingsM.Unlock()
}

// Settings returns the current desktop settings.
func (f *Filesystem) Settings() DesktopSettings {
	f.settingsM.RLock()
	defer f.settingsM.RUnlock()
	return f.settings
}

// UpdateSettings applies change to the settings, saves them and returns the
// result.
func (f *Filesystem) UpdateSettings(change func(*DesktopSettings)) DesktopSettings {
	f.settingsM.Lock()
	s := f.settings
	change(&s)
	s.normalize()
	f.settings = s
	f.settingsM.Unlock()

	raw, _ := json.Marshal(s)
	f.db.Batch(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(bucketSettings)
		if err != nil {
			return err
		}
		return b.Put(settingsKeyDesktop, raw)
	})
	// the pin interval may have changed
	select {
	case f.sync.kick <- struct{}{}:
	default:
	}
	return s
}

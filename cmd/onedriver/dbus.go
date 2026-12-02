package main

// D-Bus API for desktop integration (file manager emblems/menus, tray).
//
//   bus name:  io.github.onedriver.Sync
//   object:    /io/github/onedriver/Sync
//   interface: io.github.onedriver.Sync1
//
// All paths are absolute filesystem paths under the mountpoint.

import (
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
	"github.com/jstaf/onedriver/fs"
	"github.com/rs/zerolog/log"
)

const (
	dbusName  = "io.github.onedriver.Sync"
	dbusPath  = dbus.ObjectPath("/io/github/onedriver/Sync")
	dbusIface = "io.github.onedriver.Sync1"
)

type syncService struct {
	connM  sync.Mutex
	c      *dbus.Conn // current session bus connection
	fs     *fs.Filesystem
	mounts []string // mountpoint spellings (as given + symlinks resolved)
	mount  string   // canonical (symlinks resolved)
}

// rel converts an absolute path to a mount-relative one.
func (s *syncService) rel(path string) (string, bool) {
	path = filepath.Clean(path)
	for _, m := range s.mounts {
		if path == m {
			return "/", true
		}
		if strings.HasPrefix(path, m+"/") {
			return strings.TrimPrefix(path, m), true
		}
	}
	return "", false
}

// spelling returns which mountpoint spelling path uses ("" if none).
func (s *syncService) spelling(path string) string {
	path = filepath.Clean(path)
	for _, root := range thumbnailRoots(s.mounts) {
		if path == root || strings.HasPrefix(path, root+"/") {
			return root
		}
	}
	return ""
}

func (s *syncService) GetMountpoint() (string, *dbus.Error) {
	return s.mount, nil
}

// GetStatus returns one status per path: cloud, local, pinned, syncing,
// error, or "" if unknown.
func (s *syncService) GetStatus(paths []string) ([]string, *dbus.Error) {
	out := make([]string, len(paths))
	for i, p := range paths {
		if r, ok := s.rel(p); ok {
			out[i] = string(s.fs.StatusPath(r))
		}
	}
	return out, nil
}

// GetChildrenStatus returns (names, statuses) for every cached child of a
// folder. Empty if the folder was never listed. Lets file managers fill a
// whole directory in one round trip.
func (s *syncService) GetChildrenStatus(dir string) ([]string, []string, *dbus.Error) {
	r, ok := s.rel(dir)
	if !ok {
		return nil, nil, nil
	}
	if root := s.spelling(dir); root != "" {
		s.fs.NoteThumbnailRoot(root) // the path as the file manager has it
	}
	s.fs.FolderViewedPath(r) // the Files extension asks when it shows a folder
	m, ok := s.fs.ChildrenStatus(r)
	if !ok {
		return []string{}, []string{}, nil
	}
	names := make([]string, 0, len(m))
	statuses := make([]string, 0, len(m))
	for n, st := range m {
		names = append(names, n)
		statuses = append(statuses, string(st))
	}
	return names, statuses, nil
}

// GetItemInfo returns status plus whether the item is pinned directly or via
// a parent folder.
func (s *syncService) GetItemInfo(path string) (string, bool, bool, *dbus.Error) {
	r, ok := s.rel(path)
	if !ok {
		return "", false, false, nil
	}
	direct, inherited := s.fs.IsPinnedPath(r)
	return string(s.fs.StatusPath(r)), direct, inherited, nil
}

func (s *syncService) Pin(path string) *dbus.Error {
	r, ok := s.rel(path)
	if !ok {
		return dbus.MakeFailedError(errNotInMount)
	}
	if err := s.fs.Pin(r); err != nil {
		return dbus.MakeFailedError(err)
	}
	return nil
}

func (s *syncService) Unpin(path string) *dbus.Error {
	r, ok := s.rel(path)
	if !ok {
		return dbus.MakeFailedError(errNotInMount)
	}
	if err := s.fs.Unpin(r); err != nil {
		return dbus.MakeFailedError(err)
	}
	return nil
}

func (s *syncService) FreeSpace(path string) (uint64, *dbus.Error) {
	r, ok := s.rel(path)
	if !ok {
		return 0, dbus.MakeFailedError(errNotInMount)
	}
	freed, err := s.fs.FreeSpace(r)
	if err != nil {
		return 0, dbus.MakeFailedError(err)
	}
	return freed, nil
}

type activityEntry struct {
	Path   string
	Kind   string
	Detail string
	Time   int64
}

// GetActivity returns (online, in-flight transfers, recent events newest
// first). Entries are (path, kind, detail, unix time).
func (s *syncService) GetActivity() (bool, []activityEntry, []activityEntry, *dbus.Error) {
	active, recent := s.fs.SyncActivity()
	conv := func(in []fs.Activity) []activityEntry {
		out := make([]activityEntry, 0, len(in))
		for _, a := range in {
			var t int64
			if !a.Time.IsZero() {
				t = a.Time.Unix()
			}
			out = append(out, activityEntry{s.abs(a.Path), a.Kind, a.Detail, t})
		}
		return out
	}
	return !s.fs.IsOffline(), conv(active), conv(recent), nil
}

type transferEntry struct {
	Path       string
	Kind       string
	Program    string
	Pid        uint32
	Done       uint64
	Total      uint64
	ElapsedMs  uint64
	Foreground bool
}

// GetTransfers returns in-flight transfers as (path, kind, program, pid,
// bytes done, bytes total, elapsed ms, foreground), followed by queued
// downloads (kind "queued", at most 500), plus the full queue length.
// foreground is true when a program is blocked opening the file. Upload byte
// counts are not tracked.
func (s *syncService) GetTransfers() ([]transferEntry, uint32, *dbus.Error) {
	ts, queued := s.fs.Transfers()
	out := make([]transferEntry, 0, len(ts))
	for _, t := range ts {
		out = append(out, transferEntry{s.abs(t.Path), t.Kind, t.Program, t.Pid,
			t.Done, t.Total, uint64(t.Elapsed.Milliseconds()), t.Foreground})
	}
	return out, uint32(queued), nil
}

// settingsMap converts settings to a{sv} (keys match the JSON names).
func settingsMap(st fs.DesktopSettings) map[string]dbus.Variant {
	return map[string]dbus.Variant{
		"cloudThumbnails":   dbus.MakeVariant(st.CloudThumbnails),
		"blockThumbnailers": dbus.MakeVariant(st.BlockThumbnailers),
		"embeddedPreviews":  dbus.MakeVariant(st.EmbeddedPreviews),
		"pinCheckMinutes":   dbus.MakeVariant(int32(st.PinCheckMinutes)),
	}
}

// GetSettings returns the desktop integration settings.
func (s *syncService) GetSettings() (map[string]dbus.Variant, *dbus.Error) {
	return settingsMap(s.fs.Settings()), nil
}

// SetSetting changes one setting. Emits SettingsChanged.
func (s *syncService) SetSetting(key string, value dbus.Variant) *dbus.Error {
	var bad bool
	st := s.fs.UpdateSettings(func(st *fs.DesktopSettings) {
		switch v := value.Value().(type) {
		case bool:
			switch key {
			case "cloudThumbnails":
				st.CloudThumbnails = v
			case "blockThumbnailers":
				st.BlockThumbnailers = v
			case "embeddedPreviews":
				st.EmbeddedPreviews = v
			default:
				bad = true
			}
		case int32:
			if key == "pinCheckMinutes" {
				st.PinCheckMinutes = int(v)
			} else {
				bad = true
			}
		default:
			bad = true
		}
	})
	if bad {
		return dbus.MakeFailedError(dbusErr("unknown setting or wrong type: " + key))
	}
	if conn := s.conn(); conn != nil {
		conn.Emit(dbusPath, dbusIface+".SettingsChanged", settingsMap(st))
	}
	return nil
}

// GetCacheUsage returns (downloaded bytes, downloaded files, kept bytes,
// kept files, thumbnail bytes, thumbnail files).
func (s *syncService) GetCacheUsage() (uint64, uint64, uint64, uint64, uint64, uint64, *dbus.Error) {
	u := s.fs.CacheUsage()
	return u.Downloaded, u.DownloadedFiles, u.Kept, u.KeptFiles, u.Thumbnails, u.ThumbnailFiles, nil
}

// ClearCache clears "downloads" (all but kept files), "thumbnails" or
// "listings". Returns bytes freed.
func (s *syncService) ClearCache(what string) (uint64, *dbus.Error) {
	switch what {
	case "downloads":
		return s.fs.ClearDownloads(), nil
	case "thumbnails":
		return s.fs.ClearThumbnails(), nil
	case "listings":
		s.fs.ClearListings()
		return 0, nil
	}
	return 0, dbus.MakeFailedError(dbusErr("unknown cache: " + what))
}

func (s *syncService) conn() *dbus.Conn {
	s.connM.Lock()
	defer s.connM.Unlock()
	return s.c
}

// CancelTransfer cancels an in-flight download. A program waiting to open the
// file gets ECANCELED.
func (s *syncService) CancelTransfer(path string) (bool, *dbus.Error) {
	r, ok := s.rel(path)
	if !ok {
		return false, nil
	}
	return s.fs.CancelDownload(r), nil
}

func (s *syncService) abs(rel string) string {
	if rel == "/" || rel == "" {
		return s.mount
	}
	return s.mount + "/" + strings.TrimPrefix(rel, "/")
}

type dbusErr string

func (e dbusErr) Error() string { return string(e) }

const errNotInMount = dbusErr("path is not inside the onedriver mount")

// startDBus exports the sync service on the session bus and keeps it
// exported: onedriver outlives login sessions, and the session bus restarts
// on logout, so a dropped connection is re-established. Failures are logged
// and otherwise ignored; the filesystem works without D-Bus.
func startDBus(filesystem *fs.Filesystem, mountpoint string) {
	canonical := mountpoint
	if p, err := filepath.EvalSymlinks(filepath.Dir(mountpoint)); err == nil {
		canonical = filepath.Join(p, filepath.Base(mountpoint))
	}
	svc := &syncService{fs: filesystem, mount: canonical, mounts: []string{canonical}}
	if canonical != mountpoint {
		svc.mounts = append(svc.mounts, mountpoint)
	}
	filesystem.SetThumbnailRoots(thumbnailRoots(svc.mounts))

	go func() {
		const maxDelay = 30 * time.Second
		delay := time.Second
		failures := 0
		for {
			conn, err := serveDBus(svc)
			if err == nil {
				log.Info().Str("name", dbusName).Msg("Desktop integration D-Bus service started.")
				delay, failures = time.Second, 0
				<-conn.Context().Done()
				log.Info().Msg("Lost the session bus connection, reconnecting.")
			} else {
				if failures == 0 {
					log.Warn().Err(err).Msg("Desktop integration D-Bus service unavailable, will keep retrying.")
				}
				failures++
			}
			time.Sleep(delay)
			if delay *= 2; delay > maxDelay {
				delay = maxDelay
			}
		}
	}()
}

// thumbnailRoots lists the mountpoint spellings file managers may use. On
// Fedora Atomic /home is a symlink to /var/home and both appear in URIs.
func thumbnailRoots(mounts []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, m := range mounts {
		add(m)
		if strings.HasPrefix(m, "/var/home/") {
			add(strings.TrimPrefix(m, "/var"))
		}
	}
	return out
}

// serveDBus connects to the session bus, exports svc and claims the bus name.
func serveDBus(svc *syncService) (*dbus.Conn, error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*dbus.Conn, error) {
		conn.Close()
		return nil, err
	}
	if err := conn.Export(svc, dbusPath, dbusIface); err != nil {
		return fail(err)
	}
	node := &introspect.Node{
		Name: string(dbusPath),
		Interfaces: []introspect.Interface{
			introspect.IntrospectData,
			{
				Name:    dbusIface,
				Methods: introspect.Methods(svc),
				Signals: []introspect.Signal{
					{Name: "StatusChanged", Args: []introspect.Arg{{Name: "paths", Type: "as"}}},
					{Name: "TransfersChanged"},
					{Name: "SettingsChanged", Args: []introspect.Arg{{Name: "settings", Type: "a{sv}"}}},
				},
			},
		},
	}
	conn.Export(introspect.NewIntrospectable(node), dbusPath, "org.freedesktop.DBus.Introspectable")

	reply, err := conn.RequestName(dbusName, dbus.NameFlagDoNotQueue)
	if err != nil {
		return fail(err)
	}
	if reply != dbus.RequestNameReplyPrimaryOwner {
		return fail(dbusErr("bus name " + dbusName + " is taken (another onedriver mount?)"))
	}

	svc.fs.SetSyncListener(func(paths []string) {
		abs := make([]string, len(paths))
		for i, p := range paths {
			abs[i] = svc.abs(p)
		}
		conn.Emit(dbusPath, dbusIface+".StatusChanged", abs)
	})
	svc.fs.SetTransferListener(func() {
		conn.Emit(dbusPath, dbusIface+".TransfersChanged")
	})
	svc.connM.Lock()
	svc.c = conn
	svc.connM.Unlock()
	return conn, nil
}

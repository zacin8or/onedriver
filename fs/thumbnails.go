package fs

// Thumbnail cache seeding. Desktop thumbnailers read a file's content, which
// onedriver can only provide by downloading the whole file. Instead, when a
// folder is listed onedriver writes thumbnails straight into the shared
// freedesktop thumbnail cache (~/.cache/thumbnails), using:
//
//   - OneDrive's own thumbnails for files that aren't downloaded, and
//   - the preview embedded in Clip Studio / Blender files (from the local copy,
//     or by downloading only the part of the file that holds it).
//
// File managers find a valid cached thumbnail and never run a thumbnailer.
// If a thumbnailer opens a cloud-only file anyway (it raced the seeding), the
// open waits for that file's thumbnail to be written and then fails, so the
// file manager reloads the file and picks the cached thumbnail up.

import (
	"bytes"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"image"
	_ "image/jpeg" // OneDrive thumbnails are JPEG
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jstaf/onedriver/fs/graph"
	"github.com/rs/zerolog/log"
)

// GNOME thumbnail cache sizes and the matching Graph custom thumbnail sizes.
var thumbSizes = []struct {
	dir   string
	px    int
	graph string
}{
	{"normal", 128, "c128x128"},
	{"large", 256, "c256x256"},
	{"x-large", 512, "c512x512"},
}

// graphThumbSizes is what's requested from OneDrive: only the largest; the
// smaller sizes are scaled locally (a third of the requests).
func graphThumbSizes() []string {
	return []string{thumbSizes[len(thumbSizes)-1].graph}
}

const (
	thumbWorkers     = 4
	thumbSyncTimeout = 15 * time.Second
	thumbMaxBytes    = 8 << 20
)

// thumbSem bounds thumbnail work across all folders.
var thumbSem = make(chan struct{}, thumbWorkers)

type thumbSeeder struct {
	mu       sync.Mutex
	roots    []string                 // absolute mountpoint spellings
	used     map[string]bool          // spellings a file manager was seen using
	busyDirs map[string]bool          // dirs being seeded
	inflight map[string]chan struct{} // file id -> done
	none     map[string]uint64        // file id -> mtime known to have no thumbnail
}

func newThumbSeeder() *thumbSeeder {
	return &thumbSeeder{
		busyDirs: make(map[string]bool),
		inflight: make(map[string]chan struct{}),
		none:     make(map[string]uint64),
	}
}

// SetThumbnailRoots sets the absolute mountpoint spellings that file
// managers may use (for example /home/u/OneDrive and /var/home/u/OneDrive).
// Thumbnails are keyed by URI, so each spelling gets its own cache entry.
func (f *Filesystem) SetThumbnailRoots(roots []string) {
	f.thumbs.mu.Lock()
	f.thumbs.roots = append([]string(nil), roots...)
	f.thumbs.mu.Unlock()
}

// thumbJob is a snapshot of what's needed to seed one file's thumbnail.
type thumbJob struct {
	id, name, path string // path is mount-relative
	mtime, size    uint64
	local          bool
	allSizes       bool // write every size, not just the one file managers use
}

// sizes returns the sizes to write. Ahead of time only x-large (512 px, what
// GNOME Files requests) is written; when a thumbnailer asks for a file the
// file manager wanted a size that wasn't there, so every size is written.
func (job thumbJob) sizes() []struct {
	dir   string
	px    int
	graph string
} {
	if job.allSizes {
		return thumbSizes
	}
	return thumbSizes[len(thumbSizes)-1:]
}

func (f *Filesystem) newThumbJob(inode *Inode) thumbJob {
	return thumbJob{
		id: inode.ID(), name: inode.Name(), path: inode.Path(),
		mtime: inode.ModTime(), size: inode.Size(), local: f.hasLocalContent(inode),
	}
}

// --- freedesktop thumbnail cache ---

func thumbCacheDir() string {
	if dir := os.Getenv("XDG_CACHE_HOME"); dir != "" {
		return filepath.Join(dir, "thumbnails")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "thumbnails")
}

// fileURI escapes a path the way GLib's g_filename_to_uri does.
func fileURI(path string) string {
	const keep = "!$&'()*+,;=:@/-._~"
	var b strings.Builder
	b.WriteString("file://")
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte(keep, c) >= 0 {
			b.WriteByte(c)
		} else {
			b.WriteString("%" + strings.ToUpper(hex.EncodeToString([]byte{c})))
		}
	}
	return b.String()
}

func thumbName(uri string) string {
	sum := md5.Sum([]byte(uri))
	return hex.EncodeToString(sum[:]) + ".png"
}

// NoteThumbnailRoot records which mountpoint spelling a file manager uses, so
// thumbnails are only written for spellings that are actually used.
func (f *Filesystem) NoteThumbnailRoot(root string) {
	f.thumbs.mu.Lock()
	if f.thumbs.used == nil {
		f.thumbs.used = make(map[string]bool)
	}
	f.thumbs.used[root] = true
	f.thumbs.mu.Unlock()
}

func (f *Filesystem) thumbURIs(path string) []string {
	f.thumbs.mu.Lock()
	roots := f.thumbs.roots
	var used []string
	for _, r := range roots {
		if f.thumbs.used[r] {
			used = append(used, r)
		}
	}
	f.thumbs.mu.Unlock()
	if len(used) > 0 {
		roots = used // until a file manager is seen, write every spelling
	}
	out := make([]string, 0, len(roots))
	for _, root := range roots {
		out = append(out, fileURI(root+"/"+strings.TrimPrefix(path, "/")))
	}
	return out
}

// thumbMTime reads Thumb::MTime from a cached thumbnail (-1 if unreadable).
func thumbMTime(file string) int64 {
	fd, err := os.Open(file)
	if err != nil {
		return -1
	}
	defer fd.Close()
	head := make([]byte, 4096)
	n, _ := fd.Read(head)
	key := []byte("Thumb::MTime\x00")
	i := bytes.Index(head[:n], key)
	if i < 0 {
		return -1
	}
	rest := head[i+len(key) : n]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	v, err := strconv.ParseInt(string(rest[:end]), 10, 64)
	if err != nil {
		return -1
	}
	return v
}

// hasThumbnail reports whether every URI has a current thumbnail at every
// size we write.
func (f *Filesystem) hasThumbnail(job thumbJob) bool {
	cache := thumbCacheDir()
	for _, uri := range f.thumbURIs(job.path) {
		name := thumbName(uri)
		for _, s := range job.sizes() {
			if thumbMTime(filepath.Join(cache, s.dir, name)) != int64(job.mtime) {
				return false
			}
		}
	}
	return true
}

// encodeThumb encodes img as PNG with the freedesktop metadata chunks.
func encodeThumb(img image.Image, uri string, mtime uint64) ([]byte, error) {
	var buf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&buf, img); err != nil {
		return nil, err
	}
	raw := buf.Bytes()
	const ihdrEnd = 8 + 4 + 4 + 13 + 4 // signature + IHDR chunk
	var out bytes.Buffer
	out.Write(raw[:ihdrEnd])
	for _, kv := range [][2]string{
		{"Software", "onedriver"},
		{"Thumb::URI", uri},
		{"Thumb::MTime", strconv.FormatUint(mtime, 10)},
	} {
		data := append([]byte("tEXt"), []byte(kv[0]+"\x00"+kv[1])...)
		binary.Write(&out, binary.BigEndian, uint32(len(data)-4))
		out.Write(data)
		binary.Write(&out, binary.BigEndian, crc32.ChecksumIEEE(data))
	}
	out.Write(raw[ihdrEnd:])
	return out.Bytes(), nil
}

// writeThumb stores img (already sized for sizeDir) for every URI of job.
func (f *Filesystem) writeThumb(job thumbJob, sizeDir string, img image.Image) error {
	cache := thumbCacheDir()
	dir := filepath.Join(cache, sizeDir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for _, uri := range f.thumbURIs(job.path) {
		data, err := encodeThumb(img, uri, job.mtime)
		if err != nil {
			return err
		}
		name := thumbName(uri)
		tmp, err := os.CreateTemp(dir, ".onedriver-*.png")
		if err != nil {
			return err
		}
		_, err = tmp.Write(data)
		tmp.Close()
		if err == nil {
			err = os.Rename(tmp.Name(), filepath.Join(dir, name))
		}
		if err != nil {
			os.Remove(tmp.Name())
			return err
		}
		// a failed attempt from before would otherwise linger
		os.Remove(filepath.Join(cache, "fail", "gnome-thumbnail-factory", name))
	}
	return nil
}

// --- seeding ---

// seedDirAsync seeds thumbnails for a folder's files in the background.
// Called when a folder is opened; cheap when everything is already cached.
func (f *Filesystem) seedDirAsync(dir *Inode) {
	s := f.Settings()
	if !s.CloudThumbnails && !s.EmbeddedPreviews {
		return
	}
	dirID := dir.ID()
	f.thumbs.mu.Lock()
	if f.thumbs.busyDirs[dirID] || len(f.thumbs.roots) == 0 {
		f.thumbs.mu.Unlock()
		return
	}
	f.thumbs.busyDirs[dirID] = true
	f.thumbs.mu.Unlock()

	go func() {
		defer func() {
			f.thumbs.mu.Lock()
			delete(f.thumbs.busyDirs, dirID)
			f.thumbs.mu.Unlock()
		}()
		f.seedDir(dirID, s)
	}()
}

func (f *Filesystem) seedDir(dirID string, s DesktopSettings) {
	if graph.Throttled() {
		return
	}
	children, err := f.GetChildrenID(dirID, f.auth)
	if err != nil {
		return
	}
	var embedded, cloud []thumbJob
	for _, child := range children {
		if child.IsDir() || isLocalID(child.ID()) {
			continue
		}
		job := f.newThumbJob(child)
		f.thumbs.mu.Lock()
		noneAt, known := f.thumbs.none[job.id]
		f.thumbs.mu.Unlock()
		if known && noneAt == job.mtime {
			continue
		}
		switch {
		case s.EmbeddedPreviews && embeddedPreviewKind(job.name) != nil:
			if !f.hasThumbnail(job) {
				embedded = append(embedded, job)
			}
		case s.CloudThumbnails && !job.local:
			// downloaded files are left to the desktop's own thumbnailers
			if !f.hasThumbnail(job) {
				cloud = append(cloud, job)
			}
		}
	}
	log.Debug().Str("dirID", dirID).Int("embedded", len(embedded)).Int("cloud", len(cloud)).
		Msg("Seeding thumbnails.")
	if len(embedded)+len(cloud) == 0 {
		return
	}

	var urls map[string]graph.ThumbnailURLs
	if len(cloud) > 0 && !f.IsOffline() {
		urls, err = graph.GetChildrenThumbnails(dirID, f.auth, graphThumbSizes())
		if err != nil {
			log.Debug().Err(err).Str("dirID", dirID).Msg("Could not list cloud thumbnails.")
		}
	}

	jobs := make(chan func(), len(embedded)+len(cloud))
	for _, job := range embedded {
		job := job
		jobs <- func() { f.seedOne(job, nil) }
	}
	for _, job := range cloud {
		job := job
		u := urls[job.id]
		jobs <- func() {
			if u == nil {
				f.markNoThumb(job)
				return
			}
			f.seedOne(job, u)
		}
	}
	close(jobs)
	var wg sync.WaitGroup
	for i := 0; i < thumbWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for fn := range jobs {
				fn()
			}
		}()
	}
	wg.Wait()
}

func (f *Filesystem) markNoThumb(job thumbJob) {
	f.thumbs.mu.Lock()
	f.thumbs.none[job.id] = job.mtime
	f.thumbs.mu.Unlock()
}

// seedOne writes one file's thumbnails, deduplicating concurrent requests.
// urls may be nil (they are looked up if needed).
func (f *Filesystem) seedOne(job thumbJob, urls graph.ThumbnailURLs) error {
	f.thumbs.mu.Lock()
	if done, busy := f.thumbs.inflight[job.id]; busy {
		f.thumbs.mu.Unlock()
		<-done
		return nil
	}
	done := make(chan struct{})
	f.thumbs.inflight[job.id] = done
	f.thumbs.mu.Unlock()
	defer func() {
		f.thumbs.mu.Lock()
		delete(f.thumbs.inflight, job.id)
		f.thumbs.mu.Unlock()
		close(done)
	}()

	if f.hasThumbnail(job) {
		return nil
	}
	if graph.Throttled() && !job.local {
		return graph.ErrThrottled
	}
	thumbSem <- struct{}{}
	err := f.produceThumb(job, urls)
	<-thumbSem
	if err != nil {
		f.markNoThumb(job)
		log.Debug().Err(err).Str("path", job.path).Msg("No thumbnail.")
	}
	return err
}

func (f *Filesystem) produceThumb(job thumbJob, urls graph.ThumbnailURLs) error {
	s := f.Settings()
	if parse := embeddedPreviewKind(job.name); parse != nil && s.EmbeddedPreviews {
		img, err := parse(f.contentReader(job), job.size)
		if err == nil {
			for _, size := range job.sizes() {
				if err := f.writeThumb(job, size.dir, scaleToFit(img, size.px)); err != nil {
					return err
				}
			}
			log.Debug().Str("path", job.path).Bool("local", job.local).Msg("Wrote embedded preview thumbnail.")
			return nil
		}
		if job.local || !s.CloudThumbnails {
			return err
		}
		// fall back to OneDrive's thumbnail
	}
	if job.local || !s.CloudThumbnails || f.IsOffline() {
		return errNoPreview
	}
	if urls == nil {
		var err error
		if urls, err = graph.GetItemThumbnails(job.id, f.auth, graphThumbSizes()); err != nil {
			return err
		}
		if urls == nil {
			return errNoPreview
		}
	}
	u := urls[graphThumbSizes()[0]]
	if u == "" {
		return errNoPreview
	}
	data, err := graph.GetPreauthenticated(u, thumbMaxBytes)
	if err != nil {
		return err
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return err
	}
	for _, size := range job.sizes() {
		if err := f.writeThumb(job, size.dir, scaleToFit(img, size.px)); err != nil {
			return err
		}
	}
	log.Debug().Str("path", job.path).Msg("Wrote OneDrive thumbnail.")
	return nil
}

// contentReader reads from the local copy when there is one, otherwise with
// HTTP range requests.
func (f *Filesystem) contentReader(job thumbJob) readAtFunc {
	if job.local {
		path := f.content.contentPath(job.id)
		return func(off, length uint64) ([]byte, error) {
			fd, err := os.Open(path)
			if err != nil {
				return nil, err
			}
			defer fd.Close()
			buf := make([]byte, length)
			n, err := fd.ReadAt(buf, int64(off))
			if n == len(buf) {
				err = nil
			}
			return buf[:n], err
		}
	}
	return func(off, length uint64) ([]byte, error) {
		if f.IsOffline() {
			return nil, errors.New("offline")
		}
		return graph.GetItemContentRange(job.id, f.auth, off, length)
	}
}

// --- thumbnailer detection ---

// procStat returns a process's name and parent pid.
func procStat(pid uint32) (string, uint32) {
	raw, err := os.ReadFile("/proc/" + strconv.FormatUint(uint64(pid), 10) + "/stat")
	if err != nil {
		return "", 0
	}
	s := string(raw)
	lp, rp := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if lp < 0 || rp < lp {
		return "", 0
	}
	fields := strings.Fields(s[rp+1:])
	if len(fields) < 2 {
		return "", 0
	}
	ppid, _ := strconv.ParseUint(fields[1], 10, 32)
	return s[lp+1 : rp], uint32(ppid)
}

// isThumbnailer reports whether a FUSE caller is a thumbnail generator: a
// process (or ancestor) named like one, or anything sandboxed by bwrap on
// behalf of the file manager.
func isThumbnailer(tid uint32) bool {
	pid, _ := callerProcess(tid)
	sandboxed := false
	for i := 0; i < 12 && pid > 1; i++ {
		comm, ppid := procStat(pid)
		lower := strings.ToLower(comm)
		switch {
		case strings.Contains(lower, "thumb"):
			return true
		case lower == "bwrap":
			sandboxed = true
		case sandboxed && lower == "nautilus":
			return true
		}
		pid = ppid
	}
	return false
}

// serveThumbnailerOpen handles a thumbnailer opening a file that isn't
// downloaded: write the thumbnail ourselves (bounded wait), and tell the
// caller to fail instead of downloading.
func (f *Filesystem) serveThumbnailerOpen(inode *Inode) {
	f.FolderViewed(inode.ParentID())
	job := f.newThumbJob(inode)
	job.allSizes = true // the file manager wants a size that may not exist yet
	f.thumbs.mu.Lock()
	noneAt, known := f.thumbs.none[job.id]
	f.thumbs.mu.Unlock()
	if known && noneAt == job.mtime {
		return
	}
	done := make(chan struct{})
	go func() {
		f.seedOne(job, nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(thumbSyncTimeout):
		return
	}
	if f.hasThumbnail(job) {
		go f.nudgeFileManager(job)
	}
}

// nudgeFileManager makes file managers pick up a thumbnail that was written
// after their thumbnailer had already been turned away. The thumbnail
// factory records the failure once the thumbnailer exits; after that, the
// failure record is removed and the file's attributes are "changed" (chmod
// to the same mode, which onedriver treats as a no-op) so inotify tells the
// file manager to reload the file, and it finds the cached thumbnail.
func (f *Filesystem) nudgeFileManager(job thumbJob) {
	time.Sleep(2 * time.Second)
	cache := thumbCacheDir()
	for _, uri := range f.thumbURIs(job.path) {
		os.Remove(filepath.Join(cache, "fail", "gnome-thumbnail-factory", thumbName(uri)))
	}
	f.thumbs.mu.Lock()
	roots := f.thumbs.roots
	f.thumbs.mu.Unlock()
	if len(roots) == 0 {
		return
	}
	abs := roots[0] + "/" + strings.TrimPrefix(job.path, "/")
	if st, err := os.Stat(abs); err == nil {
		os.Chmod(abs, st.Mode().Perm())
	}
}

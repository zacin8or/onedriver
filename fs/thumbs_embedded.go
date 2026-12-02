package fs

// Previews embedded in application files, read without the whole file:
//
//   - Blender (.blend): a TEST block near the start holds an RGBA thumbnail.
//     Files may be zstd or gzip compressed; only the start is decompressed.
//   - Clip Studio Paint (.clip): an SQLite database in the "CHNKSQLi" chunk
//     near the end holds a PNG in the CanvasPreview table.

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// readAtFunc returns length bytes starting at off.
type readAtFunc func(off, length uint64) ([]byte, error)

var errNoPreview = errors.New("no embedded preview")

// embeddedPreviewKind returns the parser for a file name, or nil.
func embeddedPreviewKind(name string) func(readAtFunc, uint64) (image.Image, error) {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".blend"):
		return blendPreview
	case strings.HasSuffix(lower, ".clip"):
		return clipPreview
	}
	return nil
}

// --- Blender ---

// Bytes fetched from the start of a .blend file: the preview is usually in
// the first few hundred KB, compressed or not.
var blendHeadSteps = []uint64{256 << 10, 2 << 20}

const blendHeadMax = 8 << 20 // decompressed bytes examined at most

func blendPreview(read readAtFunc, size uint64) (image.Image, error) {
	var head []byte
	for _, step := range blendHeadSteps {
		if step > size {
			step = size
		}
		more, err := read(uint64(len(head)), step-uint64(len(head)))
		if err != nil {
			return nil, err
		}
		head = append(head, more...)
		img, err := blendPreviewFrom(head)
		if err == nil || err != errNoPreview || step == size {
			return img, err
		}
	}
	return nil, errNoPreview
}

func blendPreviewFrom(head []byte) (image.Image, error) {
	switch {
	case bytes.HasPrefix(head, []byte{0x28, 0xb5, 0x2f, 0xfd}): // zstd
		dec, err := zstd.NewReader(bytes.NewReader(head), zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, err
		}
		head, _ = io.ReadAll(io.LimitReader(dec, blendHeadMax)) // truncated input is expected
		dec.Close()
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}): // gzip
		gz, err := gzip.NewReader(bytes.NewReader(head))
		if err != nil {
			return nil, err
		}
		head, _ = io.ReadAll(io.LimitReader(gz, blendHeadMax))
	}
	return parseBlendThumbnail(head)
}

// parseBlendThumbnail walks .blend file blocks until the TEST block.
func parseBlendThumbnail(b []byte) (image.Image, error) {
	if len(b) < 12 || string(b[:7]) != "BLENDER" {
		return nil, errors.New("not a blend file")
	}
	var (
		order   binary.ByteOrder = binary.LittleEndian
		pos     int
		ptrSize int
		large   bool // Blender 5+ header with 64-bit block lengths
	)
	switch b[7] {
	case '_', '-': // "BLENDER-v405": pointer size, endianness, version
		ptrSize = 4
		if b[7] == '-' {
			ptrSize = 8
		}
		if b[8] == 'V' {
			order = binary.BigEndian
		}
		pos = 12
	default: // "BLENDER17-01v0500": header size, format version, endianness, version
		hdr, err := strconv.Atoi(string(b[7:9]))
		if err != nil || hdr < 12 || len(b) < hdr {
			return nil, errors.New("unknown blend header")
		}
		if b[12] == 'V' {
			order = binary.BigEndian
		}
		large, ptrSize, pos = true, 8, hdr
	}

	for {
		var code string
		var length, headSize int
		if large { // code, sdna, old pointer (8), length (8), count (8)
			headSize = 32
			if pos+headSize > len(b) {
				return nil, errNoPreview
			}
			code = string(b[pos : pos+4])
			length = int(order.Uint64(b[pos+16 : pos+24]))
		} else { // code, length, old pointer, sdna, count
			headSize = 16 + ptrSize
			if pos+headSize > len(b) {
				return nil, errNoPreview
			}
			code = string(b[pos : pos+4])
			length = int(int32(order.Uint32(b[pos+4 : pos+8])))
		}
		data := pos + headSize
		if length < 0 || code == "ENDB" {
			return nil, errNoPreview
		}
		if code == "TEST" {
			if data+8 > len(b) {
				return nil, errNoPreview
			}
			w := int(int32(order.Uint32(b[data:])))
			h := int(int32(order.Uint32(b[data+4:])))
			px := data + 8
			if w <= 0 || h <= 0 || w > 4096 || h > 4096 || px+w*h*4 > len(b) {
				return nil, errNoPreview
			}
			img := image.NewNRGBA(image.Rect(0, 0, w, h))
			for y := 0; y < h; y++ { // stored bottom row first
				copy(img.Pix[y*img.Stride:y*img.Stride+w*4], b[px+(h-1-y)*w*4:px+(h-y)*w*4])
			}
			return img, nil
		}
		pos = data + length
		if pos > len(b) {
			return nil, errNoPreview
		}
	}
}

// --- Clip Studio Paint ---

var clipSQLiteMarker = []byte("CHNKSQLi")

// Bytes fetched from the end of a .clip file, growing until the SQLite chunk
// is found. Its size grows with the number of layers.
var clipTailSteps = []uint64{4 << 20, 16 << 20, 48 << 20}

func clipPreview(read readAtFunc, size uint64) (image.Image, error) {
	var tail []byte // the last len(tail) bytes of the file
	for _, step := range clipTailSteps {
		if step > size {
			step = size
		}
		have := uint64(len(tail))
		more, err := read(size-step, step-have)
		if err != nil {
			return nil, err
		}
		tail = append(more, tail...)
		if i := bytes.LastIndex(tail, clipSQLiteMarker); i >= 0 && i+16 <= len(tail) {
			dbLen := binary.BigEndian.Uint64(tail[i+8 : i+16])
			dbStart := uint64(i + 16)
			if dbStart+dbLen > uint64(len(tail)) {
				return nil, errNoPreview
			}
			blob, err := sqliteFindPNG(tail[dbStart:dbStart+dbLen], "CanvasPreview")
			if err != nil {
				return nil, err
			}
			return png.Decode(bytes.NewReader(blob))
		}
		if step == size {
			break
		}
	}
	return nil, errNoPreview
}

// --- minimal read-only SQLite reader ---

type sqliteDB struct {
	b        []byte
	pageSize int
	usable   int
}

var pngSignature = []byte("\x89PNG\r\n\x1a\n")

// sqliteFindPNG returns the first PNG blob stored in table.
func sqliteFindPNG(b []byte, table string) ([]byte, error) {
	if len(b) < 100 || string(b[:16]) != "SQLite format 3\x00" {
		return nil, errors.New("not an SQLite database")
	}
	db := &sqliteDB{b: b, pageSize: int(binary.BigEndian.Uint16(b[16:18]))}
	if db.pageSize == 1 {
		db.pageSize = 65536
	}
	db.usable = db.pageSize - int(b[20])
	if db.pageSize < 512 || db.usable < 480 {
		return nil, errors.New("bad SQLite page size")
	}

	// sqlite_schema (page 1): type, name, tbl_name, rootpage, sql
	root := 0
	err := db.scanTable(1, func(rec []interface{}) bool {
		if len(rec) >= 4 && rec[0] == "table" && rec[1] == table {
			if n, ok := rec[3].(int64); ok {
				root = int(n)
			}
			return false
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if root == 0 {
		return nil, errNoPreview
	}
	var found []byte
	err = db.scanTable(root, func(rec []interface{}) bool {
		for _, v := range rec {
			if blob, ok := v.([]byte); ok && bytes.HasPrefix(blob, pngSignature) {
				found = blob
				return false
			}
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if found == nil {
		return nil, errNoPreview
	}
	return found, nil
}

func (db *sqliteDB) page(n int) ([]byte, int, error) {
	start := (n - 1) * db.pageSize
	if n < 1 || start+db.pageSize > len(db.b) {
		return nil, 0, errors.New("SQLite page out of range")
	}
	hdr := 0
	if n == 1 {
		hdr = 100
	}
	return db.b[start : start+db.pageSize], hdr, nil
}

// scanTable walks a table b-tree, calling fn for each row until it returns
// false.
func (db *sqliteDB) scanTable(root int, fn func([]interface{}) bool) error {
	var walk func(n, depth int) (bool, error)
	walk = func(n, depth int) (bool, error) {
		if depth > 32 {
			return false, errors.New("SQLite tree too deep")
		}
		p, h, err := db.page(n)
		if err != nil {
			return false, err
		}
		kind := p[h]
		cells := int(binary.BigEndian.Uint16(p[h+3:]))
		switch kind {
		case 0x05: // interior table page
			ptrs := h + 12
			for i := 0; i < cells; i++ {
				off := int(binary.BigEndian.Uint16(p[ptrs+2*i:]))
				if off+4 > len(p) {
					return false, errors.New("bad SQLite cell")
				}
				if more, err := walk(int(binary.BigEndian.Uint32(p[off:])), depth+1); !more || err != nil {
					return more, err
				}
			}
			return walk(int(binary.BigEndian.Uint32(p[h+8:])), depth+1)
		case 0x0d: // leaf table page
			ptrs := h + 8
			for i := 0; i < cells; i++ {
				off := int(binary.BigEndian.Uint16(p[ptrs+2*i:]))
				payload, err := db.cellPayload(p, off)
				if err != nil {
					return false, err
				}
				rec, err := decodeRecord(payload)
				if err != nil {
					return false, err
				}
				if !fn(rec) {
					return false, nil
				}
			}
			return true, nil
		}
		return false, errors.New("unexpected SQLite page type")
	}
	_, err := walk(root, 0)
	return err
}

// cellPayload returns the full payload of a table leaf cell, following
// overflow pages.
func (db *sqliteDB) cellPayload(p []byte, off int) ([]byte, error) {
	total, n := readVarint(p[off:])
	off += n
	_, n = readVarint(p[off:]) // rowid
	off += n
	if total < 0 || total > int64(len(db.b)) {
		return nil, errors.New("bad SQLite payload size")
	}
	size := int(total)
	u := db.usable
	maxLocal := u - 35
	local := size
	if size > maxLocal {
		minLocal := (u-12)*32/255 - 23
		local = minLocal + (size-minLocal)%(u-4)
		if local > maxLocal {
			local = minLocal
		}
	}
	if off+local > len(p) {
		return nil, errors.New("bad SQLite cell")
	}
	out := make([]byte, 0, size)
	out = append(out, p[off:off+local]...)
	if local == size {
		return out, nil
	}
	if off+local+4 > len(p) {
		return nil, errors.New("bad SQLite cell")
	}
	next := int(binary.BigEndian.Uint32(p[off+local:]))
	for len(out) < size && next != 0 {
		op, _, err := db.page(next)
		if err != nil {
			return nil, err
		}
		chunk := u - 4
		if rest := size - len(out); rest < chunk {
			chunk = rest
		}
		out = append(out, op[4:4+chunk]...)
		next = int(binary.BigEndian.Uint32(op))
	}
	if len(out) < size {
		return nil, errors.New("truncated SQLite overflow chain")
	}
	return out, nil
}

func readVarint(b []byte) (int64, int) {
	var v uint64
	for i := 0; i < 9 && i < len(b); i++ {
		if i == 8 {
			return int64(v<<8 | uint64(b[i])), 9
		}
		v = v<<7 | uint64(b[i]&0x7f)
		if b[i] < 0x80 {
			return int64(v), i + 1
		}
	}
	return int64(v), len(b)
}

// decodeRecord decodes an SQLite record into int64, float64 (as nil),
// string, []byte or nil values.
func decodeRecord(p []byte) ([]interface{}, error) {
	hdrLen, n := readVarint(p)
	if hdrLen < int64(n) || hdrLen > int64(len(p)) {
		return nil, errors.New("bad SQLite record")
	}
	var types []int64
	for pos := n; pos < int(hdrLen); {
		t, k := readVarint(p[pos:])
		types = append(types, t)
		pos += k
	}
	body := int(hdrLen)
	out := make([]interface{}, 0, len(types))
	intSizes := map[int64]int{1: 1, 2: 2, 3: 3, 4: 4, 5: 6, 6: 8}
	for _, t := range types {
		switch {
		case t == 0:
			out = append(out, nil)
		case t >= 1 && t <= 6:
			size := intSizes[t]
			if body+size > len(p) {
				return nil, errors.New("bad SQLite record")
			}
			var v int64
			for _, c := range p[body : body+size] {
				v = v<<8 | int64(c)
			}
			shift := uint(64 - 8*size) // sign-extend
			out = append(out, v<<shift>>shift)
			body += size
		case t == 7:
			out = append(out, nil)
			body += 8
		case t == 8:
			out = append(out, int64(0))
		case t == 9:
			out = append(out, int64(1))
		case t >= 12:
			size := int((t - 12) / 2)
			if t%2 == 1 {
				size = int((t - 13) / 2)
			}
			if body+size > len(p) {
				return nil, errors.New("bad SQLite record")
			}
			if t%2 == 0 {
				out = append(out, p[body:body+size])
			} else {
				out = append(out, string(p[body:body+size]))
			}
			body += size
		default:
			return nil, errors.New("bad SQLite serial type")
		}
	}
	return out, nil
}

// --- scaling ---

// scaleToFit downscales img (box filter) so it fits in max x max. Smaller
// images are returned unchanged.
func scaleToFit(img image.Image, max int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= max && h <= max {
		return img
	}
	nw, nh := max, h*max/w
	if h > w {
		nw, nh = w*max/h, max
	}
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	out := image.NewNRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		y0, y1 := b.Min.Y+y*h/nh, b.Min.Y+(y+1)*h/nh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < nw; x++ {
			x0, x1 := b.Min.X+x*w/nw, b.Min.X+(x+1)*w/nw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var r, g, bl, a, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					c := color.NRGBAModel.Convert(img.At(sx, sy)).(color.NRGBA)
					// premultiply so transparent pixels don't bleed colour
					r += uint64(c.R) * uint64(c.A)
					g += uint64(c.G) * uint64(c.A)
					bl += uint64(c.B) * uint64(c.A)
					a += uint64(c.A)
					n++
				}
			}
			if a > 0 {
				out.SetNRGBA(x, y, color.NRGBA{uint8(r / a), uint8(g / a), uint8(bl / a), uint8(a / n)})
			}
		}
	}
	return out
}

package fs

// Adapted from Leif Rossau's server thumbnail cache (a17f20f).
import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	_ "image/gif" // decoders for server thumbnails
	_ "image/jpeg"
	"image/png"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	bolt "go.etcd.io/bbolt"
)

// thumbTier is one directory of the thumbnail cache.
type thumbTier struct {
	dir  string
	size int // longest edge in pixels
}

var thumbTiers = []thumbTier{{"normal", 128}, {"large", 256}, {"x-large", 512}}

// thumbExts are the file types OneDrive renders thumbnails for (images,
// videos, PDFs and Office documents).
var thumbExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".bmp": true,
	".tif": true, ".tiff": true, ".webp": true, ".heic": true, ".heif": true,
	".avif": true, ".svg": true,
	".mp4": true, ".mov": true, ".m4v": true, ".avi": true, ".wmv": true, ".mkv": true,
	".pdf": true,
	".doc": true, ".docx": true, ".xls": true, ".xlsx": true, ".ppt": true, ".pptx": true,
	".odt": true, ".ods": true, ".odp": true, ".rtf": true, ".vsdx": true,
}

// Match GLib g_filename_to_uri, including %3B for semicolons.
func thumbnailURI(mountpoint, p string) string {
	full := path.Join(filepath.ToSlash(mountpoint), p)
	var b strings.Builder
	b.WriteString("file://")
	for i := 0; i < len(full); i++ {
		c := full[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			strings.IndexByte("-._~!$&'()*+,=:@/", c) >= 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// thumbnailName is the file name of a URI's thumbnail: the lowercase hex md5
// of the URI plus ".png".
func thumbnailName(uri string) string {
	sum := md5.Sum([]byte(uri))
	return hex.EncodeToString(sum[:]) + ".png"
}

// encodePNGWithText encodes img as PNG with tEXt chunks (which image/png
// cannot write) inserted right after IHDR.
func encodePNGWithText(img image.Image, text map[string]string) ([]byte, error) {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	enc := buf.Bytes()
	const ihdrEnd = 8 + 4 + 4 + 13 + 4 // signature + length, type, data, crc
	if len(enc) < ihdrEnd {
		return nil, errors.New("short PNG")
	}
	var out bytes.Buffer
	out.Write(enc[:ihdrEnd])
	for key, value := range text {
		data := append(append([]byte(key), 0), value...)
		var head [4]byte
		binary.BigEndian.PutUint32(head[:], uint32(len(data)))
		out.Write(head[:])
		crc := crc32.NewIEEE()
		for _, part := range [][]byte{[]byte("tEXt"), data} {
			out.Write(part)
			crc.Write(part)
		}
		binary.BigEndian.PutUint32(head[:], crc.Sum32())
		out.Write(head[:])
	}
	out.Write(enc[ihdrEnd:])
	return out.Bytes(), nil
}

// readPNGText returns the tEXt chunks of a PNG file.
func readPNGText(data []byte) (map[string]string, error) {
	const sig = "\x89PNG\r\n\x1a\n"
	if !bytes.HasPrefix(data, []byte(sig)) {
		return nil, errors.New("not a PNG")
	}
	text := make(map[string]string)
	for pos := len(sig); pos+12 <= len(data); {
		n := int(binary.BigEndian.Uint32(data[pos:]))
		typ := string(data[pos+4 : pos+8])
		if n < 0 || n > len(data)-pos-12 {
			return nil, errors.New("truncated PNG")
		}
		if crc32.ChecksumIEEE(data[pos+4:pos+8+n]) != binary.BigEndian.Uint32(data[pos+8+n:]) {
			return nil, errors.New("bad PNG checksum")
		}
		body := data[pos+8 : pos+8+n]
		if typ == "tEXt" {
			if i := bytes.IndexByte(body, 0); i > 0 {
				text[string(body[:i])] = string(body[i+1:])
			}
		}
		if typ == "IEND" {
			return text, nil
		}
		pos += 12 + n
	}
	return nil, errors.New("missing IEND")
}

const (
	maxPNG            = 1 << 20
	maxThumbnailFiles = 768
)

func readThumbnail(p string) ([]byte, error) {
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxPNG {
		return nil, errors.New("invalid thumbnail file")
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxPNG+1))
}

// A valid thumbnail from another producer is also a hit. For ours,
// compare the Graph revision even when size and Unix seconds match.
func checkThumbnail(p string, meta map[string]string) bool {
	data, err := readThumbnail(p)
	if err != nil {
		return false
	}
	text, err := readPNGText(data)
	if err != nil || text["Thumb::URI"] != meta["Thumb::URI"] {
		return false
	}
	size, ok := text["Thumb::Size"]
	valid := text["Thumb::MTime"] == meta["Thumb::MTime"] && (!ok || size == meta["Thumb::Size"])
	if text["Software"] == "onedriver" {
		valid = valid && text["onedriver::Revision"] == meta["onedriver::Revision"]
		if !valid {
			// GIO cannot detect a change that preserved the mtime. Discard
			// stale previews even if Graph has no replacement.
			os.Remove(p)
		}
	}
	return valid
}

// A persistent FIFO per mount bounds our contribution to the shared
// cache. Never evict a file another producer has since replaced.
func (t *thumbnailer) publish(p string, data []byte) error {
	if len(data) > maxPNG {
		return errors.New("encoded thumbnail too large")
	}
	sum := sha256.Sum256(data)
	var old []byte
	err := t.f.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte("thumbnailFIFO"))
		if err != nil {
			return err
		}
		seq, err := b.NextSequence()
		if err != nil {
			return err
		}
		key := []byte(strconv.FormatUint(seq%maxThumbnailFiles, 10))
		old = append(old, b.Get(key)...)
		return b.Put(key, append(sum[:], p...))
	})
	if err != nil {
		return err
	}
	if len(old) > sha256.Size {
		prev := string(old[sha256.Size:])
		if prev != p && filepath.Dir(filepath.Dir(prev)) == t.root {
			if buf, err := readThumbnail(prev); err == nil {
				digest := sha256.Sum256(buf)
				if bytes.Equal(digest[:], old[:sha256.Size]) {
					os.Remove(prev)
				}
			}
		}
	}
	return writeFileAtomic(p, data)
}

// writeFileAtomic writes data to p (mode 0600, directories 0700) via a
// temporary file and a rename, so file managers never see partial files.
func writeFileAtomic(p string, data []byte) error {
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".onedriver-tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

// scaleToFit shrinks src (box filter) so its longest edge is at most max. It
// never enlarges.
func scaleToFit(src image.Image, max int) image.Image {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= max && sh <= max {
		return src
	}
	dw, dh := max, max
	if sw > sh {
		dh = (sh*max + sw/2) / sw
	} else {
		dw = (sw*max + sh/2) / sh
	}
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		y0, y1 := y*sh/dh, (y+1)*sh/dh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < dw; x++ {
			x0, x1 := x*sw/dw, (x+1)*sw/dw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var r, g, bl, a, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					cr, cg, cb, ca := src.At(b.Min.X+sx, b.Min.Y+sy).RGBA()
					r, g, bl, a, n = r+uint64(cr), g+uint64(cg), bl+uint64(cb), a+uint64(ca), n+1
				}
			}
			dst.SetRGBA(x, y, color.RGBA{uint8(r / n >> 8), uint8(g / n >> 8), uint8(bl / n >> 8), uint8(a / n >> 8)})
		}
	}
	return dst
}

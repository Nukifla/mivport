// Package media checks uploaded photos and stores them.
//
// Clients do all the image work: they send each photo as two JPEGs (see
// Sizes), already scaled and turned upright. The server never decodes
// pixels, so an upload costs almost nothing. It reads only the JPEG
// headers to check the format and sizes, and drops every metadata segment
// (EXIF, XMP, comments, ...) byte by byte, so camera details and GPS never
// reach the public files. A client that wants the time taken and position
// kept reads them first and sends them as fields.
package media

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Size is one stored size of a photo: the long edge it is scaled to (or
// the photo's own, when smaller) and the most bytes the JPEG may have.
type Size struct {
	Name     string
	Edge     int
	MaxBytes int
}

var Sizes = []Size{
	{"view", 1600, 2 << 20},
	{"thumb", 320, 200 << 10},
}

// MaxUploadBytes is the most all sizes together may have.
const MaxUploadBytes = 2<<20 + 200<<10

// sizeSlack is how many pixels a smaller size may differ from the exact
// scaled size, for clients that round differently.
const sizeSlack = 2

type Photo struct {
	Files         map[string][]byte // size name -> JPEG without metadata
	Width, Height int               // of "view"
	SHA256        []byte            // of the stored "view"
}

// Check checks the JPEG of every size (name -> file) and strips their
// metadata. Errors are meant for the client.
func Check(files map[string][]byte) (*Photo, error) {
	p := &Photo{Files: map[string][]byte{}}
	for _, sz := range Sizes {
		data, ok := files[sz.Name]
		if !ok {
			return nil, fmt.Errorf("%s is missing: send view and thumb", sz.Name)
		}
		if len(data) > sz.MaxBytes {
			return nil, fmt.Errorf("%s is larger than %d KB", sz.Name, sz.MaxBytes>>10)
		}
		clean, w, h, err := Strip(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", sz.Name, err)
		}
		if sz.Name == "view" {
			if max(w, h) > sz.Edge {
				return nil, fmt.Errorf("view is %dx%d: the long edge may be at most %d px", w, h, sz.Edge)
			}
			p.Width, p.Height = w, h
			sum := sha256.Sum256(clean)
			p.SHA256 = sum[:]
		} else if ew, eh := scaled(p.Width, p.Height, sz.Edge); abs(w-ew) > sizeSlack || abs(h-eh) > sizeSlack {
			return nil, fmt.Errorf("%s is %dx%d: expected %dx%d (view scaled to a long edge of %d px)",
				sz.Name, w, h, ew, eh, sz.Edge)
		}
		p.Files[sz.Name] = clean
	}
	return p, nil
}

// scaled is w x h scaled down so the long edge is at most edge.
func scaled(w, h, edge int) (int, int) {
	long := max(w, h)
	if long <= edge {
		return w, h
	}
	return max(1, (w*edge+long/2)/long), max(1, (h*edge+long/2)/long)
}

func abs(x int) int { return max(x, -x) }

var ErrNotJPEG = errors.New("not a JPEG")

// Strip returns a JPEG without metadata segments, and its size. It keeps
// what decoders need: APP0 (JFIF), the ICC colour profile (APP2) and
// APP14 (Adobe colour transform). Everything else in APP1-APP15 and
// comments is dropped. The image data is copied as is.
func Strip(data []byte) (out []byte, width, height int, err error) {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return nil, 0, 0, ErrNotJPEG
	}
	var buf bytes.Buffer
	buf.Grow(len(data))
	buf.Write(data[:2])
	i := 2
	for {
		// Markers may be padded with extra 0xFF bytes.
		for i < len(data) && data[i] == 0xFF && i+1 < len(data) && data[i+1] == 0xFF {
			i++
		}
		if i+4 > len(data) || data[i] != 0xFF {
			return nil, 0, 0, errors.New("broken JPEG")
		}
		marker := data[i+1]
		if marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) { // no length
			buf.Write(data[i : i+2])
			i += 2
			continue
		}
		n := int(data[i+2])<<8 | int(data[i+3])
		end := i + 2 + n
		if n < 2 || end > len(data) {
			return nil, 0, 0, errors.New("broken JPEG")
		}
		seg := data[i:end]
		body := data[i+4 : end]
		switch {
		case marker == 0xD9: // EOI before any image data
			return nil, 0, 0, errors.New("JPEG has no image data")
		case isSOF(marker):
			if len(body) < 5 {
				return nil, 0, 0, errors.New("broken JPEG")
			}
			height = int(body[1])<<8 | int(body[2])
			width = int(body[3])<<8 | int(body[4])
		case marker == 0xE0, marker == 0xEE, marker == 0xE2 && bytes.HasPrefix(body, []byte("ICC_PROFILE\x00")):
			// keep
		case marker >= 0xE1 && marker <= 0xEF, marker == 0xFE:
			seg = nil // metadata
		}
		buf.Write(seg)
		i = end
		if marker == 0xDA { // start of scan: the rest is image data
			if width == 0 || height == 0 {
				return nil, 0, 0, errors.New("JPEG has no size")
			}
			buf.Write(data[i:])
			return buf.Bytes(), width, height, nil
		}
	}
}

// isSOF reports whether m is a start-of-frame marker (which holds the size).
func isSOF(m byte) bool {
	return m >= 0xC0 && m <= 0xCF && m != 0xC4 && m != 0xC8 && m != 0xCC
}

// Store keeps photo files. FS is the only implementation so far; an S3
// one (Hetzner Object Storage) can be added behind the same interface.
type Store interface {
	Put(key string, data []byte) error
	DeletePhoto(photoID string) error // every size; no error if already gone
}

// FS stores files under a directory; the API serves them at /media/.
type FS struct{ Dir string }

func (f FS) Put(key string, data []byte) error {
	if strings.Contains(key, "..") {
		return errors.New("bad key")
	}
	path := filepath.Join(f.Dir, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (f FS) DeletePhoto(photoID string) error {
	if strings.ContainsAny(photoID, "/\\.") || photoID == "" {
		return errors.New("bad photo id")
	}
	return os.RemoveAll(filepath.Join(f.Dir, "photos", photoID))
}

// Key is where one size of a photo is stored.
func Key(photoID, size string) string {
	return "photos/" + photoID + "/" + size + ".jpg"
}

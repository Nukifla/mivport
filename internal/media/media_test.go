package media

import (
	"bytes"
	"image"
	"image/jpeg"
	"strings"
	"testing"
)

func jpegOf(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// set is a valid upload of a w x h photo.
func set(t *testing.T, w, h int) map[string][]byte {
	files := map[string][]byte{}
	for _, sz := range Sizes {
		sw, sh := scaled(w, h, sz.Edge)
		files[sz.Name] = jpegOf(t, sw, sh)
	}
	return files
}

// withMetadata puts an EXIF segment and a comment right after SOI.
func withMetadata(j []byte) []byte {
	exif := append([]byte{0xFF, 0xE1, 0, 14}, "Exif\x00\x00GPS!xx"...)
	com := append([]byte{0xFF, 0xFE, 0, 7}, "hello"...)
	return bytes.Join([][]byte{j[:2], exif, com, j[2:]}, nil)
}

func TestCheck(t *testing.T) {
	files := set(t, 1600, 900)
	files["view"] = withMetadata(files["view"])
	p, err := Check(files)
	if err != nil {
		t.Fatal(err)
	}
	if p.Width != 1600 || p.Height != 900 || len(p.SHA256) != 32 {
		t.Errorf("photo = %dx%d", p.Width, p.Height)
	}
	if bytes.Contains(p.Files["view"], []byte("GPS!")) || bytes.Contains(p.Files["view"], []byte("hello")) {
		t.Error("metadata kept")
	}
	if _, err := jpeg.DecodeConfig(bytes.NewReader(p.Files["view"])); err != nil {
		t.Errorf("stripped JPEG does not decode: %v", err)
	}
	// Small photos keep their own size in every size.
	if _, err := Check(set(t, 200, 100)); err != nil {
		t.Errorf("small photo: %v", err)
	}
	// Off by a pixel from rounding is fine.
	files = set(t, 1600, 800)
	files["thumb"] = jpegOf(t, 320, 161)
	if _, err := Check(files); err != nil {
		t.Errorf("rounding: %v", err)
	}
}

func TestCheckRejects(t *testing.T) {
	tooBig := set(t, 2000, 1000)
	tooBig["view"] = jpegOf(t, 2000, 1000)
	wrongThumb := set(t, 1600, 800)
	wrongThumb["thumb"] = jpegOf(t, 320, 320)
	missing := set(t, 2000, 1000)
	delete(missing, "thumb")
	notJPEG := set(t, 2000, 1000)
	notJPEG["view"] = []byte("\x89PNG nope")
	huge := set(t, 2000, 1000)
	huge["thumb"] = append(huge["thumb"], make([]byte, 300<<10)...)
	for name, tc := range map[string]struct {
		files map[string][]byte
		want  string
	}{
		"too big":        {tooBig, "at most 1600"},
		"wrong thumb":    {wrongThumb, "expected 320x160"},
		"missing":        {missing, "thumb is missing"},
		"not JPEG":       {notJPEG, "not a JPEG"},
		"too many bytes": {huge, "larger than"},
	} {
		if _, err := Check(tc.files); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestStripBroken(t *testing.T) {
	j := jpegOf(t, 10, 10)
	for _, b := range [][]byte{j[:3], j[:20], {0xFF, 0xD8, 0xFF, 0xD9}} {
		if _, _, _, err := Strip(b); err == nil {
			t.Errorf("no error for % x", b)
		}
	}
}

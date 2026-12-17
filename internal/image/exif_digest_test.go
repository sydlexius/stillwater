package image

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
)

// tagged is what the library import writes: a real ExifMeta through InjectMeta.
func tagged(t *testing.T, data []byte) []byte {
	t.Helper()
	out, err := InjectMeta(data, &ExifMeta{Source: "emby", Fetched: time.Unix(1700000000, 0).UTC(), Mode: "user"})
	if err != nil {
		t.Fatalf("InjectMeta: %v", err)
	}
	if bytes.Equal(out, data) {
		t.Fatal("precondition: tagging must change the bytes")
	}
	return out
}

// withOrientation inserts an EXIF APP1 carrying only an orientation tag (0 means
// no tag at all) right after the JPEG's SOI, the way a camera or server would.
func withOrientation(t *testing.T, data []byte, orientation uint16) []byte {
	t.Helper()
	tiff := append([]byte{}, tiffHeaderLE...)
	if orientation == 0 {
		tiff = append(tiff, 0, 0, 0, 0, 0, 0) // IFD with no entries, no next IFD
	} else {
		tiff = append(tiff, 1, 0, 0x12, 0x01, 3, 0, 1, 0, 0, 0, byte(orientation), 0, 0, 0, 0, 0, 0, 0)
	}
	seg := append(append([]byte{0xFF, 0xE1}, 0, 0), append(append([]byte{}, exifHeader...), tiff...)...)
	binary.BigEndian.PutUint16(seg[2:4], uint16(len(seg)-2)) // #nosec G115 -- tiny fixture
	return append(append(append([]byte{}, data[:2]...), seg...), data[2:]...)
}

func digestOf(t *testing.T, data []byte) (string, int) {
	t.Helper()
	d, o, err := ContentDigestWithoutProvenance(data)
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	return d, o
}

func TestContentDigestWithoutProvenance_TaggedAndOriginalAgree(t *testing.T) {
	for _, format := range []string{"jpeg", "png"} {
		t.Run(format, func(t *testing.T) {
			orig := makeImageBytes(t, format)
			want, wantO := digestOf(t, orig)
			got, gotO := digestOf(t, tagged(t, orig))
			if got != want || gotO != 1 || wantO != 1 {
				t.Errorf("tagged copy digest/orientation = %s/%d, original %s/%d, want equal and 1", got, gotO, want, wantO)
			}
		})
	}
	a := makeImageBytes(t, "jpeg")
	b := append([]byte{}, a...)
	b[len(b)/2] ^= 0xFF // different picture data
	da, _ := digestOf(t, a)
	if db, _ := digestOf(t, b); da == db {
		t.Error("different picture data must give a different digest")
	}
}

func TestContentDigestWithoutProvenance_ServerOwnEXIFAndOrientation(t *testing.T) {
	orig := makeImageBytes(t, "jpeg")
	local := tagged(t, orig)
	want, _ := digestOf(t, local)
	for _, tc := range []struct {
		name       string
		server     []byte
		wantOrient int
		sameDigest bool
	}{
		{"own EXIF, orientation 1", withOrientation(t, orig, 1), 1, true},
		{"own EXIF, no orientation tag", withOrientation(t, orig, 0), 1, true},
		{"own EXIF, orientation 6", withOrientation(t, orig, 6), 6, true},
		{"orientation outside 1-8", withOrientation(t, orig, 9), 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, o := digestOf(t, tc.server)
			if (d == want) != tc.sameDigest || o != tc.wantOrient {
				t.Errorf("digest equal=%v orientation=%d, want equal=%v orientation=%d", d == want, o, tc.sameDigest, tc.wantOrient)
			}
		})
	}
	xmp := append([]byte("http://ns.adobe.com/xap/1.0/\x00<x tiff:Orientation=\"6\"/>"), 0)
	seg := append([]byte{0xFF, 0xE1, byte((len(xmp) + 2) >> 8), byte(len(xmp) + 2)}, xmp...)
	withXMP := append(append(append([]byte{}, orig[:2]...), seg...), orig[2:]...)
	if _, o := digestOf(t, withXMP); o != 0 {
		t.Errorf("XMP orientation must read as unknown (0), got %d", o)
	}
}

// Broken files return an error and no digest, so two different broken files can
// never compare equal on what is left after stripping.
func TestContentDigestWithoutProvenance_BrokenFilesHaveNoDigest(t *testing.T) {
	jpg, png := makeImageBytes(t, "jpeg"), makeImageBytes(t, "png")
	app1 := withOrientation(t, jpg, 1)[:2+4+1]
	broken := map[string][]byte{
		"jpeg: SOI only":                  {0xFF, 0xD8},
		"jpeg: SOI and a cut APP1":        app1,
		"jpeg: cut before the scan":       jpg[:30],
		"jpeg: another cut APP1":          append(append([]byte{}, jpg[:2]...), 0xFF, 0xE1, 0x00, 0x20, 'E', 'x'),
		"png: signature only":             pngSignature,
		"png: cut mid chunk":              png[:len(png)/2],
		"png: tagged then cut":            tagged(t, png)[:40],
		"png: signature and a bad length": append(append([]byte{}, pngSignature...), 0xFF, 0xFF, 0xFF, 0xFF, 'I', 'H', 'D', 'R'),
	}
	for name, data := range broken {
		if d, _, err := ContentDigestWithoutProvenance(data); err == nil || d != "" {
			t.Errorf("%s: want an error and no digest, got %q, %v", name, d, err)
		}
	}
}

func TestContentDigestWithoutProvenance_OtherFormatsUsePlainDigest(t *testing.T) {
	data := []byte("RIFF....WEBPVP8 not-a-jpeg-or-png")
	if d, o, err := ContentDigestWithoutProvenance(data); err != nil || d != ContentHash(data) || o != 1 {
		t.Errorf("got %q, %d, %v, want the plain sha256 and orientation 1", d, o, err)
	}
}

// An orientation the walk cannot vouch for reads as unknown (0): a standalone
// marker (no length field), an APP1 that is not exactly the EXIF header or the
// Adobe XMP namespace, and more than one EXIF segment.
func TestJPEGOrientation_UnvouchedForReadsAsUnknown(t *testing.T) {
	orig := makeImageBytes(t, "jpeg")
	six := withOrientation(t, orig, 6)
	if got := jpegOrientation(six); got != 6 {
		t.Fatalf("precondition: a plain orientation-6 file must read 6, got %d", got)
	}
	badHeader := append([]byte{}, six...)
	badHeader[bytes.Index(badHeader, exifHeader)+5] = 0xFF // "Exif\0\xFF"
	// Padded past 64 KB so a walk that wrongly reads the next two bytes as a
	// length would skip right over the EXIF instead of running off the end.
	standalone := append(append(append([]byte{}, six[:2]...), 0xFF, 0xD0), six[2:]...)
	standalone = append(standalone, make([]byte, 70000)...)
	twoExif := withOrientation(t, six, 6)
	for name, data := range map[string][]byte{"bad EXIF header": badHeader, "marker before the EXIF": standalone, "two EXIF segments": twoExif} {
		if got := jpegOrientation(data); got != 0 {
			t.Errorf("%s: orientation = %d, want 0 (unknown)", name, got)
		}
	}
}

// withXMP inserts Adobe XMP APP1 segments right after the SOI: the standard one,
// and optionally the extended one a large XMP packet is split into. Neither
// mentions orientation.
func withXMP(data []byte, extended bool) []byte {
	app1 := func(payload []byte) []byte {
		n := len(payload) + 2
		return append([]byte{0xFF, 0xE1, byte(n >> 8), byte(n)}, payload...)
	}
	segs := app1([]byte("http://ns.adobe.com/xap/1.0/\x00<x:xmpmeta><dc:title>cover</dc:title></x:xmpmeta>"))
	if extended {
		ext := []byte("http://ns.adobe.com/xmp/extension/\x00")
		ext = append(ext, bytes.Repeat([]byte("0"), 32)...) // GUID
		ext = append(ext, 0, 0, 0, 12, 0, 0, 0, 0)          // full length, offset
		ext = append(ext, []byte("<x:xmpmeta/>")...)        // this chunk
		segs = append(segs, app1(ext)...)
	}
	return append(append(append([]byte{}, data[:2]...), segs...), data[2:]...)
}

// Adobe XMP without an orientation (and its extended form) is not a reason to
// distrust the file: orientation reads as 1 and the digest still matches the
// import-tagged copy of the same picture.
func TestContentDigestWithoutProvenance_XMPWithoutOrientationStillMatches(t *testing.T) {
	orig := makeImageBytes(t, "jpeg")
	want, _ := digestOf(t, tagged(t, orig))
	for _, tc := range []struct {
		name     string
		extended bool
	}{{"standard XMP", false}, {"standard and extended XMP", true}} {
		t.Run(tc.name, func(t *testing.T) {
			server := withXMP(orig, tc.extended)
			if got := jpegOrientation(server); got != 1 {
				t.Fatalf("orientation = %d, want 1", got)
			}
			if d, o := digestOf(t, server); d != want || o != 1 {
				t.Errorf("digest equal=%v orientation=%d, want equal and 1", d == want, o)
			}
		})
	}
}

// A JPEG that ends inside its SOS header (or right after it, with no scan data)
// is truncated: no digest. The same file complete still has one.
func TestContentDigestWithoutProvenance_CutInsideTheScanHeaderHasNoDigest(t *testing.T) {
	jpg := makeImageBytes(t, "jpeg")
	sos := bytes.Index(jpg, []byte{0xFF, jpegSOS})
	if sos < 0 {
		t.Fatal("precondition: fixture has no SOS marker")
	}
	hdrLen := int(binary.BigEndian.Uint16(jpg[sos+2 : sos+4]))
	if hdrLen < 6 || sos+2+hdrLen >= len(jpg) {
		t.Fatalf("precondition: want a scan header of 6+ bytes followed by scan data, got %d", hdrLen)
	}
	if _, _, err := ContentDigestWithoutProvenance(jpg); err != nil {
		t.Fatalf("precondition: the complete file must have a digest: %v", err)
	}
	for name, cut := range map[string]int{
		"marker and half the length": sos + 3,
		"length but not the header":  sos + 4 + 2,
		"header minus one byte":      sos + 1 + hdrLen,
		"whole header, no scan data": sos + 2 + hdrLen,
	} {
		if d, _, err := ContentDigestWithoutProvenance(jpg[:cut]); err == nil || d != "" {
			t.Errorf("%s: want an error and no digest, got %q, %v", name, d, err)
		}
	}
}

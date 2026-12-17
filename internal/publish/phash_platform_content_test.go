package publish

import (
	"bytes"
	"context"
	"encoding/binary"
	stdimage "image"
	"image/jpeg"
	"image/png"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sydlexius/stillwater/internal/connection"
	"github.com/sydlexius/stillwater/internal/image"
	"github.com/sydlexius/stillwater/internal/publish/publishtest"
)

// A server backdrop is deleted only if it is similar to the removed picture AND
// its sha256 is approved. These run the real Emby client against
// publishtest.Peer and assert the peer's STATE.

// reencode re-saves the picture at lower JPEG quality: a look-alike, new bytes.
func reencode(t *testing.T, data []byte) []byte {
	t.Helper()
	m, _, err := stdimage.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decoding fixture: %v", err)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, m, &jpeg.Options{Quality: 40}); err != nil {
		t.Fatalf("re-encoding fixture: %v", err)
	}
	return buf.Bytes()
}

// requireLookAlike asserts the precondition of every "stays" test: similar at
// the removal's tolerance, different sha256.
func requireLookAlike(t *testing.T, a, b []byte) {
	t.Helper()
	if sim := image.Similarity(phashOf(t, a), phashOf(t, b)); sim < testTolerance {
		t.Fatalf("precondition: fixtures must be similar (>= %.2f), got %.3f", testTolerance, sim)
	}
	if image.ContentHash(a) == image.ContentHash(b) {
		t.Fatal("precondition: fixtures must differ in sha256")
	}
}

type contentRig struct {
	f *ledgerFixture
}

func newContentRig(t *testing.T, seed ...[]byte) *contentRig {
	t.Helper()
	return &contentRig{f: newLedgerFixture(t, connection.TypeEmby, seed, nil)}
}

func (r *contentRig) remove(t *testing.T, picture []byte, approved ApprovedBackdropContent) PlatformBackdropDeleteResult {
	t.Helper()
	res, err := r.f.p.DeletePollutedBackdropOnPlatforms(context.Background(), r.f.a.ID,
		image.HashHex(phashOf(t, picture)), testTolerance, approved)
	if err != nil {
		t.Fatalf("delete on platforms: %v", err)
	}
	return res
}

// holds fails unless the peer holds exactly want, in order.
func (r *contentRig) holds(t *testing.T, want ...[]byte) {
	t.Helper()
	got, _ := r.f.peer.State()
	if len(got) != len(want) {
		t.Fatalf("peer holds %d backdrops, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Errorf("peer slot %d holds the wrong picture", i)
		}
	}
}

func TestPlatformDelete_ExactCopyIsDeleted(t *testing.T) {
	polluted, b0, b2 := bandJPEG(t, 32), bandJPEG(t, 8), bandJPEG(t, 56)
	assertDistinct(t, polluted, b0, b2)
	r := newContentRig(t, b0, polluted, b2)

	res := r.remove(t, polluted, approveOf(polluted))

	r.holds(t, b0, b2)
	if res.Deleted != 1 || len(res.Failures) != 0 || len(res.Left) != 0 || len(res.Targets) != 1 {
		t.Errorf("result = %+v, want one delete, one target, nothing left, no failures", res)
	}
}

func TestPlatformDelete_LookAlikeWithOtherBytesStaysAndIsReported(t *testing.T) {
	polluted, b0 := bandJPEG(t, 32), bandJPEG(t, 8)
	near := reencode(t, polluted)
	assertDistinct(t, polluted, b0)
	requireLookAlike(t, polluted, near)
	r := newContentRig(t, b0, polluted, near)

	res := r.remove(t, polluted, approveOf(polluted))

	// The exact copy went; the look-alike is still on the server, and is named.
	r.holds(t, b0, near)
	want := []PlatformBackdropLeft{{ConnectionID: r.f.conn.ID, SHA256: image.ContentHash(near)}}
	if len(res.Left) != 1 || res.Left[0] != want[0] {
		t.Errorf("left = %+v, want %+v", res.Left, want)
	}
	if res.Deleted != 1 || len(res.Failures) != 0 {
		t.Errorf("a kept look-alike is not a failure: %+v", res)
	}
}

// The server holds only a similar picture the artist keeps: nothing is deleted,
// no restore target is recorded, and it is reported.
func TestPlatformDelete_KeptPictureStaysEvenWhenSimilar(t *testing.T) {
	removed := bandJPEG(t, 32)
	kept := reencode(t, removed)
	requireLookAlike(t, removed, kept)
	r := newContentRig(t, kept)

	res := r.remove(t, removed, approveOf(removed))

	r.holds(t, kept)
	if got := r.f.peer.DeleteCount(); got != 0 {
		t.Errorf("DELETE requests = %d, want 0", got)
	}
	if res.Deleted != 0 || len(res.Targets) != 0 || len(res.Left) != 1 {
		t.Errorf("result = %+v, want nothing deleted, no target, one left", res)
	}
}

// A nil or empty set, and values that are not the digest, delete nothing.
func TestPlatformDelete_NoApprovalDeletesNothing(t *testing.T) {
	polluted := bandJPEG(t, 32)
	sha := image.ContentHash(polluted)
	cases := map[string]ApprovedBackdropContent{
		"zero value":      {},
		"empty maps":      {Exact: map[string]struct{}{}, NoTag: map[TagFreeContent]struct{}{}},
		"empty digest":    {Exact: map[string]struct{}{"": {}}},
		"uppercase":       {Exact: map[string]struct{}{strings.ToUpper(sha): {}}},
		"another picture": approveOf(bandJPEG(t, 8)),
	}
	for name, approved := range cases {
		t.Run(name, func(t *testing.T) {
			r := newContentRig(t, polluted)
			res := r.remove(t, polluted, approved)
			r.holds(t, polluted)
			if got := r.f.peer.DeleteCount(); got != 0 {
				t.Errorf("DELETE requests = %d, want 0", got)
			}
			if res.Deleted != 0 || len(res.Targets) != 0 || len(res.Left) != 1 || res.Left[0].SHA256 != sha {
				t.Errorf("result = %+v, want nothing deleted and the copy reported as left", res)
			}
		})
	}
}

// shiftingFront operator-deletes slot 0 right after the chosen backdrop GETs
// (1-based), so the list the delete planned from goes stale.
type shiftingFront struct {
	peer       *publishtest.Peer
	shiftAfter map[int32]bool
	gets       atomic.Int32
	shifts     atomic.Int32
	failGets   map[int32]bool // 1-based GET numbers answered 500
	// onShift runs right after a shift, still before the pass's next request.
	onShift func()
	// afterDelete runs once, right after the first DELETE is served.
	afterDelete func()
	deleted     atomic.Bool
}

var backdropGet = regexp.MustCompile(`/Images/Backdrop/\d+$`)

func (s *shiftingFront) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && backdropGet.MatchString(r.URL.Path) {
		n := s.gets.Add(1)
		if s.failGets[n] {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		s.peer.ServeHTTP(w, r)
		if s.shiftAfter[n] && s.peer.OperatorDelete(0) {
			s.shifts.Add(1)
			if s.onShift != nil {
				s.onShift()
			}
		}
		return
	}
	s.peer.ServeHTTP(w, r)
	if r.Method == http.MethodDelete && s.afterDelete != nil && s.deleted.CompareAndSwap(false, true) {
		s.afterDelete()
	}
}

func newShiftRig(t *testing.T, front func(*publishtest.Peer) *shiftingFront, seed ...[]byte) (*contentRig, *shiftingFront) {
	t.Helper()
	peer := publishtest.NewPeer(connection.TypeEmby, seed)
	sf := front(peer)
	return &contentRig{f: newLedgerFixtureServing(t, connection.TypeEmby, peer, sf, nil)}, sf
}

// An operator deletes slot 0 after the listing, so the approved picture moves to
// slot 0 and a bystander takes slot 1. The stale index 1 must not be deleted.
func TestPlatformDelete_IndexShiftDeletesTheRightPictureAndSparesTheBystander(t *testing.T) {
	polluted, b0, b2 := bandJPEG(t, 32), bandJPEG(t, 8), bandJPEG(t, 56)
	assertDistinct(t, polluted, b0, b2)
	// GETs 1-3 are the listing; the shift lands right after it.
	r, sf := newShiftRig(t, func(p *publishtest.Peer) *shiftingFront {
		return &shiftingFront{peer: p, shiftAfter: map[int32]bool{3: true}}
	}, b0, polluted, b2)

	res := r.remove(t, polluted, approveOf(polluted))

	if sf.shifts.Load() != 1 {
		t.Fatalf("precondition: the peer's list must shift exactly once, shifted %d times", sf.shifts.Load())
	}
	r.holds(t, b2) // b0 went with the operator's delete; polluted went with ours; b2 survives
	if res.Deleted != 1 || len(res.Failures) != 0 {
		t.Errorf("result = %+v, want one confirmed delete and no failure", res)
	}
}

// The operator removes slot 0 and the server gains another approved copy before
// the first DELETE: the fresh listing starts a new baseline, so both deletes
// that follow are counted.
func TestPlatformDelete_RemovalsAfterAReListAreCounted(t *testing.T) {
	polluted, b0, b2 := bandJPEG(t, 32), bandJPEG(t, 8), bandJPEG(t, 56)
	assertDistinct(t, polluted, b0, b2)
	r, sf := newShiftRig(t, func(p *publishtest.Peer) *shiftingFront {
		return &shiftingFront{peer: p, shiftAfter: map[int32]bool{3: true}, onShift: func() { p.OperatorAdd(polluted) }}
	}, b0, polluted, b2)

	res := r.remove(t, polluted, approveOf(polluted))

	if sf.shifts.Load() != 1 {
		t.Fatalf("precondition: the peer's list must shift exactly once, shifted %d times", sf.shifts.Load())
	}
	r.holds(t, b2)
	if res.Deleted != 2 || len(res.Failures) != 0 {
		t.Errorf("result = %+v, want both removals counted and no failure", res)
	}
}

// The list moves again after the second look: stop, delete nothing, say why.
func TestPlatformDelete_ListKeepsChangingStopsAndSparesBystanders(t *testing.T) {
	polluted, b0, b2, b3 := bandJPEG(t, 32), bandJPEG(t, 8), bandJPEG(t, 56), bandJPEG(t, 71)
	assertDistinct(t, polluted, b0, b2, b3)
	// GETs 1-4 list [b0 polluted b2 b3]; shift. GET 5 re-reads slot 1 (now b2),
	// GETs 6-8 relist [polluted b2 b3]; shift. GET 9 re-reads slot 0 (now b2).
	r, sf := newShiftRig(t, func(p *publishtest.Peer) *shiftingFront {
		return &shiftingFront{peer: p, shiftAfter: map[int32]bool{4: true, 8: true}}
	}, b0, polluted, b2, b3)

	res := r.remove(t, polluted, approveOf(polluted))

	if sf.shifts.Load() != 2 {
		t.Fatalf("precondition: the peer's list must shift twice, shifted %d times", sf.shifts.Load())
	}
	r.holds(t, b2, b3)
	if got := r.f.peer.DeleteCount(); got != 0 {
		t.Errorf("DELETE requests = %d, want 0 (nothing may be deleted at a stale index)", got)
	}
	if res.Deleted != 0 || len(res.Failures) != 1 || res.Failures[0].Message != MsgDeleteChanged {
		t.Errorf("result = %+v, want one %q failure and no delete", res, MsgDeleteChanged)
	}
}

// A failed re-read just before a delete means no delete for that copy.
func TestPlatformDelete_RereadFailureDeletesNothingAndIsReported(t *testing.T) {
	polluted, b0 := bandJPEG(t, 32), bandJPEG(t, 8)
	assertDistinct(t, polluted, b0)
	// GET 1 and 2 are the listing; GET 3 is the re-read of slot 1 before its delete.
	r, _ := newShiftRig(t, func(p *publishtest.Peer) *shiftingFront {
		return &shiftingFront{peer: p, failGets: map[int32]bool{3: true}}
	}, b0, polluted)

	res := r.remove(t, polluted, approveOf(polluted))

	r.holds(t, b0, polluted)
	if got := r.f.peer.DeleteCount(); got != 0 {
		t.Errorf("DELETE requests = %d, want 0", got)
	}
	if res.Deleted != 0 || len(res.Targets) != 0 || len(res.Failures) != 1 || res.Failures[0].Message != MsgDeleteFailed {
		t.Errorf("result = %+v, want one %q failure and no delete", res, MsgDeleteFailed)
	}
}

// Two servers: the exact copy goes, the look-alike stays, and only the
// connection holding it reports it.
func TestPlatformDelete_ConnectionsDoNotShareWhatWasLeft(t *testing.T) {
	polluted := bandJPEG(t, 32)
	near := reencode(t, polluted)
	requireLookAlike(t, polluted, near)

	good := &fakePhashClient{backdrops: [][]byte{polluted}}
	bad := &fakePhashClient{backdrops: [][]byte{near}}
	withFakePhashClientByConn(t, map[string]phashPlatformClient{"c-good": good, "c-bad": bad})
	p := twoEmbyConnPublisher()

	res, err := p.DeletePollutedBackdropOnPlatforms(context.Background(), "a1",
		image.HashHex(phashOf(t, polluted)), testTolerance, approveOf(polluted))
	if err != nil {
		t.Fatalf("delete on platforms: %v", err)
	}
	if len(good.backdrops) != 0 || len(bad.backdrops) != 1 || !bytes.Equal(bad.backdrops[0], near) {
		t.Errorf("good holds %d, bad holds %d; want 0 and the look-alike", len(good.backdrops), len(bad.backdrops))
	}
	want := PlatformBackdropLeft{ConnectionID: "c-bad", SHA256: image.ContentHash(near)}
	if len(res.Left) != 1 || res.Left[0] != want {
		t.Errorf("left = %+v, want only %+v", res.Left, want)
	}
	if len(res.Targets) != 1 || res.Targets[0].ConnectionID != "c-good" {
		t.Errorf("targets = %+v, want only c-good", res.Targets)
	}
}

// A server that ignores deletes while an operator removes slot 0 after the first
// one: the re-list must not turn an ignored DELETE into a counted removal.
func TestPlatformDelete_IgnoredDeleteAfterReListIsNotCounted(t *testing.T) {
	polluted, b0, b2 := bandJPEG(t, 32), bandJPEG(t, 8), bandJPEG(t, 56)
	assertDistinct(t, polluted, b0, b2)
	r, sf := newShiftRig(t, func(p *publishtest.Peer) *shiftingFront {
		p.IgnoreDeletes(10)
		return &shiftingFront{peer: p, afterDelete: func() { p.OperatorDelete(0) }}
	}, b0, polluted, b2, polluted)

	res := r.remove(t, polluted, approveOf(polluted))

	if !sf.deleted.Load() {
		t.Fatal("precondition: the first DELETE never happened")
	}
	r.holds(t, polluted, b2, polluted) // b0 went with the operator; both copies are still there
	if res.Deleted != 0 || len(res.Failures) != 1 || res.Failures[0].Message != MsgDeleteIgnored {
		t.Errorf("result = %+v, want Deleted=0 and one %q failure", res, MsgDeleteIgnored)
	}
}

// A look-alike that lands on the server during the pass is reported, because
// Left comes from the final read.
func TestPlatformDelete_LookAlikeArrivingDuringThePassIsReported(t *testing.T) {
	polluted := bandJPEG(t, 32)
	near := reencode(t, polluted)
	requireLookAlike(t, polluted, near)
	r, _ := newShiftRig(t, func(p *publishtest.Peer) *shiftingFront {
		return &shiftingFront{peer: p, afterDelete: func() { p.OperatorAdd(near) }}
	}, polluted)

	res := r.remove(t, polluted, approveOf(polluted))

	r.holds(t, near)
	if res.Deleted != 1 || len(res.Left) != 1 || res.Left[0].SHA256 != image.ContentHash(near) {
		t.Errorf("result = %+v, want one delete and the late look-alike left", res)
	}
}

// importTag is what the library import does to a downloaded picture before it
// saves it: a real ExifMeta through InjectMeta.
func importTag(t *testing.T, data []byte) []byte {
	t.Helper()
	out, err := image.InjectMeta(data, &image.ExifMeta{Source: "emby", Fetched: time.Now().UTC(), Mode: "user"})
	if err != nil || bytes.Equal(out, data) {
		t.Fatalf("tagging the fixture: %v (changed=%v)", err, !bytes.Equal(out, data))
	}
	return out
}

// approveQuarantined is what a back-out approves for one removed file: its exact
// sha256 plus its digest without the import's tag.
func approveQuarantined(t *testing.T, quarantined []byte) ApprovedBackdropContent {
	t.Helper()
	d, o, err := image.ContentDigestWithoutProvenance(quarantined)
	if err != nil {
		t.Fatal(err)
	}
	return ApprovedBackdropContent{Exact: approveOf(quarantined).Exact, NoTag: map[TagFreeContent]struct{}{{Digest: d, Orientation: o}: {}}}
}

func bandPNG(t *testing.T, seed int) []byte {
	t.Helper()
	m, err := jpeg.Decode(bytes.NewReader(bandJPEG(t, seed)))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, m); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// withOrientation inserts a camera-style EXIF APP1 holding only an orientation
// tag right after the JPEG's SOI.
func withOrientation(t *testing.T, data []byte, orientation byte) []byte {
	t.Helper()
	tiff := []byte{'I', 'I', 42, 0, 8, 0, 0, 0, 1, 0, 0x12, 0x01, 3, 0, 1, 0, 0, 0, orientation, 0, 0, 0, 0, 0, 0, 0}
	seg := append([]byte{0xFF, 0xE1, 0, 0}, append([]byte("Exif\x00\x00"), tiff...)...)
	binary.BigEndian.PutUint16(seg[2:4], uint16(len(seg)-2)) // #nosec G115 -- tiny fixture
	return append(append(append([]byte{}, data[:2]...), seg...), data[2:]...)
}

// The library import tags what it saves, so the local file never has the server
// copy's sha256. The quarantined (tagged) file still approves the untagged
// original on the server; a look-alike stays and is reported.
func TestPlatformDelete_ImportTaggedLocalCopyApprovesTheServerOriginal(t *testing.T) {
	for _, format := range []string{"jpeg", "png"} {
		t.Run(format, func(t *testing.T) {
			b0 := bandJPEG(t, 8)
			orig := bandJPEG(t, 32)
			if format == "png" {
				orig = bandPNG(t, 32)
			}
			near := reencode(t, orig)
			requireLookAlike(t, orig, near)
			local := importTag(t, orig)
			if image.ContentHash(local) == image.ContentHash(orig) {
				t.Fatal("precondition: the tagged copy must not share the original's sha256")
			}
			r := newContentRig(t, b0, orig, near)

			res := r.remove(t, local, approveQuarantined(t, local))

			r.holds(t, b0, near)
			if res.Deleted != 1 || len(res.Left) != 1 || res.Left[0].SHA256 != image.ContentHash(near) || len(res.Failures) != 0 {
				t.Errorf("result = %+v, want the original deleted and only the look-alike left", res)
			}
		})
	}
}

// Without the tag-free digest only the exact sha256 counts: the same server
// original is left and reported.
func TestPlatformDelete_TaggedLocalCopyWithoutTagFreeDigestApprovesNothingElse(t *testing.T) {
	orig := bandJPEG(t, 32)
	local := importTag(t, orig)
	r := newContentRig(t, orig)

	res := r.remove(t, local, approveOf(local))

	r.holds(t, orig)
	if res.Deleted != 0 || len(res.Left) != 1 {
		t.Errorf("result = %+v, want nothing deleted and the original reported", res)
	}
}

// The server's own EXIF is not a reason to keep its copy, but a different
// orientation is: the two could display differently. An orientation that
// cannot be read is not assumed to be 1.
func TestPlatformDelete_ServerEXIFOrientationDecidesApproval(t *testing.T) {
	orig := bandJPEG(t, 32)
	local := importTag(t, orig)
	for _, tc := range []struct {
		name        string
		orientation byte
		deleted     int
	}{{"same orientation, own EXIF", 1, 1}, {"orientation 6", 6, 0}, {"unknown orientation (9)", 9, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			server := withOrientation(t, orig, tc.orientation)
			requireLookAlike(t, local, server)
			r := newContentRig(t, server)

			res := r.remove(t, local, approveQuarantined(t, local))

			if res.Deleted != tc.deleted || len(res.Left) != 1-tc.deleted {
				t.Errorf("result = %+v, want deleted=%d left=%d", res, tc.deleted, 1-tc.deleted)
			}
			if tc.deleted == 0 {
				r.holds(t, server)
			}
		})
	}
}

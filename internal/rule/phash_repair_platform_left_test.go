package rule

import (
	"bytes"
	"context"
	"database/sql"
	"image/jpeg"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sydlexius/stillwater/internal/connection/emby"

	img "github.com/sydlexius/stillwater/internal/image"
)

// lookAlike returns the picture re-saved at lower JPEG quality: similar at the
// back-out's tolerance but with different bytes (a server's re-encode). It
// fails the test unless both hold, so no assertion rests on an unrelated fixture.
func lookAlike(t *testing.T, data []byte) []byte {
	t.Helper()
	m, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decoding fixture: %v", err)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, m, &jpeg.Options{Quality: 40}); err != nil {
		t.Fatalf("re-encoding fixture: %v", err)
	}
	near := buf.Bytes()
	a, err1 := img.PerceptualHash(bytes.NewReader(data))
	b, err2 := img.PerceptualHash(bytes.NewReader(near))
	if err1 != nil || err2 != nil {
		t.Fatalf("hashing fixtures: %v, %v", err1, err2)
	}
	if sim := img.Similarity(a, b); sim < defaultPHashMismatchTolerance {
		t.Fatalf("precondition: look-alike must be similar (>= %.2f), got %.3f", defaultPHashMismatchTolerance, sim)
	}
	if sha256Hex(data) == sha256Hex(near) {
		t.Fatal("precondition: look-alike must differ in sha256")
	}
	return near
}

// A server holds the removed picture's exact copy AND a look-alike. Only the
// exact copy is deleted; the look-alike is reported and a restore stacks nothing.
func TestPHashRepair_LookAlikeOnServerStaysReportedAndRestoreAddsNoDuplicate(t *testing.T) {
	ctx := context.Background()
	rig := newPlatformRig(t, "", "ok")
	near := lookAlike(t, pollutionJPEG(t, 1))
	rig.peer.OperatorAdd(near)

	rem := remediateA(t, rig.p, PHashRemediateOpts{})

	got, _ := rig.peer.State()
	if len(got) != 3 || !bytes.Equal(got[0], pollutionJPEG(t, 0)) || !bytes.Equal(got[1], pollutionJPEG(t, 2)) || !bytes.Equal(got[2], near) {
		t.Fatalf("peer must hold variants 0 and 2 plus the look-alike; holds %d backdrops", len(got))
	}
	want := PHashPlatformLeft{ArtistID: "art-a", ConnectionID: rig.conn.ID, SHA256: sha256Hex(near)}
	if rem.PlatformDeleted != 1 || len(rem.PlatformFailures) != 0 || len(rem.PlatformLeft) != 1 || rem.PlatformLeft[0] != want {
		t.Errorf("platform_deleted=%d failures=%+v left=%+v, want 1, none, and %+v", rem.PlatformDeleted, rem.PlatformFailures, rem.PlatformLeft, want)
	}

	res, err := rig.p.RestorePHashQuarantine(ctx, "art-a", rem.OpID)
	if err != nil {
		t.Fatal(err)
	}
	if res.Restored != 1 || res.PlatformRestored != 0 || res.PlatformAlreadyPresent != 1 || len(res.PlatformFailures) != 0 {
		t.Errorf("restore = %+v, want the look-alike counted as already present and nothing uploaded", res)
	}
	if got, _ := rig.peer.State(); len(got) != 3 {
		t.Errorf("restore stacked a duplicate: peer holds %d backdrops, want 3", len(got))
	}
}

// No exact copy on the server: nothing is deleted, no restore target recorded.
func TestPHashRepair_OnlyLookAlikeOnServerIsNeverDeleted(t *testing.T) {
	rig := newPlatformRigWith(t, "", "ok", seedPollutedLibrary, 0, 2)
	near := lookAlike(t, pollutionJPEG(t, 1))
	rig.peer.OperatorAdd(near)

	rem := remediateA(t, rig.p, PHashRemediateOpts{})

	if rem.SlotsRemoved != 1 || rem.PlatformDeleted != 0 || len(rem.PlatformFailures) != 0 || len(rem.PlatformLeft) != 1 {
		t.Errorf("removed=%d platform_deleted=%d failures=%+v left=%+v, want 1, 0, none, one left",
			rem.SlotsRemoved, rem.PlatformDeleted, rem.PlatformFailures, rem.PlatformLeft)
	}
	if got, _ := rig.peer.State(); len(got) != 3 || rig.peer.DeleteCount() != 0 {
		t.Errorf("peer holds %d backdrops after %d deletes, want 3 after 0", len(got), rig.peer.DeleteCount())
	}
	m, err := img.ReadRepairManifest(context.Background(), rig.dirA, rem.OpID)
	if err != nil || m == nil || len(m.Entries) != 1 || len(m.Entries[0].PlatformTargets) != 0 {
		t.Errorf("nothing was deleted from the server, so no restore target may be recorded: %+v, %v", m, err)
	}
}

// seedDuplicatedPollutionLibrary: A holds the polluted picture in slots 1 and 3.
func seedDuplicatedPollutionLibrary(t *testing.T, db *sql.DB) string {
	t.Helper()
	dirA, dirB := t.TempDir(), t.TempDir()
	seedRepairArtist(t, db, "art-a", "Artist A", dirA)
	seedRepairArtist(t, db, "art-b", "Artist B", dirB)
	for slot, name := range []string{"fanart.jpg", "fanart2.jpg", "fanart3.jpg", "fanart4.jpg"} {
		variant := slot
		if slot == 3 {
			variant = 1
		}
		seedHashedImage(t, db, "art-a", "fanart", slot, writePollutionFanart(t, dirA, name, variant))
	}
	seedHashedImage(t, db, "art-b", "fanart", 0, writePollutionFanart(t, dirB, "fanart.jpg", 1))
	return dirA
}

// Two removed files nominate the same look-alike: reported once, both exact
// copies deleted.
func TestPHashRepair_LeftIsReportedOncePerCopy(t *testing.T) {
	rig := newPlatformRigWith(t, "", "ok", seedDuplicatedPollutionLibrary, 0, 1, 2, 1)
	near := lookAlike(t, pollutionJPEG(t, 1))
	rig.peer.OperatorAdd(near)

	rem := remediateA(t, rig.p, PHashRemediateOpts{})

	if rem.SlotsRemoved != 2 {
		t.Fatalf("precondition: both duplicated slots must be removed, removed %d", rem.SlotsRemoved)
	}
	got, _ := rig.peer.State()
	if len(got) != 3 || !bytes.Equal(got[2], near) {
		t.Errorf("peer holds %d backdrops, want variants 0 and 2 plus the look-alike", len(got))
	}
	if rem.PlatformDeleted != 2 || len(rem.PlatformLeft) != 1 || rem.PlatformLeft[0].SHA256 != sha256Hex(near) {
		t.Errorf("platform_deleted=%d left=%+v, want 2 and the look-alike once", rem.PlatformDeleted, rem.PlatformLeft)
	}
}

// seedLookAlikeLibrary: A holds flagged X (v1, slot 1) and a flagged look-alike
// Y of it (slot 3); B holds v1. Both X and Y collide with B.
func seedLookAlikeLibrary(t *testing.T, db *sql.DB) string {
	t.Helper()
	dirA, dirB := t.TempDir(), t.TempDir()
	seedRepairArtist(t, db, "art-a", "Artist A", dirA)
	seedRepairArtist(t, db, "art-b", "Artist B", dirB)
	for slot, name := range []string{"fanart.jpg", "fanart2.jpg", "fanart3.jpg"} {
		seedHashedImage(t, db, "art-a", "fanart", slot, writePollutionFanart(t, dirA, name, slot))
	}
	y := lookAlike(t, pollutionJPEG(t, 1))
	writeAt(t, filepath.Join(dirA, "fanart4.jpg"), y)
	h, err := img.PerceptualHash(bytes.NewReader(y))
	if err != nil {
		t.Fatal(err)
	}
	seedHashedImage(t, db, "art-a", "fanart", 3, img.HashHex(h))
	seedHashedImage(t, db, "art-b", "fanart", 0, writePollutionFanart(t, dirB, "fanart.jpg", 1))
	return dirA
}

// The allow-list for the server delete comes only from files actually removed in
// this run. Y is flagged and its exact copy is on the server, but Y itself is not
// removed (not in `expect`, or put back as content_changed), so its server copy
// must stay and be reported while X's goes.
func TestPHashRepair_ServerCopyOfAFlaggedButKeptSlotStays(t *testing.T) {
	y := lookAlike(t, pollutionJPEG(t, 1))
	tests := []struct {
		name       string
		opts       PHashRemediateOpts
		hook       func(t *testing.T, path string)
		wantReason string
	}{
		{"not previewed", PHashRemediateOpts{ExpectSHA256: map[string]struct{}{sha256Hex(pollutionJPEG(t, 1)): {}}}, nil, "not_previewed"},
		{"changed before staging", PHashRemediateOpts{}, func(t *testing.T, path string) {
			if filepath.Base(path) == "fanart4.jpg" {
				writeAt(t, path, pollutionJPEG(t, 9))
			}
		}, "content_changed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rig := newPlatformRigWith(t, "", "ok", seedLookAlikeLibrary, 0, 1, 2)
			rig.peer.OperatorAdd(y) // the server holds X (slot 1) and Y (slot 3) exactly
			if prev := remediateA(t, rig.p, PHashRemediateOpts{DryRun: true}); len(prev.Outcomes) != 2 {
				t.Fatalf("precondition: X and Y must both be flagged, got %+v", prev.Outcomes)
			}
			if tc.hook != nil {
				rig.p.stageHook = func(point, path string) {
					if point == "before_rename" {
						tc.hook(t, path)
					}
				}
			}

			rem := remediateA(t, rig.p, tc.opts)

			reasons := map[string]bool{}
			for _, o := range rem.Outcomes {
				reasons[o.Action+"/"+o.Reason] = true
			}
			if rem.SlotsRemoved != 1 || !reasons["skipped/"+tc.wantReason] {
				t.Fatalf("precondition: want X removed and Y skipped/%s, got %+v", tc.wantReason, rem.Outcomes)
			}
			got, _ := rig.peer.State()
			if len(got) != 3 || !bytes.Equal(got[2], y) || rem.PlatformDeleted != 1 {
				t.Errorf("peer holds %d backdrops (platform_deleted=%d), want v0, v2 and Y", len(got), rem.PlatformDeleted)
			}
			want := PHashPlatformLeft{ArtistID: "art-a", ConnectionID: rig.conn.ID, SHA256: sha256Hex(y)}
			if len(rem.PlatformLeft) != 1 || rem.PlatformLeft[0] != want {
				t.Errorf("platform_left = %+v, want %+v", rem.PlatformLeft, want)
			}
		})
	}
}

// importFromPeer is the library import for backdrops: download each picture from
// the server, ConvertFormat it, tag it with InjectMeta and a real ExifMeta, and
// save it as the artist's slot i. It returns what it saved, in slot order.
func importFromPeer(t *testing.T, rig *platformRig) [][]byte {
	t.Helper()
	var saved [][]byte
	for i, data := range importFromPeerSubset(t, rig) {
		converted, _, err := img.ConvertFormat(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		tagged := importTag(t, converted)
		writeAt(t, filepath.Join(rig.dirA, []string{"fanart.jpg", "fanart2.jpg", "fanart3.jpg"}[i]), tagged)
		saved = append(saved, tagged)
	}
	return saved
}

// A picture imported from a server carries the import's tag, so the local file
// never has the server copy's sha256. Backing it out must still remove the
// server's original (otherwise the next import brings it back), and a restore
// puts the quarantined, tagged file back.
func TestPHashRepair_ImportedPictureIsBackedOutAndDoesNotComeBack(t *testing.T) {
	ctx := context.Background()
	rig := newPlatformRig(t, "", "ok")
	imported := importFromPeer(t, rig)
	if sha256Hex(imported[1]) == sha256Hex(pollutionJPEG(t, 1)) {
		t.Fatal("precondition: the imported file must not share the server original's sha256")
	}

	rem := remediateA(t, rig.p, PHashRemediateOpts{})

	got, _ := rig.peer.State()
	if rem.SlotsRemoved != 1 || rem.PlatformDeleted != 1 || len(rem.PlatformLeft) != 0 || len(rem.PlatformFailures) != 0 {
		t.Fatalf("removed=%d platform_deleted=%d left=%+v failures=%+v, want 1, 1, none, none",
			rem.SlotsRemoved, rem.PlatformDeleted, rem.PlatformLeft, rem.PlatformFailures)
	}
	if len(got) != 2 || !bytes.Equal(got[0], pollutionJPEG(t, 0)) || !bytes.Equal(got[1], pollutionJPEG(t, 2)) {
		t.Fatalf("server must hold only variants 0 and 2; holds %d backdrops", len(got))
	}

	// Import again: nothing the server still offers is the removed picture.
	removed := pollutionHash(t, 1)
	for _, saved := range importFromPeerSubset(t, rig) {
		h, err := img.PerceptualHash(bytes.NewReader(saved))
		if err != nil || img.Similarity(removed, h) >= defaultPHashMismatchTolerance {
			t.Errorf("the removed picture came back from the server (err=%v)", err)
		}
	}

	// Restore re-uploads the quarantined file: the picture is back on the server,
	// with the import's tag rather than the server copy's own metadata.
	res, err := rig.p.RestorePHashQuarantine(ctx, "art-a", rem.OpID)
	if err != nil {
		t.Fatal(err)
	}
	got, _ = rig.peer.State()
	if res.PlatformRestored != 1 || len(got) != 3 || !bytes.Equal(got[2], imported[1]) {
		t.Errorf("restore = %+v, peer holds %d backdrops; want the tagged file appended", res, len(got))
	}
}

// importFromPeerSubset downloads whatever the server offers, without saving.
func importFromPeerSubset(t *testing.T, rig *platformRig) [][]byte {
	t.Helper()
	client := emby.New(rig.conn.URL, "k", "u1", testLogger())
	held, _ := rig.peer.State()
	var out [][]byte
	for i := range held {
		data, _, err := client.GetArtistBackdrop(context.Background(), "plat-a", i)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, data)
	}
	return out
}

// tamperQuarantine changes the quarantined copy of fanart2.jpg right after it is
// written (before the local file is staged for removal).
func tamperQuarantine(t *testing.T, rig *platformRig, tamper func(path string)) {
	t.Helper()
	rig.p.stageHook = func(point, path string) {
		if point != "before_rename" || filepath.Base(path) != "fanart2.jpg" {
			return
		}
		ops, err := img.ListRepairOps(rig.dirA)
		if err != nil || len(ops) != 1 {
			t.Errorf("quarantine ops = %v, %v", ops, err)
			return
		}
		m, err := img.ReadRepairManifest(context.Background(), rig.dirA, ops[0])
		if err != nil || m == nil || len(m.Entries) != 1 {
			t.Errorf("manifest = %+v, %v", m, err)
			return
		}
		found := false
		_ = filepath.WalkDir(rig.dirA, func(p string, d fs.DirEntry, _ error) error {
			if d != nil && !d.IsDir() && d.Name() == m.Entries[0].StoredName {
				tamper(p)
				found = true
			}
			return nil
		})
		if !found {
			t.Error("quarantined file not found")
		}
	}
}

// The allow-list needs the quarantined bytes read back and verified. A missing
// or damaged quarantine file approves nothing: the server copy would be the last
// one, so it stays and is reported.
func TestPHashRepair_DamagedQuarantineKeepsTheServerCopy(t *testing.T) {
	for name, tamper := range map[string]func(string){
		"removed":  func(p string) { _ = os.Remove(p) },
		"replaced": func(p string) { _ = os.WriteFile(p, pollutionJPEG(t, 9), 0o644) },
	} {
		t.Run(name, func(t *testing.T) {
			rig := newPlatformRig(t, "", "ok")
			tamperQuarantine(t, rig, tamper)

			rem := remediateA(t, rig.p, PHashRemediateOpts{})

			got, _ := rig.peer.State()
			if rem.SlotsRemoved != 1 || rem.PlatformDeleted != 0 || len(got) != 3 || rig.peer.DeleteCount() != 0 {
				t.Errorf("removed=%d platform_deleted=%d, server holds %d after %d deletes; want 1, 0, 3, 0",
					rem.SlotsRemoved, rem.PlatformDeleted, len(got), rig.peer.DeleteCount())
			}
			want := PHashPlatformLeft{ArtistID: "art-a", ConnectionID: rig.conn.ID, SHA256: sha256Hex(pollutionJPEG(t, 1))}
			if len(rem.PlatformLeft) != 1 || rem.PlatformLeft[0] != want {
				t.Errorf("platform_left = %+v, want %+v", rem.PlatformLeft, want)
			}
		})
	}
}

// Two quarantined files with the same picture data but different orientations
// both count, whatever the slot order: the orientation-1 server original goes.
func TestPHashRepair_SameDigestDifferentOrientationsApproveBothInAnyOrder(t *testing.T) {
	plain := pollutionJPEG(t, 1)
	one := importTag(t, plain)          // orientation 1
	six := withOrientationSix(t, plain) // orientation 6
	for name, files := range map[string][2][]byte{"1 then 6": {one, six}, "6 then 1": {six, one}} {
		t.Run(name, func(t *testing.T) {
			rig := newPlatformRigWith(t, "", "ok", seedDuplicatedPollutionLibrary, 0, 1, 2)
			writeAt(t, filepath.Join(rig.dirA, "fanart2.jpg"), files[0])
			writeAt(t, filepath.Join(rig.dirA, "fanart4.jpg"), files[1])

			rem := remediateA(t, rig.p, PHashRemediateOpts{})

			got, _ := rig.peer.State()
			if rem.SlotsRemoved != 2 || rem.PlatformDeleted != 1 || len(got) != 2 || len(rem.PlatformLeft) != 0 {
				t.Errorf("removed=%d platform_deleted=%d left=%+v, server holds %d; want 2, 1, none, 2",
					rem.SlotsRemoved, rem.PlatformDeleted, rem.PlatformLeft, len(got))
			}
		})
	}
}

// importTag tags a picture the way the library import does.
func importTag(t *testing.T, data []byte) []byte {
	t.Helper()
	out, err := img.InjectMeta(data, &img.ExifMeta{Source: "emby", Fetched: time.Now().UTC(), Mode: "user"})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// withOrientationSix inserts a camera-style EXIF APP1 with orientation 6 right
// after the JPEG's SOI.
func withOrientationSix(t *testing.T, data []byte) []byte {
	t.Helper()
	tiff := []byte{'I', 'I', 42, 0, 8, 0, 0, 0, 1, 0, 0x12, 0x01, 3, 0, 1, 0, 0, 0, 6, 0, 0, 0, 0, 0, 0, 0}
	seg := append([]byte{0xFF, 0xE1, 0, byte(2 + 6 + len(tiff))}, append([]byte("Exif\x00\x00"), tiff...)...)
	return append(append(append([]byte{}, data[:2]...), seg...), data[2:]...)
}

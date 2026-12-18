package rule

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/sydlexius/stillwater/internal/artist"
	"github.com/sydlexius/stillwater/internal/image"
	"github.com/sydlexius/stillwater/internal/pushledger"
)

// newRemovalRecorder wires a real pushledger into a removal recorder.
func newRemovalRecorder(t *testing.T, led *pushledger.Ledger) *image.FanartRemovalRecorder {
	t.Helper()
	rec := image.NewFanartRemovalRecorder(testLogger())
	rec.SetLedger(led)
	return rec
}

// wantRemoved asserts the artist's removal records are exactly these contents.
func wantRemoved(t *testing.T, led *pushledger.Ledger, artistID string, contents ...[]byte) {
	t.Helper()
	got, err := led.RemovedHashes(context.Background(), artistID)
	if err != nil {
		t.Fatalf("RemovedHashes: %v", err)
	}
	want := []string{}
	for _, c := range contents {
		want = append(want, image.ContentHash(c))
	}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RemovedHashes(%s) = %v, want %v", artistID, got, want)
	}
}

// gradientBytes writes gradient variant n to dir/name and returns its bytes.
func gradientBytes(t *testing.T, dir, name string, n int) []byte {
	t.Helper()
	path := filepath.Join(dir, name)
	createGradientJPEG(t, path, n)
	return readBytes(t, path)
}

// TestExtraneousFixer_Removals: the stray file is recorded, unless the SAME
// bytes are still held by a kept image under another name (F1).
func TestExtraneousFixer_Removals(t *testing.T) {
	for _, tc := range []struct {
		name       string
		keepName   string
		keepSameAs bool // the kept file holds the stray's bytes: no record
	}{
		{"stray bytes recorded", "fanart.jpg", false},
		{"bytes still held under another name are not recorded", "folder.jpg", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, db := newDupTestEngine(t)
			led := pushledger.New(db)
			dir := t.TempDir()
			stray := gradientBytes(t, dir, "stray.jpg", 1)
			if tc.keepSameAs {
				writeBytes(t, filepath.Join(dir, tc.keepName), stray)
			} else {
				gradientBytes(t, dir, tc.keepName, 0)
			}
			f := NewExtraneousImagesFixer(nil, nonSharedFSCheck(), testLogger())
			f.SetFanartRemovalRecorder(newRemovalRecorder(t, led))
			res, err := f.Fix(context.Background(), &artist.Artist{ID: "art-ext", Name: "Extraneous", Path: dir, LibraryID: "lib-test"}, nil)
			if err != nil || !res.Fixed {
				t.Fatalf("precondition failed: the stray file was not removed (err %v, res %+v)", err, res)
			}
			if _, statErr := os.Stat(filepath.Join(dir, "stray.jpg")); !os.IsNotExist(statErr) {
				t.Fatalf("precondition failed: stray.jpg still exists (stat err = %v)", statErr)
			}
			if tc.keepSameAs {
				wantRemoved(t, led, "art-ext")
			} else {
				wantRemoved(t, led, "art-ext", stray)
			}
		})
	}
}

// TestDuplicateFixer_TombRemovals: an EXACT duplicate's bytes survive, so
// nothing is recorded; a PERCEPTUAL one is only similar, so its record IS written.
func TestDuplicateFixer_TombRemovals(t *testing.T) {
	for _, tc := range []struct {
		name      string
		identical bool // byte-identical: the survivor holds the bytes, no record
	}{
		{"exact duplicate records nothing", true},
		{"perceptual duplicate records the removed bytes", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, db := newDupTestEngine(t)
			led := pushledger.New(db)
			dir := t.TempDir()
			survivor := gradientBytes(t, dir, "fanart.jpg", 0)
			doomed := survivor
			if tc.identical {
				writeBytes(t, filepath.Join(dir, "fanart1.jpg"), survivor)
			} else {
				doomed = gradientBytes(t, dir, "fanart1.jpg", 1) // similar, not identical
			}
			f := newDupFixerFor(t, &fakeHashRecorder{})
			f.SetFanartRemovalRecorder(newRemovalRecorder(t, led))
			a := &artist.Artist{ID: "art-dup", Name: "Duplicate", Path: dir, LibraryID: "lib-test"}
			removed, err := f.deleteDuplicateFanartWithRollback(context.Background(), a, "fanart.jpg", false, map[int]bool{1: true})
			if err != nil || len(removed) != 1 {
				t.Fatalf("precondition failed: removed %d file(s) (err %v), want 1; with no deletion every assertion is vacuous", len(removed), err)
			}
			if tc.identical {
				wantRemoved(t, led, "art-dup")
			} else {
				wantRemoved(t, led, "art-dup", doomed)
			}
		})
	}
}

// backedOut runs the real phash remediation over the polluted fixture.
func backedOut(t *testing.T) (p *Pipeline, led *pushledger.Ledger, dir string, res PHashRemediateResult, before time.Time) {
	t.Helper()
	p, db := newPHashRepairPipeline(t)
	led = pushledger.New(db)
	p.SetFanartRemovalRecorder(newRemovalRecorder(t, led))
	dir = seedPollutedLibrary(t, db)
	assertNoFixerIntentYet(t, dir, "fanart")
	before = time.Now()
	res, err := p.RemediatePHashMismatches(context.Background(), PHashMismatchScope{ArtistID: "art-a"}, PHashRemediateOpts{})
	if err != nil {
		t.Fatalf("RemediatePHashMismatches: %v", err)
	}
	if res.SlotsRemoved != 1 {
		t.Fatalf("precondition failed: SlotsRemoved = %d, want 1; with no removal the record assertions are vacuous", res.SlotsRemoved)
	}
	return p, led, dir, res, before
}

// TestPHashBackout_RecordsRemovedBackdrop: the removed bytes are recorded and
// the delete intent is marked (F2d).
func TestPHashBackout_RecordsRemovedBackdrop(t *testing.T) {
	_, led, dir, _, before := backedOut(t)
	assertFixerIntentSince(t, dir, "fanart", before, "phash back-out")
	wantRemoved(t, led, "art-a", pollutionJPEG(t, 1))
}

// TestPHashRestore_ClearsRemovalRecord: a quarantine restore clears the record
// (only the explicit clear can), written back or already present.
func TestPHashRestore_ClearsRemovalRecord(t *testing.T) {
	for _, alreadyPresent := range []bool{false, true} {
		p, led, dir, res, _ := backedOut(t)
		wantRemoved(t, led, "art-a", pollutionJPEG(t, 1))
		if alreadyPresent {
			writePollutionFanart(t, dir, "fanart3.jpg", 1) // a hand copy or a peer
		}
		if _, err := p.RestorePHashQuarantine(context.Background(), "art-a", res.OpID); err != nil {
			t.Fatalf("RestorePHashQuarantine: %v", err)
		}
		found := false
		for _, n := range []string{"fanart.jpg", "fanart2.jpg", "fanart3.jpg", "fanart4.jpg"} {
			found = found || fanartVariantAt(t, dir, n, []int{1}) == 1
		}
		if !found {
			t.Fatalf("alreadyPresent=%v: the restored backdrop is not on disk; the record assertion would be vacuous", alreadyPresent)
		}
		wantRemoved(t, led, "art-a")
	}
}

// TestRemovalRecord_ClearedByDuplicateEvaluationBackfill: the duplicate
// evaluation's hash backfill of an EMPTY-hash scan row clears the record.
func TestRemovalRecord_ClearedByDuplicateEvaluationBackfill(t *testing.T) {
	e, db := newDupTestEngine(t)
	led := pushledger.New(db)
	dir := t.TempDir()
	back := gradientBytes(t, dir, "fanart.jpg", 3)
	insertTestArtist(t, db, "art-scan", "Scan Artist")
	insertTestImage(t, db, "art-scan", "fanart", 0) // content_hash '', the scan's shape
	if err := led.RecordRemoval(context.Background(), "art-scan", image.ContentHash(back), int64(len(back))); err != nil {
		t.Fatalf("seeding the removal record: %v", err)
	}
	wantRemoved(t, led, "art-scan", back)
	e.makeImageDuplicateChecker()(context.Background(), &artist.Artist{ID: "art-scan", Name: "Scan Artist", Path: dir}, RuleConfig{})
	wantRemoved(t, led, "art-scan")
}

// TestFanartRemovalRecorder_Getters: each holder returns its wired recorder.
func TestFanartRemovalRecorder_Getters(t *testing.T) {
	rec := image.NewFanartRemovalRecorder(testLogger())
	p, _ := newPHashRepairPipeline(t)
	ext := NewExtraneousImagesFixer(nil, nonSharedFSCheck(), testLogger())
	dup := newDupFixerFor(t, &fakeHashRecorder{})
	if p.FanartRemovalRecorder() != nil || ext.FanartRemovalRecorder() != nil || dup.FanartRemovalRecorder() != nil {
		t.Fatal("precondition failed: an unwired holder must return nil")
	}
	p.SetFanartRemovalRecorder(rec)
	ext.SetFanartRemovalRecorder(rec)
	dup.SetFanartRemovalRecorder(rec)
	if p.FanartRemovalRecorder() != rec || ext.FanartRemovalRecorder() != rec || dup.FanartRemovalRecorder() != rec {
		t.Error("a getter did not return the wired recorder")
	}
}

// TestUnlinkStagedTombs_FailedUnlinkDoesNotStopTheRest: a gone tomb only logs.
func TestUnlinkStagedTombs_FailedUnlinkDoesNotStopTheRest(t *testing.T) {
	p, db := newPHashRepairPipeline(t)
	led := pushledger.New(db)
	p.SetFanartRemovalRecorder(newRemovalRecorder(t, led))
	dir := t.TempDir()
	tomb := filepath.Join(dir, "fanart2.jpg.tomb.tmp")
	body := gradientBytes(t, dir, "fanart2.jpg.tomb.tmp", 1)
	a := &artist.Artist{ID: "art-tomb", Name: "Tomb", Path: dir}
	p.unlinkStagedTombs(context.Background(), a, "op-1", []string{filepath.Join(dir, "absent.tmp"), tomb})
	if _, err := os.Stat(tomb); !os.IsNotExist(err) {
		t.Fatalf("the later tomb must still be unlinked (stat err = %v)", err)
	}
	wantRemoved(t, led, "art-tomb", body)
}

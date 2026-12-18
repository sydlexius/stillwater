package image

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

// fakeRemovalLedger captures the recorder's calls without a database.
type fakeRemovalLedger struct {
	mu          sync.Mutex
	recorded    []string // hashes recorded for artist-1
	cleared     []string
	recordErr   error
	hasDeadline bool   // the last record's context, snapshotted AT RECORD TIME
	ctxErr      error  // (the recorder cancels it right after the call)
	afterRecord func() // runs inside RecordRemoval, to interleave a concurrent restore
}

func (f *fakeRemovalLedger) RecordRemoval(ctx context.Context, _, contentHash string, _ int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recordErr != nil {
		return f.recordErr
	}
	f.recorded = append(f.recorded, contentHash)
	f.ctxErr = ctx.Err()
	_, f.hasDeadline = ctx.Deadline()
	if f.afterRecord != nil {
		f.afterRecord()
	}
	return nil
}

func (f *fakeRemovalLedger) ClearRemoval(_ context.Context, _, contentHash string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleared = append(f.cleared, contentHash)
	return nil
}

// newTestRecorder returns a recorder wired to a fresh fake ledger.
func newTestRecorder(t *testing.T) (*FanartRemovalRecorder, *fakeRemovalLedger) {
	t.Helper()
	led := &fakeRemovalLedger{}
	rec := NewFanartRemovalRecorder(testLogger(t))
	rec.SetLedger(led)
	return rec, led
}

// wantRecorded asserts the hashes recorded are exactly those of contents.
func wantRecorded(t *testing.T, led *fakeRemovalLedger, contents ...string) {
	t.Helper()
	led.mu.Lock()
	defer led.mu.Unlock()
	var want []string
	for _, c := range contents {
		want = append(want, ContentHash([]byte(c)))
	}
	if !slices.Equal(led.recorded, want) {
		t.Fatalf("recorded = %v, want %v", led.recorded, want)
	}
}

// fixture writes a fanart file, returning its path.
func fixture(t *testing.T, dir, name, content string) string {
	t.Helper()
	writeFanartFile(t, dir, name, content)
	return filepath.Join(dir, name)
}

func gone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("%s must be gone (stat err = %v)", filepath.Base(path), err)
	}
}

// oneFile returns a temp artist dir holding fanart.jpg ("bytes-A") and its path.
func oneFile(t *testing.T) (dir, path string) {
	t.Helper()
	dir = t.TempDir()
	return dir, fixture(t, dir, "fanart.jpg", "bytes-A")
}

// removeOK deletes path through the recorder and requires success and absence.
func removeOK(t *testing.T, rec *FanartRemovalRecorder, dir, path string, budget *RemovalBudget) {
	t.Helper()
	if err := rec.RemoveFanartRecorded(context.Background(), dir, "artist-1", path, os.Remove, budget); err != nil {
		t.Fatalf("RemoveFanartRecorded(%s): %v", filepath.Base(path), err)
	}
	gone(t, path)
}

// swapReadSeam swaps the file reader for one test.
func swapReadSeam(t *testing.T, fn func(context.Context, string) ([]byte, error)) {
	t.Helper()
	orig := removalReadFile
	removalReadFile = fn
	t.Cleanup(func() { removalReadFile = orig })
}

// TestRemoveFanartRecorded_RecordsAfterUnlink: the happy path records the exact bytes.
func TestRemoveFanartRecorded_RecordsAfterUnlink(t *testing.T) {
	dir := t.TempDir()
	pathA := fixture(t, dir, "fanart.jpg", "bytes-A")
	pathB := fixture(t, dir, "fanart2.jpg", "bytes-B")
	rec, led := newTestRecorder(t)
	removeOK(t, rec, dir, pathA, nil)
	if _, err := os.Stat(pathB); err != nil {
		t.Errorf("the other image must be untouched (stat err = %v)", err)
	}
	wantRecorded(t, led, "bytes-A")
}

// TestRemoveFanartRecorded_ReturnedBytesAreStillLocal (F1): the same bytes
// surviving under another name, extension or extrafanart/ never record.
func TestRemoveFanartRecorded_ReturnedBytesAreStillLocal(t *testing.T) {
	for name, survivor := range map[string]string{
		"differently named file": "folder.jpg",
		"other extension":        "fanart.png",
		"extrafanart subfolder":  filepath.Join("extrafanart", "other.jpg"),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(survivor)), 0o755); err != nil {
				t.Fatalf("creating subfolder: %v", err)
			}
			pathA := fixture(t, dir, "fanart.jpg", "same-bytes")
			pathB := fixture(t, dir, survivor, "same-bytes")
			rec, led := newTestRecorder(t)
			removeOK(t, rec, dir, pathA, nil)
			wantRecorded(t, led) // the survivor still holds the bytes
			if _, err := os.Stat(pathB); err != nil {
				t.Errorf("the survivor must be untouched (stat err = %v)", err)
			}
		})
	}
}

// TestRemoveFanartRecorded_FailOpen: neither an unreadable file nor a failing
// ledger write fails the delete.
func TestRemoveFanartRecorded_FailOpen(t *testing.T) {
	t.Run("unhashable file", func(t *testing.T) {
		dir, path := oneFile(t)
		swapReadSeam(t, func(context.Context, string) ([]byte, error) { return nil, fs.ErrPermission }) // chmod 000 is readable as root
		rec, led := newTestRecorder(t)
		removeOK(t, rec, dir, path, nil)
		wantRecorded(t, led)
	})
	t.Run("record failure", func(t *testing.T) {
		dir, path := oneFile(t)
		rec, led := newTestRecorder(t)
		led.recordErr = errors.New("db down")
		removeOK(t, rec, dir, path, nil)
	})
}

// TestRemoveFanartRecorded_SharedBudgetEndsRecording (F3): a spent budget ends RECORDING only.
func TestRemoveFanartRecorded_SharedBudgetEndsRecording(t *testing.T) {
	dir := t.TempDir()
	pathA := fixture(t, dir, "fanart.jpg", "bytes-A")
	pathB := fixture(t, dir, "fanart2.jpg", "bytes-B-longer")
	swapReadSeam(t, func(ctx context.Context, path string) ([]byte, error) {
		time.Sleep(300 * time.Millisecond)
		return readFileBounded(context.WithoutCancel(ctx), path) // only Exhausted() may stop the record
	})
	rec, led := newTestRecorder(t)
	budget := NewRemovalBudget(450 * time.Millisecond)
	removeOK(t, rec, dir, pathA, budget)
	removeOK(t, rec, dir, pathB, budget) // the budget ends recording, never the delete
	wantRecorded(t, led, "bytes-A")      // the second recording found the budget spent
}

// TestRemoveFanartRecorded_BudgetEndsASlowRead (N2): a read outlasting the
// budget is cut; the file is still deleted, unrecorded.
func TestRemoveFanartRecorded_BudgetEndsASlowRead(t *testing.T) {
	dir, path := oneFile(t)
	swapReadSeam(t, func(ctx context.Context, _ string) ([]byte, error) { return stall(ctx) })
	rec, led := newTestRecorder(t)
	start := time.Now()
	removeOK(t, rec, dir, path, NewRemovalBudget(150*time.Millisecond))
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("the removal took %v: the slow read overran the 150ms budget", elapsed)
	}
	wantRecorded(t, led)
}

// stall blocks until ctx ends; the 3s fallback only keeps an unbounded read
// from hanging the suite (it returns an error, so nothing is recorded).
func stall(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(3 * time.Second):
		return nil, errors.New("read was never bounded")
	}
}

// TestRemoveFanartRecorded_NoBudgetStillBoundsTheRead (CR #2): with a nil
// budget a stalled pre-delete read ends at removalRecordTimeout; the file is
// still deleted and nothing is recorded.
func TestRemoveFanartRecorded_NoBudgetStillBoundsTheRead(t *testing.T) {
	orig := removalRecordTimeout
	removalRecordTimeout = 100 * time.Millisecond
	t.Cleanup(func() { removalRecordTimeout = orig })
	dir, path := oneFile(t)
	swapReadSeam(t, func(ctx context.Context, _ string) ([]byte, error) { return stall(ctx) })
	rec, led := newTestRecorder(t)
	start := time.Now()
	removeOK(t, rec, dir, path, nil)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("the removal took %v: the stalled read was not bounded", elapsed)
	}
	wantRecorded(t, led)
}

// TestRemoveFanartRecorded_RecordSurvivesCanceledRequest: a cancel after the unlink still records.
func TestRemoveFanartRecorded_RecordSurvivesCanceledRequest(t *testing.T) {
	dir, path := oneFile(t)
	rec, led := newTestRecorder(t)
	ctx, cancel := context.WithCancel(context.Background())
	if err := rec.RemoveFanartRecorded(ctx, dir, "artist-1", path, func(p string) error {
		cancel() // the request dies between the hash and the record
		return os.Remove(p)
	}, nil); err != nil {
		t.Fatalf("RemoveFanartRecorded: %v", err)
	}
	wantRecorded(t, led, "bytes-A")
	led.mu.Lock()
	defer led.mu.Unlock()
	if !led.hasDeadline || led.ctxErr != nil {
		t.Errorf("record ctx: deadline=%v err=%v, want a deadline and no inherited cancellation", led.hasDeadline, led.ctxErr)
	}
}

// TestRemoveFanartRecorded_EdgeCases: ways the record is skipped or the delete
// defaulted (deleted unless the unlink fails), plus the clear.
func TestRemoveFanartRecorded_EdgeCases(t *testing.T) {
	t.Run("nil recorder with a nil remove func is a plain os.Remove", func(t *testing.T) {
		dir, path := oneFile(t)
		var rec *FanartRemovalRecorder
		if err := rec.RemoveFanartRecorded(context.Background(), dir, "artist-1", path, nil, nil); err != nil {
			t.Fatalf("RemoveFanartRecorded: %v", err)
		}
		gone(t, path)
	})
	t.Run("stalled survivor check ends at the budget", func(t *testing.T) {
		dir, path := oneFile(t)
		fixture(t, dir, "other.jpg", "bytes-B") // same size: the check reads it
		swapReadSeam(t, func(ctx context.Context, p string) ([]byte, error) {
			if filepath.Base(p) == "other.jpg" {
				return stall(ctx)
			}
			return readFileBounded(ctx, p)
		})
		rec, led := newTestRecorder(t)
		start := time.Now()
		removeOK(t, rec, dir, path, NewRemovalBudget(150*time.Millisecond))
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Errorf("the removal took %v: the survivor check overran the 150ms budget", elapsed)
		}
		wantRecorded(t, led)
	})
	t.Run("bytes restored between check and write withdraw the record", func(t *testing.T) {
		dir, path := oneFile(t)
		rec, led := newTestRecorder(t)
		led.afterRecord = func() { writeFanartFile(t, dir, "restored.jpg", "bytes-A") } // a concurrent restore
		removeOK(t, rec, dir, path, nil)
		if hash := ContentHash([]byte("bytes-A")); len(led.cleared) != 1 || led.cleared[0] != hash {
			t.Errorf("cleared = %v, want the restored bytes' record withdrawn", led.cleared)
		}
	})
	t.Run("failed re-check withdraws the record", func(t *testing.T) {
		dir, path := oneFile(t)
		fixture(t, dir, "other.jpg", "bytes-B") // same size: both checks read it
		rec, led := newTestRecorder(t)
		reads := 0
		swapReadSeam(t, func(c context.Context, p string) ([]byte, error) {
			if filepath.Base(p) == "other.jpg" {
				if reads++; reads > 1 {
					return nil, errors.New("read failed")
				}
			}
			return readFileBounded(c, p)
		})
		removeOK(t, rec, dir, path, nil)
		wantRecorded(t, led, "bytes-A")
		if hash := ContentHash([]byte("bytes-A")); len(led.cleared) != 1 || led.cleared[0] != hash {
			t.Errorf("cleared = %v, want the record withdrawn when the re-check cannot run", led.cleared)
		}
	})
	t.Run("nil remove func defaults to os.Remove", func(t *testing.T) {
		dir, path := oneFile(t)
		rec, led := newTestRecorder(t)
		if err := rec.RemoveFanartRecorded(context.Background(), dir, "artist-1", path, nil, nil); err != nil {
			t.Fatalf("RemoveFanartRecorded: %v", err)
		}
		gone(t, path)
		wantRecorded(t, led, "bytes-A")
	})
	t.Run("spent budget deletes without reading or recording", func(t *testing.T) {
		dir, path := oneFile(t)
		reads := 0
		swapReadSeam(t, func(c context.Context, p string) ([]byte, error) { reads++; return readFileBounded(c, p) })
		rec, led := newTestRecorder(t)
		removeOK(t, rec, dir, path, NewRemovalBudget(-time.Second))
		wantRecorded(t, led)
		if reads != 0 {
			t.Errorf("read %d files under a spent budget, want 0", reads)
		}
	})
	t.Run("unreadable sibling is doubt: deleted, not recorded", func(t *testing.T) {
		dir, path := oneFile(t)
		fixture(t, dir, "other.jpg", "bytes-B") // same size, so the check reads it
		swapReadSeam(t, func(c context.Context, p string) ([]byte, error) {
			if filepath.Base(p) == "other.jpg" {
				return nil, errors.New("read failed")
			}
			return readFileBounded(c, p)
		})
		rec, led := newTestRecorder(t)
		removeOK(t, rec, dir, path, nil)
		wantRecorded(t, led)
	})
	t.Run("budget spent during the survivor check records nothing", func(t *testing.T) {
		dir, path := oneFile(t)
		fixture(t, dir, "other.jpg", "bytes-B") // same size: its slow read spends the budget
		swapReadSeam(t, func(c context.Context, p string) ([]byte, error) {
			if filepath.Base(p) == "other.jpg" {
				time.Sleep(300 * time.Millisecond)
			}
			return readFileBounded(context.WithoutCancel(c), p)
		})
		rec, led := newTestRecorder(t)
		removeOK(t, rec, dir, path, NewRemovalBudget(150*time.Millisecond))
		wantRecorded(t, led)
	})
	t.Run("unwired ledger still deletes", func(t *testing.T) {
		dir := t.TempDir()
		rec := NewFanartRemovalRecorder(testLogger(t))
		removeOK(t, rec, dir, fixture(t, dir, "fanart.jpg", "bytes-A"), nil)
		rec.ClearFanartRemoval(context.Background(), "artist-1", "hash") // no ledger: a no-op, not a panic
	})
	t.Run("failed unlink records nothing", func(t *testing.T) {
		// A TOMB name, so a survivor cannot hide a record-before-unlink bug.
		dir := t.TempDir()
		tomb := fixture(t, dir, "fanart1.jpg.dup_pending_delete.tmp", "tomb-bytes")
		rec, led := newTestRecorder(t)
		sentinel := errors.New("remove failed")
		if err := rec.RemoveFanartRecorded(context.Background(), dir, "artist-1", tomb, func(string) error { return sentinel }, nil); !errors.Is(err, sentinel) {
			t.Fatalf("error = %v, want the remove error", err)
		}
		wantRecorded(t, led)
	})
	t.Run("restore-side clear, and the nil no-op", func(t *testing.T) {
		rec, led := newTestRecorder(t)
		hash := ContentHash([]byte("bytes-A"))
		rec.ClearFanartRemoval(context.Background(), "artist-1", hash)
		led.mu.Lock()
		got := led.cleared
		led.mu.Unlock()
		if len(got) != 1 || got[0] != hash {
			t.Fatalf("cleared = %v, want the one hash", got)
		}
		var nilRec *FanartRemovalRecorder
		nilRec.ClearFanartRemoval(context.Background(), "artist-1", hash) // must not panic
		if !rec.LedgerWired() || nilRec.LedgerWired() {
			t.Error("LedgerWired must be true with a ledger and false for a nil recorder")
		}
	})
}

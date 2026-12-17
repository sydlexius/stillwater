package scanner

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sydlexius/stillwater/internal/image"
	"github.com/sydlexius/stillwater/internal/library"
	"github.com/sydlexius/stillwater/internal/pushledger"
)

// TestScan_ClearsReturnedRemovalRecords drives REAL scans: a record whose
// bytes come back (even under a non-fanart name, next to unreadable files) is
// cleared by the next scan; a record whose bytes are absent survives.
func TestScan_ClearsReturnedRemovalRecords(t *testing.T) {
	libDir := t.TempDir()
	artistDir := filepath.Join(libDir, "Removal Artist")
	if err := os.MkdirAll(artistDir, 0o755); err != nil {
		t.Fatalf("creating artist dir: %v", err)
	}
	// A canonical image so the directory registers as an artist.
	if err := os.WriteFile(filepath.Join(artistDir, "folder.jpg"), []byte("thumb"), 0o644); err != nil {
		t.Fatalf("writing folder.jpg: %v", err)
	}
	svc, artistSvc, db := setupScannerWithDB(t, libDir)
	svc.SetRemovalLedger(pushledger.New(db))
	svc.SetLibraryLister(&stubLibraryLister{
		libs: []library.Library{{ID: "lib-1", Name: "Main", Path: libDir, Type: library.TypeRegular}},
	})
	ctx := context.Background()
	scan := func(n int) {
		t.Helper()
		if _, err := svc.Run(ctx); err != nil {
			t.Fatalf("Run %d: %v", n, err)
		}
		if final := waitForScan(t, svc, 5*time.Second); final.Status != "completed" {
			t.Fatalf("scan %d status = %q, want completed", n, final.Status)
		}
	}

	scan(1)
	a, err := artistSvc.GetByPath(ctx, artistDir)
	if err != nil || a == nil {
		t.Fatalf("artist not found after first scan (err %v)", err)
	}
	returned, absent := []byte("returned-bytes"), []byte("absent-bytes")
	led := pushledger.New(db)
	for _, b := range [][]byte{returned, absent} {
		if err := led.RecordRemoval(ctx, a.ID, image.ContentHash(b), int64(len(b))); err != nil {
			t.Fatalf("seeding a record: %v", err)
		}
	}

	scan(2) // neither set of bytes is local: both records survive
	if got, err := led.RemovedHashes(ctx, a.ID); err != nil || len(got) != 2 {
		t.Fatalf("after scan 2: records = %v (err %v), want both to survive", got, err)
	}

	// The bytes come back under a NON-fanart name, which only the all-image
	// listing sees, next to a dangling symlink and an unreadable file of the
	// SAME size: neither may block the clear (#3175 S2c fix N1).
	locked := filepath.Join(artistDir, "locked.jpg")
	if err := os.WriteFile(locked, []byte("locked-bytes!!"), 0o000); err != nil {
		t.Fatalf("writing locked.jpg: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o644) })
	if err := os.Symlink(filepath.Join(artistDir, "gone.jpg"), filepath.Join(artistDir, "dangling.jpg")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if err := os.WriteFile(filepath.Join(artistDir, "photo.jpg"), returned, 0o644); err != nil {
		t.Fatalf("writing photo.jpg: %v", err)
	}
	scan(3)
	got, err := led.RemovedHashes(ctx, a.ID)
	if err != nil || len(got) != 1 || got[0] != image.ContentHash(absent) {
		t.Fatalf("after scan 3: records = %v (err %v), want only the absent bytes' record", got, err)
	}
}

// countingRemovalLedger counts Removals calls, to prove the no-record path.
type countingRemovalLedger struct{ removalsCalls int }

func (c *countingRemovalLedger) RemovalArtistIDs(context.Context) ([]string, error) {
	return []string{"other-artist"}, nil
}

func (c *countingRemovalLedger) Removals(context.Context, string) ([]pushledger.Removal, error) {
	c.removalsCalls++
	return nil, nil
}

func (c *countingRemovalLedger) ClearRemoval(context.Context, string, string) error { return nil }

// TestClearReturnedRemovals_ArtistsWithoutRecordsCostNothing pins the F2b
// economy: an artist outside the once-per-scan set triggers no per-artist
// query and no file reads.
func TestClearReturnedRemovals_ArtistsWithoutRecordsCostNothing(t *testing.T) {
	led := &countingRemovalLedger{}
	svc := &Service{logger: slog.Default(), removalLedger: led, removalArtistIDs: map[string]bool{"other-artist": true}}
	svc.clearReturnedRemovals(context.Background(), "recordless-artist", t.TempDir())
	if led.removalsCalls != 0 {
		t.Errorf("Removals called %d times for an artist without records, want 0", led.removalsCalls)
	}
}

package publish

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sydlexius/stillwater/internal/artist"
	"github.com/sydlexius/stillwater/internal/image"
)

// removalClearLedger records the clears the recorder performs.
type removalClearLedger struct {
	mu      sync.Mutex
	cleared map[string][]string // artistID -> hashes
}

func (l *removalClearLedger) RecordRemoval(_ context.Context, _, _ string, _ int64) error {
	return nil
}

func (l *removalClearLedger) ClearRemoval(_ context.Context, artistID, contentHash string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cleared[artistID] = append(l.cleared[artistID], contentHash)
	return nil
}

// TestReassertLocalImage_FanartClearsRemovalRecord is the F2c reassert leg: a
// push repair that writes a fanart file back to disk must clear that file's
// removal record (the registry trigger never sees this write, because the
// repair path records no artist_images hash).
func TestReassertLocalImage_FanartClearsRemovalRecord(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "fanart.jpg") // missing: the repair restores it
	data := []byte("PEER-HELD-BYTES")

	led := &removalClearLedger{cleared: map[string][]string{}}
	rec := image.NewFanartRemovalRecorder(silentLogger())
	rec.SetLedger(led)
	p := New(Deps{Logger: silentLogger()})
	p.SetFanartRemovalRecorder(rec)

	a := &artist.Artist{ID: "a1", Name: "Test Artist", Path: dir}
	p.reassertLocalImage(context.Background(), a, "fanart", victim, data,
		time.Now().Add(-time.Hour), pushScope{dir: dir, at: time.Now()}, []string{"Peer"}, repairAllDamage)

	if got, err := os.ReadFile(victim); err != nil || string(got) != string(data) {
		t.Fatalf("precondition failed: the repair must restore the file (got %q, err %v)", got, err)
	}
	led.mu.Lock()
	cleared := led.cleared["a1"]
	led.mu.Unlock()
	if len(cleared) != 1 || cleared[0] != image.ContentHash(data) {
		t.Fatalf("cleared = %v, want [%s] (the restored fanart bytes must clear their removal record)", cleared, image.ContentHash(data))
	}
}

// TestReassertLocalImage_FailedRestoreDoesNotClearRecord: when the write-back
// fails the bytes are NOT local, so the removal record must stay. The parent is
// a dangling symlink: the file reads as missing, but the write cannot create
// its directory (unlike a plain missing parent, which the write creates).
func TestReassertLocalImage_FailedRestoreDoesNotClearRecord(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(dir, "blocked")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	victim := filepath.Join(dir, "blocked", "fanart.jpg")
	led := &removalClearLedger{cleared: map[string][]string{}}
	rec := image.NewFanartRemovalRecorder(silentLogger())
	rec.SetLedger(led)
	p := New(Deps{Logger: silentLogger()})
	p.SetFanartRemovalRecorder(rec)

	a := &artist.Artist{ID: "a1", Name: "Test Artist", Path: dir}
	p.reassertLocalImage(context.Background(), a, "fanart", victim, []byte("PEER-HELD-BYTES"),
		time.Now().Add(-time.Hour), pushScope{dir: dir, at: time.Now()}, []string{"Peer"}, repairAllDamage)

	if _, err := os.Stat(victim); !os.IsNotExist(err) {
		t.Fatalf("precondition failed: the restore must fail and leave the destination absent (stat err = %v)", err)
	}
	led.mu.Lock()
	defer led.mu.Unlock()
	if len(led.cleared) != 0 {
		t.Errorf("cleared = %v, want no clear after a failed restore", led.cleared)
	}
}

package pushledger

import (
	"context"
	"database/sql"
	"reflect"
	"testing"
)

// seedArtist inserts a minimal artist row (FK cascade and trigger tests).
func seedArtist(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO artists (id, name, path) VALUES (?, ?, '')`, id, id); err != nil {
		t.Fatalf("seeding artist %s: %v", id, err)
	}
}

// seedFanartRow inserts one artist_images row; an empty hash is the state a
// scan leaves a row in.
func seedFanartRow(t *testing.T, db *sql.DB, artistID, imageType string, slot int, contentHash string) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), `
		INSERT INTO artist_images (id, artist_id, image_type, slot_index, content_hash)
		VALUES (?, ?, ?, ?, ?)`,
		artistID+"-"+imageType+"-"+string(rune('0'+slot)), artistID, imageType, slot, contentHash); err != nil {
		t.Fatalf("seeding image row: %v", err)
	}
}

// removedIs asserts the artist's removal hashes (sorted); no want = none.
func removedIs(t *testing.T, l *Ledger, artistID string, want ...string) {
	t.Helper()
	got, err := l.RemovedHashes(context.Background(), artistID)
	if err != nil {
		t.Fatalf("RemovedHashes: %v", err)
	}
	if len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
		t.Fatalf("RemovedHashes(%s) = %v, want %v", artistID, got, want)
	}
}

// TestRemovalLedger_RecordsListsAndClears covers the round trip, upsert
// idempotence, per-artist scoping, clearing, the cascade, and the validation
// errors.
func TestRemovalLedger_RecordsListsAndClears(t *testing.T) {
	ctx := context.Background()
	l, _, _, _ := newTestLedger(t)
	seedArtist(t, l.db, "artist-a")
	seedArtist(t, l.db, "artist-b")

	for name, err := range map[string]error{
		"empty artist id": l.RecordRemoval(ctx, "", hashA, 0),
		"malformed hash":  l.RecordRemoval(ctx, "artist-a", "not-a-hash", 0),
		"negative size":   l.RecordRemoval(ctx, "artist-a", hashA, -1),
		"clear malformed": l.ClearRemoval(ctx, "artist-a", "not-a-hash"),
	} {
		if err == nil {
			t.Errorf("%s must error", name)
		}
	}
	if _, err := l.RemovedHashes(ctx, ""); err == nil {
		t.Error("RemovedHashes with an empty artist id must error")
	}

	for _, h := range []string{hashB, hashA, hashA} { // hashA twice: upsert
		if err := l.RecordRemoval(ctx, "artist-a", h, 7); err != nil {
			t.Fatalf("RecordRemoval: %v", err)
		}
	}
	if err := l.RecordRemoval(ctx, "artist-b", hashB, 7); err != nil {
		t.Fatalf("RecordRemoval artist-b: %v", err)
	}
	removedIs(t, l, "artist-a", hashA, hashB) // sorted, no duplicate
	removedIs(t, l, "artist-b", hashB)        // rows must not leak across artists

	if err := l.ClearRemoval(ctx, "artist-a", hashA); err != nil {
		t.Fatalf("ClearRemoval: %v", err)
	}
	removedIs(t, l, "artist-a", hashB)

	// Deleting an artist cascades its records away.
	if _, err := l.db.ExecContext(ctx, `DELETE FROM artists WHERE id = 'artist-a'`); err != nil {
		t.Fatalf("deleting artist: %v", err)
	}
	removedIs(t, l, "artist-a")
}

// TestRemovalLedger_TriggerClearsWhenBytesReturn pins the migration-032
// triggers: a fanart row with a non-empty hash clears the matching record; an
// empty-hash row and a non-fanart row do not.
func TestRemovalLedger_TriggerClearsWhenBytesReturn(t *testing.T) {
	ctx := context.Background()
	l, _, _, _ := newTestLedger(t)
	seedArtist(t, l.db, "artist-a")
	record := func() {
		t.Helper()
		if err := l.RecordRemoval(ctx, "artist-a", hashA, 7); err != nil {
			t.Fatalf("RecordRemoval: %v", err)
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := l.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	record() // INSERT of a fanart row carrying the hash clears
	seedFanartRow(t, l.db, "artist-a", "fanart", 0, hashA)
	removedIs(t, l, "artist-a")

	record() // an EMPTY hash (the scan's row shape) does not clear...
	seedFanartRow(t, l.db, "artist-a", "fanart", 1, "")
	removedIs(t, l, "artist-a", hashA)
	exec(`UPDATE artist_images SET content_hash = ? WHERE artist_id = 'artist-a' AND slot_index = 1`, hashA)
	removedIs(t, l, "artist-a") // ...but the later UPDATE that fills it does

	record() // a NON-fanart row carrying the hash does not clear...
	seedFanartRow(t, l.db, "artist-a", "thumb", 2, hashA)
	removedIs(t, l, "artist-a", hashA)
	exec(`UPDATE artist_images SET image_type = 'fanart' WHERE artist_id = 'artist-a' AND image_type = 'thumb'`)
	removedIs(t, l, "artist-a") // ...until an UPDATE turns it into a fanart row
}

// TestRemovalLedger_ReRemovalRefreshesRemovedAt: a second removal of the same
// bytes keeps one row, moves removed_at forward, and refreshes the size.
func TestRemovalLedger_ReRemovalRefreshesRemovedAt(t *testing.T) {
	ctx := context.Background()
	l, _, _, _ := newTestLedger(t)
	seedArtist(t, l.db, "artist-a")
	if _, err := l.db.ExecContext(ctx, `
		INSERT INTO fanart_removals (artist_id, content_hash, size_bytes, removed_at)
		VALUES ('artist-a', ?, 7, '2001-01-01T00:00:00.000Z')`, hashA); err != nil {
		t.Fatalf("seeding old row: %v", err)
	}
	if err := l.RecordRemoval(ctx, "artist-a", hashA, 9); err != nil {
		t.Fatalf("RecordRemoval: %v", err)
	}
	var removedAt string
	var size int64
	if err := l.db.QueryRowContext(ctx, `SELECT removed_at, size_bytes FROM fanart_removals WHERE content_hash = ?`,
		hashA).Scan(&removedAt, &size); err != nil {
		t.Fatalf("reading the row: %v", err)
	}
	if removedAt[:4] == "2001" || size != 9 {
		t.Errorf("removed_at = %s, size = %d: want a refreshed timestamp and size 9", removedAt, size)
	}
}

// TestRemovalLedger_RemovalsAndArtistIDs pins the scan-facing reads: hash+size
// pairs sorted, and only artists that actually have records are listed.
func TestRemovalLedger_RemovalsAndArtistIDs(t *testing.T) {
	ctx := context.Background()
	l, _, _, _ := newTestLedger(t)
	seedArtist(t, l.db, "artist-a")
	seedArtist(t, l.db, "artist-b")
	for h, size := range map[string]int64{hashB: 11, hashA: 7} {
		if err := l.RecordRemoval(ctx, "artist-a", h, size); err != nil {
			t.Fatalf("RecordRemoval: %v", err)
		}
	}

	got, err := l.Removals(ctx, "artist-a")
	if want := []Removal{{ContentHash: hashA, Size: 7}, {ContentHash: hashB, Size: 11}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("Removals = %v (err %v), want %v", got, err, want)
	}
	if empty, err := l.Removals(ctx, "artist-b"); err != nil || len(empty) != 0 {
		t.Errorf("Removals(artist-b) = %v (err %v), want empty", empty, err)
	}
	if _, err := l.Removals(ctx, ""); err == nil {
		t.Error("Removals with an empty artist id must error")
	}
	if ids, err := l.RemovalArtistIDs(ctx); err != nil || !reflect.DeepEqual(ids, []string{"artist-a"}) {
		t.Errorf("RemovalArtistIDs = %v (err %v), want [artist-a]", ids, err)
	}
}

package pushledger

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sydlexius/stillwater/internal/connection"
	"github.com/sydlexius/stillwater/internal/database"
	"github.com/sydlexius/stillwater/internal/encryption"
)

var (
	hashA = strings.Repeat("a", 64)
	hashB = strings.Repeat("b", 64)
)

const (
	urlA = "http://emby-a.example:8096"
	urlB = "http://emby-b.example:8096"
)

// newTestLedger opens a real SQLite DB with foreign keys ON (so the cascade
// test is meaningful) and returns the ledger plus two real connection ids.
func newTestLedger(t *testing.T) (l *Ledger, connSvc *connection.Service, connA, connB string) {
	t.Helper()
	ctx := context.Background()
	db, err := database.OpenRuntime(filepath.Join(t.TempDir(), "sw.db"))
	if err != nil {
		t.Fatalf("opening db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := database.Migrate(db); err != nil {
		t.Fatalf("migrating: %v", err)
	}
	enc, _, err := encryption.NewEncryptor("")
	if err != nil {
		t.Fatalf("encryptor: %v", err)
	}
	connSvc = connection.NewService(db, enc)
	ids := make([]string, 2)
	for i, name := range []string{"one", "two"} {
		c := &connection.Connection{Name: name, Type: connection.TypeEmby, URL: "http://127.0.0.1:1", APIKey: "k", Enabled: true, Status: "ok"}
		if err := connSvc.Create(ctx, c); err != nil {
			t.Fatalf("creating connection: %v", err)
		}
		ids[i] = c.ID
	}
	return New(db), connSvc, ids[0], ids[1]
}

func mustHashes(t *testing.T, l *Ledger, conn, item string) []string {
	t.Helper()
	got, err := l.Hashes(context.Background(), conn, urlA, item)
	if err != nil {
		t.Fatalf("Hashes(%s, %s): %v", conn, item, err)
	}
	return got
}

// TestPushLedger_RecordsAndScopes covers the round trip, upsert idempotence,
// per-(connection, item) scoping, and the cascade when a connection is deleted.
func TestPushLedger_RecordsAndScopes(t *testing.T) {
	ctx := context.Background()
	l, connSvc, connA, connB := newTestLedger(t)

	// An item that was never pushed to has no provenance (also what a relinked
	// item looks like: a new platform id starts with no rows).
	if got := mustHashes(t, l, connA, "item1"); len(got) != 0 {
		t.Fatalf("fresh item holds %v, want nothing", got)
	}

	for _, h := range []string{hashB, hashA, hashA} { // hashA twice: upsert
		if err := l.Record(ctx, connA, urlA, "item1", h); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	if err := l.Record(ctx, connA, urlA, "item2", hashA); err != nil {
		t.Fatalf("Record item2: %v", err)
	}
	if err := l.Record(ctx, connB, urlA, "item1", hashB); err != nil {
		t.Fatalf("Record connB: %v", err)
	}

	if got, want := mustHashes(t, l, connA, "item1"), []string{hashA, hashB}; !reflect.DeepEqual(got, want) {
		t.Errorf("connA/item1 = %v, want %v (sorted, no duplicate from the repeated Record)", got, want)
	}
	if got, want := mustHashes(t, l, connA, "item2"), []string{hashA}; !reflect.DeepEqual(got, want) {
		t.Errorf("connA/item2 = %v, want %v: rows must not leak across platform items", got, want)
	}
	if got, want := mustHashes(t, l, connB, "item1"), []string{hashB}; !reflect.DeepEqual(got, want) {
		t.Errorf("connB/item1 = %v, want %v: rows must not leak across connections", got, want)
	}

	if err := connSvc.Delete(ctx, connA); err != nil {
		t.Fatalf("deleting connection: %v", err)
	}
	if got := mustHashes(t, l, connA, "item1"); len(got) != 0 {
		t.Errorf("after deleting connA, item1 still holds %v, want the cascade to remove it", got)
	}
	if got := mustHashes(t, l, connB, "item1"); len(got) != 1 {
		t.Errorf("deleting connA removed connB's rows: %v", got)
	}
}

// TestPushLedger_RecordKeepsFirstPushedAt pins that a repeat push moves only
// last_pushed_at, so the first-seen time survives.
func TestPushLedger_RecordKeepsFirstPushedAt(t *testing.T) {
	ctx := context.Background()
	l, _, connA, _ := newTestLedger(t)
	if _, err := l.db.ExecContext(ctx, `INSERT INTO platform_fanart_pushes
		(connection_id, server_url, platform_artist_id, content_hash, first_pushed_at, last_pushed_at)
		VALUES (?, ?, 'item1', ?, '2001-01-01T00:00:00.000Z', '2001-01-01T00:00:00.000Z')`, connA, urlA, hashA); err != nil {
		t.Fatalf("seeding old row: %v", err)
	}
	if err := l.Record(ctx, connA, urlA, "item1", hashA); err != nil {
		t.Fatalf("Record: %v", err)
	}
	var first, last string
	if err := l.db.QueryRowContext(ctx, `SELECT first_pushed_at, last_pushed_at FROM platform_fanart_pushes
		WHERE connection_id = ?`, connA).Scan(&first, &last); err != nil {
		t.Fatalf("reading row: %v", err)
	}
	if first != "2001-01-01T00:00:00.000Z" {
		t.Errorf("first_pushed_at = %q, want it unchanged by a repeat Record", first)
	}
	if last <= first {
		t.Errorf("last_pushed_at = %q, want it moved past %q", last, first)
	}
}

// TestPushLedger_ValidatesInput pins that Record refuses empty ids and any hash
// that is not 64 lowercase hex characters, writing no row for a rejected call,
// and that Hashes refuses empty ids.
func TestPushLedger_ValidatesInput(t *testing.T) {
	ctx := context.Background()
	l, _, connA, _ := newTestLedger(t)
	cases := []struct {
		name, conn, item, hash string
	}{
		{"empty connection", "", "item1", hashA},
		{"empty item", connA, "", hashA},
		{"empty hash", connA, "item1", ""},
		{"short hash", connA, "item1", "abc123"},
		{"uppercase hash", connA, "item1", strings.ToUpper(hashA)},
		{"non-hex hash", connA, "item1", strings.Repeat("g", 64)},
		{"hash with trailing newline", connA, "item1", hashA + "\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := l.Record(ctx, tc.conn, urlA, tc.item, tc.hash); err == nil {
				t.Errorf("Record(%q, %q, %q) succeeded, want an error", tc.conn, tc.item, tc.hash)
			}
		})
	}
	if got := mustHashes(t, l, connA, "item1"); len(got) != 0 {
		t.Errorf("rejected inputs still wrote rows: %v", got)
	}
	if _, err := l.Hashes(ctx, "", urlA, "item1"); err == nil {
		t.Error("Hashes with an empty connection id succeeded, want an error")
	}
	if _, err := l.Hashes(ctx, connA, urlA, ""); err == nil {
		t.Error("Hashes with an empty platform artist id succeeded, want an error")
	}
}

// TestPushLedger_RecordFailsOnUnknownConnection pins the foreign key: a row for
// a connection that does not exist is refused, not silently orphaned.
func TestPushLedger_RecordFailsOnUnknownConnection(t *testing.T) {
	l, _, _, _ := newTestLedger(t)
	if err := l.Record(context.Background(), "no-such-connection", urlA, "item1", hashA); err == nil {
		t.Error("Record for an unknown connection succeeded, want a foreign key error")
	}
}

// TestPushLedger_ScopedToServerURL pins that provenance is per server: rows
// recorded for one URL are invisible under another on the same connection and
// item, each URL can hold the same hash independently, switching back to the
// first URL returns its rows, and an empty URL is refused by both methods.
func TestPushLedger_ScopedToServerURL(t *testing.T) {
	ctx := context.Background()
	l, _, connA, _ := newTestLedger(t)
	if err := l.Record(ctx, connA, urlA, "item1", hashA); err != nil {
		t.Fatalf("Record urlA: %v", err)
	}
	got, err := l.Hashes(ctx, connA, urlB, "item1")
	if err != nil || len(got) != 0 {
		t.Fatalf("Hashes(urlB) = %v, %v; want nothing: urlA rows must not prove anything on urlB", got, err)
	}
	if err := l.Record(ctx, connA, urlB, "item1", hashA); err != nil {
		t.Fatalf("Record urlB: %v", err)
	}
	if err := l.Record(ctx, connA, urlB, "item1", hashB); err != nil {
		t.Fatalf("Record urlB second hash: %v", err)
	}
	if got, _ := l.Hashes(ctx, connA, urlB, "item1"); !reflect.DeepEqual(got, []string{hashA, hashB}) {
		t.Errorf("urlB = %v, want both hashes", got)
	}
	if got, _ := l.Hashes(ctx, connA, urlA, "item1"); !reflect.DeepEqual(got, []string{hashA}) {
		t.Errorf("back on urlA = %v, want only its own row (no bleed from urlB)", got)
	}
	if err := l.Record(ctx, connA, "", "item1", hashA); err == nil {
		t.Error("Record with an empty server url succeeded, want an error")
	}
	if _, err := l.Hashes(ctx, connA, "", "item1"); err == nil {
		t.Error("Hashes with an empty server url succeeded, want an error")
	}
}

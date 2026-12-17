package publish

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sydlexius/stillwater/internal/artist"
	"github.com/sydlexius/stillwater/internal/connection"
	img "github.com/sydlexius/stillwater/internal/image"
	"github.com/sydlexius/stillwater/internal/publish/publishtest"
	"github.com/sydlexius/stillwater/internal/pushledger"
)

// These tests pin the push ledger recording rule (#3175 S1): a hash is written
// only after the exact bytes AFFIRMATIVELY landed on an Emby item, never for a
// failed or unconfirmed upload, Jellyfin, or a restore. The strongest check is
// that the ledger equals the hashes of what the peer really holds.

type ledgerFixture struct {
	p    *Publisher
	a    *artist.Artist
	peer *publishtest.Peer
	conn *connection.Connection
	pid  artist.PlatformID
}

func newLedgerFixture(t *testing.T, connType string, seed, local [][]byte) *ledgerFixture {
	t.Helper()
	peer := publishtest.NewPeer(connType, seed)
	return newLedgerFixtureServing(t, connType, peer, peer, local)
}

// newLedgerFixtureServing is newLedgerFixture with the HTTP handler in front of
// the peer chosen by the caller (see appendingHandler).
func newLedgerFixtureServing(t *testing.T, connType string, peer *publishtest.Peer, h http.Handler, local [][]byte) *ledgerFixture {
	t.Helper()
	ctx := context.Background()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	p, a := durabilityPublisher(t, connType, srv.URL, "k", "u1", "p1", local)
	pids, err := p.artistService.GetPlatformIDs(ctx, a.ID)
	if err != nil || len(pids) != 1 {
		t.Fatalf("platform ids = %v, %v; want exactly one", pids, err)
	}
	conn, err := p.connectionService.GetByID(ctx, pids[0].ConnectionID)
	if err != nil {
		t.Fatalf("loading connection: %v", err)
	}
	return &ledgerFixture{p: p, a: a, peer: peer, conn: conn, pid: pids[0]}
}

// recorded returns the ledger's hashes for the fixture's platform item.
func (f *ledgerFixture) recorded(t *testing.T) []string {
	t.Helper()
	got, err := f.p.pushLedger.(*pushledger.Ledger).Hashes(context.Background(), f.pid.ConnectionID, f.conn.URL, f.pid.PlatformArtistID)
	if err != nil {
		t.Fatalf("reading ledger: %v", err)
	}
	return got
}

// peerHashes returns the sorted hashes of what the peer holds right now.
func (f *ledgerFixture) peerHashes() []string {
	held, _ := f.peer.State()
	return hashesOf(held...)
}

func hashesOf(bs ...[]byte) []string {
	out := []string{}
	for _, b := range bs {
		out = append(out, sha256Hex(b))
	}
	slices.Sort(out)
	return out
}

// sha256Hex computes the expected ledger value independently of
// img.ContentHash, so a change to the production hash cannot agree with itself.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// uploadSet runs one full-set upload of snap straight through
// uploadFanartSetIssued, using the real HTTP clients against the peer. It
// reaches states a directory sync cannot easily build (an unreadable slot, so
// an upload goes past the platform's count).
func (f *ledgerFixture) uploadSet(snap []fanartSnapshot) []string {
	c := newFanartReplaceClient(f.conn, silentLogger())
	warnings, _ := f.p.uploadFanartSetIssued(context.Background(), fanartUpload{
		artist: f.a, conn: f.conn, pid: f.pid, uploader: c, reader: c, snapshot: snap,
		identityIdx: []img.FanartIdentityEntry{}, notified: map[string]bool{},
	})
	return warnings
}

func equalLedger(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("ledger = %v, want %v", got, want)
	}
}

// TestFanartPush_Emby_RecordsLandedHashes pins the happy path: after a clean
// five-image Emby push, the ledger holds exactly the hashes of what the peer holds.
func TestFanartPush_Emby_RecordsLandedHashes(t *testing.T) {
	local := [][]byte{bandJPEG(t, 61), bandJPEG(t, 62), bandJPEG(t, 63), bandJPEG(t, 64), bandJPEG(t, 65)}
	f := newLedgerFixture(t, connection.TypeEmby, nil, local)
	if w := f.p.SyncAllFanartToPlatforms(context.Background(), f.a); len(w) != 0 {
		t.Fatalf("push warnings = %v, want none", w)
	}
	holdsExactly(t, "after the push", f.peer, local) // PRECONDITION: all five landed
	// The ledger holds the sha256 of the exact bytes the peer now holds.
	equalLedger(t, f.recorded(t), f.peerHashes())
}

// A failed upload must not be recorded. The peer ends up holding only what
// landed, and the ledger must match that exactly: image 3 never reached it.
func TestFanartPush_Emby_FailedUploadNotRecorded(t *testing.T) {
	local := [][]byte{bandJPEG(t, 61), bandJPEG(t, 62), bandJPEG(t, 63), bandJPEG(t, 64), bandJPEG(t, 65)}
	f := newLedgerFixture(t, connection.TypeEmby, nil, local)
	f.peer.InjectFault("POST", 3, 1)
	if w := f.p.SyncAllFanartToPlatforms(context.Background(), f.a); len(w) != 1 {
		t.Fatalf("push warnings = %v, want exactly one (the failed upload)", w)
	}
	if slices.Contains(f.peerHashes(), sha256Hex(local[3])) {
		t.Fatal("precondition: image 3 must not have landed")
	}
	got := f.recorded(t)
	if slices.Contains(got, sha256Hex(local[3])) {
		t.Errorf("ledger records the failed upload's hash: %v", got)
	}
	equalLedger(t, got, f.peerHashes())
}

// The Emby quirk: an upload past the platform's count lands but answers 500.
// When the peer's own content confirms it, the bytes are recorded; when the
// write was dropped, they are not.
func TestFanartPush_Emby_PastCountUpload(t *testing.T) {
	A, B, C, D := bandJPEG(t, 71), bandJPEG(t, 72), bandJPEG(t, 73), bandJPEG(t, 74)
	// Slot 3 is unreadable locally (spends the index), so slot 4 goes past count 3.
	snap := []fanartSnapshot{{path: "fanart4.jpg", index: 3}, {path: "fanart5.jpg", index: 4, data: D}}
	for _, tc := range []struct {
		name     string
		fault    bool
		wantHeld int
		want     []string
	}{
		{"landed despite the error is recorded", false, 4, hashesOf(D)},
		{"not landed is not recorded", true, 3, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLedgerFixture(t, connection.TypeEmby, [][]byte{A, B, C}, nil)
			if tc.fault {
				f.peer.InjectFault("POST", 4, 1)
			}
			w := f.uploadSet(snap)
			if held, _ := f.peer.State(); len(held) != tc.wantHeld {
				t.Fatalf("precondition: peer holds %d backdrops, want %d", len(held), tc.wantHeld)
			}
			if tc.fault != (len(w) == 1) {
				t.Errorf("warnings = %v, want a failure warning only for the dropped write", w)
			}
			equalLedger(t, f.recorded(t), tc.want)
		})
	}
}

// The single-image Emby path (uploadFanartForSync) records its indexed write.
func TestFanartPush_Emby_SingleImageIndexedPath(t *testing.T) {
	local := [][]byte{bandJPEG(t, 81)}
	for _, fault := range []bool{false, true} {
		name := "clean"
		if fault {
			name = "failed"
		}
		t.Run(name, func(t *testing.T) {
			f := newLedgerFixture(t, connection.TypeEmby, nil, local)
			if fault {
				f.peer.InjectFault("POST", 0, 1)
			}
			f.p.SyncImageToPlatforms(context.Background(), f.a, "fanart")
			want := []string{}
			if !fault {
				holdsExactly(t, "after the push", f.peer, local) // PRECONDITION
				want = f.peerHashes()
			}
			equalLedger(t, f.recorded(t), want)
		})
	}
}

// Jellyfin appends and resyncs the whole set, so it is never recorded.
func TestFanartPush_Jellyfin_NotRecorded(t *testing.T) {
	local := [][]byte{bandJPEG(t, 91), bandJPEG(t, 92)}
	t.Run("full set and single image", func(t *testing.T) {
		f := newLedgerFixture(t, connection.TypeJellyfin, nil, local)
		f.p.SyncAllFanartToPlatforms(context.Background(), f.a)
		holdsExactly(t, "after the full-set push", f.peer, local) // PRECONDITION
		f.p.SyncImageToPlatforms(context.Background(), f.a, "fanart")
		equalLedger(t, f.recorded(t), []string{})
	})
	// A Jellyfin upload that reaches the record call directly must still be
	// refused by recordFanartPush's own platform gate.
	t.Run("record site refuses a Jellyfin connection", func(t *testing.T) {
		f := newLedgerFixture(t, connection.TypeJellyfin, nil, nil)
		f.uploadSet([]fanartSnapshot{{path: "fanart.jpg", index: 0, data: local[0]}})
		if held, _ := f.peer.State(); len(held) != 1 {
			t.Fatalf("precondition: peer holds %d backdrops, want 1", len(held))
		}
		equalLedger(t, f.recorded(t), []string{})
	})
}

// A restore re-uploads bytes that came FROM the platform, so recording them
// would credit an operator's image to Stillwater. publishtest.Peer models only
// the indexed endpoint and a restore appends without an index, so the
// platform side here is the phash fake (the ledger and harness are the real
// ones).
func TestRestoreBackdrop_NotRecorded(t *testing.T) {
	A, restored := bandJPEG(t, 101), bandJPEG(t, 102)
	f := newLedgerFixture(t, connection.TypeEmby, nil, nil)
	platform := &fakePhashClient{backdrops: [][]byte{A}}
	withFakePhashClient(t, platform)
	res, err := f.p.RestoreBackdropToPlatforms(context.Background(),
		[]img.RepairPlatformTarget{{ConnectionID: f.pid.ConnectionID, PlatformArtistID: f.pid.PlatformArtistID}}, restored, testTolerance)
	if err != nil || res.Appended != 1 || platform.uploads != 1 {
		t.Fatalf("restore = %+v, %v, uploads %d; want one appended", res, err, platform.uploads)
	}
	equalLedger(t, f.recorded(t), []string{})
}

// cancelAfterUpload cancels the caller's context as soon as the peer has
// accepted the bytes, like a request that is aborted right after its upload.
type cancelAfterUpload struct {
	connection.IndexedImageUploader
	cancel context.CancelFunc
}

func (u cancelAfterUpload) UploadImageAtIndex(ctx context.Context, id, typ string, idx int, data []byte, ct string) error {
	err := u.IndexedImageUploader.UploadImageAtIndex(ctx, id, typ, idx, data, ct)
	u.cancel()
	return err
}

// TestFanartPush_Emby_CancelAfterUploadStillRecords pins that a caller context
// canceled right after the peer accepted the bytes does not lose their ledger row.
func TestFanartPush_Emby_CancelAfterUploadStillRecords(t *testing.T) {
	data := bandJPEG(t, 131)
	f := newLedgerFixture(t, connection.TypeEmby, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := newFanartReplaceClient(f.conn, silentLogger())
	f.p.uploadFanartSetIssued(ctx, fanartUpload{
		artist: f.a, conn: f.conn, pid: f.pid, uploader: cancelAfterUpload{c, cancel}, reader: c,
		snapshot: []fanartSnapshot{{path: "fanart.jpg", data: data}}, notified: map[string]bool{},
	})
	holdsExactly(t, "after the upload", f.peer, [][]byte{data}) // PRECONDITION
	if ctx.Err() == nil {
		t.Fatal("precondition: the context must be canceled")
	}
	equalLedger(t, f.recorded(t), f.peerHashes())
}

// errLedger fails every write, and counts the attempts so a test can tell
// "tried and failed" from "never tried".
type errLedger struct {
	mu    sync.Mutex
	calls int
}

func (l *errLedger) Record(context.Context, string, string, string, string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	return errors.New("disk full")
}

// TestFanartPush_Emby_LedgerRowsDoNotSurviveAURLEdit pins that provenance is
// per server: after a real push, editing the connection's URL through
// connection.Service.Update (the id is kept) leaves the new URL with no proof
// while the old URL still holds the pushed hashes.
func TestFanartPush_Emby_LedgerRowsDoNotSurviveAURLEdit(t *testing.T) {
	ctx := context.Background()
	local := [][]byte{bandJPEG(t, 171), bandJPEG(t, 172)}
	f := newLedgerFixture(t, connection.TypeEmby, nil, local)
	if w := f.p.SyncAllFanartToPlatforms(ctx, f.a); len(w) != 0 {
		t.Fatalf("push warnings = %v, want none", w)
	}
	oldURL := f.conn.URL
	led := f.p.pushLedger.(*pushledger.Ledger)
	if got, _ := led.Hashes(ctx, f.pid.ConnectionID, oldURL, f.pid.PlatformArtistID); len(got) != len(local) {
		t.Fatalf("precondition: the push recorded %v under the old URL, want %d hashes", got, len(local))
	}

	edited, err := f.p.connectionService.GetByID(ctx, f.pid.ConnectionID)
	if err != nil {
		t.Fatalf("reloading connection: %v", err)
	}
	edited.URL = "http://127.0.0.1:2"
	if err := f.p.connectionService.(*connection.Service).Update(ctx, edited); err != nil {
		t.Fatalf("editing connection URL: %v", err)
	}
	if got, err := led.Hashes(ctx, f.pid.ConnectionID, edited.URL, f.pid.PlatformArtistID); err != nil || len(got) != 0 {
		t.Errorf("new URL holds %v, %v; want no proof after a URL edit", got, err)
	}
	if got, _ := led.Hashes(ctx, f.pid.ConnectionID, oldURL, f.pid.PlatformArtistID); !slices.Equal(got, f.peerHashes()) {
		t.Errorf("old URL holds %v, want the pushed hashes %v", got, f.peerHashes())
	}
}

// TestFanartLedgerBatch_LabelsRowWithURLAtNoteTime pins that a queued upload is
// recorded under the URL the connection had when the upload was noted, even if
// the same *Connection value is edited before the flush.
func TestFanartLedgerBatch_LabelsRowWithURLAtNoteTime(t *testing.T) {
	ctx := context.Background()
	f := newLedgerFixture(t, connection.TypeEmby, nil, nil)
	oldURL := f.conn.URL
	b := &fanartLedgerBatch{}
	f.p.noteFanartLanded(ctx, b, f.a, f.conn, f.pid, []byte("x"))
	f.conn.URL = "http://127.0.0.1:2" // an edit between the upload and the flush
	f.p.flushFanartLedger(ctx, b)
	led := f.p.pushLedger.(*pushledger.Ledger)
	if got, _ := led.Hashes(ctx, f.pid.ConnectionID, oldURL, f.pid.PlatformArtistID); len(got) != 1 {
		t.Errorf("old URL holds %v, want the queued row", got)
	}
	if got, _ := led.Hashes(ctx, f.pid.ConnectionID, f.conn.URL, f.pid.PlatformArtistID); len(got) != 0 {
		t.Errorf("edited URL holds %v, want nothing: the row was relabelled", got)
	}
}

// A ledger write error must never fail a push whose bytes already landed.
func TestFanartPush_LedgerWriteErrorDoesNotFailPush(t *testing.T) {
	local := [][]byte{bandJPEG(t, 111), bandJPEG(t, 112), bandJPEG(t, 113)}
	f := newLedgerFixture(t, connection.TypeEmby, nil, local)
	led := &errLedger{}
	f.p.SetFanartPushLedger(led)
	var logs bytes.Buffer
	f.p.logger = slog.New(slog.NewTextHandler(&logs, nil))
	if w := f.p.SyncAllFanartToPlatforms(context.Background(), f.a); len(w) != 0 {
		t.Errorf("push warnings = %v, want none: a ledger error must not surface as a push failure", w)
	}
	holdsExactly(t, "after the push", f.peer, local)
	if led.calls != len(local) {
		t.Errorf("ledger write attempts = %d, want %d", led.calls, len(local))
	}
	// The warning must say which item lost its row.
	for _, want := range []string{"platform_artist_id=" + f.pid.PlatformArtistID, "artist_id=" + f.a.ID, "artist="} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("ledger warning lacks %q: %s", want, logs.String())
		}
	}
}

// A nil ledger is a wiring bug: the push still works, and the error is logged
// once, not once per image.
func TestFanartPush_NilLedgerLogsOnceAndPushes(t *testing.T) {
	local := [][]byte{bandJPEG(t, 121), bandJPEG(t, 122)}
	f := newLedgerFixture(t, connection.TypeEmby, nil, local)
	var buf bytes.Buffer
	f.p.logger = slog.New(slog.NewTextHandler(&buf, nil))
	f.p.SetFanartPushLedger(nil)
	f.p.SyncAllFanartToPlatforms(context.Background(), f.a)
	f.p.SyncAllFanartToPlatforms(context.Background(), f.a)
	holdsExactly(t, "after the pushes", f.peer, local)
	if n := strings.Count(buf.String(), "fanart push ledger not wired"); n != 1 {
		t.Errorf("not-wired error logged %d times, want exactly once", n)
	}
}

// appendingHandler makes the peer honor the UNINDEXED backdrop POST that the
// append fallback sends (publishtest.Peer answers it 404, by design). It
// rewrites that POST to the next free index, which the peer treats as a clean
// append, so the real client and the real peer state are still exercised.
func appendingHandler(peer *publishtest.Peer) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Images/Backdrop") {
			held, _ := peer.State()
			r.URL.Path += "/" + strconv.Itoa(len(held))
		}
		peer.ServeHTTP(w, r)
	})
}

// The append fallback (the previous primary cannot be matched) uploads without
// an index. A landed append is recorded with the exact bytes sent; a failed one
// is not.
func TestFanartPush_Emby_AppendFallbackRecords(t *testing.T) {
	op1, op2, mine := bandJPEG(t, 141), bandJPEG(t, 142), bandJPEG(t, 143)
	for _, fault := range []bool{false, true} {
		name := "landed"
		if fault {
			name = "failed"
		}
		t.Run(name, func(t *testing.T) {
			peer := publishtest.NewPeer(connection.TypeEmby, [][]byte{op1, op2})
			f := newLedgerFixtureServing(t, connection.TypeEmby, peer, appendingHandler(peer), [][]byte{mine})
			if fault {
				peer.InjectFault("POST", 2, 1) // the append lands at index 2
			}
			f.p.SyncImageToPlatforms(context.Background(), f.a, "fanart")
			held, _ := peer.State()
			if !fault {
				// PRECONDITION: only the operator images existed, so this was an append.
				if len(held) != 3 || !bytes.Equal(held[2], mine) {
					t.Fatalf("peer holds %d backdrops, want the 2 operator images plus the append", len(held))
				}
				equalLedger(t, f.recorded(t), []string{sha256Hex(held[len(held)-1])})
				return
			}
			if len(held) != 2 {
				t.Fatalf("precondition: failed append must not land, peer holds %d", len(held))
			}
			equalLedger(t, f.recorded(t), []string{})
		})
	}
}

// blockingLedger's Record waits for its context to end, like a write stuck
// behind the database's only connection.
type blockingLedger struct{ err chan error }

func (l blockingLedger) Record(ctx context.Context, _, _, _, _ string) error {
	<-ctx.Done()
	l.err <- ctx.Err()
	return ctx.Err()
}

// A stuck ledger write must be bounded: recordFanartPush gives up, logs it, and
// leaves the push itself successful.
func TestRecordFanartPush_LedgerWriteIsBounded(t *testing.T) {
	f := newLedgerFixture(t, connection.TypeEmby, nil, nil)
	l := blockingLedger{err: make(chan error, 1)}
	f.p.SetFanartPushLedger(l)
	f.p.ledgerWriteTimeout = 50 * time.Millisecond
	var logs bytes.Buffer
	f.p.logger = slog.New(slog.NewTextHandler(&logs, nil))
	done := make(chan struct{})
	go func() {
		f.p.recordFanartPush(context.Background(), f.a, f.conn, f.conn.URL, f.pid, []byte("x"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("recordFanartPush did not return: the ledger write is unbounded")
	}
	if err := <-l.err; !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ledger ctx ended with %v, want DeadlineExceeded", err)
	}
	if !strings.Contains(logs.String(), "the push itself succeeded") {
		t.Errorf("expiry not logged as a recording failure: %s", logs.String())
	}
}

// deleteAfterPost wraps the peer and removes the local victim file right after
// the peer answers an upload, the way Emby deletes the operator's library file
// during a push (#2698). The removal happens before the response is sent, so it
// is always done by the time the client sees the upload succeed. victim is set
// after the fixture exists (it lives in the artist's temp directory), so it is
// guarded for the server goroutine that reads it.
type deleteAfterPost struct {
	peer *publishtest.Peer
	mu   sync.Mutex
	path string
}

func (d *deleteAfterPost) setVictim(path string) {
	d.mu.Lock()
	d.path = path
	d.mu.Unlock()
}

func (d *deleteAfterPost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.peer.ServeHTTP(w, r)
	if r.Method == http.MethodPost {
		d.mu.Lock()
		path := d.path
		d.mu.Unlock()
		_ = os.Remove(path)
	}
}

// orderingLedger wraps the real ledger and, at the moment of each write, notes
// whether the post-push repair has finished: the deleted local file is back on
// disk (pass 1 restored it) and the settle window has elapsed (pass 2 ran).
type orderingLedger struct {
	inner   FanartPushLedger
	victim  string
	started time.Time

	mu       sync.Mutex
	restored []bool // per write: was the victim file present again?
	settled  []bool // per write: had a full settle window passed since the push began?
}

func (l *orderingLedger) Record(ctx context.Context, conn, serverURL, item, hash string) error {
	_, statErr := os.Stat(l.victim)
	l.mu.Lock()
	l.restored = append(l.restored, statErr == nil)
	l.settled = append(l.settled, time.Since(l.started) >= reassertSettleDelay)
	l.mu.Unlock()
	return l.inner.Record(ctx, conn, serverURL, item, hash)
}

// TestFanartPush_Emby_LedgerWrittenAfterRepair pins that the ledger write comes
// AFTER the post-push repair on both push paths. The peer deletes the local
// image during the upload; every ledger write must then see the file already
// restored and the settle window already elapsed. A write placed before the
// repair lengthens the window in which the repair can overwrite an operator's
// fresh crop.
func TestFanartPush_Emby_LedgerWrittenAfterRepair(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*Publisher, *artist.Artist)
	}{
		{"full set", func(p *Publisher, a *artist.Artist) { p.SyncAllFanartToPlatforms(context.Background(), a) }},
		{"single image", func(p *Publisher, a *artist.Artist) { p.SyncImageToPlatforms(context.Background(), a, "fanart") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := [][]byte{bandJPEG(t, 151)}
			peer := publishtest.NewPeer(connection.TypeEmby, nil)
			h := &deleteAfterPost{peer: peer}
			f := newLedgerFixtureServing(t, connection.TypeEmby, peer, h, local)
			victim := filepath.Join(f.a.Path, "fanart.jpg")
			if got, err := os.ReadFile(victim); err != nil || !bytes.Equal(got, local[0]) {
				t.Fatalf("precondition: the local image must exist before the push: %v", err)
			}
			h.setVictim(victim)
			real := f.p.pushLedger.(*pushledger.Ledger)
			led := &orderingLedger{inner: real, victim: victim, started: time.Now()}
			f.p.SetFanartPushLedger(led)

			tc.run(f.p, f.a)

			// PRECONDITION: the peer really deleted the file and the repair put it back.
			if got, err := os.ReadFile(victim); err != nil || !bytes.Equal(got, local[0]) {
				t.Fatalf("precondition: the repair must have restored the deleted image: %v", err)
			}
			led.mu.Lock()
			defer led.mu.Unlock()
			if len(led.restored) != 1 {
				t.Fatalf("ledger writes = %d, want 1", len(led.restored))
			}
			if !led.restored[0] {
				t.Error("the ledger was written before the repair restored the local image")
			}
			if !led.settled[0] {
				t.Error("the ledger was written before the repair's settle window elapsed")
			}
			got, err := real.Hashes(context.Background(), f.pid.ConnectionID, f.conn.URL, f.pid.PlatformArtistID)
			if err != nil {
				t.Fatalf("reading ledger: %v", err)
			}
			equalLedger(t, got, f.peerHashes())
		})
	}
}

// countingBlockingLedger counts attempts, then blocks until its context ends.
type countingBlockingLedger struct{ calls atomic.Int32 }

func (l *countingBlockingLedger) Record(ctx context.Context, _, _, _, _ string) error {
	l.calls.Add(1)
	<-ctx.Done()
	return ctx.Err()
}

// queueRows queues n distinct landed uploads on a new batch.
func (f *ledgerFixture) queueRows(n int) (b *fanartLedgerBatch) {
	for b = new(fanartLedgerBatch); n > 0; n-- {
		f.p.noteFanartLanded(context.Background(), b, f.a, f.conn, f.pid, []byte{byte(len(b.landed))})
	}
	return b
}

// One shared deadline bounds the whole flush: with every write stuck, one is
// attempted and the rest are skipped under ONE warning that counts them.
func TestFlushFanartLedger_OneSharedDeadline(t *testing.T) {
	const rows, timeout = 5, 100 * time.Millisecond
	f := newLedgerFixture(t, connection.TypeEmby, nil, nil)
	l := &countingBlockingLedger{}
	f.p.SetFanartPushLedger(l)
	f.p.ledgerWriteTimeout = timeout
	var logs bytes.Buffer
	f.p.logger = slog.New(slog.NewTextHandler(&logs, nil))
	b := f.queueRows(rows)
	start := time.Now()
	f.p.flushFanartLedger(context.Background(), b)
	elapsed := time.Since(start)
	if n := l.calls.Load(); n != 1 { // per-row timeouts would attempt all five
		t.Errorf("ledger write attempts = %d, want exactly 1", n)
	}
	if elapsed >= (rows-1)*timeout { // per-row timeouts take at least rows*timeout
		t.Errorf("flush took %v, want one shared %v deadline", elapsed, timeout)
	}
	if n := strings.Count(logs.String(), "rows_not_recorded"); n != 1 || !strings.Contains(logs.String(), "rows_not_recorded=4") {
		t.Errorf("want one summary warning with rows_not_recorded=4: %s", logs.String())
	}
	if strings.Contains(logs.String(), f.conn.URL) {
		t.Error("the server URL was logged")
	}
}

// firstFailsLedger fails its first write and records the rest.
type firstFailsLedger struct {
	calls  int
	hashes []string
}

func (l *firstFailsLedger) Record(_ context.Context, _, _, _, hash string) error {
	l.calls++
	if l.calls == 1 {
		return errors.New("disk full")
	}
	l.hashes = append(l.hashes, hash)
	return nil
}

// A plain error on one row must not stop the rows after it.
func TestFlushFanartLedger_PlainErrorDoesNotStopLaterRows(t *testing.T) {
	f := newLedgerFixture(t, connection.TypeEmby, nil, nil)
	l := &firstFailsLedger{}
	f.p.SetFanartPushLedger(l)
	f.p.flushFanartLedger(context.Background(), f.queueRows(2))
	if l.calls != 2 || !slices.Equal(l.hashes, []string{sha256Hex([]byte{1})}) {
		t.Errorf("attempts = %d, recorded = %v; want 2 attempts and row 2 recorded", l.calls, l.hashes)
	}
}

// The flush stays detached from the caller: a canceled context still records.
func TestFlushFanartLedger_CanceledCallerStillRecords(t *testing.T) {
	f := newLedgerFixture(t, connection.TypeEmby, nil, nil)
	b := f.queueRows(2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.p.flushFanartLedger(ctx, b)
	equalLedger(t, f.recorded(t), hashesOf([]byte{0}, []byte{1}))
}

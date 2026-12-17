package publish

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sydlexius/stillwater/internal/artist"
	"github.com/sydlexius/stillwater/internal/connection"
	"github.com/sydlexius/stillwater/internal/database"
	img "github.com/sydlexius/stillwater/internal/image"
	"github.com/sydlexius/stillwater/internal/library"
	"github.com/sydlexius/stillwater/internal/publish/publishtest"
	"github.com/sydlexius/stillwater/internal/pushledger"
)

// spyLedger wraps the real ledger to count reads and inject a read error.
type spyLedger struct {
	inner *pushledger.Ledger
	reads int
	err   error
}

func (s *spyLedger) Record(ctx context.Context, c, u, i, h string) error {
	return s.inner.Record(ctx, c, u, i, h)
}

func (s *spyLedger) Hashes(ctx context.Context, c, u, i string) ([]string, error) {
	s.reads++
	if s.err != nil {
		return nil, s.err
	}
	return s.inner.Hashes(ctx, c, u, i)
}

// libResolver answers the owning-library lookup like the real service: an empty
// path has no owner (nil, nil). hit closes on the first.
type libResolver struct {
	lib  *library.Library
	err  error
	hit  chan struct{}
	once *sync.Once
}

func (r libResolver) FindForArtistPath(_ context.Context, path string) (*library.Library, error) {
	if r.hit != nil {
		r.once.Do(func() { close(r.hit) })
	}
	if path == "" {
		return nil, nil
	}
	return r.lib, r.err
}

func libWith(status string) libResolver {
	return libResolver{lib: &library.Library{SharedFSStatus: status}}
}

type staleFx struct {
	p        *Publisher
	a        *artist.Artist
	svc      *artist.Service
	peer     *publishtest.Peer
	spy      *spyLedger
	local    [][]byte
	op       []byte // an image an operator adds on the platform
	connID   string
	url      string
	dryScope PlatformBackdropPruneScope
}

// newStaleFx builds an artist on real SQLite services mapped to an Emby (or
// Jellyfin) peer, with a non-shared, fully recorded library. With seed == nil it
// is the #3175 population: five local files pushed through the real Publisher,
// an operator image added, the LAST local file removed. With a seed the peer
// holds exactly seed, the folder its first nLocal images, and the ledger is
// EMPTY, so a test controls provenance row by row.
func newStaleFx(t *testing.T, connType string, seed [][]byte, nLocal int) *staleFx {
	t.Helper()
	ctx := context.Background()
	fx := &staleFx{op: bandJPEG(t, 99)}
	if seed == nil {
		fx.local = [][]byte{bandJPEG(t, 61), bandJPEG(t, 62), bandJPEG(t, 63), bandJPEG(t, 64), bandJPEG(t, 65)}
		fx.peer = publishtest.NewPeer(connType, nil)
	} else {
		fx.local = seed[:nLocal]
		fx.peer = publishtest.NewPeer(connType, seed)
	}
	fx.p, fx.a = durabilityHarness(t, connType, fx.peer, fx.local)
	fx.svc = fx.p.artistService.(*artist.Service)
	fx.spy = &spyLedger{inner: fx.p.pushLedger.(*pushledger.Ledger)}
	fx.p.SetFanartPushLedger(fx.spy)
	fx.p.libraryService = libWith(library.SharedFSNone)
	fx.p.artistImages = fanartRows(len(fx.local))
	fx.dryScope = PlatformBackdropPruneScope{DryRun: true, StaleTail: true}

	ids, err := fx.svc.GetPlatformIDs(ctx, fx.a.ID)
	if err != nil || len(ids) != 1 {
		t.Fatalf("platform ids %v, err %v", ids, err)
	}
	fx.connID = ids[0].ConnectionID
	conn, err := fx.p.connectionService.GetByID(ctx, fx.connID)
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	fx.url = conn.URL

	if seed == nil {
		fx.p.SyncAllFanartToPlatforms(ctx, fx.a)
		holdsExactly(t, "after the initial push", fx.peer, fx.local)
		fx.peer.OperatorAdd(fx.op)
		if err := os.Remove(filepath.Join(fx.a.Path, "fanart5.jpg")); err != nil {
			t.Fatalf("removing the last local file: %v", err)
		}
		fx.p.artistImages = fanartRows(4)
	}
	return fx
}

// record puts b in the push ledger as pushed to this item on the current URL.
func (fx *staleFx) record(t *testing.T, b []byte) {
	t.Helper()
	if err := fx.spy.inner.Record(context.Background(), fx.connID, fx.url, "p1", img.ContentHash(b)); err != nil {
		t.Fatal(err)
	}
}

// run executes one prune over the fixture's artist through the public entry.
func (fx *staleFx) run(t *testing.T, scope PlatformBackdropPruneScope) PlatformBackdropPruneResult {
	t.Helper()
	scope.ArtistID = fx.a.ID
	res, err := fx.p.PrunePlatformBackdropDuplicates(context.Background(), scope)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	return res
}

// runArtist calls the engine with the fixture's (possibly stale) artist
// snapshot, so a test can change the DB behind it.
func (fx *staleFx) runArtist(scope PlatformBackdropPruneScope) PlatformBackdropPruneResult {
	scope.ArtistID = fx.a.ID
	res := PlatformBackdropPruneResult{DryRun: scope.DryRun}
	fx.p.pruneOneArtist(context.Background(), fx.a, scope, &res)
	return res
}

// wantNothingPlanned asserts a run planned, counted and deleted nothing.
func wantNothingPlanned(t *testing.T, step string, fx *staleFx, res PlatformBackdropPruneResult) {
	t.Helper()
	if len(res.Plan) != 0 || res.BackdropsRemoved != 0 || res.StaleUnproven != 0 {
		t.Errorf("%s: plan %+v removed %d unproven %d, want none", step, res.Plan, res.BackdropsRemoved, res.StaleUnproven)
	}
	if n := fx.peer.DeleteCount(); n != 0 {
		t.Errorf("%s: peer saw %d deletes, want 0", step, n)
	}
}

// wantOneStaleSlot asserts the plan is exactly the one stale entry at index idx.
func wantOneStaleSlot(t *testing.T, step string, res PlatformBackdropPruneResult, idx int) {
	t.Helper()
	if len(res.Plan) != 1 || res.Plan[0].Index != idx || res.Plan[0].Tier != PruneTierStale ||
		res.Plan[0].Survivor != -1 || res.Plan[0].Outcome != PrunePlanPlanned {
		t.Errorf("%s: plan %+v, want one planned stale entry at %d with no survivor", step, res.Plan, idx)
	}
}

// TestStalePrune_DryRun_PlansOnlyProvenTail is the acceptance case: five
// pushed, one operator image, the last local file removed. The dry run plans
// exactly the one proven slot, counts the operator image as unproven, and
// leaves the peer untouched.
func TestStalePrune_DryRun_PlansOnlyProvenTail(t *testing.T) {
	fx := newStaleFx(t, connection.TypeEmby, nil, 0)
	want := append(append([][]byte{}, fx.local...), fx.op)
	holdsExactly(t, "fixture", fx.peer, want)
	if got, err := fx.spy.inner.Hashes(context.Background(), fx.connID, fx.url, "p1"); err != nil || len(got) != 5 {
		t.Fatalf("precondition: ledger holds %d hashes (err %v), want the 5 pushed", len(got), err)
	}

	// StaleTail unset: behavior unchanged, and the tier never reads the ledger.
	wantNothingPlanned(t, "StaleTail unset", fx, fx.run(t, PlatformBackdropPruneScope{DryRun: true}))
	if fx.spy.reads != 0 {
		t.Errorf("StaleTail unset read the ledger %d times", fx.spy.reads)
	}

	res := fx.run(t, fx.dryScope)
	wantOneStaleSlot(t, "dry run", res, 4)
	if res.StaleUnproven != 1 {
		t.Errorf("StaleUnproven = %d, want 1 (the operator image)", res.StaleUnproven)
	}
	if !res.DryRun || res.BackdropsRemoved != 0 || len(res.Failures) != 0 || len(res.Skipped) != 0 {
		t.Errorf("result = %+v, want a clean dry run", res)
	}
	holdsExactly(t, "after the dry run", fx.peer, want)
	if n := fx.peer.RequestCount("DELETE"); n != 0 {
		t.Errorf("dry run issued %d DELETE requests", n)
	}
}

// TestStalePrune_LiveRunRefused: Validate refuses before any work, and a caller
// that bypasses it still cannot reach DELETE for this tier.
func TestStalePrune_LiveRunRefused(t *testing.T) {
	fx := newStaleFx(t, connection.TypeEmby, nil, 0)
	res, err := fx.p.PrunePlatformBackdropDuplicates(context.Background(),
		PlatformBackdropPruneScope{ArtistID: fx.a.ID, StaleTail: true})
	if !errors.Is(err, ErrStaleTailLiveUnsupported) {
		t.Fatalf("err = %v, want ErrStaleTailLiveUnsupported", err)
	}
	wantNothingPlanned(t, "refused live run", fx, res)
	// Bypass Validate: call the engine below it with a live scope.
	direct := fx.runArtist(PlatformBackdropPruneScope{StaleTail: true})
	wantOneStaleSlot(t, "bypassed live call", direct, 4)
	if direct.BackdropsRemoved != 0 || fx.peer.DeleteCount() != 0 || fx.peer.RequestCount("DELETE") != 0 {
		t.Errorf("live engine call removed %d, peer deletes %d: must never delete yet", direct.BackdropsRemoved, fx.peer.DeleteCount())
	}
}

// TestStalePrune_Declines: each artist-level check declines with its own reason,
// plans nothing and never reads the ledger. (The per-target local-read declines
// are covered by TestReadStaleLocal.) The unmutated
// fixture plans slot 4 (the test above), so the decline is what removed it.
func TestStalePrune_Declines(t *testing.T) {
	ctx := context.Background()
	setPath := func(path string) func(*testing.T, *staleFx) {
		return func(t *testing.T, fx *staleFx) {
			a, err := fx.svc.GetByID(ctx, fx.a.ID)
			if err != nil {
				t.Fatal(err)
			}
			a.Path = path
			if err := fx.svc.Update(ctx, a); err != nil {
				t.Fatal(err)
			}
		}
	}
	cases := []struct {
		name   string
		mutate func(t *testing.T, fx *staleFx)
		reason string
	}{
		// The lock lands in the database AFTER the snapshot the run was handed.
		{"lock set after the snapshot", func(t *testing.T, fx *staleFx) {
			if err := fx.svc.Lock(ctx, fx.a.ID, "user"); err != nil {
				t.Fatal(err)
			}
			if fx.a.Locked {
				t.Fatal("precondition: the snapshot must not already be locked")
			}
		}, PruneSkipLockedArtist},
		{"confirmed shared filesystem", func(t *testing.T, fx *staleFx) { fx.p.libraryService = libWith(library.SharedFSConfirmed) }, PruneSkipSharedFilesystem},
		{"unknown shared-filesystem status", func(t *testing.T, fx *staleFx) { fx.p.libraryService = libWith("") }, PruneSkipSharedFilesystemUnknown},
		{"artist without a path", setPath(""), PruneSkipNoLocalFolder},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newStaleFx(t, connection.TypeEmby, nil, 0)
			tc.mutate(t, fx)
			res := fx.runArtist(fx.dryScope)
			wantNothingPlanned(t, tc.name, fx, res)
			if len(res.Skipped) != 1 || res.Skipped[0] != (PlatformBackdropPruneSkip{ArtistID: fx.a.ID, Reason: tc.reason}) {
				t.Errorf("skipped = %+v, want one artist-wide %q", res.Skipped, tc.reason)
			}
			if fx.spy.reads != 0 || len(res.Failures) != 0 {
				t.Errorf("ledger reads %d, failures %v: a policy decline reads and fails nothing", fx.spy.reads, res.Failures)
			}
		})
	}
}

// TestStalePrune_PartialMountGuard pins the guard against the REAL artist
// service and rows: a file not visible with five rows recorded gives
// partial_mount; still so after a UI-style Update (it cannot delete rows); and
// planned after the scanner's ReconcileImages (it deletes the row of a missing
// file). So the guard is weak: any scan clears it, whatever removed the file.
// It is NOT evidence of a deliberate removal.
func TestStalePrune_PartialMountGuard(t *testing.T) {
	ctx := context.Background()
	fx := newStaleFx(t, connection.TypeEmby, nil, 0)
	fx.p.artistImages = fx.svc
	fanartRowCount := func() int {
		rows, err := fx.svc.GetImagesForArtist(ctx, fx.a.ID)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, r := range rows {
			if r.ImageType == "fanart" && r.Exists {
				n++
			}
		}
		return n
	}
	a, err := fx.svc.GetByID(ctx, fx.a.ID)
	if err != nil {
		t.Fatal(err)
	}
	a.FanartExists, a.FanartCount = true, 5
	if err := fx.svc.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	if fanartRowCount() != 5 {
		t.Fatalf("precondition: %d fanart rows, want 5", fanartRowCount())
	}

	res := fx.run(t, fx.dryScope)
	wantNothingPlanned(t, "1: file missing, 5 rows", fx, res)
	if len(res.Skipped) != 1 || res.Skipped[0].Reason != PruneSkipPartialMount {
		t.Errorf("1: skipped %+v, want partial_mount", res.Skipped)
	}

	a.FanartCount = 4
	if err := fx.svc.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	if fanartRowCount() != 5 {
		t.Fatalf("precondition: Update removed rows (%d left); it must not", fanartRowCount())
	}
	res = fx.run(t, fx.dryScope)
	if len(res.Plan) != 0 || len(res.Skipped) != 1 || res.Skipped[0].Reason != PruneSkipPartialMount {
		t.Errorf("2: after the UI-style update: plan %+v skipped %+v, want partial_mount", res.Plan, res.Skipped)
	}

	if _, err := fx.svc.ReconcileImages(ctx, a, []artist.ImageEnumeration{{ImageType: "fanart", FoundSlots: 4}}); err != nil {
		t.Fatal(err)
	}
	if fanartRowCount() != 4 {
		t.Fatalf("precondition: ReconcileImages left %d rows, want 4", fanartRowCount())
	}
	wantOneStaleSlot(t, "3: after the scan reconciled", fx.run(t, fx.dryScope), 4)
}

// TestStalePrune_JellyfinSkippedWithoutReads: Jellyfin ignores the index and
// its push already resyncs the whole set, so the tier records why and does
// nothing: the platform sees exactly the reads a run without the tier makes.
func TestStalePrune_JellyfinSkippedWithoutReads(t *testing.T) {
	fx := newStaleFx(t, connection.TypeJellyfin, nil, 0)
	if got, _ := fx.peer.State(); len(got) < 5 {
		t.Fatalf("precondition: jellyfin holds %d backdrops, want a tail beyond 4 local files", len(got))
	}
	getsBefore := fx.peer.RequestCount("GET")
	fx.run(t, PlatformBackdropPruneScope{DryRun: true})
	baseline := fx.peer.RequestCount("GET") - getsBefore
	getsBefore = fx.peer.RequestCount("GET")
	res := fx.run(t, fx.dryScope)
	if got := fx.peer.RequestCount("GET") - getsBefore; got != baseline {
		t.Errorf("tier run made %d GETs, a run without it %d: the tier must read nothing", got, baseline)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].Reason != PruneSkipFullResyncPlatform || res.Skipped[0].ConnectionID != fx.connID {
		t.Errorf("skipped = %+v, want one full_resync_platform for the connection", res.Skipped)
	}
	wantNothingPlanned(t, "jellyfin", fx, res)
	if fx.spy.reads != 0 {
		t.Errorf("ledger read %d times for jellyfin", fx.spy.reads)
	}
}

// TestStalePrune_FailuresNeverWidenThePlan: every way the tier cannot get a
// complete answer gives zero candidates plus a reported Failure; the same run
// with the fault cleared plans the slot, so the fault is what removed it.
func TestStalePrune_FailuresNeverWidenThePlan(t *testing.T) {
	restoreRows := func(fx *staleFx) { fx.p.artistImages = fanartRows(4) }
	cases := []struct {
		name  string
		fault func(fx *staleFx)
		clear func(fx *staleFx)
	}{
		{"ledger read error", func(fx *staleFx) { fx.spy.err = errors.New("db locked") }, func(fx *staleFx) { fx.spy.err = nil }},
		{"ledger not wired", func(fx *staleFx) { fx.p.SetFanartPushLedger(nil) }, func(fx *staleFx) { fx.p.SetFanartPushLedger(fx.spy) }},
		{"mid-scan fetch failure", func(fx *staleFx) { fx.peer.InjectFault("GET", 2, 1) }, func(fx *staleFx) {}},
		{"protection read error", func(fx *staleFx) {
			fx.p.artistImages = &fakeArtistImages{rows: fanartRows(4).rows, err: errors.New("db locked")}
		}, restoreRows},
		{"artist image reader not wired", func(fx *staleFx) { fx.p.artistImages = nil }, restoreRows},
		{"local folder listing error", func(fx *staleFx) {
			if err := os.Rename(fx.a.Path, fx.a.Path+".gone"); err != nil {
				t.Fatal(err)
			}
		}, func(fx *staleFx) { _ = os.Rename(fx.a.Path+".gone", fx.a.Path) }},
		{"profile read error", func(fx *staleFx) { fx.p.platformService = profileFn{err: errors.New("db locked")} }, func(fx *staleFx) { fx.p.platformService = nil }},
		{"library lookup error", func(fx *staleFx) { fx.p.libraryService = libResolver{err: errors.New("db locked")} },
			func(fx *staleFx) { fx.p.libraryService = libWith(library.SharedFSNone) }},
		{"no library owns the folder", func(fx *staleFx) { fx.p.libraryService = libResolver{} },
			func(fx *staleFx) { fx.p.libraryService = libWith(library.SharedFSNone) }},
		{"library lookup not wired", func(fx *staleFx) { fx.p.libraryService = nil },
			func(fx *staleFx) { fx.p.libraryService = libWith(library.SharedFSNone) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newStaleFx(t, connection.TypeEmby, nil, 0)
			tc.fault(fx)
			res := fx.run(t, fx.dryScope)
			wantNothingPlanned(t, tc.name, fx, res)
			if len(res.Failures) != 1 || res.Failures[0].Err == "" {
				t.Errorf("failures = %+v, want exactly one", res.Failures)
			}
			tc.clear(fx)
			if again := fx.run(t, fx.dryScope); len(again.Failures) != 0 {
				t.Errorf("after clearing the fault: failures %v", again.Failures)
			} else {
				wantOneStaleSlot(t, "after clearing the fault", again, 4)
			}
		})
	}
}

// TestStalePrune_NotConverged: an operator removing an in-range slot makes the
// target non-converged; it is reported as such and nothing is planned.
func TestStalePrune_NotConverged(t *testing.T) {
	fx := newStaleFx(t, connection.TypeEmby, nil, 0)
	if !fx.peer.OperatorDelete(1) {
		t.Fatal("precondition: could not remove slot 1")
	}
	res := fx.run(t, fx.dryScope)
	wantNothingPlanned(t, "non-converged", fx, res)
	if len(res.Skipped) != 1 || res.Skipped[0].Reason != PruneSkipNotConverged || res.Skipped[0].ConnectionID != fx.connID {
		t.Errorf("skipped = %+v, want one not_converged for the connection", res.Skipped)
	}
}

// TestStalePrune_ServerURLScopesProvenance: a row recorded against another URL
// is not proof; the same row under the connection's CURRENT url is.
func TestStalePrune_ServerURLScopesProvenance(t *testing.T) {
	imgs := [][]byte{bandJPEG(t, 71), bandJPEG(t, 72), bandJPEG(t, 73), bandJPEG(t, 74), bandJPEG(t, 75)}
	fx := newStaleFx(t, connection.TypeEmby, imgs, 4)
	if err := fx.spy.inner.Record(context.Background(), fx.connID, "http://old-server.invalid", "p1", img.ContentHash(imgs[4])); err != nil {
		t.Fatal(err)
	}
	res := fx.run(t, fx.dryScope)
	if len(res.Plan) != 0 || res.StaleUnproven != 1 {
		t.Errorf("row under another URL: plan %+v unproven %d, want none and 1", res.Plan, res.StaleUnproven)
	}
	fx.record(t, imgs[4])
	res = fx.run(t, fx.dryScope)
	wantOneStaleSlot(t, "row under the current URL", res, 4)
	if res.StaleUnproven != 0 {
		t.Errorf("unproven = %d, want 0", res.StaleUnproven)
	}
}

// TestStalePrune_PerceptualTier covers the stale tier next to the perceptual
// one (#3175 review): a slot another entry points at as its survivor is never
// planned alongside it, and an index the perceptual tier claims appears once.
func TestStalePrune_PerceptualTier(t *testing.T) {
	both := PlatformBackdropPruneScope{DryRun: true, StaleTail: true, Perceptual: true}
	t.Run("survivor that is a stale candidate", func(t *testing.T) {
		// [A,B,E,Op], local [A,B]: Op is the same picture as E and points at it
		// as its survivor, while E is a proven tail slot. Planning both would
		// delete a slot together with the copy that entry keeps.
		A, B, E, Op := fieldJPEG(t, 99, 1), fieldJPEG(t, 55, 1), fieldJPEG(t, 7, 3), fieldJPEG(t, 7, 1)
		mustSimilar(t, E, Op, true)
		mustSimilar(t, A, B, false)
		fx := newStaleFx(t, connection.TypeEmby, [][]byte{A, B, E, Op}, 2)
		fx.record(t, E)
		perceptualOnly := fx.run(t, PlatformBackdropPruneScope{DryRun: true, Perceptual: true})
		if len(perceptualOnly.Plan) != 1 || perceptualOnly.Plan[0].Index != 3 || perceptualOnly.Plan[0].Survivor != 2 {
			t.Fatalf("precondition: perceptual alone plans %+v, want slot 3 with survivor 2", perceptualOnly.Plan)
		}
		res := fx.run(t, both)
		wantOneStaleSlot(t, "both tiers", res, 2)
		if res.StaleUnproven != 1 {
			t.Errorf("StaleUnproven = %d, want 1 (the dropped perceptual entry's slot)", res.StaleUnproven)
		}
	})
	t.Run("claimed by the perceptual tier", func(t *testing.T) {
		// [A,B,A'], local [A,B], A' the same picture as A and pushed. A' is a
		// proven tail slot AND the perceptual tier's (survivor: the local A).
		A, B, A2 := fieldJPEG(t, 7, 1), fieldJPEG(t, 55, 1), fieldJPEG(t, 7, 3)
		mustSimilar(t, A, A2, true)
		mustSimilar(t, A, B, false)
		fx := newStaleFx(t, connection.TypeEmby, [][]byte{A, B, A2}, 2)
		fx.record(t, A2)
		res := fx.run(t, both)
		if len(res.Plan) != 1 || res.Plan[0].Index != 2 || res.Plan[0].Tier != PruneTierPerceptual || res.StaleUnproven != 0 {
			t.Errorf("plan %+v unproven %d, want slot 2 once, under the perceptual tier", res.Plan, res.StaleUnproven)
		}
	})
}

// TestStalePrune_LocalFileLandingWhileWaiting: the local set is read under the
// target lock, after the platform scan. A fifth local file that lands while the
// run waits for the lock is local, never planned as a tail slot.
func TestStalePrune_LocalFileLandingWhileWaiting(t *testing.T) {
	imgs := [][]byte{bandJPEG(t, 71), bandJPEG(t, 72), bandJPEG(t, 73), bandJPEG(t, 74)}
	fx := newStaleFx(t, connection.TypeEmby, imgs, 4)
	hit := make(chan struct{})
	fx.p.libraryService = libResolver{lib: &library.Library{SharedFSStatus: library.SharedFSNone}, hit: hit, once: &sync.Once{}}

	unlock := fx.p.lockPhashTargetQuiet(fx.connID, "p1") // a push holds the target
	done := make(chan PlatformBackdropPruneResult)
	go func() {
		res, _ := fx.p.PrunePlatformBackdropDuplicates(context.Background(), PlatformBackdropPruneScope{ArtistID: fx.a.ID, DryRun: true, StaleTail: true})
		done <- res
	}()
	<-hit // the run is past its artist-level checks and heading for the lock
	time.Sleep(200 * time.Millisecond)

	landed := bandJPEG(t, 77)
	if err := os.WriteFile(filepath.Join(fx.a.Path, "fanart5.jpg"), landed, 0o600); err != nil {
		t.Fatal(err)
	}
	fx.peer.OperatorAdd(landed) // the push uploads it
	fx.record(t, landed)
	unlock()
	res := <-done
	if got, _ := fx.peer.State(); len(got) != 5 || !bytes.Equal(got[4], landed) {
		t.Fatal("precondition: the platform does not hold the landed file in slot 4")
	}
	wantNothingPlanned(t, "a file landed while waiting", fx, res)
	if len(res.Failures) != 0 || len(res.Skipped) != 0 {
		t.Errorf("failures %v skipped %v, want a clean run", res.Failures, res.Skipped)
	}
}

// TestStalePrune_ArtistLockedWhileWaiting: the stale tier re-checks the artist
// lock under the target lock before planning. A lock the operator sets while
// the run waits for the target must stop the stale plan (recorded once,
// artist-wide) while the exact tier's plan is still returned unchanged.
func TestStalePrune_ArtistLockedWhileWaiting(t *testing.T) {
	ctx := context.Background()
	A, B, X := bandJPEG(t, 81), bandJPEG(t, 82), bandJPEG(t, 83)
	// Peer holds [A,B,X,A]: X is a proven stale tail slot (pushed per the
	// ledger), and the trailing A is an exact duplicate of slot 0.
	fx := newStaleFx(t, connection.TypeEmby, [][]byte{A, B, X, A}, 2)
	fx.record(t, X)

	// Precondition: without the lock change the same setup plans the stale
	// tail slot alongside the exact duplicate.
	control := fx.run(t, fx.dryScope)
	if len(control.Plan) != 2 {
		t.Fatalf("precondition: control plan %+v, want the exact duplicate and the stale tail", control.Plan)
	}
	if control.Plan[0].Index != 3 || control.Plan[0].Tier != PruneTierExact ||
		control.Plan[1].Index != 2 || control.Plan[1].Tier != PruneTierStale {
		t.Fatalf("precondition: control plan %+v, want exact slot 3 then stale slot 2", control.Plan)
	}

	hit := make(chan struct{})
	fx.p.libraryService = libResolver{lib: &library.Library{SharedFSStatus: library.SharedFSNone}, hit: hit, once: &sync.Once{}}
	unlock := fx.p.lockPhashTargetQuiet(fx.connID, "p1") // a push holds the target
	done := make(chan PlatformBackdropPruneResult)
	go func() {
		res, _ := fx.p.PrunePlatformBackdropDuplicates(context.Background(), PlatformBackdropPruneScope{ArtistID: fx.a.ID, DryRun: true, StaleTail: true})
		done <- res
	}()
	<-hit // the run is past its artist-level checks and heading for the lock
	time.Sleep(200 * time.Millisecond)

	if err := fx.svc.Lock(ctx, fx.a.ID, "user"); err != nil {
		t.Fatal(err)
	}
	unlock()
	res := <-done

	for _, e := range res.Plan {
		if e.Tier == PruneTierStale {
			t.Errorf("locked artist: stale entry %+v was planned, want none", e)
		}
	}
	if len(res.Plan) != 1 || res.Plan[0].Index != 3 || res.Plan[0].Tier != PruneTierExact || res.Plan[0].Outcome != PrunePlanPlanned {
		t.Errorf("locked artist: plan %+v, want only the exact duplicate at slot 3", res.Plan)
	}
	if len(res.Skipped) != 1 || res.Skipped[0] != (PlatformBackdropPruneSkip{ArtistID: fx.a.ID, Reason: PruneSkipLockedArtist}) {
		t.Errorf("locked artist: skipped %+v, want exactly the artist-wide %q skip", res.Skipped, PruneSkipLockedArtist)
	}
	if len(res.Failures) != 0 {
		t.Errorf("locked artist: failures %v, want none", res.Failures)
	}
	if n := fx.peer.DeleteCount(); n != 0 {
		t.Errorf("locked artist: peer saw %d deletes, want 0", n)
	}
}

// TestStaleArtistChecks_UnwiredLookupIsAFailure: no artist lookup is an error (a
// Failure), never a skip or a pass. Called directly: a scoped run cannot get here.
func TestStaleArtistChecks_UnwiredLookupIsAFailure(t *testing.T) {
	fx := newStaleFx(t, connection.TypeEmby, nil, 0)
	fx.p.artistGetter = nil
	fresh, err := fx.p.staleArtistChecks(context.Background(), fx.a)
	var skip *pruneSkipError
	if fresh != nil || err == nil || errors.As(err, &skip) {
		t.Errorf("fresh %v, err %v: want a nil artist and a non-skip error", fresh, err)
	}
}

// TestStalePrune_NewLibraryIsSharedFilesystemUnknown: a library created through
// the real service has an EMPTY shared-filesystem status (nothing in production
// writes "none" yet), so the tier declines it with its own reason instead of
// planning, and never calls it "shared".
func TestStalePrune_NewLibraryIsSharedFilesystemUnknown(t *testing.T) {
	ctx := context.Background()
	fx := newStaleFx(t, connection.TypeEmby, nil, 0)
	db, err := database.Open(filepath.Join(t.TempDir(), "lib.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	libSvc := library.NewService(db)
	lib := &library.Library{Name: "Music", Type: library.TypeRegular, Path: filepath.Dir(fx.a.Path)}
	if err := libSvc.Create(ctx, lib); err != nil {
		t.Fatal(err)
	}
	if got, err := libSvc.GetByID(ctx, lib.ID); err != nil || got.SharedFSStatus != "" {
		t.Fatalf("precondition: new library status %q (err %v), want empty", got.SharedFSStatus, err)
	}
	fx.p.libraryService = libSvc
	res := fx.run(t, fx.dryScope)
	wantNothingPlanned(t, "new library", fx, res)
	if len(res.Skipped) != 1 || res.Skipped[0].Reason != PruneSkipSharedFilesystemUnknown || len(res.Failures) != 0 {
		t.Errorf("skipped %+v failures %v, want one %q", res.Skipped, res.Failures, PruneSkipSharedFilesystemUnknown)
	}
}

// TestStalePrune_PlanIsHighestFirstAcrossTiers: the exact tier's entry (slot 1,
// a copy of slot 0) and the stale tier's (slot 3) merge highest index first,
// which the live loop relies on (a delete shifts every later index).
func TestStalePrune_PlanIsHighestFirstAcrossTiers(t *testing.T) {
	A, B, X := bandJPEG(t, 71), bandJPEG(t, 72), bandJPEG(t, 73)
	fx := newStaleFx(t, connection.TypeEmby, [][]byte{A, A, B, X}, 3)
	fx.record(t, X)
	res := fx.run(t, fx.dryScope)
	var got []int
	for _, e := range res.Plan {
		got = append(got, e.Index)
	}
	if len(got) != 2 || got[0] != 3 || got[1] != 1 || res.Plan[0].Tier != PruneTierStale {
		t.Errorf("plan indexes %v (%+v), want [3 1] with the stale entry first", got, res.Plan)
	}
}

// TestStaleDeclines_RecordedOncePerRun: the artist-level checks repeat for every
// Emby target, so an identical skip or failure is listed once; a different
// connection or reason is a different entry.
func TestStaleDeclines_RecordedOncePerRun(t *testing.T) {
	p := New(Deps{Logger: silentLogger()})
	res := &PlatformBackdropPruneResult{}
	for i := 0; i < 3; i++ {
		addPruneSkip(res, "a1", "", PruneSkipLockedArtist)
		recordStaleDecline(p, res, "a1", "", errors.New("library lookup failed"))
	}
	addPruneSkip(res, "a1", "c1", PruneSkipLockedArtist)
	addPruneSkip(res, "a1", "", PruneSkipNoLocalFolder)
	recordStaleDecline(p, res, "a1", "c1", errors.New("library lookup failed"))
	if len(res.Skipped) != 3 || len(res.Failures) != 2 {
		t.Errorf("skipped %+v failures %+v, want 3 and 2 distinct entries", res.Skipped, res.Failures)
	}
}

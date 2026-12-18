package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sydlexius/stillwater/internal/artist"
	"github.com/sydlexius/stillwater/internal/connection"
	"github.com/sydlexius/stillwater/internal/database"
	"github.com/sydlexius/stillwater/internal/encryption"
	img "github.com/sydlexius/stillwater/internal/image"
	"github.com/sydlexius/stillwater/internal/publish/publishtest"
)

// classifyArtistGetter serves artist records; an unknown id is artist.ErrNotFound
// (the sqlite repo's contract, which the 404 depends on).
type classifyArtistGetter struct {
	byID map[string]*artist.Artist
}

func (f *classifyArtistGetter) GetByID(_ context.Context, id string, _ ...artist.HydrateOpts) (*artist.Artist, error) {
	a, ok := f.byID[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", artist.ErrNotFound, id)
	}
	return a, nil
}

// classifyPublisherFake is the one-artist fixture (Emby connection "c-emby" ->
// item "p1") plus the artist getter and image reader the classification needs.
func classifyPublisherFake(t *testing.T, fake backdropPruneClient, path string) *Publisher {
	t.Helper()
	p := newTestPublisherWithOneArtistOnePlatform(t, fake)
	p.artistGetter = &classifyArtistGetter{byID: map[string]*artist.Artist{
		"a1": {ID: "a1", Name: "Test Artist", Path: path},
	}}
	p.artistImages = &fakeArtistImages{}
	return p
}

// countingBackdropClient counts detail and backdrop reads.
type countingBackdropClient struct {
	*fakeBackdropClient
	detailCalls   int
	backdropCalls int
}

func (c *countingBackdropClient) GetArtistDetail(ctx context.Context, id string) (*connection.ArtistPlatformState, error) {
	c.detailCalls++
	return c.fakeBackdropClient.GetArtistDetail(ctx, id)
}

func (c *countingBackdropClient) GetArtistBackdrop(ctx context.Context, id string, i int) ([]byte, string, error) {
	c.backdropCalls++
	return c.fakeBackdropClient.GetArtistBackdrop(ctx, id, i)
}

// hookingBackdropClient runs hook once inside the first GetArtistDetail, so a
// test can act while a pass is running.
type hookingBackdropClient struct {
	backdropPruneClient
	once sync.Once
	hook func()
}

func (h *hookingBackdropClient) GetArtistDetail(ctx context.Context, id string) (*connection.ArtistPlatformState, error) {
	h.once.Do(h.hook)
	if err := ctx.Err(); err != nil { // as a real HTTP client would
		return nil, err
	}
	return h.backdropPruneClient.GetArtistDetail(ctx, id)
}

// classifyConnSpec is one connection of the real-services fixture.
type classifyConnSpec struct {
	connType string
	url      string
}

// classifyFixture is a Publisher on real SQLite services: one artist whose local
// folder holds local, mapped to each connection (real emby/jellyfin clients over
// HTTP against the peer URLs).
func classifyFixture(t *testing.T, conns []classifyConnSpec, local [][]byte) (*Publisher, *artist.Artist) {
	t.Helper()
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := database.Open(filepath.Join(t.TempDir(), "sw.db"))
	must(err)
	t.Cleanup(func() { _ = db.Close() })
	must(database.Migrate(db))
	enc, _, err := encryption.NewEncryptor("")
	must(err)
	artistSvc, connSvc := artist.NewService(db), connection.NewService(db, enc)

	a := &artist.Artist{Name: "Classify Artist", SortName: "Classify Artist", Path: localDir(t, local...)}
	must(artistSvc.Create(ctx, a))
	for i, spec := range conns {
		conn := &connection.Connection{Name: fmt.Sprintf("peer-%d", i), Type: spec.connType, URL: spec.url, APIKey: "k", Enabled: true, Status: "ok"}
		if spec.connType == connection.TypeEmby {
			conn.Emby = &connection.EmbyConfig{PlatformUserID: "u1", FeatureImageWrite: true}
		} else {
			conn.Jellyfin = &connection.JellyfinConfig{PlatformUserID: "u1", FeatureImageWrite: true}
		}
		must(connSvc.Create(ctx, conn))
		must(artistSvc.SetPlatformID(ctx, a.ID, conn.ID, fmt.Sprintf("p%d", i+1)))
	}
	return New(Deps{
		Logger: silentLogger(), ArtistService: artistSvc, ArtistLister: artistSvc,
		ArtistGetter: artistSvc, ArtistImages: artistSvc, ConnectionService: connSvc,
	}), a
}

// localDir writes files as fanart.jpg, fanart2.jpg, ... in a fresh directory
// and returns it.
func localDir(t *testing.T, files ...[]byte) string {
	t.Helper()
	dir := t.TempDir()
	for i, b := range files {
		name := "fanart.jpg"
		if i > 0 {
			name = fmt.Sprintf("fanart%d.jpg", i+1)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatalf("writing local fanart: %v", err)
		}
	}
	return dir
}

// classifyOne classifies artist a1 and fails the test on an error.
func classifyOne(t *testing.T, p *Publisher, refresh bool) BackdropSourcesResult {
	t.Helper()
	res, err := p.ClassifyPlatformBackdrops(context.Background(), "a1", refresh)
	if err != nil {
		t.Fatalf("classify: %v", err)
	}
	return res
}

// twinFake is a one-slot server holding the same bytes as the local file.
func twinFake(t *testing.T) (*fakeBackdropClient, string) {
	t.Helper()
	twin := fieldJPEG(t, 7, 1)
	return &fakeBackdropClient{backdrops: [][]byte{twin}, failAt: -1, failDeleteAt: -1}, localDir(t, twin)
}

// TestClassifyPlatformBackdrops_TwinFlagsAndVerdictsMatchTheDryRunPrune: a peer
// holding [byte twin of a local file, unrelated picture, near-duplicate]. Rows
// carry the right sha256 and twin flags, and the verdict equals what a REAL
// dry-run prune of the same peer plans.
func TestClassifyPlatformBackdrops_TwinFlagsAndVerdictsMatchTheDryRunPrune(t *testing.T) {
	twin := fieldJPEG(t, 7, 2)
	unrelated := fieldJPEG(t, 99, 1)
	nearDup := fieldJPEG(t, 7, 1) // the same picture, different bytes
	mustSimilar(t, twin, nearDup, true)
	mustSimilar(t, twin, unrelated, false)
	seed := [][]byte{twin, unrelated, nearDup}
	peer := publishtest.NewPeer(connection.TypeEmby, seed)
	srv := httptest.NewServer(peer)
	t.Cleanup(srv.Close)
	p, a := classifyFixture(t, []classifyConnSpec{{connType: connection.TypeEmby, url: srv.URL}}, [][]byte{twin})

	res, err := p.ClassifyPlatformBackdrops(context.Background(), a.ID, false)
	if err != nil || len(res.Connections) != 1 || res.Connections[0].State != ClassifyStateDetermined || len(res.Connections[0].Slots) != 3 {
		t.Fatalf("classify = %+v, %v; want one determined connection with 3 slots", res.Connections, err)
	}
	c := res.Connections[0]
	if !c.PruneEnabled {
		t.Error("prune_enabled = false on an image-write connection")
	}
	for i, slot := range c.Slots {
		if slot.SHA256 != sha256Hex(seed[i]) || slot.ByteSize != len(seed[i]) || slot.PHash == nil || slot.Width == nil || slot.Height == nil {
			t.Errorf("slot %d sha256/byte_size/decoded metadata wrong: %+v", i, slot)
		}
		if slot.LocalTwin == nil || *slot.LocalTwin != (i == 0) {
			t.Errorf("slot %d local_twin = %v, want %v (only slot 0 is a local file)", i, slot.LocalTwin, i == 0)
		}
	}

	pruneRes, err := p.PrunePlatformBackdropsForArtist(context.Background(), a, ArtistBackdropPruneOptions{Perceptual: true, DryRun: true, Tolerance: img.DefaultDuplicateTolerance})
	if err != nil || len(pruneRes.Plan) != 1 {
		t.Fatalf("dry-run prune = %+v, %v; want exactly one entry (the near-duplicate)", pruneRes.Plan, err)
	}
	plan := pruneRes.Plan[0]
	for i, slot := range c.Slots {
		planned := i == plan.Index
		if slot.WouldPrune != planned || (planned && (slot.PruneTier != plan.Tier || slot.SurvivorIndex == nil || *slot.SurvivorIndex != plan.Survivor)) {
			t.Errorf("slot %d verdict = %+v, want the prune plan %+v (planned: %v)", i, slot, plan, planned)
		}
	}
	if data, writes := peer.State(); writes != 0 || len(data) != 3 { // a read never writes
		t.Fatalf("peer state = %d slots after %d writes, want 3 and 0", len(data), writes)
	}
}

// TestClassifyPlatformBackdrops_SingleBackdropServer: the count <= 1 path, where
// the scan does not fetch and the display does.
func TestClassifyPlatformBackdrops_SingleBackdropServer(t *testing.T) {
	fake, dir := twinFake(t)
	p := classifyPublisherFake(t, fake, dir)

	c := classifyOne(t, p, false).Connections[0]
	if c.State != ClassifyStateDetermined || len(c.Slots) != 1 {
		t.Fatalf("connection = %+v, want one determined slot", c)
	}
	if slot := c.Slots[0]; slot.SHA256 != sha256Hex(fake.backdrops[0]) || slot.LocalTwin == nil || !*slot.LocalTwin || slot.PHash == nil || slot.WouldPrune {
		t.Fatalf("slot = %+v, want the twin's hash, local_twin true, a phash, not prunable", slot)
	}
}

// TestClassifyPlatformBackdrops_UndeterminedStates: every fail-closed skip gives
// state undetermined with its token and no twin claim (null, never false), while
// the exact tier still names a duplicate.
func TestClassifyPlatformBackdrops_UndeterminedStates(t *testing.T) {
	twin := fieldJPEG(t, 7, 1)
	// Slot 1 repeats slot 0, so the exact tier names it whatever the twin state.
	seed := [][]byte{twin, twin, fieldJPEG(t, 99, 1)}
	getter := func(p *Publisher) *artist.Artist { return p.artistGetter.(*classifyArtistGetter).byID["a1"] }
	cases := []struct {
		name   string
		mutate func(t *testing.T, p *Publisher, dir string)
		want   string
	}{
		{"locked artist", func(t *testing.T, p *Publisher, _ string) { getter(p).Locked = true }, PruneSkipLockedArtist},
		{"protected fanart", func(t *testing.T, p *Publisher, _ string) {
			p.artistImages = &fakeArtistImages{rows: []artist.ArtistImage{{ImageType: "fanart", Locked: true}}}
		}, PruneSkipProtectedFanart},
		{"no local folder", func(t *testing.T, p *Publisher, _ string) { getter(p).Path = "" }, PruneSkipNoLocalFolder},
		{"empty local folder", func(t *testing.T, _ *Publisher, dir string) {
			if err := os.Remove(filepath.Join(dir, "fanart.jpg")); err != nil {
				t.Fatal(err)
			}
		}, PruneSkipEmptyLocalFolder},
		{"unreadable local file", func(t *testing.T, _ *Publisher, dir string) { unreadableFanart(t, filepath.Join(dir, "fanart.jpg")) }, PruneSkipUnreadableLocal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeBackdropClient{backdrops: append([][]byte(nil), seed...), failAt: -1, failDeleteAt: -1}
			dir := localDir(t, twin)
			p := classifyPublisherFake(t, fake, dir)
			tc.mutate(t, p, dir)

			c := classifyOne(t, p, false).Connections[0]
			if c.State != ClassifyStateUndetermined || c.SkipReason != tc.want || len(c.Slots) != 3 {
				t.Fatalf("connection = state %q skip %q slots %d, want undetermined/%q/3", c.State, c.SkipReason, len(c.Slots), tc.want)
			}
			for i, slot := range c.Slots {
				if slot.LocalTwin != nil {
					t.Errorf("slot %d local_twin = %v, want null on an undetermined connection", i, *slot.LocalTwin)
				}
			}
			if s := c.Slots[1]; !s.WouldPrune || s.PruneTier != PruneTierExact || s.SurvivorIndex == nil || *s.SurvivorIndex != 0 {
				t.Errorf("slot 1 verdict = %+v, want the exact-tier plan (pruned, survivor 0)", s)
			}
		})
	}
}

// TestClassifyPlatformBackdrops_OneServerFailingDoesNotHideTheOther: the dead
// server gets its own fixed-message error entry while the healthy one still
// classifies, and nothing of the raw error or URL reaches the result.
func TestClassifyPlatformBackdrops_OneServerFailingDoesNotHideTheOther(t *testing.T) {
	twin := fieldJPEG(t, 7, 1)
	srv := httptest.NewServer(publishtest.NewPeer(connection.TypeEmby, [][]byte{twin}))
	t.Cleanup(srv.Close)
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := dead.URL
	dead.Close() // every request is now refused
	p, a := classifyFixture(t, []classifyConnSpec{
		{connType: connection.TypeEmby, url: srv.URL},
		{connType: connection.TypeJellyfin, url: deadURL},
	}, [][]byte{twin})

	res, err := p.ClassifyPlatformBackdrops(context.Background(), a.ID, false)
	if err != nil || len(res.Connections) != 2 {
		t.Fatalf("classify = %+v, %v; want two connections (one healthy, one failed)", res.Connections, err)
	}
	var healthy, failed *BackdropSourceConnection
	for i := range res.Connections {
		if c := &res.Connections[i]; c.State == ClassifyStateError {
			failed = c
		} else {
			healthy = c
		}
	}
	if healthy == nil || failed == nil {
		t.Fatalf("connections = %+v, want one healthy and one error", res.Connections)
	}
	if healthy.State != ClassifyStateDetermined || len(healthy.Slots) != 1 || healthy.Slots[0].LocalTwin == nil || !*healthy.Slots[0].LocalTwin {
		t.Errorf("healthy connection = %+v, want one twin slot", healthy)
	}
	if failed.Error != classifyErrorServerUnreadable || failed.Slots == nil || len(failed.Slots) != 0 {
		t.Errorf("failed connection = %+v, want the fixed message and slots []", failed)
	}
	if body, _ := json.Marshal(res); strings.Contains(string(body), deadURL) || strings.Contains(string(body), "refused") {
		t.Errorf("response leaks raw error detail: %s", body)
	}
}

// TestClassifyPlatformBackdrops_MemoLifecycle: a repeat call costs no server
// reads; a platform write (production observer seam), a local fanart write and
// refresh each force a re-read.
func TestClassifyPlatformBackdrops_MemoLifecycle(t *testing.T) {
	fake, dir := twinFake(t)
	counter := &countingBackdropClient{fakeBackdropClient: fake}
	p := classifyPublisherFake(t, counter, dir)
	NewPlatformDupSweep(p, func(context.Context) (float64, bool, error) {
		return img.DefaultDuplicateTolerance, false, nil
	}, PlatformDupSweepConfig{}, silentLogger())

	classifyOne(t, p, false)
	backdrops := counter.backdropCalls
	if counter.detailCalls != 1 || backdrops == 0 {
		t.Fatalf("precondition: the first pass must read the server (details=%d backdrops=%d)", counter.detailCalls, backdrops)
	}
	classifyOne(t, p, false)
	if counter.detailCalls != 1 || counter.backdropCalls != backdrops {
		t.Fatalf("memo hit read the server: details=%d backdrops %d->%d", counter.detailCalls, backdrops, counter.backdropCalls)
	}
	for i, drop := range []struct {
		name string
		act  func()
	}{
		{"a platform write", func() { p.lockPhashTarget("c-emby", "p1")() }},
		{"a local fanart write", func() { p.InvalidateBackdropSources("a1") }},
	} {
		drop.act()
		classifyOne(t, p, false)
		if want := i + 2; counter.detailCalls != want {
			t.Errorf("%s must drop the memo: detail reads = %d, want %d", drop.name, counter.detailCalls, want)
		}
	}

	slots := func(refresh bool) int { return len(classifyOne(t, p, refresh).Connections[0].Slots) }
	fake.backdrops = append(fake.backdrops, fieldJPEG(t, 99, 1)) // the server gains a backdrop
	// memo serves the stored 1; refresh re-reads (2) and replaces the entry
	if got := [3]int{slots(false), slots(true), slots(false)}; got != [3]int{1, 2, 2} {
		t.Fatalf("slots over memo, refresh, memo = %v, want [1 2 2]", got)
	}
}

// TestClassifyPlatformBackdrops_WriteDuringClassificationPreventsStoring: a
// write landing mid-pass keeps that pass's result out of the memo.
func TestClassifyPlatformBackdrops_WriteDuringClassificationPreventsStoring(t *testing.T) {
	fake, dir := twinFake(t)
	var p *Publisher
	hooked := &hookingBackdropClient{backdropPruneClient: fake, hook: func() {
		p.classifyMemo.invalidateTarget("c-emby", "p1") // the write lands mid-flight
	}}
	p = classifyPublisherFake(t, hooked, dir)

	if res := classifyOne(t, p, false); len(res.Connections) != 1 || res.Connections[0].State != ClassifyStateDetermined {
		t.Fatalf("classify = %+v, want a determined answer", res.Connections)
	}
	if _, ok := p.classifyMemo.get("a1", time.Now()); ok {
		t.Fatal("a result that raced a write was stored in the memo")
	}
}

// TestClassifyPlatformBackdrops_NoImageWriteConnectionCarriesNoPruneVerdict: the
// prune skips a connection without image write, so no slot may claim a prune.
func TestClassifyPlatformBackdrops_NoImageWriteConnectionCarriesNoPruneVerdict(t *testing.T) {
	twin, nearDup := fieldJPEG(t, 7, 2), fieldJPEG(t, 7, 1)
	mustSimilar(t, twin, nearDup, true)
	fake := &fakeBackdropClient{backdrops: [][]byte{twin, nearDup}, failAt: -1, failDeleteAt: -1}
	p := classifyPublisherFake(t, fake, localDir(t, twin))

	if c := classifyOne(t, p, false).Connections[0]; !c.PruneEnabled || !c.Slots[1].WouldPrune {
		t.Fatalf("precondition: with image write on, the near-duplicate must be a prune candidate; got %+v", c)
	}
	p.connectionService.(*fakeConnectionGetter).conns["c-emby"].Emby.FeatureImageWrite = false
	c := classifyOne(t, p, true).Connections[0]
	if c.PruneEnabled || len(c.Slots) != 2 {
		t.Fatalf("connection = %+v, want prune_enabled false and both backdrops still listed", c)
	}
	for i, slot := range c.Slots {
		if slot.WouldPrune || slot.PruneTier != "" || slot.SurvivorIndex != nil {
			t.Errorf("slot %d claims a prune verdict the prune would never act on: %+v", i, slot)
		}
	}
	a := p.artistGetter.(*classifyArtistGetter).byID["a1"]
	pruneRes, err := p.PrunePlatformBackdropsForArtist(context.Background(), a, ArtistBackdropPruneOptions{Perceptual: true, DryRun: true, Tolerance: img.DefaultDuplicateTolerance})
	if err != nil || len(pruneRes.Plan) != 0 {
		t.Fatalf("real dry-run prune = %+v, %v; want an empty plan", pruneRes.Plan, err)
	}
}

// TestClassifyPlatformBackdrops_ConnectionLoadFailureIsAnErrorRow: a connection
// that cannot be loaded is reported (no raw error text), and never memoized.
func TestClassifyPlatformBackdrops_ConnectionLoadFailureIsAnErrorRow(t *testing.T) {
	fake, dir := twinFake(t)
	p := classifyPublisherFake(t, fake, dir)
	conns := p.connectionService.(*fakeConnectionGetter)
	good := conns.conns["c-emby"]
	delete(conns.conns, "c-emby") // the lookup now fails ("no connection c-emby")

	res := classifyOne(t, p, false)
	if len(res.Connections) != 1 {
		t.Fatalf("connections = %+v, want one error row", res.Connections)
	}
	if c := res.Connections[0]; c.State != ClassifyStateError || c.Error != classifyErrorServerUnreadable || c.ConnectionID != "c-emby" || c.PlatformArtistID != "p1" || c.Slots == nil {
		t.Errorf("row = %+v, want the fixed error with ids filled and slots []", c)
	}
	if body, _ := json.Marshal(res); strings.Contains(string(body), "no connection") {
		t.Errorf("response leaks the raw lookup error: %s", body)
	}

	conns.conns["c-emby"] = good // recovers; a memoized error would hide that
	if c := classifyOne(t, p, false).Connections[0]; c.State != ClassifyStateDetermined {
		t.Fatalf("after recovery = %+v, want determined (the error must not be memoized)", c)
	}
}

// TestClassifyPlatformBackdrops_ArtistAbsentOnServerIsZeroSlots: a 404 for the
// item means no backdrops; the connection still shows.
func TestClassifyPlatformBackdrops_ArtistAbsentOnServerIsZeroSlots(t *testing.T) {
	p := classifyPublisherFake(t, statusDetailBackdropClient{status: http.StatusNotFound}, localDir(t, fieldJPEG(t, 7, 1)))
	res := classifyOne(t, p, false)
	if len(res.Connections) != 1 || res.Connections[0].State != ClassifyStateDetermined || res.Connections[0].Backdrops != 0 || len(res.Connections[0].Slots) != 0 {
		t.Fatalf("connections = %+v, want one determined connection with 0 slots", res.Connections)
	}
}

// TestClassifyPlatformBackdrops_ASharedPassSurvivesTheFirstCallerLeaving: the
// caller that started a shared pass canceling must not fail the one that joined,
// and the two callers must have shared ONE pass. Not parallel: it sets a package hook.
func TestClassifyPlatformBackdrops_ASharedPassSurvivesTheFirstCallerLeaving(t *testing.T) {
	fake, dir := twinFake(t)
	counted := &countingBackdropClient{fakeBackdropClient: fake}
	joined := make(chan struct{}, 2)
	classifyJoinedHook = func() { joined <- struct{}{} }
	t.Cleanup(func() { classifyJoinedHook = nil })
	started, proceed := make(chan struct{}), make(chan struct{})
	p := classifyPublisherFake(t, &hookingBackdropClient{backdropPruneClient: counted, hook: func() {
		close(started)
		<-proceed
	}}, dir)
	ctx1, cancel1 := context.WithCancel(context.Background())
	var err1, err2 error
	var res2 BackdropSourcesResult
	done := make(chan struct{}, 2)
	go func() {
		_, err1 = p.ClassifyPlatformBackdrops(ctx1, "a1", false)
		done <- struct{}{}
	}()
	<-started // the first caller's pass is running and parked on the server
	go func() {
		res2, err2 = p.ClassifyPlatformBackdrops(context.Background(), "a1", false)
		done <- struct{}{}
	}()
	<-joined // each caller has registered on the shared pass
	<-joined
	cancel1()
	<-done // the first caller returns on its own cancellation
	if !errors.Is(err1, context.Canceled) {
		t.Fatalf("first caller err = %v, want its own cancellation", err1)
	}
	close(proceed)
	<-done
	if err2 != nil || len(res2.Connections) != 1 || res2.Connections[0].State != ClassifyStateDetermined {
		t.Fatalf("second caller = %+v, %v; want the shared pass's determined answer", res2, err2)
	}
	if counted.detailCalls != 1 {
		t.Errorf("underlying passes = %d, want exactly 1 shared pass", counted.detailCalls)
	}
}

// TestClassifyPlatformBackdrops_WaitForAWriterEndsAtThePassDeadline: a writer
// holding the target past the pass deadline must not hold the pass (and every
// caller sharing it) past it. Not parallel: it shortens a package var.
func TestClassifyPlatformBackdrops_WaitForAWriterEndsAtThePassDeadline(t *testing.T) {
	old := classifyPassTimeout
	classifyPassTimeout = 150 * time.Millisecond
	t.Cleanup(func() { classifyPassTimeout = old })
	fake, dir := twinFake(t)
	p := classifyPublisherFake(t, fake, dir)
	unlock := p.lockPhashTargetQuiet("c-emby", "p1") // the writer
	var once sync.Once
	release := func() { once.Do(unlock) }
	t.Cleanup(release)
	time.AfterFunc(5*time.Second, release) // bounds a regression's wait; the test fails first

	start := time.Now()
	_, err := p.ClassifyPlatformBackdrops(context.Background(), "a1", false)
	if elapsed := time.Since(start); !errors.Is(err, context.DeadlineExceeded) || elapsed > 2*time.Second {
		t.Fatalf("classify = %v after %v; want the pass deadline (DeadlineExceeded) well under 2s", err, elapsed)
	}
	release()
	if c := classifyOne(t, p, false).Connections; len(c) != 1 || c[0].State != ClassifyStateDetermined {
		t.Fatalf("after the writer left: %+v, want determined (the timed-out wait must hold no lock)", c)
	}
}

// TestClassifyPlatformBackdrops_MetadataForEveryReadableSlot: phash and size
// come from the bytes the pass already holds, so every decodable slot carries
// them whether or not the perceptual tier runs (a locked artist), and one
// undecodable slot does not hide the rest. The prune's own verdicts are
// separate and are pinned by the dry-run comparison test.
func TestClassifyPlatformBackdrops_MetadataForEveryReadableSlot(t *testing.T) {
	good, other := fieldJPEG(t, 7, 1), fieldJPEG(t, 99, 2)
	garbage := []byte("not an image")
	cases := []struct {
		name    string
		locked  bool
		slots   [][]byte
		decoded []bool // which slots must carry phash, width and height
	}{
		{"locked artist", true, [][]byte{good, other}, []bool{true, true}},
		{"locked, single slot", true, [][]byte{good}, []bool{true}},
		{"undecodable slot first", false, [][]byte{garbage, other}, []bool{false, true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeBackdropClient{backdrops: tc.slots, failAt: -1, failDeleteAt: -1}
			p := classifyPublisherFake(t, fake, localDir(t, good))
			p.artistGetter.(*classifyArtistGetter).byID["a1"].Locked = tc.locked
			conn := classifyOne(t, p, false).Connections[0]
			if len(conn.Slots) != len(tc.slots) {
				t.Fatalf("slots = %d, want %d", len(conn.Slots), len(tc.slots))
			}
			for i, want := range tc.decoded {
				s := conn.Slots[i]
				if got := s.PHash != nil && s.Width != nil && s.Height != nil; got != want {
					t.Errorf("slot %d carries metadata = %v, want %v (%+v)", i, got, want, s)
				}
			}
		})
	}
}

// TestLockPhashTargetQuietCtx_ExpiredContextTakesNoLock: an expired ctx must
// fail even when the target is free (TryLock succeeds at once), and the lock
// must be left free for the next writer.
func TestLockPhashTargetQuietCtx_ExpiredContextTakesNoLock(t *testing.T) {
	p := classifyPublisherFake(t, &fakeBackdropClient{failAt: -1, failDeleteAt: -1}, t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	unlock, err := p.lockPhashTargetQuietCtx(ctx, "c-emby", "p1")
	if !errors.Is(err, context.Canceled) || unlock != nil {
		t.Fatalf("lock on an expired ctx = (unlock set: %v, %v); want the ctx error and no lock", unlock != nil, err)
	}
	got := make(chan struct{})
	go func() {
		p.lockPhashTargetQuiet("c-emby", "p1")()
		close(got)
	}()
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("the lock was left held after the ctx error")
	}
}

// TestClassifyPlatformBackdrops_UnknownArtistAndNoConnections: unknown artist is
// ErrNotFound (the 404); no mapping is an empty, non-nil list.
func TestClassifyPlatformBackdrops_UnknownArtistAndNoConnections(t *testing.T) {
	p := classifyPublisherFake(t, &fakeBackdropClient{failAt: -1, failDeleteAt: -1}, t.TempDir())
	if _, err := p.ClassifyPlatformBackdrops(context.Background(), "nope", false); !errors.Is(err, artist.ErrNotFound) {
		t.Fatalf("err = %v, want artist.ErrNotFound", err)
	}
	p.artistService.(*fakePlatformLister).ids = nil
	if res := classifyOne(t, p, false); res.Connections == nil || len(res.Connections) != 0 {
		t.Fatalf("connections = %#v, want a non-nil empty list", res.Connections)
	}
}

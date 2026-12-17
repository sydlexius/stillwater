package rule

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/sydlexius/stillwater/internal/artist"
	"github.com/sydlexius/stillwater/internal/connection"
	"github.com/sydlexius/stillwater/internal/connection/emby"
	"github.com/sydlexius/stillwater/internal/encryption"
	img "github.com/sydlexius/stillwater/internal/image"
	"github.com/sydlexius/stillwater/internal/publish"
	"github.com/sydlexius/stillwater/internal/publish/publishtest"
)

// sha256Hex is the digest the API reports as content_sha256.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// remediateA runs the back-out for art-a, the polluted artist.
func remediateA(t *testing.T, p *Pipeline, opts PHashRemediateOpts) PHashRemediateResult {
	t.Helper()
	res, err := p.RemediatePHashMismatches(context.Background(), PHashMismatchScope{ArtistID: "art-a"}, opts)
	if err != nil {
		t.Fatalf("remediate: %v", err)
	}
	return res
}

// previewSHA returns the content_sha256 a dry run reports for its one removable
// slot, which is exactly what the UI sends back as `expect`.
func previewSHA(t *testing.T, p *Pipeline) string {
	t.Helper()
	res := remediateA(t, p, PHashRemediateOpts{DryRun: true})
	if len(res.Outcomes) != 1 || res.Outcomes[0].Action != "would-remove" {
		t.Fatalf("preview found nothing to remove: %+v", res.Outcomes)
	}
	return res.Outcomes[0].ContentSHA256
}

// TestSlotPreviewed pins the allow-list predicate: membership is the only way
// through a non-nil set, and nil (no `expect` sent) is the one and only "no
// constraint" state.
func TestSlotPreviewed(t *testing.T) {
	set := map[string]struct{}{"aa": {}, "bb": {}}
	tests := []struct {
		name   string
		expect map[string]struct{}
		sha    string
		want   bool
	}{
		{"nil set means no constraint", nil, "cc", true},
		{"member is admitted", set, "aa", true},
		{"value outside the set is refused", set, "cc", false},
		{"zero value (unreadable slot) is refused", set, "", false},
		{"empty set admits nothing", map[string]struct{}{}, "aa", false},
		{"empty set refuses the zero value too", map[string]struct{}{}, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := slotPreviewed(tc.expect, tc.sha); got != tc.want {
				t.Errorf("slotPreviewed(%v, %q) = %v, want %v", tc.expect, tc.sha, got, tc.want)
			}
		})
	}
}

// TestRemediatePHashMismatches_ContentSHA256 proves the reported digest is the
// sha256 of the file, both for a slot that passes re-verification and for one
// that is skipped because its bytes changed.
func TestRemediatePHashMismatches_ContentSHA256(t *testing.T) {
	p, db := newPHashRepairPipeline(t)
	dirA := seedPollutedLibrary(t, db)
	flagged := filepath.Join(dirA, "fanart2.jpg")

	onDisk, err := os.ReadFile(flagged)
	if err != nil {
		t.Fatal(err)
	}
	if got := previewSHA(t, p); got != sha256Hex(onDisk) {
		t.Errorf("content_sha256 = %s, want sha256 of the file %s", got, sha256Hex(onDisk))
	}

	other := pollutionJPEG(t, 3)
	if err := os.WriteFile(flagged, other, 0o644); err != nil {
		t.Fatal(err)
	}
	res := remediateA(t, p, PHashRemediateOpts{DryRun: true})
	if len(res.Outcomes) != 1 || res.Outcomes[0].Action != "skipped" || res.Outcomes[0].ContentSHA256 != sha256Hex(other) {
		t.Errorf("skipped slot must report the digest of the bytes found: %+v", res.Outcomes)
	}
}

// TestRemediatePHashMismatches_ExpectAllowList is the preview-to-commit bind:
// the commit removes only the bytes the operator approved, even when the
// library moved between the two calls.
func TestRemediatePHashMismatches_ExpectAllowList(t *testing.T) {
	tests := []struct {
		name string
		// mutate changes the library AFTER the preview and BEFORE the commit.
		mutate      func(t *testing.T, db *sql.DB, dirA string)
		emptySet    bool // send an empty allow-list instead of the previewed digest
		wantRemoved int
		wantSkipped int
		wantOnDisk  []int // pollution variants left in A's folder
	}{
		{name: "previewed slot is removed", wantRemoved: 1, wantOnDisk: []int{0, 2}},
		{
			// Same ordinal, new bytes that still pass the perceptual re-verify
			// (trailing bytes after the JPEG end marker). Only the content
			// allow-list can tell them from what the operator saw.
			name: "slot swapped after preview is skipped and kept",
			mutate: func(t *testing.T, _ *sql.DB, dirA string) {
				swapped := append(pollutionJPEG(t, 1), 0x00, 0x01, 0x02)
				if err := os.WriteFile(filepath.Join(dirA, "fanart2.jpg"), swapped, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantSkipped: 1, wantOnDisk: []int{0, 1, 2},
		},
		{
			// A gains v3 and B gains a copy of it: a second collision the
			// operator never previewed.
			name: "suspect that appeared after preview is skipped and kept",
			mutate: func(t *testing.T, db *sql.DB, dirA string) {
				seedHashedImage(t, db, "art-a", "fanart", 3, writePollutionFanart(t, dirA, "fanart4.jpg", 3))
				var dirB string
				if err := db.QueryRow(`SELECT path FROM artists WHERE id = 'art-b'`).Scan(&dirB); err != nil {
					t.Fatal(err)
				}
				seedHashedImage(t, db, "art-b", "fanart", 1, writePollutionFanart(t, dirB, "fanart2.jpg", 3))
			},
			wantRemoved: 1, wantSkipped: 1, wantOnDisk: []int{0, 2, 3},
		},
		{name: "empty allow-list admits nothing", emptySet: true, wantSkipped: 1, wantOnDisk: []int{0, 1, 2}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, db := newPHashRepairPipeline(t)
			dirA := seedPollutedLibrary(t, db)
			expect := map[string]struct{}{previewSHA(t, p): {}}
			if tc.emptySet {
				expect = map[string]struct{}{}
			}
			if tc.mutate != nil {
				tc.mutate(t, db, dirA)
			}
			res := remediateA(t, p, PHashRemediateOpts{ExpectSHA256: expect})
			if res.SlotsRemoved != tc.wantRemoved || res.Quarantined != tc.wantRemoved || res.SlotsSkipped != tc.wantSkipped {
				t.Errorf("removed/quarantined/skipped = %d/%d/%d, want %d/%d/%d",
					res.SlotsRemoved, res.Quarantined, res.SlotsSkipped, tc.wantRemoved, tc.wantRemoved, tc.wantSkipped)
			}
			for _, o := range res.Outcomes {
				if o.Action == "skipped" && o.Reason != "not_previewed" {
					t.Errorf("skip reason = %q, want not_previewed: %+v", o.Reason, o)
				}
			}
			got := map[int]bool{}
			for _, path := range discoverForTest(t, dirA) {
				got[fanartVariantAt(t, dirA, filepath.Base(path), []int{0, 1, 2, 3})] = true
			}
			if len(got) != len(tc.wantOnDisk) {
				t.Fatalf("pictures on disk = %v, want %v", got, tc.wantOnDisk)
			}
			for _, v := range tc.wantOnDisk {
				if !got[v] {
					t.Errorf("pictures on disk = %v, want %v", got, tc.wantOnDisk)
				}
			}
		})
	}
}

// TestRemediatePHashMismatches_ExpectRequiresSingleArtist: the pipeline refuses
// an allow-list without a single artist scope, even if the handler is bypassed.
func TestRemediatePHashMismatches_ExpectRequiresSingleArtist(t *testing.T) {
	p, db := newPHashRepairPipeline(t)
	seedPollutedLibrary(t, db)
	_, err := p.RemediatePHashMismatches(context.Background(), PHashMismatchScope{},
		PHashRemediateOpts{AllArtists: true, ExpectSHA256: map[string]struct{}{"aa": {}}})
	if err == nil || !strings.Contains(err.Error(), "expect") {
		t.Fatalf("expect with all-artists scope must be refused, got %v", err)
	}
}

// TestPHashRepair_ReportsPlatformOutcome drives a back-out and its restore
// against an Emby-behaving publishtest.Peer that mirrors artist A's three
// backdrops, and checks the reported counters against the peer's STATE.
func TestPHashRepair_ReportsPlatformOutcome(t *testing.T) {
	tests := []struct {
		name         string
		status       string // connection status; empty means "ok"
		deleteFaults int
		uploadFaults int // faults on the unindexed POST the restore sends
		alreadyBack  bool
		wantDeleted  int
		wantRestored int
		wantPresent  int
		wantDelFail  bool
		wantUpFail   bool
		afterRemove  []int // peer variants, in order
		afterRestore []int
	}{
		{name: "healthy peer", wantDeleted: 1, wantRestored: 1, afterRemove: []int{0, 2}, afterRestore: []int{0, 2, 1}},
		{name: "picture already back on the peer", alreadyBack: true, wantDeleted: 1, wantPresent: 1,
			afterRemove: []int{0, 2}, afterRestore: []int{0, 2, 1}},
		// The polluted picture stays ON the peer, so the result must not read
		// as a clean back-out. Nothing was deleted, so restore has no target.
		{name: "delete fault", deleteFaults: 5, wantDelFail: true, afterRemove: []int{0, 1, 2}, afterRestore: []int{0, 1, 2}},
		{name: "unhealthy connection", status: "error", wantDelFail: true, afterRemove: []int{0, 1, 2}, afterRestore: []int{0, 1, 2}},
		// The local restore succeeds but the peer is still missing the picture.
		{name: "upload fault", uploadFaults: 5, wantDeleted: 1, wantUpFail: true, afterRemove: []int{0, 2}, afterRestore: []int{0, 2}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			rig := newPlatformRig(t, "", cmp.Or(tc.status, "ok"))
			p, peer, conn := rig.p, rig.peer, rig.conn
			// peerHolds reads the peer's STATE, not its request log.
			peerHolds := func(want []int) {
				t.Helper()
				got, _ := peer.State()
				if len(got) != len(want) {
					t.Fatalf("peer holds %d backdrops, want %d", len(got), len(want))
				}
				for i, v := range want {
					if !bytes.Equal(got[i], pollutionJPEG(t, v)) {
						t.Errorf("peer slot %d does not hold variant %d", i, v)
					}
				}
			}
			// A failure must name the connection it happened on.
			checkFailures := func(got []PHashPlatformFailure, want bool) {
				t.Helper()
				if (len(got) > 0) != want || (want && got[0].ConnectionID != conn.ID) {
					t.Errorf("platform_failures = %+v, want failure=%v on %s", got, want, conn.ID)
				}
			}

			peer.InjectFault(http.MethodDelete, publishtest.AnyIndex, tc.deleteFaults)
			rem := remediateA(t, p, PHashRemediateOpts{})
			if rem.SlotsRemoved != 1 || rem.PlatformDeleted != tc.wantDeleted {
				t.Errorf("slots_removed=%d platform_deleted=%d, want 1 and %d", rem.SlotsRemoved, rem.PlatformDeleted, tc.wantDeleted)
			}
			checkFailures(rem.PlatformFailures, tc.wantDelFail)
			peerHolds(tc.afterRemove)

			if tc.alreadyBack {
				client := emby.New(rig.conn.URL, "k", "u1", testLogger())
				if err := client.UploadImage(ctx, "plat-a", "fanart", pollutionJPEG(t, 1), "image/jpeg"); err != nil {
					t.Fatal(err)
				}
			}
			peer.InjectFault(http.MethodPost, publishtest.AppendIndex, tc.uploadFaults)
			res, err := p.RestorePHashQuarantine(ctx, "art-a", rem.OpID)
			if err != nil {
				t.Fatal(err)
			}
			if res.Restored != 1 || res.PlatformRestored != tc.wantRestored || res.PlatformAlreadyPresent != tc.wantPresent {
				t.Errorf("restored=%d platform_restored=%d platform_already_present=%d, want 1, %d, %d",
					res.Restored, res.PlatformRestored, res.PlatformAlreadyPresent, tc.wantRestored, tc.wantPresent)
			}
			checkFailures(res.PlatformFailures, tc.wantUpFail)
			peerHolds(tc.afterRestore)
		})
	}
}

// faultFront makes a Peer's deletes/uploads fail with a chosen body, clearably.
type faultFront struct {
	peer       http.Handler
	failDelete atomic.Bool
	failPost   atomic.Bool
	body       string
	// onDelete, when set, runs before each DELETE is served.
	onDelete atomic.Pointer[func()]
	// failReadsAfterDelete makes every backdrop GET fail once a DELETE has been
	// served, so only the re-read that verifies a delete breaks.
	failReadsAfterDelete atomic.Bool
	deleted              atomic.Bool
}

func (f *faultFront) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if (r.Method == http.MethodDelete && f.failDelete.Load()) || (r.Method == http.MethodPost && f.failPost.Load()) {
		http.Error(w, f.body, http.StatusInternalServerError)
		return
	}
	if r.Method == http.MethodDelete {
		if fn := f.onDelete.Load(); fn != nil {
			(*fn)()
		}
		f.deleted.Store(true)
	}
	if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/Images/Backdrop") && f.failReadsAfterDelete.Load() && f.deleted.Load() {
		http.Error(w, f.body, http.StatusInternalServerError)
		return
	}
	f.peer.ServeHTTP(w, r)
}

type platformRig struct {
	p     *Pipeline
	peer  *publishtest.Peer
	front *faultFront
	conn  *connection.Connection
	dirA  string
}

func newPlatformRig(t *testing.T, failBody, status string) *platformRig {
	t.Helper()
	return newPlatformRigWith(t, failBody, status, seedPollutedLibrary, 0, 1, 2)
}

// newPlatformRigWith builds the rig over a chosen library; the peer holds one
// backdrop per variant, in order.
func newPlatformRigWith(t *testing.T, failBody, status string, seed func(*testing.T, *sql.DB) string, variants ...int) *platformRig {
	t.Helper()
	e, db := newDupTestEngine(t)
	svc := artist.NewService(db)
	enc, _, err := encryption.NewEncryptor("")
	if err != nil {
		t.Fatal(err)
	}
	connSvc := connection.NewService(db, enc)
	pub := publish.New(publish.Deps{ArtistService: svc, ConnectionService: connSvc, Logger: testLogger()})
	dirA := seed(t, db)
	var seedData [][]byte
	for _, v := range variants {
		seedData = append(seedData, pollutionJPEG(t, v))
	}
	peer := publishtest.NewPeer(connection.TypeEmby, seedData)
	front := &faultFront{peer: peer, body: failBody}
	srv := httptest.NewServer(front)
	t.Cleanup(srv.Close)
	conn := &connection.Connection{Name: "peer", Type: connection.TypeEmby, URL: srv.URL, APIKey: "k", Enabled: true, Status: status,
		Emby: &connection.EmbyConfig{PlatformUserID: "u1", FeatureImageWrite: true}}
	if err := connSvc.Create(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	if err := svc.SetPlatformID(t.Context(), "art-a", conn.ID, "plat-a"); err != nil {
		t.Fatal(err)
	}
	return &platformRig{p: NewPipeline(e, svc, nil, nil, pub, testLogger()), peer: peer, front: front, conn: conn, dirA: dirA}
}

func (r *platformRig) restoreFailures(t *testing.T, op string) []PHashPlatformFailure {
	t.Helper()
	res, err := r.p.RestorePHashQuarantine(context.Background(), "art-a", op)
	if err != nil {
		t.Fatal(err)
	}
	return res.PlatformFailures
}

// TestPHashRepair_PlatformErrorsNeverEchoPeerText has the peer echo a token in
// both header shapes (JSON and Authorization: Bearer) in its error body, for the
// delete AND the restore, and requires that neither the secret nor the raw body
// appears anywhere in the marshaled result: the message is a fixed constant.
func TestPHashRepair_PlatformErrorsNeverEchoPeerText(t *testing.T) {
	const body = `{"X-Emby-Token":"SECRET"} Authorization: Bearer SECRET api_key=SECRET`
	for _, phase := range []string{"remediate", "restore"} {
		t.Run(phase, func(t *testing.T) {
			rig := newPlatformRig(t, body, "ok")
			rig.front.failDelete.Store(phase == "remediate")
			rem := remediateA(t, rig.p, PHashRemediateOpts{})
			var res any = rem
			got, want := rem.PlatformFailures, publish.MsgDeleteFailed
			if phase == "restore" {
				rig.front.failPost.Store(true)
				rr, err := rig.p.RestorePHashQuarantine(context.Background(), "art-a", rem.OpID)
				if err != nil {
					t.Fatal(err)
				}
				res, got, want = rr, rr.PlatformFailures, publish.MsgUploadFailed
			}
			raw, err := json.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), "SECRET") || strings.Contains(string(raw), "api_key") {
				t.Errorf("peer text leaked into the result: %s", raw)
			}
			if len(got) != 1 || got[0].ConnectionID != rig.conn.ID || got[0].Error != want {
				t.Errorf("platform_failures = %+v, want one on %s with the fixed message %q", got, rig.conn.ID, want)
			}
		})
	}
}

// TestPHashRepair_PlatformPassErrorIsOneUnattributedFailure: a pass that errors
// before reaching any connection yields one failure with an empty connection_id.
func TestPHashRepair_PlatformPassErrorIsOneUnattributedFailure(t *testing.T) {
	for _, phase := range []string{"remediate", "restore"} {
		t.Run(phase, func(t *testing.T) {
			rig := newPlatformRig(t, "", "ok")
			unwired := publish.New(publish.Deps{ArtistService: rig.p.artistService, Logger: testLogger()})
			if phase == "remediate" {
				rig.p.publisher = unwired
			}
			rem := remediateA(t, rig.p, PHashRemediateOpts{}) // on restore: records the target
			got := rem.PlatformFailures
			if phase == "restore" {
				rig.p.publisher = unwired
				got = rig.restoreFailures(t, rem.OpID)
			}
			want := map[string]string{"remediate": msgRemediatePassFailed, "restore": msgRestorePassFailed}[phase]
			if len(got) != 1 || got[0].ConnectionID != "" || got[0].Error != want || got[0].ArtistID != "art-a" || got[0].FileName == "" {
				t.Errorf("platform_failures = %+v, want exactly one attributed to the backdrop, no connection_id, fixed message %q", got, want)
			}
		})
	}
}

// TestPHashRestore_PlatformFailureKeepsEntryThenRetries: a failed re-upload keeps
// the entry; a re-run after the fault clears re-uploads, then consumes it.
func TestPHashRestore_PlatformFailureKeepsEntryThenRetries(t *testing.T) {
	rig := newPlatformRig(t, "upload refused", "ok")
	rem := remediateA(t, rig.p, PHashRemediateOpts{})
	state := func() (entries, peerSlots int) {
		m, err := img.ReadRepairManifest(context.Background(), rig.dirA, rem.OpID)
		if err != nil {
			t.Fatal(err)
		}
		if m != nil {
			entries = len(m.Entries)
		}
		d, _ := rig.peer.State()
		return entries, len(d)
	}
	rig.front.failPost.Store(true)
	if f := rig.restoreFailures(t, rem.OpID); len(f) != 1 {
		t.Fatalf("failed upload: platform_failures = %+v, want 1", f)
	}
	if e, n := state(); e != 1 || n != 2 {
		t.Fatalf("after failed upload: entries=%d peer=%d, want 1 and 2", e, n)
	}
	rig.front.failPost.Store(false)
	res, err := rig.p.RestorePHashQuarantine(context.Background(), "art-a", rem.OpID)
	if err != nil {
		t.Fatal(err)
	}
	if e, n := state(); res.AlreadyPresent != 1 || res.PlatformRestored != 1 || e != 0 || n != 3 {
		t.Errorf("retry: already_present=%d platform_restored=%d entries=%d peer=%d, want 1, 1, 0, 3",
			res.AlreadyPresent, res.PlatformRestored, e, n)
	}
}

// seedTwoPollutedLibrary: artist A holds variants 0..3 at slots 0..3, and slots
// 1 and 3 are pollution (artist B holds the same pictures). Returns A's dir.
func seedTwoPollutedLibrary(t *testing.T, db *sql.DB) string {
	t.Helper()
	dirA, dirB := t.TempDir(), t.TempDir()
	seedRepairArtist(t, db, "art-a", "Artist A", dirA)
	seedRepairArtist(t, db, "art-b", "Artist B", dirB)
	for slot, name := range []string{"fanart.jpg", "fanart2.jpg", "fanart3.jpg", "fanart4.jpg"} {
		seedHashedImage(t, db, "art-a", "fanart", slot, writePollutionFanart(t, dirA, name, slot))
	}
	seedHashedImage(t, db, "art-b", "fanart", 0, writePollutionFanart(t, dirB, "fanart.jpg", 1))
	seedHashedImage(t, db, "art-b", "fanart", 1, writePollutionFanart(t, dirB, "fanart2.jpg", 3))
	return dirA
}

// writeAt overwrites the file at path, the way a concurrent writer would.
func writeAt(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Errorf("writing %s: %v", path, err)
	}
}

// fileHolds fails the test unless dir/name holds exactly the pollutionJPEG variant.
func fileHolds(t *testing.T, dir, name string, variant int) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || !bytes.Equal(got, pollutionJPEG(t, variant)) {
		t.Errorf("%s does not hold variant %d (err=%v)", name, variant, err)
	}
}

// TestRemediatePHashMismatches_SwappedSlotSurvivesAndOthersAreRemoved swaps one
// confirmed slot's file after it was quarantined and before it is staged. The
// swapped file must survive with its new bytes, reported skipped content_changed,
// while the unswapped slot in the same run is still removed. The approved bytes
// stay quarantined for both.
func TestRemediatePHashMismatches_SwappedSlotSurvivesAndOthersAreRemoved(t *testing.T) {
	p, db := newPHashRepairPipeline(t)
	dirA := seedTwoPollutedLibrary(t, db)
	p.stageHook = func(point, path string) {
		if point == "before_rename" && filepath.Base(path) == "fanart2.jpg" {
			writeAt(t, path, pollutionJPEG(t, 9))
		}
	}
	res := remediateA(t, p, PHashRemediateOpts{})
	if res.SlotsRemoved != 1 || res.SlotsSkipped != 1 || res.Failures != 0 {
		t.Fatalf("removed=%d skipped=%d failures=%d, want 1, 1, 0", res.SlotsRemoved, res.SlotsSkipped, res.Failures)
	}
	got := map[int]string{}
	for _, o := range res.Outcomes {
		got[o.SlotIndex] = o.Action + "/" + o.Reason
	}
	if got[1] != "skipped/content_changed" || got[3] != "removed/" {
		t.Errorf("outcomes by slot = %v, want slot 1 skipped/content_changed and slot 3 removed", got)
	}
	// Survivors keep their order: v0, the swapped file, v2.
	fileHolds(t, dirA, "fanart.jpg", 0)
	fileHolds(t, dirA, "fanart2.jpg", 9)
	fileHolds(t, dirA, "fanart3.jpg", 2)
	if _, err := os.Stat(filepath.Join(dirA, "fanart4.jpg")); !os.IsNotExist(err) {
		t.Errorf("slot 3 must be gone: %v", err)
	}
	if m, err := img.ReadRepairManifest(context.Background(), dirA, res.OpID); err != nil || m == nil || len(m.Entries) != 2 {
		t.Errorf("both approved copies must stay quarantined: %+v, %v", m, err)
	}
}

// TestRemediatePHashMismatches_UnreadableTombIsReadFailedNotContentChanged
// makes the staged tomb unreadable. Nothing was read, so reporting
// content_changed would claim something unknown: the slot is put back and
// skipped with its own reason, and the other slot is still removed.
func TestRemediatePHashMismatches_UnreadableTombIsReadFailedNotContentChanged(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads mode-000 files; the unreadable-tomb fixture cannot be built")
	}
	p, db := newPHashRepairPipeline(t)
	dirA := seedTwoPollutedLibrary(t, db)
	p.stageHook = func(point, path string) {
		if point == "after_rename" && filepath.Base(path) == "fanart2.jpg" {
			tomb := path + phashTombSuffix
			if err := os.Chmod(tomb, 0o000); err != nil {
				t.Errorf("chmod tomb: %v", err)
			}
			if _, err := os.ReadFile(tomb); err == nil {
				t.Errorf("precondition: the tomb must be unreadable")
			}
		}
	}
	res := remediateA(t, p, PHashRemediateOpts{})
	got := map[int]string{}
	for _, o := range res.Outcomes {
		got[o.SlotIndex] = o.Action + "/" + o.Reason
	}
	if got[1] != "skipped/read_failed" || got[3] != "removed/" || res.SlotsRemoved != 1 || res.SlotsSkipped != 1 {
		t.Errorf("outcomes by slot = %v removed=%d skipped=%d, want slot 1 skipped/read_failed and slot 3 removed",
			got, res.SlotsRemoved, res.SlotsSkipped)
	}
	// The tomb went back to the original path (it is the same file, still mode 000).
	if err := os.Chmod(filepath.Join(dirA, "fanart2.jpg"), 0o644); err != nil {
		t.Fatalf("the slot must be back at its original path: %v", err)
	}
	fileHolds(t, dirA, "fanart.jpg", 0)
	fileHolds(t, dirA, "fanart2.jpg", 1)
	fileHolds(t, dirA, "fanart3.jpg", 2)
}

// TestRemediatePHashMismatches_CanceledTombReadAbortsAndPutsTheTombBack cancels
// the context right after the first slot is staged. A cancellation is about the
// whole run, not that slot: the tomb must be put back, the run must abort
// without removing the next slot, and no slot may be reported content_changed.
func TestRemediatePHashMismatches_CanceledTombReadAbortsAndPutsTheTombBack(t *testing.T) {
	p, db := newPHashRepairPipeline(t)
	dirA := seedTwoPollutedLibrary(t, db)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	p.stageHook = func(point, path string) {
		if point == "after_rename" && filepath.Base(path) == "fanart2.jpg" {
			cancel()
		}
	}
	res, err := p.RemediatePHashMismatches(ctx, PHashMismatchScope{ArtistID: "art-a"}, PHashRemediateOpts{})
	if err == nil && res.Failures == 0 {
		t.Errorf("a canceled run must report an error or a failure; got %+v", res)
	}
	for _, o := range res.Outcomes {
		if o.Reason == "content_changed" {
			t.Errorf("a canceled read is not a content change: %+v", o)
		}
	}
	if res.SlotsRemoved != 0 {
		t.Errorf("slots_removed = %d, want 0", res.SlotsRemoved)
	}
	for slot, name := range []string{"fanart.jpg", "fanart2.jpg", "fanart3.jpg", "fanart4.jpg"} {
		fileHolds(t, dirA, name, slot)
	}
}

// TestRemediatePHashMismatches_SwappedSlotOnOccupiedPathRollsBack makes a third
// writer take the swapped slot's path right after it was staged, so the tomb
// cannot be put back. The artist rolls back, nothing is overwritten, and the
// tomb is left holding the swapped bytes.
func TestRemediatePHashMismatches_SwappedSlotOnOccupiedPathRollsBack(t *testing.T) {
	p, db := newPHashRepairPipeline(t)
	dirA := seedTwoPollutedLibrary(t, db)
	p.stageHook = func(point, path string) {
		switch {
		case filepath.Base(path) != "fanart2.jpg":
		case point == "before_rename":
			writeAt(t, path, pollutionJPEG(t, 9))
		case point == "after_rename":
			writeAt(t, path, pollutionJPEG(t, 8))
		}
	}
	res := remediateA(t, p, PHashRemediateOpts{})
	if res.Failures != 1 || res.SlotsRemoved != 0 {
		t.Fatalf("failures=%d removed=%d, want 1 and 0", res.Failures, res.SlotsRemoved)
	}
	fileHolds(t, dirA, "fanart.jpg", 0)
	fileHolds(t, dirA, "fanart2.jpg", 8) // the occupant was not overwritten
	fileHolds(t, dirA, "fanart2.jpg"+phashTombSuffix, 9)
	fileHolds(t, dirA, "fanart3.jpg", 2)
	fileHolds(t, dirA, "fanart4.jpg", 3)
}

// TestRemediatePHashMismatches_AllSlotsChangedRemovesNothing swaps the only
// confirmed slot: nothing is removed, renumbered or deleted on the platform.
func TestRemediatePHashMismatches_AllSlotsChangedRemovesNothing(t *testing.T) {
	rig := newPlatformRig(t, "", "ok")
	rig.p.stageHook = func(point, path string) {
		if point == "before_rename" {
			writeAt(t, path, pollutionJPEG(t, 9))
		}
	}
	res := remediateA(t, rig.p, PHashRemediateOpts{})
	if res.SlotsRemoved != 0 || res.SlotsSkipped != 1 || res.PlatformDeleted != 0 || len(res.PlatformFailures) != 0 {
		t.Errorf("removed=%d skipped=%d platform_deleted=%d failures=%v, want 0, 1, 0, none",
			res.SlotsRemoved, res.SlotsSkipped, res.PlatformDeleted, res.PlatformFailures)
	}
	if n := len(rig.peer.Requests()); n != 0 {
		t.Errorf("the platform must not be contacted, saw %d requests", n)
	}
	fileHolds(t, rig.dirA, "fanart2.jpg", 9)
	fileHolds(t, rig.dirA, "fanart3.jpg", 2)
}

// TestRemediatePHashMismatches_ChangedBeforeQuarantineIsSkipped swaps the file
// between re-verification and the quarantine copy: QuarantineImageVerified
// refuses, the slot is skipped content_changed, and nothing is stored or removed.
func TestRemediatePHashMismatches_ChangedBeforeQuarantineIsSkipped(t *testing.T) {
	p, db := newPHashRepairPipeline(t)
	dirA := seedPollutedLibrary(t, db)
	p.stageHook = func(point, path string) {
		if point == "before_quarantine" {
			writeAt(t, path, pollutionJPEG(t, 9))
		}
	}
	res := remediateA(t, p, PHashRemediateOpts{})
	if res.SlotsSkipped != 1 || res.Quarantined != 0 || res.SlotsRemoved != 0 || res.Failures != 0 {
		t.Fatalf("skipped=%d quarantined=%d removed=%d failures=%d, want 1, 0, 0, 0",
			res.SlotsSkipped, res.Quarantined, res.SlotsRemoved, res.Failures)
	}
	if len(res.Outcomes) != 1 || res.Outcomes[0].Action != "skipped" || res.Outcomes[0].Reason != "content_changed" {
		t.Errorf("outcomes = %+v, want one skipped/content_changed", res.Outcomes)
	}
	fileHolds(t, dirA, "fanart2.jpg", 9)
	if m, err := img.ReadRepairManifest(context.Background(), dirA, res.OpID); err != nil || (m != nil && len(m.Entries) != 0) {
		t.Errorf("a refused quarantine must store nothing: %+v, %v", m, err)
	}
}

// TestPHashRepair_UnsavedRestoreTargetIsReported breaks the manifest while the
// platform delete runs. The picture really left the server, so the delete
// counts, but the response must carry a distinct failure saying a restore will
// not put it back there.
func TestPHashRepair_UnsavedRestoreTargetIsReported(t *testing.T) {
	rig := newPlatformRig(t, "", "ok")
	breakManifest := func() {
		paths, err := filepath.Glob(filepath.Join(rig.dirA, img.RepairDirName, "*", "manifest.json"))
		if err != nil || len(paths) != 1 {
			t.Errorf("manifest glob = %v, %v", paths, err)
			return
		}
		if err := os.Remove(paths[0]); err != nil {
			t.Error(err)
		}
		if err := os.Mkdir(paths[0], 0o755); err != nil { // unreadable and unwritable as a manifest
			t.Error(err)
		}
	}
	rig.front.onDelete.Store(&breakManifest)
	rem := remediateA(t, rig.p, PHashRemediateOpts{})
	want := PHashPlatformFailure{ArtistID: "art-a", FileName: "fanart2.jpg", ConnectionID: rig.conn.ID, Error: msgTargetsNotRecorded}
	if rem.PlatformDeleted != 1 || len(rem.PlatformFailures) != 1 || rem.PlatformFailures[0] != want {
		t.Errorf("platform_deleted=%d failures=%+v, want 1 and [%+v]", rem.PlatformDeleted, rem.PlatformFailures, want)
	}
}

// TestPHashRepair_FailuresNameTheirBackdrop backs out two backdrops against a
// server that fails every call: each phase reports one item per backdrop and
// connection, each naming the artist and file, none deduplicated.
func TestPHashRepair_FailuresNameTheirBackdrop(t *testing.T) {
	wantFiles := []string{"fanart2.jpg", "fanart4.jpg"}
	check := func(t *testing.T, got []PHashPlatformFailure, rig *platformRig) {
		t.Helper()
		var files []string
		for _, f := range got {
			if f.ArtistID != "art-a" || f.ConnectionID != rig.conn.ID || f.Error == "" {
				t.Errorf("unattributed failure %+v", f)
			}
			files = append(files, f.FileName)
		}
		slices.Sort(files)
		if !slices.Equal(files, wantFiles) {
			t.Errorf("failure files = %v, want %v", files, wantFiles)
		}
	}
	t.Run("remediate", func(t *testing.T) {
		rig := newPlatformRigWith(t, "", "ok", seedTwoPollutedLibrary, 0, 1, 2, 3)
		rig.peer.InjectFault(http.MethodDelete, publishtest.AnyIndex, 100)
		check(t, remediateA(t, rig.p, PHashRemediateOpts{}).PlatformFailures, rig)
	})
	t.Run("restore", func(t *testing.T) {
		rig := newPlatformRigWith(t, "", "ok", seedTwoPollutedLibrary, 0, 1, 2, 3)
		rem := remediateA(t, rig.p, PHashRemediateOpts{})
		rig.front.failPost.Store(true)
		check(t, rig.restoreFailures(t, rem.OpID), rig)
	})
}

// TestPHashRepair_PlatformDeleteCountsOnlyConfirmedRemovals: the count is the
// matches the re-read no longer shows, not accepted DELETE calls, while the
// restore target is recorded whenever a DELETE was accepted.
func TestPHashRepair_PlatformDeleteCountsOnlyConfirmedRemovals(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(rig *platformRig)
		wantDeleted int
		wantMessage string
	}{
		{"server ignores the delete", func(r *platformRig) { r.peer.IgnoreDeletes(1) }, 0, publish.MsgDeleteIgnored},
		{"partial removal then an error", func(r *platformRig) {
			r.peer.OperatorAdd(pollutionJPEG(t, 1)) // two matches: slots 1 and 3
			r.peer.InjectFault(http.MethodDelete, 1, 1)
		}, 1, publish.MsgDeleteFailed},
		{"re-read fails", func(r *platformRig) { r.front.failReadsAfterDelete.Store(true) }, 0, publish.MsgDeleteUnverified},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rig := newPlatformRig(t, "", "ok")
			tc.setup(rig)
			rem := remediateA(t, rig.p, PHashRemediateOpts{})
			if rem.PlatformDeleted != tc.wantDeleted || len(rem.PlatformFailures) != 1 || rem.PlatformFailures[0].Error != tc.wantMessage {
				t.Errorf("platform_deleted=%d failures=%+v, want %d and one %q", rem.PlatformDeleted, rem.PlatformFailures, tc.wantDeleted, tc.wantMessage)
			}
			m, err := img.ReadRepairManifest(context.Background(), rig.dirA, rem.OpID)
			if err != nil || m == nil || len(m.Entries) != 1 || len(m.Entries[0].PlatformTargets) != 1 {
				t.Errorf("the restore target must be recorded once a delete was accepted: %+v, %v", m, err)
			}
		})
	}
}

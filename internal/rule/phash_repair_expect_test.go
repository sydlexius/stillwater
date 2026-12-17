package rule

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// TestScrubPlatformError: credentials in a URL never reach the API client, and
// the message is length-bounded.
func TestScrubPlatformError(t *testing.T) {
	got := scrubPlatformError(`Get "http://emby.local/Items?api_key=SUPERSECRET&x=1": connection refused`)
	if strings.Contains(got, "SUPERSECRET") || !strings.Contains(got, "api_key=REDACTED") {
		t.Errorf("api key not scrubbed: %q", got)
	}
	for _, in := range []string{
		"X-Emby-Token: HDRSECRET", "x-mediabrowser-token:HDRSECRET trailing",
		`Authorization: MediaBrowser Token="HDRSECRET", Client="x"`, `MediaBrowser Token = "HDRSECRET"`,
	} {
		if out := scrubPlatformError(in); strings.Contains(out, "HDRSECRET") {
			t.Errorf("credential survived scrubbing %q -> %q", in, out)
		}
	}
	if long := scrubPlatformError(strings.Repeat("x", 1000)); len(long) > 310 {
		t.Errorf("message not bounded: %d bytes", len(long))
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
}

func (f *faultFront) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if (r.Method == http.MethodDelete && f.failDelete.Load()) || (r.Method == http.MethodPost && f.failPost.Load()) {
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
	e, db := newDupTestEngine(t)
	svc := artist.NewService(db)
	enc, _, err := encryption.NewEncryptor("")
	if err != nil {
		t.Fatal(err)
	}
	connSvc := connection.NewService(db, enc)
	pub := publish.New(publish.Deps{ArtistService: svc, ConnectionService: connSvc, Logger: testLogger()})
	dirA := seedPollutedLibrary(t, db)
	peer := publishtest.NewPeer(connection.TypeEmby, [][]byte{pollutionJPEG(t, 0), pollutionJPEG(t, 1), pollutionJPEG(t, 2)})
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

// TestPHashRepair_PlatformErrorsAreScrubbedPerConnection sends a credential in
// every form through a REAL per-connection failure, pinning the call sites.
func TestPHashRepair_PlatformErrorsAreScrubbedPerConnection(t *testing.T) {
	const body = `api_key=SECRET X-Emby-Token: SECRET Authorization: MediaBrowser Token="SECRET"`
	for _, phase := range []string{"remediate", "restore"} {
		t.Run(phase, func(t *testing.T) {
			rig := newPlatformRig(t, body, "ok")
			rig.front.failDelete.Store(phase == "remediate")
			rem := remediateA(t, rig.p, PHashRemediateOpts{})
			got := rem.PlatformFailures
			if phase == "restore" {
				rig.front.failPost.Store(true)
				got = rig.restoreFailures(t, rem.OpID)
			}
			// REDACTED proves the credential reached the scrubber.
			if len(got) != 1 || got[0].ConnectionID == "" || !strings.Contains(got[0].Error, "REDACTED") || strings.Contains(got[0].Error, "SECRET") {
				t.Errorf("platform_failures = %+v, want one attributed failure with no SECRET", got)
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
			if len(got) != 1 || got[0].ConnectionID != "" || got[0].Error == "" {
				t.Errorf("platform_failures = %+v, want exactly one with an empty connection_id", got)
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

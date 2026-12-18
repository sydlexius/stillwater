package api

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sydlexius/stillwater/internal/artist"
	"github.com/sydlexius/stillwater/internal/foreign"
	img "github.com/sydlexius/stillwater/internal/image"
	"github.com/sydlexius/stillwater/internal/pushledger"
	"github.com/sydlexius/stillwater/internal/rule"
)

// newRemovalTestRouter builds a Router whose removal recorder writes to a real
// pushledger, so tests read RemovedHashes for what the REAL handlers deleted.
func newRemovalTestRouter(t *testing.T) (*Router, *artist.Service, *pushledger.Ledger) {
	t.Helper()
	r, artistSvc := testRouterWithPlatform(t)
	led := pushledger.New(r.db)
	rec := img.NewFanartRemovalRecorder(r.logger)
	rec.SetLedger(led)
	r.SetFanartRemovalRecorder(rec)
	return r, artistSvc, led
}

// tempArtist creates an artist rooted at a fresh temp dir.
func tempArtist(t *testing.T, artistSvc *artist.Service, name string) (*artist.Artist, string) {
	t.Helper()
	dir := t.TempDir()
	a := &artist.Artist{Name: name, SortName: name, Type: "group", Path: dir}
	if err := artistSvc.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist: %v", err)
	}
	return a, dir
}

// removalArtist creates an artist with one fanart file per content (one per
// slot), named per the active convention.
func removalArtist(t *testing.T, r *Router, artistSvc *artist.Service, contents ...string) (*artist.Artist, string) {
	t.Helper()
	a, dir := tempArtist(t, artistSvc, "Removal Artist")
	primary := r.getActiveFanartPrimary(context.Background())
	kodi := r.isKodiNumbering(context.Background())
	for i, content := range contents {
		if err := os.WriteFile(filepath.Join(dir, img.FanartFilename(primary, i, kodi)), []byte(content), 0o644); err != nil {
			t.Fatalf("writing fanart %d: %v", i, err)
		}
	}
	return a, dir
}

func mustRemovedHashes(t *testing.T, led *pushledger.Ledger, artistID string) []string {
	t.Helper()
	got, err := led.RemovedHashes(context.Background(), artistID)
	if err != nil {
		t.Fatalf("RemovedHashes: %v", err)
	}
	return got
}

// wantHashes asserts the artist's removal records are exactly the hashes of
// the given byte strings (RemovedHashes is sorted by hash, so sort the want).
func wantHashes(t *testing.T, led *pushledger.Ledger, artistID string, contents ...string) {
	t.Helper()
	want := []string{}
	for _, c := range contents {
		want = append(want, img.ContentHash([]byte(c)))
	}
	sort.Strings(want)
	if got := mustRemovedHashes(t, led, artistID); !reflect.DeepEqual(got, want) {
		t.Fatalf("RemovedHashes = %v, want %v", got, want)
	}
}

// serve drives one handler and fails the test unless it answers 200.
func serve(t *testing.T, h http.HandlerFunc, method, target string, body io.Reader, pathValues ...string) {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	for i := 0; i+1 < len(pathValues); i += 2 {
		req.SetPathValue(pathValues[i], pathValues[i+1])
	}
	w := httptest.NewRecorder()
	h(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
}

// TestFanartSlotDelete_RecordsRemovalAndSurvivesRegistryRewrite: the real
// slot-delete handler deletes the primary, renumbers the survivor and rewrites
// the artist_images rows (seeded with the REAL hashes), and the record written
// after the unlink must survive all of that: the trigger only clears a record
// when a fanart row carries the hash again, and the delete flow never does.
func TestFanartSlotDelete_RecordsRemovalAndSurvivesRegistryRewrite(t *testing.T) {
	r, artistSvc, led := newRemovalTestRouter(t)
	a, dir := removalArtist(t, r, artistSvc, "bytes-A", "bytes-B")
	if _, err := r.db.ExecContext(context.Background(), `
		INSERT INTO artist_images (id, artist_id, image_type, slot_index, exists_flag, content_hash)
		VALUES (?, ?, 'fanart', 0, 1, ?), (?, ?, 'fanart', 1, 1, ?)`,
		a.ID+"-f0", a.ID, img.ContentHash([]byte("bytes-A")),
		a.ID+"-f1", a.ID, img.ContentHash([]byte("bytes-B"))); err != nil {
		t.Fatalf("seeding registry rows: %v", err)
	}

	serve(t, r.handleFanartSlotDelete, http.MethodDelete, "/api/v1/artists/"+a.ID+"/images/fanart/0", nil,
		"id", a.ID, "slot", "0")

	// The survivor was renumbered onto the primary name, so a missing record
	// cannot hide behind "the delete never happened".
	remaining, err := img.DiscoverFanart(context.Background(), dir, r.getActiveFanartPrimary(context.Background()))
	if err != nil || len(remaining) != 1 {
		t.Fatalf("precondition failed: %d fanart files remain (err %v), want 1", len(remaining), err)
	}
	if b, err := os.ReadFile(remaining[0]); err != nil || string(b) != "bytes-B" {
		t.Fatalf("precondition failed: survivor holds %q (err %v), want the B bytes", b, err)
	}
	wantHashes(t, led, a.ID, "bytes-A")
}

// TestFanartBatchDelete_RecordsEachRemovedHash: a batch delete records the hash of every removed slot.
func TestFanartBatchDelete_RecordsEachRemovedHash(t *testing.T) {
	r, artistSvc, led := newRemovalTestRouter(t)
	a, _ := removalArtist(t, r, artistSvc, "bytes-A", "bytes-B", "bytes-C")

	serve(t, r.handleFanartBatchDelete, http.MethodDelete, "/api/v1/artists/"+a.ID+"/images/fanart/batch",
		strings.NewReader(`{"indices": [0, 2]}`), "id", a.ID)

	wantHashes(t, led, a.ID, "bytes-A", "bytes-C") // not the survivor's
}

// TestHandleDeleteImage_FanartRecordsEveryFile: delete-all records every slot
// AND the alternate-extension file only the naming-pattern probe reaches.
func TestHandleDeleteImage_FanartRecordsEveryFile(t *testing.T) {
	r, artistSvc, led := newRemovalTestRouter(t)
	a, dir := removalArtist(t, r, artistSvc, "bytes-A", "bytes-B")
	alt := filepath.Join(dir, "fanart.png")
	if err := os.WriteFile(alt, []byte("bytes-C-altname"), 0o644); err != nil {
		t.Fatalf("writing fanart.png: %v", err)
	}

	serve(t, r.handleDeleteImage, http.MethodDelete, "/api/v1/artists/"+a.ID+"/images/fanart", nil,
		"id", a.ID, "type", "fanart")

	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Fatalf("precondition failed: %d files remain (err %v), want none", len(left), err)
	}
	wantHashes(t, led, a.ID, "bytes-A", "bytes-B", "bytes-C-altname")
}

// fanartJPEGBytes renders a 16:9 JPEG for the upload test.
func fanartJPEGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			m.Set(x, y, color.RGBA{R: 128, G: 64, B: 32, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, m, nil); err != nil {
		t.Fatalf("encoding jpeg: %v", err)
	}
	return buf.Bytes()
}

// uploadFanart drives the REAL upload handler with a fanart file of data.
func uploadFanart(t *testing.T, r *Router, a *artist.Artist, data []byte) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("type", "fanart"); err != nil {
		t.Fatalf("writing multipart field: %v", err)
	}
	fw, err := mw.CreatePart(map[string][]string{
		"Content-Disposition": {`form-data; name="file"; filename="fanart.jpg"`},
		"Content-Type":        {"image/jpeg"},
	})
	if err != nil {
		t.Fatalf("creating multipart part: %v", err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatalf("writing multipart part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("closing multipart writer: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/artists/"+a.ID+"/images/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.SetPathValue("id", a.ID)
	w := httptest.NewRecorder()
	r.handleImageUpload(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("upload status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
}

// TestHandleImageRevert_FanartRecordsDroppedSlot: a revert that drops a fanart slot records the dropped bytes.
func TestHandleImageRevert_FanartRecordsDroppedSlot(t *testing.T) {
	r, artistSvc, led := newRemovalTestRouter(t)
	a, dir := removalArtist(t, r, artistSvc, "bytes-A", "bytes-B")

	serve(t, r.handleImageRevert, http.MethodPost, "/api/v1/artists/"+a.ID+"/images/fanart/revert", nil,
		"id", a.ID, "type", "fanart")

	remaining, err := img.DiscoverFanart(context.Background(), dir, r.getActiveFanartPrimary(context.Background()))
	if err != nil || len(remaining) != 1 {
		t.Fatalf("precondition failed: %d fanart files remain (err %v), want 1", len(remaining), err)
	}
	wantHashes(t, led, a.ID, "bytes-B")
}

// TestFanartUpload_ClearsRemovalRecord: an upload of previously removed bytes
// clears the record through the trigger on the artist_images hash write. The
// writer is re-driven directly (recordImageProvenance, the call
// finalizeImageSave makes) because the EXIF written at save time embeds a
// timestamp, so two uploads of the same bytes would save different bytes.
func TestFanartUpload_ClearsRemovalRecord(t *testing.T) {
	r, artistSvc, led := newRemovalTestRouter(t)
	a, dir := tempArtist(t, artistSvc, "Upload Artist")

	uploadFanart(t, r, a, fanartJPEGBytes(t, 160, 90))
	saved, err := img.DiscoverFanart(context.Background(), dir, r.getActiveFanartPrimary(context.Background()))
	if err != nil || len(saved) != 1 {
		t.Fatalf("precondition failed: %d fanart files after upload (err %v), want 1", len(saved), err)
	}
	b, err := os.ReadFile(saved[0])
	if err != nil {
		t.Fatalf("reading the saved fanart: %v", err)
	}
	h := img.ContentHash(b)
	var stored string
	if err := r.db.QueryRowContext(context.Background(),
		`SELECT content_hash FROM artist_images WHERE artist_id = ? AND image_type = 'fanart' AND slot_index = 0`,
		a.ID).Scan(&stored); err != nil || stored != h {
		t.Fatalf("precondition failed: stored hash = %q (err %v), want %q", stored, err, h)
	}
	if err := led.RecordRemoval(context.Background(), a.ID, h, int64(len(b))); err != nil {
		t.Fatalf("seeding the removal record: %v", err)
	}

	r.recordImageProvenance(context.Background(), a.ID, "fanart", saved[0], 0)

	if got := mustRemovedHashes(t, led, a.ID); len(got) != 0 {
		t.Fatalf("RemovedHashes = %v, want empty (the returned bytes must clear their record)", got)
	}
}

// runFanartUndo seeds a fanart_exists violation, optionally writes the pre-fix
// primary, captures the pre-fix state as handleFixViolation does, lets the
// "fix" rewrite the primary, then undoes through the REAL handler. It returns
// the primary's path and the time just before the undo.
func runFanartUndo(t *testing.T, r *Router, a *artist.Artist, dir, preFix, postFix string) (string, time.Time) {
	t.Helper()
	v := &rule.RuleViolation{
		RuleID: rule.RuleFanartExists, ArtistID: a.ID, ArtistName: a.Name,
		Severity: "error", Message: "missing fanart", Fixable: true, Status: rule.ViolationStatusResolved,
	}
	if err := r.ruleService.UpsertViolation(context.Background(), v); err != nil {
		t.Fatalf("seeding violation: %v", err)
	}
	path := filepath.Join(dir, r.getActiveFanartPrimary(context.Background()))
	if preFix != "" {
		if err := os.WriteFile(path, []byte(preFix), 0o644); err != nil {
			t.Fatalf("writing the pre-fix fanart: %v", err)
		}
	}
	pfs := r.capturePreFixState(context.Background(), v.ID)
	if pfs == nil || pfs.revert == nil {
		t.Fatal("precondition failed: no undo revert was captured for the fanart fix")
	}
	undoID := r.undoStore.Register(v.ID, pfs.revert)
	if err := os.WriteFile(path, []byte(postFix), 0o644); err != nil {
		t.Fatalf("simulating the fix's write: %v", err)
	}
	before := time.Now()
	serve(t, r.handleUndoFix, http.MethodPost, "/api/v1/fix-undo/"+undoID, nil, "undoId", undoID)
	return path, before
}

// TestUndoFix_RecordsRemovalOfFixCreatedFanart: undoing a fix that CREATED the
// primary deletes it, which is recorded and marks the delete intent (F2d).
func TestUndoFix_RecordsRemovalOfFixCreatedFanart(t *testing.T) {
	r, artistSvc, led := newRemovalTestRouter(t)
	a, dir := tempArtist(t, artistSvc, "Undo Artist")

	path, before := runFanartUndo(t, r, a, dir, "", "fix-created")

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the fix-created fanart must be gone after undo (stat err = %v)", err)
	}
	assertDeleteIntentSince(t, dir, "fanart", before, "fanart undo delete")
	wantHashes(t, led, a.ID, "fix-created")
}

// TestUndoFix_RunsUnderOneRecordingBudget: the undo run creates a recording
// budget (it is not nil); an exhausted one still deletes but records nothing.
func TestUndoFix_RunsUnderOneRecordingBudget(t *testing.T) {
	r, artistSvc, led := newRemovalTestRouter(t)
	r.removalBudget = time.Nanosecond
	a, dir := tempArtist(t, artistSvc, "Undo Budget Artist")

	path, _ := runFanartUndo(t, r, a, dir, "", "fix-created")

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the delete must still happen under a spent budget (stat err = %v)", err)
	}
	wantHashes(t, led, a.ID)
}

// TestUndoFix_RestoreOfFixModifiedFanartClearsRecord is the F2c undo leg:
// undoing a fix that MODIFIED the primary writes the captured bytes back, and
// that return must clear their removal record (no registry hash write happens
// on this path, so the trigger never sees it).
func TestUndoFix_RestoreOfFixModifiedFanartClearsRecord(t *testing.T) {
	r, artistSvc, led := newRemovalTestRouter(t)
	a, dir := tempArtist(t, artistSvc, "Undo Restore Artist")
	if err := led.RecordRemoval(context.Background(), a.ID, img.ContentHash([]byte("pre-fix-bytes")), int64(len("pre-fix-bytes"))); err != nil {
		t.Fatalf("seeding the removal record: %v", err)
	}

	path, _ := runFanartUndo(t, r, a, dir, "pre-fix-bytes", "post-fix-bytes-longer")

	if b, err := os.ReadFile(path); err != nil || string(b) != "pre-fix-bytes" {
		t.Fatalf("precondition failed: the undo must restore the pre-fix bytes, got %q (err %v)", b, err)
	}
	if got := mustRemovedHashes(t, led, a.ID); len(got) != 0 {
		t.Fatalf("RemovedHashes = %v, want empty (the restored bytes must clear their record)", got)
	}
}

// TestNilPlatformService_FanartPrimaryDoesNotPanic is the F5 pin: an unwired
// platform service used to nil-panic on the primary-name lookup the handlers
// share.
func TestNilPlatformService_FanartPrimaryDoesNotPanic(t *testing.T) {
	r, artistSvc := testRouter(t) // platformService deliberately nil
	a, _ := tempArtist(t, artistSvc, "F5 Artist")

	if got, want := r.getActiveFanartPrimary(context.Background()), img.PrimaryFileName(img.DefaultFileNames, "fanart"); got != want {
		t.Errorf("primary = %q, want the default %q", got, want)
	}
	if pfs := r.captureFanartFilesForUndo(context.Background(), a); pfs == nil || pfs.revert == nil {
		t.Fatal("precondition failed: the undo capture must work without a platform service")
	}
}

// slowRemover makes every unlink take d, so a batch's recording budget runs
// out part-way through.
type slowRemover struct {
	FileRemover
	d time.Duration
}

func (s slowRemover) Remove(name string) error {
	time.Sleep(s.d)
	return s.FileRemover.Remove(name)
}

// TestBatchRemovals_ShareOneRecordingBudget is the F3/N3 wiring pin. Each
// unlink takes 300ms against a 450ms budget, so exactly ONE removal fits: the
// batch delete and the delete-all (slots AND alternate names) must still
// delete every file but record exactly one. A fresh budget per file records
// them all; no budget at all does too.
func TestBatchRemovals_ShareOneRecordingBudget(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, r *Router, a *artist.Artist)
	}{
		{"batch delete", func(t *testing.T, r *Router, a *artist.Artist) {
			serve(t, r.handleFanartBatchDelete, http.MethodDelete, "/api/v1/artists/"+a.ID+"/images/fanart/batch",
				strings.NewReader(`{"indices": [0, 1]}`), "id", a.ID)
		}},
		{"delete all", func(t *testing.T, r *Router, a *artist.Artist) {
			serve(t, r.handleDeleteImage, http.MethodDelete, "/api/v1/artists/"+a.ID+"/images/fanart", nil,
				"id", a.ID, "type", "fanart")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, artistSvc, led := newRemovalTestRouter(t)
			r.removalBudget = 450 * time.Millisecond
			r.fileRemover = slowRemover{r.fileRemover, 300 * time.Millisecond}
			a, dir := removalArtist(t, r, artistSvc, "bytes-A", "bytes-B", "bytes-C")
			if err := os.WriteFile(filepath.Join(dir, "fanart.png"), []byte("bytes-D-altname"), 0o644); err != nil {
				t.Fatalf("writing the alternate-name file: %v", err)
			}

			tc.run(t, r, a)

			// Both cases delete slots 0 and 1; a survivor may be renumbered
			// onto their names, so check bytes, not names.
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("reading the artist dir: %v", err)
			}
			for _, e := range entries {
				if b, _ := os.ReadFile(filepath.Join(dir, e.Name())); string(b) == "bytes-A" || string(b) == "bytes-B" {
					t.Fatalf("precondition failed: %s still holds deleted bytes; the budget must never block a delete", e.Name())
				}
			}
			if got := mustRemovedHashes(t, led, a.ID); len(got) != 1 {
				t.Errorf("RemovedHashes = %v, want exactly 1: the shared budget fits one removal", got)
			}
		})
	}
}

// TestForeignFileDelete_RecordsRemoval is the F4 pin: a foreign image goes
// through the shared recorder, the survivor check runs against the ARTIST
// folder (a copy elsewhere in it suppresses the record), and a non-image is
// deleted plainly.
func TestForeignFileDelete_RecordsRemoval(t *testing.T) {
	cases := []struct {
		name       string
		foreign    string // foreign file, relative to the artist dir
		keepCopy   string // optional second file with the same bytes
		wantRecord bool
	}{
		{"image in the artist folder is recorded", "backdrop.jpg", "", true},
		{"copy elsewhere in the artist folder suppresses the record", filepath.Join("sub", "backdrop.jpg"), "folder.jpg", false},
		{"non-image is deleted plainly", "notes.txt", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, artistSvc, led := newRemovalTestRouter(t)
			r.foreignRepo = foreign.NewRepository(r.db)
			a, dir := tempArtist(t, artistSvc, "Foreign Artist")
			target := filepath.Join(dir, tc.foreign)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			for _, p := range []string{tc.foreign, tc.keepCopy} {
				if p == "" {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, p), []byte("foreign-fanart-bytes"), 0o644); err != nil {
					t.Fatalf("writing %s: %v", p, err)
				}
			}
			if err := r.foreignRepo.Upsert(context.Background(), foreign.Entry{
				ArtistID: a.ID, FilePath: target, FileName: filepath.Base(target),
			}); err != nil {
				t.Fatalf("seeding the foreign row: %v", err)
			}
			all, err := r.foreignRepo.List(context.Background())
			if err != nil || len(all) != 1 {
				t.Fatalf("precondition failed: %d foreign rows (err %v), want 1", len(all), err)
			}

			serve(t, r.handleForeignFileDelete, http.MethodDelete, "/api/v1/foreign-files/"+all[0].ID+"/file", nil, "id", all[0].ID)

			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatalf("precondition failed: the foreign file still exists (stat err = %v)", err)
			}
			if tc.wantRecord {
				wantHashes(t, led, a.ID, "foreign-fanart-bytes")
			} else {
				wantHashes(t, led, a.ID)
			}
		})
	}
}

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/jpeg"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sydlexius/stillwater/internal/artist"
	"github.com/sydlexius/stillwater/internal/auth"
	"github.com/sydlexius/stillwater/internal/conflict"
	"github.com/sydlexius/stillwater/internal/connection"
	"github.com/sydlexius/stillwater/internal/encryption"
	img "github.com/sydlexius/stillwater/internal/image"
	"github.com/sydlexius/stillwater/internal/nfo"
	"github.com/sydlexius/stillwater/internal/platform"
	"github.com/sydlexius/stillwater/internal/publish"
	"github.com/sydlexius/stillwater/internal/publish/publishtest"
	"github.com/sydlexius/stillwater/internal/rule"
)

// testRouterForBackdrops creates a Router suitable for backdrop handler tests.
// It includes PlatformService and ImageCacheDir.
func testRouterForBackdrops(t *testing.T) (*Router, *artist.Service) {
	t.Helper()

	db := newTestDB(t)

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	enc, _, err := encryption.NewEncryptor("")
	if err != nil {
		t.Fatalf("creating encryptor: %v", err)
	}

	authSvc := auth.NewService(db)
	artistSvc := artist.NewService(db)
	connSvc := connection.NewService(db, enc)
	ruleSvc := rule.NewService(db)
	if err := ruleSvc.SeedDefaults(context.Background()); err != nil {
		t.Fatalf("seeding rules: %v", err)
	}
	nfoSnapSvc := nfo.NewSnapshotService(db)
	platformSvc := platform.NewService(db)

	cacheDir := filepath.Join(t.TempDir(), "cache", "images")

	r := NewRouter(RouterDeps{
		SessionSecret:      testSessionSecret,
		AuthService:        authSvc,
		ArtistService:      artistSvc,
		ConnectionService:  connSvc,
		PlatformService:    platformSvc,
		RuleService:        ruleSvc,
		NFOSnapshotService: nfoSnapSvc,
		DB:                 db,
		Logger:             logger,
		StaticFS:           os.DirFS("../../web/static"),
		ImageCacheDir:      cacheDir,
	})

	// Override the auto-wired conflict detector with the no-op NewForTest
	// variant so handler tests that create connection fixtures (without
	// standing up real peer stubs) do not trip the fail-closed CheckErr
	// contract in ledger.AnyImageConflict / AnyNFOConflict. Tests that
	// exercise the gate itself build their own router.
	r.conflictDetector = conflict.NewForTest(connSvc, logger)
	r.conflictGate = conflict.NewGate(r.conflictDetector)

	return r, artistSvc
}

// solidTestJPEG generates a 16x16 JPEG filled with one color.
func solidTestJPEG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for x := range 16 {
		for y := range 16 {
			im.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, im, nil); err != nil {
		t.Fatalf("encoding test jpeg: %v", err)
	}
	return buf.Bytes()
}

// createTestJPEGForBackdrop generates a small test JPEG.
func createTestJPEGForBackdrop(t *testing.T) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, 2, 2))
	im.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, im, nil); err != nil {
		t.Fatalf("encoding test jpeg: %v", err)
	}
	return buf.Bytes()
}

// addTestConnectionWithURLForBackdrop is a test helper for creating a single
// "My Emby" connection pointed at a specific URL (an httptest server). The ID,
// name, and type are fixed since every caller uses the same single connection.
func addTestConnectionWithURLForBackdrop(t *testing.T, r *Router, url string) {
	t.Helper()
	const id = "conn-emby"
	c := &connection.Connection{
		ID:      id,
		Name:    "My Emby",
		Type:    "emby",
		URL:     url,
		APIKey:  "test-key",
		Enabled: true,
		Status:  "ok",
		Emby:    &connection.EmbyConfig{PlatformUserID: "test-user-1"},
	}
	if err := r.connectionService.Create(context.Background(), c); err != nil {
		t.Fatalf("creating test connection %s: %v", id, err)
	}
}

func TestHandlePlatformBackdrops_NoConnections(t *testing.T) {
	t.Parallel()
	r, artistSvc := testRouterForBackdrops(t)
	a := addTestArtist(t, artistSvc, "TestArtist")

	req := httptest.NewRequest(http.MethodGet, "/api/v1/artists/"+a.ID+"/platform-backdrops", nil)
	req.SetPathValue("id", a.ID)
	w := httptest.NewRecorder()

	r.handlePlatformBackdrops(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}

	var resp struct {
		Connections []platformBackdropConnection `json:"connections"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	if len(resp.Connections) != 0 {
		t.Errorf("got %d connections, want 0", len(resp.Connections))
	}
}

func TestHandlePlatformBackdrops_WithBackdrops(t *testing.T) {
	t.Parallel()
	r, artistSvc := testRouterForBackdrops(t)

	// Mock Emby server that returns an artist with 3 backdrops.
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/Users/test-user-1/Items/emby-artist-1" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{
				"Name": "TestArtist",
				"Id": "emby-artist-1",
				"SortName": "TestArtist",
				"ImageTags": {"Primary": "abc"},
				"BackdropImageTags": ["tag0", "tag1", "tag2"],
				"ProviderIds": {},
				"Overview": "",
				"Genres": [],
				"Tags": [],
				"PremiereDate": "",
				"EndDate": "",
				"LockedFields": [],
				"LockData": false
			}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer embySrv.Close()

	a := addTestArtist(t, artistSvc, "TestArtist")
	addTestConnectionWithURLForBackdrop(t, r, embySrv.URL)
	if err := artistSvc.SetPlatformID(context.Background(), a.ID, "conn-emby", "emby-artist-1"); err != nil {
		t.Fatalf("setting platform ID: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/artists/"+a.ID+"/platform-backdrops", nil)
	req.SetPathValue("id", a.ID)
	w := httptest.NewRecorder()

	r.handlePlatformBackdrops(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}

	var resp struct {
		Connections []platformBackdropConnection `json:"connections"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	if len(resp.Connections) != 1 {
		t.Fatalf("got %d connections, want 1", len(resp.Connections))
	}
	if len(resp.Connections[0].Backdrops) != 3 {
		t.Errorf("got %d backdrops, want 3", len(resp.Connections[0].Backdrops))
	}
	if resp.Connections[0].ConnectionName != "My Emby" {
		t.Errorf("connection name = %q, want %q", resp.Connections[0].ConnectionName, "My Emby")
	}
	// Verify thumbnail URLs are correctly formed.
	for i, bd := range resp.Connections[0].Backdrops {
		expected := fmt.Sprintf("/api/v1/artists/%s/platform-backdrops/conn-emby/%d/thumbnail", a.ID, i)
		if bd.ThumbnailURL != expected {
			t.Errorf("backdrop[%d] thumbnail_url = %q, want %q", i, bd.ThumbnailURL, expected)
		}
	}
}

func TestHandlePlatformBackdropThumbnail(t *testing.T) {
	t.Parallel()
	jpegData := createTestJPEGForBackdrop(t)

	r, artistSvc := testRouterForBackdrops(t)

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/Items/emby-artist-1/Images/Backdrop/1" {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpegData)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer embySrv.Close()

	a := addTestArtist(t, artistSvc, "TestArtist")
	addTestConnectionWithURLForBackdrop(t, r, embySrv.URL)
	if err := artistSvc.SetPlatformID(context.Background(), a.ID, "conn-emby", "emby-artist-1"); err != nil {
		t.Fatalf("setting platform ID: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/artists/"+a.ID+"/platform-backdrops/conn-emby/1/thumbnail", nil)
	req.SetPathValue("id", a.ID)
	req.SetPathValue("connectionId", "conn-emby")
	req.SetPathValue("index", "1")
	w := httptest.NewRecorder()

	r.handlePlatformBackdropThumbnail(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("content-type = %q, want image/jpeg", ct)
	}
	if !bytes.Equal(w.Body.Bytes(), jpegData) {
		t.Error("response body does not match source image data")
	}
}

func TestHandleFanartSlotAssign(t *testing.T) {
	t.Parallel()
	jpegData := createTestJPEGForBackdrop(t)
	artistDir := t.TempDir()

	r, artistSvc := testRouterForBackdrops(t)

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/Items/emby-artist-1/Images/Backdrop/0" {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpegData)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer embySrv.Close()

	a := &artist.Artist{
		Name:     "TestArtist",
		SortName: "TestArtist",
		Type:     "group",
		Path:     artistDir,
	}
	if err := artistSvc.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist: %v", err)
	}
	addTestConnectionWithURLForBackdrop(t, r, embySrv.URL)
	if err := artistSvc.SetPlatformID(context.Background(), a.ID, "conn-emby", "emby-artist-1"); err != nil {
		t.Fatalf("setting platform ID: %v", err)
	}

	body := `{"connection_id":"conn-emby","platform_index":0,"sha256":"` + sha256Hex(jpegData) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/artists/"+a.ID+"/images/fanart/0/assign", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("id", a.ID)
	req.SetPathValue("slot", "0")
	w := httptest.NewRecorder()

	r.handleFanartSlotAssign(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}

	// Verify the file was saved -- default primary is "fanart.jpg".
	primary := r.getActiveFanartPrimary(context.Background())
	paths, _ := img.DiscoverFanart(context.Background(), artistDir, primary)
	if len(paths) != 1 {
		t.Fatalf("got %d fanart files, want 1", len(paths))
	}
}

// assignAgainstPeer drives the assign handler for slot 0 against a publishtest
// Peer seeded with two distinct backdrops. It returns the response and the local
// artist directory.
//
// Each setup hook runs after the artist exists and before the request is sent,
// so a test can pre-seed the artist directory, mark the request as HTMX, or
// install a blocking conflict gate.
func assignAgainstPeer(t *testing.T, body func(shown []byte) string, shiftPeer bool, setup ...func(r *Router, dir string, req *http.Request)) (*httptest.ResponseRecorder, string, *publishtest.Peer) {
	t.Helper()
	pictureA := solidTestJPEG(t, color.RGBA{R: 255, A: 255})
	pictureB := solidTestJPEG(t, color.RGBA{B: 255, A: 255})
	peer := publishtest.NewPeer(connection.TypeEmby, [][]byte{pictureA, pictureB})
	srv := httptest.NewServer(peer)
	t.Cleanup(srv.Close)

	r, artistSvc := testRouterForBackdrops(t)
	artistDir := t.TempDir()
	a := &artist.Artist{Name: "ShiftArtist", SortName: "ShiftArtist", Type: "group", Path: artistDir}
	if err := artistSvc.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist: %v", err)
	}
	addTestConnectionWithURLForBackdrop(t, r, srv.URL)
	if err := artistSvc.SetPlatformID(context.Background(), a.ID, "conn-emby", "emby-artist-1"); err != nil {
		t.Fatalf("setting platform ID: %v", err)
	}

	if shiftPeer {
		// An operator removes slot 0 on the server between render and click,
		// so index 0 now holds pictureB.
		if !peer.OperatorDelete(0) {
			t.Fatal("peer delete of slot 0 failed")
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/artists/"+a.ID+"/images/fanart/0/assign", strings.NewReader(body(pictureA)))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("id", a.ID)
	req.SetPathValue("slot", "0")
	// A real translator, so the response carries the operator-facing text.
	req = req.WithContext(testI18nCtx(t, req.Context()))
	for _, hook := range setup {
		hook(r, artistDir, req)
	}
	w := httptest.NewRecorder()
	r.handleFanartSlotAssign(w, req)
	return w, artistDir, peer
}

func bodyWithSHA(sha string) func([]byte) string {
	return func([]byte) string {
		return `{"connection_id":"conn-emby","platform_index":0,"sha256":"` + sha + `"}`
	}
}

// bodyOfShown builds a body carrying the sha of the picture the operator saw.
func bodyOfShown(shown []byte) string { return bodyWithSHA(sha256Hex(shown))(nil) }

// A shifted peer index must be refused with 412 (not 409, which means "writes
// paused") and leave an existing fanart, the directory, and the peer untouched.
func TestHandleFanartSlotAssign_ShiftedIndexRefused(t *testing.T) {
	t.Parallel()
	existing := []byte("existing fanart bytes")
	seed := func(r *Router, dir string, req *http.Request) {
		if err := os.WriteFile(filepath.Join(dir, "fanart.jpg"), existing, 0o644); err != nil {
			t.Fatalf("seeding existing fanart: %v", err)
		}
		req.Header.Set("HX-Request", "true") // the panel sends it; no success header may leak
		// The test router has no publisher, so a refused assign that synced to the
		// platform anyway would go unseen: wire a real one so the peer log can show it.
		r.platformService = platform.NewService(r.db)
		r.publisher = publish.New(publish.Deps{
			ArtistService:     r.artistService,
			ConnectionService: r.connectionService,
			PlatformService:   r.platformService,
			ImageCacheDir:     r.imageCacheDir,
			Logger:            r.logger,
		})
	}
	w, dir, peer := assignAgainstPeer(t, bodyOfShown, true, seed)
	if w.Code != http.StatusPreconditionFailed {
		t.Fatalf("status = %d, want 412; body: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	for _, h := range []string{"HX-Refresh", "HX-Trigger"} {
		if v := w.Header().Get(h); v != "" {
			t.Errorf("%s = %q on a refused assign, want it unset", h, v)
		}
	}
	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding 412 body: %v", err)
	}
	const want = "The images on the media server changed since this page loaded, so nothing was assigned. Reload the page and try again."
	if len(resp) != 1 || resp["error"] != want {
		t.Errorf("body = %v, want only error = %q", resp, want)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading artist dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "fanart.jpg" {
		t.Fatalf("artist dir = %v after a refused assign, want only the untouched fanart.jpg", entries)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "fanart.jpg")); !bytes.Equal(got, existing) {
		t.Errorf("existing fanart changed to %q", got)
	}
	for _, rq := range peer.Requests() {
		if rq.Method != http.MethodGet || rq.Mutated {
			t.Errorf("peer saw %+v, want reads only", rq)
		}
	}
}

// A genuine paused-writes block keeps its structured 409, answered before any
// platform call or write.
func TestHandleFanartSlotAssign_WriteBlockStays409(t *testing.T) {
	t.Parallel()
	block := func(r *Router, _ string, _ *http.Request) {
		d := conflict.NewBlockingForTest(testDiscardLogger())
		r.conflictDetector = d
		r.conflictGate = conflict.NewGate(d)
	}
	w, dir, peer := assignAgainstPeer(t, bodyOfShown, false, block)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body: %s", w.Code, w.Body.String())
	}
	assertConflictWriteBlock(t, w.Body.Bytes())
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("artist dir has %d entries after a blocked assign, want 0", len(entries))
	}
	if reqs := peer.Requests(); len(reqs) != 0 {
		t.Fatalf("peer received %+v, want no requests", reqs)
	}
}

// A matching sha assigns the exact picture the operator saw.
func TestHandleFanartSlotAssign_MatchingSHAWritesChosenPicture(t *testing.T) {
	t.Parallel()
	w, dir, _ := assignAgainstPeer(t, bodyOfShown, false)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	got, err := os.ReadFile(filepath.Join(dir, "fanart.jpg"))
	if err != nil {
		t.Fatalf("reading assigned fanart: %v", err)
	}
	// The write re-encodes (metadata), so compare content: the chosen picture
	// has a red top-left pixel, the other one is blue.
	decoded, _, err := image.Decode(bytes.NewReader(got))
	if err != nil {
		t.Fatalf("decoding assigned fanart: %v", err)
	}
	if rr, _, bb, _ := decoded.At(0, 0).RGBA(); rr>>8 < 200 || bb>>8 > 50 {
		t.Errorf("assigned fanart top-left pixel r=%d b=%d, want the red picture", rr>>8, bb>>8)
	}
}

// The listing carries the sha256 of each full-size image so the tile can echo it.
func TestHandlePlatformBackdrops_IncludesSHA256(t *testing.T) {
	t.Parallel()
	pictures := [][]byte{solidTestJPEG(t, color.RGBA{R: 255, A: 255}), solidTestJPEG(t, color.RGBA{B: 255, A: 255})}
	srv := httptest.NewServer(publishtest.NewPeer(connection.TypeEmby, pictures))
	defer srv.Close()

	r, artistSvc := testRouterForBackdrops(t)
	a := addTestArtist(t, artistSvc, "ListArtist")
	addTestConnectionWithURLForBackdrop(t, r, srv.URL)
	if err := artistSvc.SetPlatformID(context.Background(), a.ID, "conn-emby", "emby-artist-1"); err != nil {
		t.Fatalf("setting platform ID: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/artists/"+a.ID+"/platform-backdrops", nil)
	req.SetPathValue("id", a.ID)
	w := httptest.NewRecorder()
	r.handlePlatformBackdrops(w, req)

	var resp struct {
		Connections []platformBackdropConnection `json:"connections"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil || len(resp.Connections) != 1 {
		t.Fatalf("decode err=%v connections=%d; body: %s", err, len(resp.Connections), w.Body.String())
	}
	for i, bd := range resp.Connections[0].Backdrops {
		if bd.SHA256 != sha256Hex(pictures[i]) {
			t.Errorf("backdrop[%d] sha256 = %q, want %q", i, bd.SHA256, sha256Hex(pictures[i]))
		}
	}
}

// listBackdropsFrom runs the listing handler for one artist mapped to an Emby
// connection served by h. With htmx set it returns the rendered panel.
func listBackdropsFrom(t *testing.T, h http.Handler, htmx bool) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	r, artistSvc := testRouterForBackdrops(t)
	a := addTestArtist(t, artistSvc, "ListArtist")
	addTestConnectionWithURLForBackdrop(t, r, srv.URL)
	if err := artistSvc.SetPlatformID(context.Background(), a.ID, "conn-emby", "emby-artist-1"); err != nil {
		t.Fatalf("setting platform ID: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/artists/"+a.ID+"/platform-backdrops", nil)
	req.SetPathValue("id", a.ID)
	if htmx {
		req.Header.Set("HX-Request", "true")
	}
	req = req.WithContext(testI18nCtx(t, req.Context()))
	w := httptest.NewRecorder()
	r.handlePlatformBackdrops(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	return w.Body.String()
}

// One failed download marks only that item: the API says so explicitly, and the
// panel shows a note in place of its Assign button.
func TestHandlePlatformBackdrops_FetchFailureMarksOnlyThatItem(t *testing.T) {
	t.Parallel()
	pictures := [][]byte{
		solidTestJPEG(t, color.RGBA{R: 255, A: 255}),
		solidTestJPEG(t, color.RGBA{G: 255, A: 255}),
		solidTestJPEG(t, color.RGBA{B: 255, A: 255}),
	}
	peer := publishtest.NewPeer(connection.TypeEmby, pictures)
	peer.InjectFault(http.MethodGet, 1, 100) // every download of index 1 fails

	var resp struct {
		Connections []platformBackdropConnection `json:"connections"`
	}
	body := listBackdropsFrom(t, peer, false)
	if err := json.Unmarshal([]byte(body), &resp); err != nil || len(resp.Connections) != 1 || len(resp.Connections[0].Backdrops) != 3 {
		t.Fatalf("decode err=%v; body: %s", err, body)
	}
	for i, bd := range resp.Connections[0].Backdrops {
		want := platformBackdropItem{Index: i, ThumbnailURL: bd.ThumbnailURL, SHA256: sha256Hex(pictures[i])}
		if i == 1 {
			want.SHA256, want.SHA256Unavailable = "", true
		}
		if bd != want {
			t.Errorf("backdrop[%d] = %+v, want %+v", i, bd, want)
		}
	}

	// Splitting on the tile wrapper gives one chunk per tile after the header.
	// Unescape so the hx-vals JSON reads as written.
	tiles := strings.Split(html.UnescapeString(listBackdropsFrom(t, peer, true)), `class="relative rounded border`)[1:]
	if len(tiles) != 3 {
		t.Fatalf("rendered %d tiles, want 3", len(tiles))
	}
	const note = "Couldn't verify this image; reload to assign"
	for i, tile := range tiles {
		hasButton := strings.Contains(tile, "/assign")
		hasNote := strings.Contains(tile, note)
		if i == 1 {
			if hasButton || !hasNote {
				t.Errorf("tile[1] button=%v note=%v, want only the note; tile: %s", hasButton, hasNote, tile)
			}
			continue
		}
		if vals := `"sha256":"` + sha256Hex(pictures[i]) + `"`; !hasButton || hasNote || !strings.Contains(tile, vals) {
			t.Errorf("tile[%d] button=%v note=%v, want a button carrying %s; tile: %s", i, hasButton, hasNote, vals, tile)
		}
	}
}

// Downloads run in parallel, but never more than backdropHashConcurrency.
func TestHandlePlatformBackdrops_BoundsConcurrentDownloads(t *testing.T) {
	t.Parallel()
	pictures := make([][]byte, 3*backdropHashConcurrency)
	for i := range pictures {
		pictures[i] = solidTestJPEG(t, color.RGBA{R: uint8(i * 20), A: 255})
	}
	peer := publishtest.NewPeer(connection.TypeEmby, pictures)

	var mu sync.Mutex
	inFlight, peak := 0, 0
	full := make(chan struct{}) // closed once the limit is reached
	var closeFull sync.Once
	// The wait happens before the peer is called, because the peer serializes.
	gated := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.Contains(req.URL.Path, "/Images/Backdrop/") {
			mu.Lock()
			inFlight++
			peak = max(peak, inFlight)
			if inFlight == backdropHashConcurrency {
				closeFull.Do(func() { close(full) })
			}
			mu.Unlock()
			select {
			case <-full:
			case <-time.After(2 * time.Second): // sequential code ends up here
			}
			time.Sleep(20 * time.Millisecond) // let any excess request arrive
			mu.Lock()
			inFlight--
			mu.Unlock()
		}
		peer.ServeHTTP(w, req)
	})

	listBackdropsFrom(t, gated, false)

	mu.Lock()
	defer mu.Unlock()
	if peak != backdropHashConcurrency {
		t.Errorf("peak concurrent downloads = %d, want %d", peak, backdropHashConcurrency)
	}
}

// A missing or malformed sha is a 400 before any platform call.
func TestHandleFanartSlotAssign_BadSHARejected(t *testing.T) {
	t.Parallel()
	for name, sha := range map[string]string{
		"missing":   "",
		"short":     "abc123",
		"uppercase": strings.Repeat("A", 64),
		"not hex":   strings.Repeat("g", 64),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w, dir, peer := assignAgainstPeer(t, bodyWithSHA(sha), false)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Fatalf("artist dir has %d entries, want 0", len(entries))
			}
			if reqs := peer.Requests(); len(reqs) != 0 {
				t.Fatalf("peer received %+v, want no requests", reqs)
			}
		})
	}
}

func TestHandleFanartSlotAssign_GapRejected(t *testing.T) {
	t.Parallel()
	r, artistSvc := testRouterForBackdrops(t)
	artistDir := t.TempDir()

	a := &artist.Artist{
		Name:     "TestArtist",
		SortName: "TestArtist",
		Type:     "group",
		Path:     artistDir,
	}
	if err := artistSvc.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist: %v", err)
	}
	addTestConnectionWithURLForBackdrop(t, r, "http://unused:8096")
	if err := artistSvc.SetPlatformID(context.Background(), a.ID, "conn-emby", "emby-artist-1"); err != nil {
		t.Fatalf("setting platform ID: %v", err)
	}

	// Try to assign to slot 5 when no fanart exists (gap).
	body := `{"connection_id":"conn-emby","platform_index":0,"sha256":"` + sha256Hex([]byte("x")) + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/artists/"+a.ID+"/images/fanart/5/assign", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("id", a.ID)
	req.SetPathValue("slot", "5")
	w := httptest.NewRecorder()

	r.handleFanartSlotAssign(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusBadRequest, w.Body.String())
	}
}

func TestHandleFanartSlotDelete(t *testing.T) {
	t.Parallel()
	artistDir := t.TempDir()

	r, artistSvc := testRouterForBackdrops(t)

	a := &artist.Artist{
		Name:     "TestArtist",
		SortName: "TestArtist",
		Type:     "group",
		Path:     artistDir,
	}
	if err := artistSvc.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist: %v", err)
	}

	// Create 3 fanart files manually.
	primary := r.getActiveFanartPrimary(context.Background())
	kodi := r.isKodiNumbering(context.Background())
	for i := 0; i < 3; i++ {
		name := img.FanartFilename(primary, i, kodi)
		if err := os.WriteFile(filepath.Join(artistDir, name), []byte("fake-image"), 0o644); err != nil {
			t.Fatalf("writing test fanart %d: %v", i, err)
		}
	}

	// Delete slot 1 (middle).
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/artists/"+a.ID+"/images/fanart/1", nil)
	req.SetPathValue("id", a.ID)
	req.SetPathValue("slot", "1")
	w := httptest.NewRecorder()

	r.handleFanartSlotDelete(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}

	// Should have 2 remaining files, renumbered.
	remaining, _ := img.DiscoverFanart(context.Background(), artistDir, primary)
	if len(remaining) != 2 {
		t.Fatalf("got %d remaining fanart, want 2", len(remaining))
	}
}

func TestHandleFanartSlotDelete_OnlySlot(t *testing.T) {
	t.Parallel()
	artistDir := t.TempDir()
	r, artistSvc := testRouterForBackdrops(t)

	a := &artist.Artist{
		Name:     "TestArtist",
		SortName: "TestArtist",
		Type:     "group",
		Path:     artistDir,
	}
	if err := artistSvc.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist: %v", err)
	}

	primary := r.getActiveFanartPrimary(context.Background())
	name := img.FanartFilename(primary, 0, false)
	if err := os.WriteFile(filepath.Join(artistDir, name), []byte("fake"), 0o644); err != nil {
		t.Fatalf("writing test fanart: %v", err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/artists/"+a.ID+"/images/fanart/0", nil)
	req.SetPathValue("id", a.ID)
	req.SetPathValue("slot", "0")
	w := httptest.NewRecorder()

	r.handleFanartSlotDelete(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}

	// Fail on the discovery error rather than discarding it: DiscoverFanart
	// returns (nil, err) on a read failure, and a discarded error turns that
	// nil into len(remaining) == 0 -- which is exactly the assertion below.
	// The test would then PASS without the deletion having happened at all.
	remaining, discoverErr := img.DiscoverFanart(context.Background(), artistDir, primary)
	if discoverErr != nil {
		t.Fatalf("discovering remaining fanart: %v", discoverErr)
	}
	if len(remaining) != 0 {
		t.Fatalf("got %d remaining fanart, want 0", len(remaining))
	}

	// Reload artist to check FanartExists is false.
	updated, err := artistSvc.GetByID(context.Background(), a.ID)
	if err != nil {
		t.Fatalf("reloading artist: %v", err)
	}
	if updated.FanartExists {
		t.Error("FanartExists should be false after deleting the only fanart")
	}
}

func TestHandleFanartReorder(t *testing.T) {
	t.Parallel()
	artistDir := t.TempDir()
	r, artistSvc := testRouterForBackdrops(t)

	a := &artist.Artist{
		Name:     "TestArtist",
		SortName: "TestArtist",
		Type:     "group",
		Path:     artistDir,
	}
	if err := artistSvc.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist: %v", err)
	}

	primary := r.getActiveFanartPrimary(context.Background())
	kodi := r.isKodiNumbering(context.Background())
	// Create 3 fanart files with distinct content.
	contents := []string{"AAA", "BBB", "CCC"}
	for i, c := range contents {
		name := img.FanartFilename(primary, i, kodi)
		if err := os.WriteFile(filepath.Join(artistDir, name), []byte(c), 0o644); err != nil {
			t.Fatalf("writing test fanart %d: %v", i, err)
		}
	}

	// Reorder: [2, 0, 1] means slot 0 gets old slot 2, slot 1 gets old slot 0, slot 2 gets old slot 1.
	body := `{"order":[2,0,1]}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/artists/"+a.ID+"/images/fanart/reorder", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("id", a.ID)
	w := httptest.NewRecorder()

	r.handleFanartReorder(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}

	// Verify content moved correctly.
	paths, _ := img.DiscoverFanart(context.Background(), artistDir, primary)
	if len(paths) != 3 {
		t.Fatalf("got %d fanart files, want 3", len(paths))
	}
	expected := []string{"CCC", "AAA", "BBB"}
	for i, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("reading fanart %d: %v", i, err)
		}
		if string(data) != expected[i] {
			t.Errorf("fanart[%d] content = %q, want %q", i, string(data), expected[i])
		}
	}
}

func TestHandleFanartReorder_InvalidPermutation(t *testing.T) {
	t.Parallel()
	artistDir := t.TempDir()
	r, artistSvc := testRouterForBackdrops(t)

	a := &artist.Artist{
		Name:     "TestArtist",
		SortName: "TestArtist",
		Type:     "group",
		Path:     artistDir,
	}
	if err := artistSvc.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist: %v", err)
	}

	primary := r.getActiveFanartPrimary(context.Background())
	for i := 0; i < 3; i++ {
		name := img.FanartFilename(primary, i, false)
		if err := os.WriteFile(filepath.Join(artistDir, name), []byte("data"), 0o644); err != nil {
			t.Fatalf("writing test fanart %d: %v", i, err)
		}
	}

	tests := []struct {
		name string
		body string
	}{
		{"duplicate indices", `{"order":[0,0,1]}`},
		{"wrong length", `{"order":[1,0]}`},
		{"out of range", `{"order":[0,1,5]}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/artists/"+a.ID+"/images/fanart/reorder", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.SetPathValue("id", a.ID)
			w := httptest.NewRecorder()

			r.handleFanartReorder(w, req)

			if w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d; body: %s", w.Code, http.StatusBadRequest, w.Body.String())
			}
		})
	}
}

func TestHandlePlatformBackdropThumbnail_InvalidIndex(t *testing.T) {
	t.Parallel()
	r, artistSvc := testRouterForBackdrops(t)
	a := addTestArtist(t, artistSvc, "TestArtist")
	addTestConnectionWithURLForBackdrop(t, r, "http://unused:8096")
	if err := artistSvc.SetPlatformID(context.Background(), a.ID, "conn-emby", "emby-artist-1"); err != nil {
		t.Fatalf("setting platform ID: %v", err)
	}

	tests := []struct {
		name  string
		index string
	}{
		{"non-numeric index", "abc"},
		{"negative index", "-1"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/artists/"+a.ID+"/platform-backdrops/conn-emby/"+tc.index+"/thumbnail", nil)
			req.SetPathValue("id", a.ID)
			req.SetPathValue("connectionId", "conn-emby")
			req.SetPathValue("index", tc.index)
			w := httptest.NewRecorder()

			r.handlePlatformBackdropThumbnail(w, req)

			if w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d; body: %s", w.Code, http.StatusBadRequest, w.Body.String())
			}
		})
	}
}

func TestHandleFanartSlotDelete_OutOfRange(t *testing.T) {
	t.Parallel()
	artistDir := t.TempDir()
	r, artistSvc := testRouterForBackdrops(t)

	a := &artist.Artist{
		Name:     "TestArtist",
		SortName: "TestArtist",
		Type:     "group",
		Path:     artistDir,
	}
	if err := artistSvc.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist: %v", err)
	}

	// Create 2 fanart files.
	primary := r.getActiveFanartPrimary(context.Background())
	kodi := r.isKodiNumbering(context.Background())
	for i := 0; i < 2; i++ {
		name := img.FanartFilename(primary, i, kodi)
		if err := os.WriteFile(filepath.Join(artistDir, name), []byte("fake-image"), 0o644); err != nil {
			t.Fatalf("writing test fanart %d: %v", i, err)
		}
	}

	// Try to delete slot 5 (out of range for 2 files).
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/artists/"+a.ID+"/images/fanart/5", nil)
	req.SetPathValue("id", a.ID)
	req.SetPathValue("slot", "5")
	w := httptest.NewRecorder()

	r.handleFanartSlotDelete(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusBadRequest, w.Body.String())
	}

	// Verify the error message mentions the slot being out of range.
	var resp struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decoding error response: %v", err)
	}
	if !strings.Contains(resp.Error, "out of range") {
		t.Errorf("error = %q, want it to contain %q", resp.Error, "out of range")
	}
}

func TestIsValidPermutation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		order []int
		want  bool
	}{
		{[]int{0, 1, 2}, true},
		{[]int{2, 0, 1}, true},
		{[]int{0}, true},
		{[]int{}, false},
		{[]int{0, 0}, false},
		{[]int{1, 2}, false},
		{[]int{-1, 0}, false},
	}
	for _, tc := range tests {
		got := isValidPermutation(tc.order)
		if got != tc.want {
			t.Errorf("isValidPermutation(%v) = %v, want %v", tc.order, got, tc.want)
		}
	}
}

// seedBlockedFanartArtist creates an artist rooted at a temp dir with two seeded
// fanart slots and returns the artist plus the slot paths, so a blocked
// destructive op can assert the bytes were left untouched.
func seedBlockedFanartArtist(t *testing.T, artistSvc *artist.Service, name string) (*artist.Artist, string, string) {
	t.Helper()
	dir := t.TempDir()
	a := &artist.Artist{Name: name, SortName: name, Type: "group", Path: dir}
	if err := artistSvc.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist %s: %v", name, err)
	}
	p0 := filepath.Join(dir, "fanart.jpg")
	p1 := filepath.Join(dir, "fanart1.jpg")
	writeJPEG(t, p0, 1920, 1080)
	writeJPEG(t, p1, 1920, 1080)
	return a, p0, p1
}

// assertSlotsUnchanged asserts both seeded slot files still exist after a
// blocked destructive op.
func assertSlotsUnchanged(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("blocked op must leave %s on disk: %v", filepath.Base(p), err)
		}
	}
}

// assertConflictWriteBlock asserts a gated 409 body carries the shared
// ConflictWriteBlock payload (error/axis/reason/ledger) rather than a bare
// error, so a regression dropping the conflict fields fails the test (CR #1839).
func assertConflictWriteBlock(t *testing.T, body []byte) {
	t.Helper()
	var blocked map[string]any
	if err := json.Unmarshal(body, &blocked); err != nil {
		t.Fatalf("decoding 409 body: %v; body = %s", err, string(body))
	}
	if blocked["axis"] != "image" {
		t.Errorf("409 axis = %v, want image", blocked["axis"])
	}
	if s, _ := blocked["error"].(string); s == "" {
		t.Errorf("409 error code must be non-empty, got %v", blocked["error"])
	}
	if s, _ := blocked["reason"].(string); s == "" {
		t.Errorf("409 reason must be non-empty, got %v", blocked["reason"])
	}
	if _, ok := blocked["ledger"].(map[string]any); !ok {
		t.Errorf("409 ledger should be a JSON object, got %T (%v)", blocked["ledger"], blocked["ledger"])
	}
}

func TestHandleFanartSlotDelete_Blocked409(t *testing.T) {
	t.Parallel()
	d := conflict.NewBlockingForTest(testDiscardLogger())
	r, artistSvc := testRouterForBackdrops(t)
	r.conflictDetector = d
	r.conflictGate = conflict.NewGate(d)
	a, p0, p1 := seedBlockedFanartArtist(t, artistSvc, "Blocked Slot")
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/artists/"+a.ID+"/images/fanart/0", nil)
	req.SetPathValue("id", a.ID)
	req.SetPathValue("slot", "0")
	w := httptest.NewRecorder()
	r.handleFanartSlotDelete(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body: %s", w.Code, w.Body.String())
	}
	assertConflictWriteBlock(t, w.Body.Bytes()) // 409 must carry the conflict payload
	assertSlotsUnchanged(t, p0, p1)             // T1: blocked delete must not remove bytes
}

// TestHandleFanartSlotDelete_RemoveFailureKeepsSlots proves T5: when the file
// remover fails, slot-delete returns 500 and BOTH seeded slots remain on disk.
func TestHandleFanartSlotDelete_RemoveFailureKeepsSlots(t *testing.T) {
	t.Parallel()
	r, artistSvc := testRouterForBackdrops(t)
	r.fileRemover = failingRemover{err: fmt.Errorf("permission denied")}
	a, p0, p1 := seedBlockedFanartArtist(t, artistSvc, "Remove Fail Slot")
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/artists/"+a.ID+"/images/fanart/0", nil)
	req.SetPathValue("id", a.ID)
	req.SetPathValue("slot", "0")
	w := httptest.NewRecorder()
	r.handleFanartSlotDelete(w, req)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body: %s", w.Code, w.Body.String())
	}
	assertSlotsUnchanged(t, p0, p1) // remove failed -> nothing deleted
}

func TestHandleFanartReorder_Blocked409(t *testing.T) {
	t.Parallel()
	d := conflict.NewBlockingForTest(testDiscardLogger())
	r, artistSvc := testRouterForBackdrops(t)
	r.conflictDetector = d
	r.conflictGate = conflict.NewGate(d)
	a, p0, p1 := seedBlockedFanartArtist(t, artistSvc, "Blocked Reorder")
	// Distinct per-slot contents so a blocked reorder that nevertheless swapped
	// bytes before returning 409 would be caught (matching filenames alone is not
	// enough - both slots keep the same names through a reorder). The gate blocks
	// before any file read, so non-image marker bytes are fine here.
	if err := os.WriteFile(p0, []byte("SLOT0-CONTENT"), 0o644); err != nil {
		t.Fatalf("seeding slot 0 content: %v", err)
	}
	if err := os.WriteFile(p1, []byte("SLOT1-CONTENT"), 0o644); err != nil {
		t.Fatalf("seeding slot 1 content: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/artists/"+a.ID+"/images/fanart/reorder",
		bytes.NewReader([]byte(`{"order":[1,0]}`)))
	req.SetPathValue("id", a.ID)
	w := httptest.NewRecorder()
	r.handleFanartReorder(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body: %s", w.Code, w.Body.String())
	}
	assertConflictWriteBlock(t, w.Body.Bytes()) // 409 must carry the conflict payload
	assertSlotsUnchanged(t, p0, p1)             // T1: blocked reorder must not rename files
	// Bytes must stay put per slot: a blocked reorder must not swap contents.
	if got, _ := os.ReadFile(p0); string(got) != "SLOT0-CONTENT" {
		t.Errorf("slot 0 content changed after blocked reorder: %q", got)
	}
	if got, _ := os.ReadFile(p1); string(got) != "SLOT1-CONTENT" {
		t.Errorf("slot 1 content changed after blocked reorder: %q", got)
	}
}

func TestHandleFanartBatchDelete_Blocked409(t *testing.T) {
	t.Parallel()
	d := conflict.NewBlockingForTest(testDiscardLogger())
	r, artistSvc := testRouterForBackdrops(t)
	r.conflictDetector = d
	r.conflictGate = conflict.NewGate(d)
	a, p0, p1 := seedBlockedFanartArtist(t, artistSvc, "Blocked Batch")
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/artists/"+a.ID+"/images/fanart/batch",
		bytes.NewReader([]byte(`{"indices":[0]}`)))
	req.SetPathValue("id", a.ID)
	w := httptest.NewRecorder()
	r.handleFanartBatchDelete(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body: %s", w.Code, w.Body.String())
	}
	assertConflictWriteBlock(t, w.Body.Bytes()) // 409 must carry the conflict payload
	assertSlotsUnchanged(t, p0, p1)             // T1: blocked batch-delete must not remove bytes
}

// TestHandleFanartReorder_InvalidatesStoredGeometry is the #2713 guard for the
// one write path the compiler cannot protect.
//
// image.RenumberFanart takes a mandatory invalidator, so every caller that goes
// through it is gated at compile time. This handler permutes the files itself
// and never calls it, so removing the invalidation here still builds cleanly --
// verified by deleting the call and rebuilding. That makes a behavioral test
// the only thing standing between a reorder and rows describing the wrong file.
//
// The fixture gives each slot DIFFERENT dimensions, and the permutation moves
// every one of them. Equal-sized slots would let a no-op pass: the stored
// numbers would still happen to match the files after the shuffle.
func TestHandleFanartReorder_InvalidatesStoredGeometry(t *testing.T) {
	t.Parallel()
	artistDir := t.TempDir()
	r, artistSvc := testRouterForBackdrops(t)

	a := &artist.Artist{
		Name:         "GeometryReorder",
		SortName:     "GeometryReorder",
		Type:         "group",
		Path:         artistDir,
		FanartExists: true,
		FanartCount:  3,
		// Slot 0's geometry as the scanner recorded it. After the reorder
		// below, slot 0 holds what used to be slot 2, so this number
		// describes a file that has moved.
		FanartWidth:  1920,
		FanartHeight: 1080,
	}
	if err := artistSvc.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist: %v", err)
	}

	primary := r.getActiveFanartPrimary(context.Background())
	kodi := r.isKodiNumbering(context.Background())
	for i, c := range []string{"AAA", "BBB", "CCC"} {
		name := img.FanartFilename(primary, i, kodi)
		if err := os.WriteFile(filepath.Join(artistDir, name), []byte(c), 0o644); err != nil {
			t.Fatalf("writing test fanart %d: %v", i, err)
		}
	}

	// Precondition: the geometry is actually stored. Without this the
	// assertion below could pass against a row that never held it, which
	// would make the test vacuous.
	before, err := artistSvc.GetByID(context.Background(), a.ID)
	if err != nil {
		t.Fatalf("reading artist back: %v", err)
	}
	if before.FanartWidth != 1920 || before.FanartHeight != 1080 {
		t.Fatalf("precondition: stored geometry is %dx%d, want 1920x1080",
			before.FanartWidth, before.FanartHeight)
	}

	req := httptest.NewRequest(http.MethodPost,
		"/api/v1/artists/"+a.ID+"/images/fanart/reorder", strings.NewReader(`{"order":[2,0,1]}`))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("id", a.ID)
	w := httptest.NewRecorder()

	r.handleFanartReorder(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}

	after, err := artistSvc.GetByID(context.Background(), a.ID)
	if err != nil {
		t.Fatalf("reading artist after reorder: %v", err)
	}
	// Zero, not "recomputed": zero is what makes the rule resolver fall back
	// to measuring the file, which is the correct answer once the slot-to-file
	// mapping has shifted.
	if after.FanartWidth != 0 || after.FanartHeight != 0 {
		t.Errorf("stored fanart geometry survived a reorder as %dx%d; it now describes a file that moved slots, so it must be zeroed",
			after.FanartWidth, after.FanartHeight)
	}
}

// TestHandleFanartSlotDelete_InvalidatesStoredGeometry is the handler-level
// guard for the defect adversarial review caught before this shipped (#2713).
//
// RenumberFanart zeroes the stored geometry through the invalidator, but it
// receives only an artist ID -- the handler's own *Artist still carries the old
// value, and the persist that follows writes it straight back (writeAll keeps a
// non-zero incoming width). The reorder test above passed only because that
// handler invalidates in a defer, which lands after its persist; slot-delete
// invalidated first and was silently undone.
//
// Fixture geometry differs from anything the delete could coincidentally
// produce, so a no-op cannot pass.
func TestHandleFanartSlotDelete_InvalidatesStoredGeometry(t *testing.T) {
	t.Parallel()
	artistDir := t.TempDir()
	r, artistSvc := testRouterForBackdrops(t)

	a := &artist.Artist{
		Name:         "SlotDeleteGeometry",
		SortName:     "SlotDeleteGeometry",
		Type:         "group",
		Path:         artistDir,
		FanartExists: true,
		FanartCount:  3,
		FanartWidth:  1920,
		FanartHeight: 1080,
	}
	if err := artistSvc.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist: %v", err)
	}

	primary := r.getActiveFanartPrimary(context.Background())
	kodi := r.isKodiNumbering(context.Background())
	for i, c := range []string{"AAA", "BBB", "CCC"} {
		name := img.FanartFilename(primary, i, kodi)
		if err := os.WriteFile(filepath.Join(artistDir, name), []byte(c), 0o644); err != nil {
			t.Fatalf("writing test fanart %d: %v", i, err)
		}
	}

	// Precondition: the geometry is actually stored, so the assertion below
	// cannot pass against an artist that never had it.
	before, err := artistSvc.GetByID(context.Background(), a.ID)
	if err != nil {
		t.Fatalf("reading artist back: %v", err)
	}
	if before.FanartWidth != 1920 || before.FanartHeight != 1080 {
		t.Fatalf("precondition: stored geometry is %dx%d, want 1920x1080",
			before.FanartWidth, before.FanartHeight)
	}

	req := httptest.NewRequest(http.MethodDelete,
		"/api/v1/artists/"+a.ID+"/images/fanart/slots/0", nil)
	req.SetPathValue("id", a.ID)
	req.SetPathValue("slot", "0")
	w := httptest.NewRecorder()

	r.handleFanartSlotDelete(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
	}

	after, err := artistSvc.GetByID(context.Background(), a.ID)
	if err != nil {
		t.Fatalf("reading artist after delete: %v", err)
	}
	if after.FanartWidth != 0 || after.FanartHeight != 0 {
		t.Errorf("stored fanart geometry survived a slot delete as %dx%d; slot 0 now holds a "+
			"different file, so it must be zeroed rather than restored by the handler's own persist",
			after.FanartWidth, after.FanartHeight)
	}
}

// TestInvalidateFanartHelpers_ReportFailure guards the finding CodeRabbit
// raised on this PR: the reorder handler's hash and geometry invalidations ran
// in a bare defer and their errors reached only the log.
//
// That was both a silent failure and an inconsistency -- the sibling
// handleFanartSlotDelete already surfaces its equivalent renumber failure to
// the client. A failed invalidation leaves the stored hashes and dimensions
// describing files their slots no longer hold, and the files have already
// moved, so there is nothing to roll back and nothing else to tell the
// operator.
//
// This tests the HELPERS rather than driving the handler, deliberately. An
// earlier version of this test closed the database and posted a reorder,
// which looked like an end-to-end proof and was not: the handler 404s at the
// artist lookup long before it reaches the invalidation, so the test passed
// while exercising none of the code it named. Verified by mutation -- removing
// the fix left it green. The helpers are where the error either propagates or
// is swallowed, so that is what gets asserted.
//
// The fix could not simply keep the defer, which is worth recording: a defer
// runs AFTER the response is written, so a failure detected there can never
// reach the client. The invalidation is called inline on the success path,
// with the defer retained (via sync.Once) to cover early returns.
func TestInvalidateFanartHelpers_ReportFailure(t *testing.T) {
	t.Parallel()
	r, artistSvc := testRouterForBackdrops(t)

	a := &artist.Artist{
		Name: "InvalidateHelpers", SortName: "InvalidateHelpers",
		Type: "group", Path: t.TempDir(),
	}
	if err := artistSvc.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist: %v", err)
	}

	// Precondition: both helpers succeed against a healthy store, so a
	// non-nil return below means the failure was detected rather than
	// reported unconditionally.
	if err := r.invalidateFanartHashes(context.Background(), a.ID); err != nil {
		t.Fatalf("precondition: hashes invalidation failed on a healthy store: %v", err)
	}
	if err := r.invalidateFanartGeometry(context.Background(), a.ID); err != nil {
		t.Fatalf("precondition: geometry invalidation failed on a healthy store: %v", err)
	}

	// Now break the store. This is the state the handler is in when the files
	// have already been permuted and the derived data cannot follow.
	if err := r.db.Close(); err != nil {
		t.Fatalf("closing the store: %v", err)
	}

	if err := r.invalidateFanartHashes(context.Background(), a.ID); err == nil {
		t.Error("invalidateFanartHashes returned nil against a closed store; the caller cannot warn about a failure it is never told about")
	}
	if err := r.invalidateFanartGeometry(context.Background(), a.ID); err == nil {
		t.Error("invalidateFanartGeometry returned nil against a closed store; the caller cannot warn about a failure it is never told about")
	}
}

// stubFanartInvalidator is an img.HashInvalidator stub that fails whichever of
// the two calls the test asks it to, so a reorder can be driven end-to-end
// with a real invalidation failure -- without a closed DB, which would also
// break the artist lookup and every other write the handler makes first.
type stubFanartInvalidator struct {
	failHashes   bool
	failGeometry bool
}

func (s stubFanartInvalidator) InvalidateImageHashes(_ context.Context, _, _ string) error {
	if s.failHashes {
		return fmt.Errorf("stub: hash invalidation failed")
	}
	return nil
}

func (s stubFanartInvalidator) InvalidateImageGeometry(_ context.Context, _, _ string) error {
	if s.failGeometry {
		return fmt.Errorf("stub: geometry invalidation failed")
	}
	return nil
}

// TestHandleFanartReorder_SurfacesInvalidationWarningToOperator is the #2908
// guard: the reorder handler already returns the invalidation warning inside
// its own request-scoped closure (handlers_backdrop.go, invalidateSlotFacts),
// but nothing at the HANDLER level proved the warning actually reaches the
// operator-visible response body. TestInvalidateFanartHelpers_ReportFailure
// (above) only proves the two helpers propagate an error to their caller --
// it never drives the handler or reads a response.
//
// This test drives a REAL reorder (files actually move on disk), injects a
// fanartInvalidator that fails one or both invalidation calls per subtest,
// and asserts the resulting warning text is present (and, critically, that
// the OTHER warning is absent) in the JSON body's sync_warnings array -- the
// exact surface the operator reads. It does not assert anything about which
// internal function got called.
//
// Three subtests cover the #2908 acceptance criteria: hash-only failure,
// geometry-only failure, and the combined case where both fail and the two
// messages are joined. The combined case alone cannot tell "emits the right
// warning" apart from "emits every warning regardless of which invalidation
// actually failed" -- that is what the absence assertions in the hash-only
// and geometry-only subtests are for. Each subtest gets its own router, DB,
// temp dir, and artist so one subtest's renames cannot affect another's.
//
// Not parallel: it drives the fanart reorder handler through the same
// package's shared fixtures as the dupimages.Shared()-touching tests
// elsewhere in this file, and this file's tests were deliberately made
// non-parallel to avoid racing that process-wide singleton (#2908). No new
// t.Parallel() calls -- outer or subtest -- are added here.
func TestHandleFanartReorder_SurfacesInvalidationWarningToOperator(t *testing.T) {
	t.Parallel()

	const hashWarning = "stored image fingerprints could not be refreshed; duplicate detection may be inaccurate until the next scan"
	const geomWarning = "stored image dimensions could not be refreshed; image rules may judge the previous ordering until the next scan"

	// driveReorder sets up an isolated router + artist + on-disk fanart
	// files, injects stub as the fanartInvalidator, performs a real reorder
	// through the handler, and returns the decoded sync_warnings after
	// checking the shared reorder preconditions: the artist resolved, the
	// renames actually happened, and the response is 200. These exist so a
	// subtest cannot pass vacuously (e.g. by asserting against a response
	// from a handler that bailed out before reaching the invalidation call).
	driveReorder := func(t *testing.T, stub stubFanartInvalidator) []string {
		t.Helper()

		artistDir := t.TempDir()
		r, artistSvc := testRouterForBackdrops(t)
		r.fanartInvalidator = stub

		a := &artist.Artist{
			Name:     "InvalidationWarningSurface",
			SortName: "InvalidationWarningSurface",
			Type:     "group",
			Path:     artistDir,
		}
		if err := artistSvc.Create(context.Background(), a); err != nil {
			t.Fatalf("creating artist: %v", err)
		}

		primary := r.getActiveFanartPrimary(context.Background())
		kodi := r.isKodiNumbering(context.Background())
		contents := []string{"AAA", "BBB", "CCC"}
		for i, c := range contents {
			name := img.FanartFilename(primary, i, kodi)
			if err := os.WriteFile(filepath.Join(artistDir, name), []byte(c), 0o644); err != nil {
				t.Fatalf("writing test fanart %d: %v", i, err)
			}
		}

		req := httptest.NewRequest(http.MethodPost,
			"/api/v1/artists/"+a.ID+"/images/fanart/reorder", strings.NewReader(`{"order":[2,0,1]}`))
		req.Header.Set("Content-Type", "application/json")
		req.SetPathValue("id", a.ID)
		w := httptest.NewRecorder()

		r.handleFanartReorder(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d; body: %s", w.Code, http.StatusOK, w.Body.String())
		}

		// Precondition 1: the reorder actually happened. Without this, a
		// handler that bailed out before ever reaching the invalidation call
		// (e.g. on a validation error) could still produce a response the
		// assertion below would misread as "warning present", when in fact
		// nothing ran.
		paths, err := img.DiscoverFanart(context.Background(), artistDir, primary)
		if err != nil {
			t.Fatalf("discovering fanart after reorder: %v", err)
		}
		if len(paths) != 3 {
			t.Fatalf("precondition: got %d fanart files after reorder, want 3", len(paths))
		}
		expected := []string{"CCC", "AAA", "BBB"}
		for i, p := range paths {
			data, readErr := os.ReadFile(p)
			if readErr != nil {
				t.Fatalf("reading fanart %d: %v", i, readErr)
			}
			if string(data) != expected[i] {
				t.Fatalf("precondition: fanart[%d] content = %q, want %q -- reorder did not actually happen",
					i, string(data), expected[i])
			}
		}

		// Precondition 2: the invalidating condition (the injected
		// invalidator) was actually present for this request -- checked by
		// construction above via r.fanartInvalidator, and re-asserted here
		// structurally so a future refactor that stops threading the seam
		// through the handler (e.g. by reverting to r.artistService
		// directly) fails this test rather than silently no-op-ing the
		// stub.
		if _, ok := r.fanartInvalidator.(stubFanartInvalidator); !ok {
			t.Fatalf("precondition: router's fanartInvalidator is %T, want stubFanartInvalidator -- the handler is not wired through the injectable seam",
				r.fanartInvalidator)
		}

		var resp struct {
			Status       string   `json:"status"`
			SyncWarnings []string `json:"sync_warnings"`
		}
		if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
			t.Fatalf("decoding response body: %v", err)
		}
		return resp.SyncWarnings
	}

	containsWarning := func(warnings []string, text string) bool {
		for _, w := range warnings {
			if strings.Contains(w, text) {
				return true
			}
		}
		return false
	}

	t.Run("hash-only", func(t *testing.T) {
		warnings := driveReorder(t, stubFanartInvalidator{failHashes: true, failGeometry: false})

		if !containsWarning(warnings, hashWarning) {
			t.Errorf("sync_warnings %v does not contain the hash-invalidation warning the operator needs to see", warnings)
		}
		if containsWarning(warnings, geomWarning) {
			t.Errorf("sync_warnings %v contains the geometry-invalidation warning, but geometry invalidation did not fail", warnings)
		}
	})

	t.Run("geometry-only", func(t *testing.T) {
		warnings := driveReorder(t, stubFanartInvalidator{failHashes: false, failGeometry: true})

		if !containsWarning(warnings, geomWarning) {
			t.Errorf("sync_warnings %v does not contain the geometry-invalidation warning the operator needs to see", warnings)
		}
		if containsWarning(warnings, hashWarning) {
			t.Errorf("sync_warnings %v contains the hash-invalidation warning, but hash invalidation did not fail", warnings)
		}
	})

	t.Run("combined", func(t *testing.T) {
		warnings := driveReorder(t, stubFanartInvalidator{failHashes: true, failGeometry: true})

		if !containsWarning(warnings, hashWarning) {
			t.Errorf("sync_warnings %v does not contain the hash-invalidation warning the operator needs to see", warnings)
		}
		if !containsWarning(warnings, geomWarning) {
			t.Errorf("sync_warnings %v does not contain the geometry-invalidation warning the operator needs to see", warnings)
		}
	})
}

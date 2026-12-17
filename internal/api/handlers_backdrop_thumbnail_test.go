package api

import (
	"bytes"
	"context"
	"encoding/json"
	"image/color"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/sydlexius/stillwater/internal/connection"
	"github.com/sydlexius/stillwater/internal/publish/publishtest"
)

// thumbEnv: one artist on an Emby fake whose list a test can change mid-run.
type thumbEnv struct {
	r        *Router
	peer     *publishtest.Peer
	artistID string
}

func newThumbEnv(t *testing.T, pictures [][]byte) thumbEnv {
	t.Helper()
	peer := publishtest.NewPeer(connection.TypeEmby, pictures)
	srv := httptest.NewServer(peer)
	t.Cleanup(srv.Close)
	r, artistSvc := testRouterForBackdrops(t)
	a := addTestArtist(t, artistSvc, "ThumbArtist")
	addTestConnectionWithURLForBackdrop(t, r, srv.URL)
	if err := artistSvc.SetPlatformID(context.Background(), a.ID, "conn-emby", "emby-artist-1"); err != nil {
		t.Fatalf("setting platform ID: %v", err)
	}
	return thumbEnv{r: r, peer: peer, artistID: a.ID}
}

// list returns the one connection's backdrops from the JSON listing.
func (e thumbEnv) list(t *testing.T) []platformBackdropItem {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/artists/"+e.artistID+"/platform-backdrops", nil)
	req.SetPathValue("id", e.artistID)
	w := httptest.NewRecorder()
	e.r.handlePlatformBackdrops(w, req)
	var resp struct {
		Connections []platformBackdropConnection `json:"connections"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || len(resp.Connections) != 1 {
		t.Fatalf("listing: err=%v", err)
	}
	return resp.Connections[0].Backdrops
}

// thumb requests target as the router would: path segments become path values.
func (e thumbEnv) thumb(t *testing.T, target string) *httptest.ResponseRecorder {
	t.Helper()
	u, err := url.Parse(target)
	if err != nil {
		t.Fatalf("parsing %q: %v", target, err)
	}
	p := strings.Split(strings.Trim(u.Path, "/"), "/") // api v1 artists ID platform-backdrops CONN INDEX thumbnail
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.SetPathValue("id", p[3])
	req.SetPathValue("connectionId", p[5])
	req.SetPathValue("index", p[6])
	w := httptest.NewRecorder()
	e.r.handlePlatformBackdropThumbnail(w, req)
	return w
}

// After indices shift, the pre-shift URL must refuse (412, no-store, no bytes)
// rather than show B under A's tile, and the new listing must name a new URL.
func TestPlatformBackdropThumbnail_ShiftedIndexIsRefused(t *testing.T) {
	t.Parallel()
	a, b := solidTestJPEG(t, color.RGBA{R: 255, A: 255}), solidTestJPEG(t, color.RGBA{B: 255, A: 255})
	e := newThumbEnv(t, [][]byte{a, b})

	urlA := e.list(t)[0].ThumbnailURL
	if w := e.thumb(t, urlA); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), a) {
		t.Fatalf("first fetch: status=%d, want 200 with A's bytes", w.Code)
	}
	e.peer.OperatorDelete(0) // A goes away, B shifts into index 0
	second := e.list(t)
	if second[0].ThumbnailURL == urlA {
		t.Errorf("index 0 holds a new image but the URL is unchanged: %s", urlA)
	}
	if w := e.thumb(t, second[0].ThumbnailURL); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), b) {
		t.Errorf("new URL: status=%d, want 200 with B's bytes", w.Code)
	}

	w := e.thumb(t, urlA) // the browser still holds, or replays, the old URL
	if w.Code != http.StatusPreconditionFailed || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("old URL: status=%d cache=%q, want 412 no-store", w.Code, w.Header().Get("Cache-Control"))
	}
	if bytes.Contains(w.Body.Bytes(), b) || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") {
		t.Errorf("412 must be a JSON error without B's bytes; type=%q", w.Header().Get("Content-Type"))
	}
}

// Each shape of the sha256 parameter; {0} in query is the listed digest.
func TestPlatformBackdropThumbnail_DigestParameter(t *testing.T) {
	t.Parallel()
	pics := [][]byte{solidTestJPEG(t, color.RGBA{R: 255, A: 255}), solidTestJPEG(t, color.RGBA{B: 255, A: 255})}
	tests := []struct {
		name     string
		query    string
		prepare  func(e thumbEnv) // runs after listing
		status   int
		cache    string
		wantBody bool // the response is image 0's bytes
		platform bool // the platform was asked for an image
	}{
		{"verified digest", "?sha256={0}", nil, http.StatusOK, "private, max-age=3600", true, true},
		{"no digest is uncacheable", "", nil, http.StatusOK, "no-store", true, true},
		{"changed after the listing", "?sha256={0}", func(e thumbEnv) { e.peer.OperatorDelete(0) }, http.StatusPreconditionFailed, "no-store", false, true},
		{"platform failure", "?sha256={0}", func(e thumbEnv) { e.peer.InjectFault(http.MethodGet, 0, 1) }, http.StatusBadGateway, "no-store", false, true},
		{"empty digest", "?sha256=", nil, http.StatusBadRequest, "no-store", false, false},
		{"uppercase hex", "?sha256=ABCDEF" + strings.Repeat("0", 58), nil, http.StatusBadRequest, "no-store", false, false},
		{"64 characters, not hex", "?sha256=" + strings.Repeat("g", 64), nil, http.StatusBadRequest, "no-store", false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := newThumbEnv(t, pics)
			listed := e.list(t)
			query := strings.ReplaceAll(tc.query, "{0}", listed[0].SHA256)
			if tc.prepare != nil {
				tc.prepare(e)
			}
			before := len(e.peer.Requests())

			w := e.thumb(t, "/api/v1/artists/"+e.artistID+"/platform-backdrops/conn-emby/0/thumbnail"+query)

			if w.Code != tc.status || w.Header().Get("Cache-Control") != tc.cache {
				t.Errorf("status=%d cache=%q, want %d %q; body: %.80s", w.Code, w.Header().Get("Cache-Control"), tc.status, tc.cache, w.Body.String())
			}
			if got := bytes.Equal(w.Body.Bytes(), pics[0]); got != tc.wantBody {
				t.Errorf("body is image 0 = %v, want %v", got, tc.wantBody)
			}
			if asked := len(e.peer.Requests()) - before; (asked > 0) != tc.platform {
				t.Errorf("platform requests = %d, want asked=%v", asked, tc.platform)
			}
		})
	}
}

// An item whose hash failed has no digest to bind to, so its URL stays plain.
func TestHandlePlatformBackdrops_ThumbnailURLCarriesDigest(t *testing.T) {
	t.Parallel()
	pics := [][]byte{solidTestJPEG(t, color.RGBA{R: 255, A: 255}), solidTestJPEG(t, color.RGBA{G: 255, A: 255})}
	e := newThumbEnv(t, pics)
	e.peer.InjectFault(http.MethodGet, 1, 100) // every download of index 1 fails

	items := e.list(t)
	prefix := "/api/v1/artists/" + e.artistID + "/platform-backdrops/conn-emby/"
	if want := prefix + "0/thumbnail?sha256=" + sha256Hex(pics[0]); items[0].ThumbnailURL != want {
		t.Errorf("hashed URL = %q, want %q", items[0].ThumbnailURL, want)
	}
	if want := prefix + "1/thumbnail"; items[1].ThumbnailURL != want {
		t.Errorf("unhashed URL = %q, want %q", items[1].ThumbnailURL, want)
	}
}

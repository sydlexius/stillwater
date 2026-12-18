package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sydlexius/stillwater/internal/api/middleware"
	"github.com/sydlexius/stillwater/internal/artist"
	"github.com/sydlexius/stillwater/internal/auth"
	"github.com/sydlexius/stillwater/internal/connection"
	"github.com/sydlexius/stillwater/internal/encryption"
	"github.com/sydlexius/stillwater/internal/platform"
	"github.com/sydlexius/stillwater/internal/publish"
	"github.com/sydlexius/stillwater/internal/publish/publishtest"
	"github.com/sydlexius/stillwater/internal/rule"
)

// secretGetter fails every artist load with an error whose text a client must
// never see.
type secretGetter struct{ called bool }

func (g *secretGetter) GetByID(context.Context, string, ...artist.HydrateOpts) (*artist.Artist, error) {
	g.called = true
	return nil, errors.New("dial tcp 10.0.0.9:5432: secret-db-password rejected")
}

// backdropSourcesRig is a Router wired to a real Publisher over real SQLite
// services, plus the services a test needs to seed an artist.
type backdropSourcesRig struct {
	router *Router
	artist *artist.Service
	conn   *connection.Service
}

// newBackdropSourcesRig builds the rig. getter, when non-nil, replaces the
// artist loader the publisher uses (to inject a failure).
func newBackdropSourcesRig(t *testing.T, getter interface {
	GetByID(context.Context, string, ...artist.HydrateOpts) (*artist.Artist, error)
}) *backdropSourcesRig {
	t.Helper()
	db := newTestDB(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	enc, _, err := encryption.NewEncryptor("")
	if err != nil {
		t.Fatalf("creating encryptor: %v", err)
	}
	artistSvc := artist.NewService(db)
	connSvc := connection.NewService(db, enc)
	ruleSvc := rule.NewService(db)
	if err := ruleSvc.SeedDefaults(context.Background()); err != nil {
		t.Fatalf("seeding rules: %v", err)
	}
	platSvc := platform.NewService(db)
	deps := publish.Deps{
		ArtistService: artistSvc, ArtistLister: artistSvc, ArtistGetter: artistSvc,
		ArtistImages: artistSvc, ConnectionService: connSvc, Logger: logger,
		PlatformService: platSvc,
	}
	if getter != nil {
		deps.ArtistGetter = getter
	}
	r := NewRouter(RouterDeps{
		SessionSecret: testSessionSecret, AuthService: auth.NewService(db), ArtistService: artistSvc,
		ConnectionService: connSvc, RuleService: ruleSvc, DB: db, Logger: logger,
		StaticFS: os.DirFS("../../web/static"), Publisher: publish.New(deps),
		PlatformService: platSvc,
	})
	drainDupCacheOnCleanup(t, r)
	return &backdropSourcesRig{router: r, artist: artistSvc, conn: connSvc}
}

func (g *backdropSourcesRig) get(ctx context.Context, id, query string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/artists/"+id+"/backdrop-sources"+query, nil)
	req.SetPathValue("id", id)
	w := httptest.NewRecorder()
	g.router.handleBackdropSources(w, req)
	return w
}

func (g *backdropSourcesRig) seedArtist(t *testing.T) *artist.Artist {
	t.Helper()
	a := &artist.Artist{Name: "Sources Artist", SortName: "Sources Artist", Path: t.TempDir()}
	if err := g.artist.Create(context.Background(), a); err != nil {
		t.Fatalf("creating artist: %v", err)
	}
	return a
}

func TestBackdropSources_NonAdminForbidden(t *testing.T) {
	t.Parallel()
	getter := &secretGetter{}
	g := newBackdropSourcesRig(t, getter)
	ctx := middleware.WithTestRole(middleware.WithTestUserID(context.Background(), "u1"), "operator")
	if w := g.get(ctx, "any", ""); w.Code != http.StatusForbidden {
		t.Errorf("non-admin status = %d, want 403", w.Code)
	}
	if getter.called {
		t.Error("a non-admin request reached the publisher")
	}
}

func TestBackdropSources_UnknownArtistIs404(t *testing.T) {
	t.Parallel()
	g := newBackdropSourcesRig(t, nil)
	if w := g.get(adminContext(), "no-such-artist", ""); w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404; body: %s", w.Code, w.Body.String())
	}
}

func TestBackdropSources_BadRefreshIs400(t *testing.T) {
	t.Parallel()
	g := newBackdropSourcesRig(t, nil)
	a := g.seedArtist(t)
	// Precondition: the same artist answers 200 with a good value, so a 400
	// below is the refresh check and not a missing artist.
	if w := g.get(adminContext(), a.ID, "?refresh=1"); w.Code != http.StatusOK {
		t.Fatalf("refresh=1 status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	// %ZZ is a malformed escape: URL.Query() would drop the pair and the request
	// would read as "no refresh" (a 200 from the memo).
	for _, q := range []string{"?refresh=0", "?refresh=true", "?refresh=", "?refresh=2", "?refresh=1&refresh=1", "?refresh=%ZZ", "?refresh=1&x=%ZZ"} {
		if w := g.get(adminContext(), a.ID, q); w.Code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400", q, w.Code)
		}
	}
}

func TestBackdropSources_NoMappedConnectionIsAnEmptyList(t *testing.T) {
	t.Parallel()
	g := newBackdropSourcesRig(t, nil)
	a := g.seedArtist(t)
	w := g.get(adminContext(), a.ID, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	if got := strings.TrimSpace(w.Body.String()); got != `{"connections":[]}` {
		t.Errorf("body = %s, want {\"connections\":[]}", got)
	}
}

// TestBackdropSources_NoRawErrorTextLeaks covers both leak paths: an internal
// failure (500 with a fixed message) and a dead media server (a 200 whose
// connection carries the fixed message, never the transport error or its URL).
func TestBackdropSources_NoRawErrorTextLeaks(t *testing.T) {
	t.Parallel()
	t.Run("internal failure", func(t *testing.T) {
		t.Parallel()
		g := newBackdropSourcesRig(t, &secretGetter{})
		w := g.get(adminContext(), "a1", "")
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", w.Code)
		}
		if body := w.Body.String(); strings.Contains(body, "secret-db-password") || strings.Contains(body, "10.0.0.9") {
			t.Errorf("500 body leaks the raw error: %q", body)
		}
	})
	t.Run("dead server", func(t *testing.T) {
		t.Parallel()
		dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		deadURL := dead.URL
		dead.Close() // every request is now refused
		g := newBackdropSourcesRig(t, nil)
		a := g.seedArtist(t)
		conn := &connection.Connection{
			Name: "dead", Type: connection.TypeEmby, URL: deadURL, APIKey: "key-must-not-leak",
			Enabled: true, Status: "ok", Emby: &connection.EmbyConfig{PlatformUserID: "u1"},
		}
		if err := g.conn.Create(context.Background(), conn); err != nil {
			t.Fatalf("creating connection: %v", err)
		}
		if err := g.artist.SetPlatformID(context.Background(), a.ID, conn.ID, "p1"); err != nil {
			t.Fatalf("mapping artist: %v", err)
		}
		w := g.get(adminContext(), a.ID, "")
		body := w.Body.String()
		if w.Code != http.StatusOK || !strings.Contains(body, `"state":"error"`) {
			t.Fatalf("status = %d body = %s, want 200 with a connection in state error", w.Code, body)
		}
		for _, leak := range []string{deadURL, "refused", "key-must-not-leak"} {
			if strings.Contains(body, leak) {
				t.Errorf("body leaks %q: %s", leak, body)
			}
		}
	})
}

// TestBackdropSources_StalledServerHitsTheDeadline: a server that never answers
// must not hold the request open. Not parallel: it shortens the package-level
// deadline, and the parallel tests only resume after it has restored it.
func TestBackdropSources_StalledServerHitsTheDeadline(t *testing.T) {
	old := classificationWorkTimeout
	classificationWorkTimeout = 200 * time.Millisecond
	t.Cleanup(func() { classificationWorkTimeout = old })

	// The server stalls for up to 3s, or until the client gives up. Without the
	// deadline the handler would wait the full 3s.
	stalled := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		select {
		case <-req.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	t.Cleanup(stalled.Close)
	g := newBackdropSourcesRig(t, nil)
	a := g.seedArtist(t)
	conn := &connection.Connection{
		Name: "stalled", Type: connection.TypeEmby, URL: stalled.URL, APIKey: "k",
		Enabled: true, Status: "ok", Emby: &connection.EmbyConfig{PlatformUserID: "u1"},
	}
	if err := g.conn.Create(context.Background(), conn); err != nil {
		t.Fatalf("creating connection: %v", err)
	}
	if err := g.artist.SetPlatformID(context.Background(), a.ID, conn.ID, "p1"); err != nil {
		t.Fatalf("mapping artist: %v", err)
	}

	start := time.Now()
	w := g.get(adminContext(), a.ID, "")
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("request took %v; the deadline did not bound it", elapsed)
	}
	if w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 once the deadline passes; body: %s", w.Code, w.Body.String())
	}
}

// memoRig is a rig whose artist is mapped to a real Emby peer, so the peer's
// read count shows whether a request was served from the memo.
type memoRig struct {
	*backdropSourcesRig
	peer   *publishtest.Peer
	artist *artist.Artist
}

func newMemoRig(t *testing.T) *memoRig {
	t.Helper()
	peer := publishtest.NewPeer(connection.TypeEmby, nil)
	srv := httptest.NewServer(peer)
	t.Cleanup(srv.Close)
	g := newBackdropSourcesRig(t, nil)
	a := g.seedArtist(t)
	conn := &connection.Connection{
		Name: "peer", Type: connection.TypeEmby, URL: srv.URL, APIKey: "key",
		Enabled: true, Status: "ok", Emby: &connection.EmbyConfig{PlatformUserID: "u1"},
	}
	if err := g.conn.Create(context.Background(), conn); err != nil {
		t.Fatalf("creating connection: %v", err)
	}
	if err := g.artist.SetPlatformID(context.Background(), a.ID, conn.ID, "p1"); err != nil {
		t.Fatalf("mapping artist: %v", err)
	}
	return &memoRig{backdropSourcesRig: g, peer: peer, artist: a}
}

// assertDropsTheMemo fills the memo, runs act (a local fanart change, which may
// fail), and requires the next request to read the server again.
func (m *memoRig) assertDropsTheMemo(t *testing.T, act func()) {
	t.Helper()
	for i := 0; i < 2; i++ {
		if w := m.get(adminContext(), m.artist.ID, ""); w.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200; body: %s", i, w.Code, w.Body.String())
		}
	}
	// Precondition: the second request was a memo hit, so a later server read
	// proves the memo was dropped rather than never filled.
	if got := m.peer.RequestCount(http.MethodGet); got != 1 {
		t.Fatalf("server reads after two requests = %d, want 1 (memo hit)", got)
	}
	act()
	if w := m.get(adminContext(), m.artist.ID, ""); w.Code != http.StatusOK {
		t.Fatalf("status after the change = %d, want 200", w.Code)
	}
	if got := m.peer.RequestCount(http.MethodGet); got != 2 {
		t.Errorf("server reads after the change = %d, want 2 (memo dropped)", got)
	}
}

// TestBackdropSources_LocalFanartDeleteDropsTheMemo: deleting fanart through
// the web handler bypasses the platform write seam, so the handler must drop
// the artist's memo itself; otherwise the panel keeps showing the deleted
// file's "local twin" for up to ten minutes (#2882 S2b).
func TestBackdropSources_LocalFanartDeleteDropsTheMemo(t *testing.T) {
	t.Parallel()
	m := newMemoRig(t)
	m.assertDropsTheMemo(t, func() {
		req := httptest.NewRequestWithContext(adminContext(), http.MethodDelete, "/api/v1/artists/"+m.artist.ID+"/images/fanart", nil)
		req.SetPathValue("id", m.artist.ID)
		req.SetPathValue("type", "fanart")
		w := httptest.NewRecorder()
		m.router.handleDeleteImage(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("delete status = %d, want 200; body: %s", w.Code, w.Body.String())
		}
	})
}

// TestBackdropSources_FailedUndoStillDropsTheMemo: an undo whose revert fails
// half-way has still changed the folder, so the memo must drop on the error
// path too, and the artist must be resolved before the revert (the violation
// is looked up while it is certain to exist).
func TestBackdropSources_FailedUndoStillDropsTheMemo(t *testing.T) {
	t.Parallel()
	m := newMemoRig(t)
	v := &rule.RuleViolation{
		RuleID: rule.RuleFanartExists, ArtistID: m.artist.ID, ArtistName: m.artist.Name,
		Severity: "error", Message: "missing fanart", Fixable: true, Status: rule.ViolationStatusResolved,
	}
	if err := m.router.ruleService.UpsertViolation(context.Background(), v); err != nil {
		t.Fatalf("seeding violation: %v", err)
	}
	m.assertDropsTheMemo(t, func() {
		undoID := m.router.undoStore.Register(v.ID, func(context.Context) error {
			return errors.New("one file restored, another failed")
		})
		req := httptest.NewRequestWithContext(adminContext(), http.MethodPost, "/api/v1/fix-undo/"+undoID, nil)
		req.SetPathValue("undoId", undoID)
		w := httptest.NewRecorder()
		m.router.handleUndoFix(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("undo status = %d, want 500 (the revert failed); body: %s", w.Code, w.Body.String())
		}
	})
}

// TestBackdropSources_FailedFixStillDropsTheMemo: a fix that errors may have
// written part of what it meant to, so the memo drops on that path too.
func TestBackdropSources_FailedFixStillDropsTheMemo(t *testing.T) {
	t.Parallel()
	m := newMemoRig(t)
	v := &rule.RuleViolation{
		RuleID: rule.RuleFanartExists, ArtistID: m.artist.ID, ArtistName: m.artist.Name,
		Severity: "error", Message: "missing fanart", Fixable: true, Status: rule.ViolationStatusOpen,
	}
	if err := m.router.ruleService.UpsertViolation(context.Background(), v); err != nil {
		t.Fatalf("seeding violation: %v", err)
	}
	m.router.pipeline = &stubPipeline{fixViolationFn: func(context.Context, string) (*rule.FixResult, error) {
		return nil, errors.New("fixer failed after writing")
	}}
	m.assertDropsTheMemo(t, func() {
		req := httptest.NewRequestWithContext(adminContext(), http.MethodPost, "/api/v1/notifications/"+v.ID+"/fix", nil)
		req.SetPathValue("id", v.ID)
		w := httptest.NewRecorder()
		m.router.handleFixViolation(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("fix status = %d, want 500; body: %s", w.Code, w.Body.String())
		}
	})
}

// TestBackdropSources_RulePassDropsTheMemoEvenWhenItFails: the rule fixers can
// renumber or delete fanart after any save or refresh, and a failing pass may
// have fixed some of it before failing.
func TestBackdropSources_RulePassDropsTheMemoEvenWhenItFails(t *testing.T) {
	t.Parallel()
	m := newMemoRig(t)
	m.router.pipeline = &stubPipeline{runForArtistFn: func(context.Context, *artist.Artist) (*rule.RunResult, error) {
		return nil, errors.New("a fixer failed after renumbering")
	}}
	m.assertDropsTheMemo(t, func() { m.router.runRulesAfterRefresh(context.Background(), m.artist) })
}

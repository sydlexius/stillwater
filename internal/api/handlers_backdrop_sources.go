// Package api -- handlers_backdrop_sources.go
//
// Read-only classification of one artist's platform backdrops (#2882 S2b):
// the backend for the artist-detail "Check media servers" panel. For every
// enabled, healthy connection the artist is mapped to, it lists each server
// backdrop with its sha256, its perceptual metadata, whether the local folder
// holds the same bytes, and the platform prune's own verdict for that slot.
//
// Route: GET {basePath}/api/v1/artists/{id}/backdrop-sources (this file).
// Admin-only via requireForeignAdmin, like the sibling
// GET {basePath}/api/v1/artists/{id}/backdrop-repairs. Read-only: it fetches
// platform bytes but changes nothing, so it claims no singleton and never 409s.
package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/sydlexius/stillwater/internal/artist"
)

// classificationWorkTimeout bounds one classification pass (#2882 S2b). The
// work is one fetch per server backdrop across the artist's connections, so
// the bound exists for a stalled server, not for a big library: a pass that
// outlives its deadline aborts and the handler answers 500 rather than holding
// the request open forever. A var, not a const, solely so tests can shorten
// it; production never reassigns it.
var classificationWorkTimeout = 2 * time.Minute

// handleBackdropSources classifies one artist's platform backdrops.
// GET {basePath}/api/v1/artists/{id}/backdrop-sources. Admin-only. The
// optional ?refresh=1 bypasses and replaces the publisher's 10-minute display
// memo; any other refresh value is a 400. An unknown artist is a 404, and an
// artist with no mapped connection is a 200 with an empty connections list.
func (r *Router) handleBackdropSources(w http.ResponseWriter, req *http.Request) {
	if !r.requireForeignAdmin(w, req) {
		return
	}
	if r.publisher == nil {
		// Fail loud: the production router always wires a Publisher; a miss is
		// a wiring bug, never a silent no-op (this repo forbids silent-failure
		// capability guards).
		r.logger.Error("publisher not wired; backdrop source classification unavailable")
		http.Error(w, "backdrop source classification unavailable", http.StatusInternalServerError)
		return
	}
	artistID := req.PathValue("id")
	refresh, ok := parseBackdropSourcesRefresh(w, req)
	if !ok {
		return
	}

	// BOUND THE WORK (#2882 S2b). Derived from req.Context() so a client
	// disconnect still cancels; the timeout adds only the upper bound the
	// request context does not supply. The pass is a read, so nothing is
	// left half-done when the deadline fires.
	ctx, cancel := context.WithTimeout(req.Context(), classificationWorkTimeout)
	defer cancel()

	result, err := r.publisher.ClassifyPlatformBackdrops(ctx, artistID, refresh)
	if err != nil {
		if errors.Is(err, artist.ErrNotFound) {
			http.Error(w, "artist not found", http.StatusNotFound)
			return
		}
		// The detail goes to the log; the response stays fixed so no internal
		// error text, URL or credential can leak through it.
		r.logger.Error("classifying platform backdrops",
			slog.String("artist_id", artistID), slog.String("error", err.Error()))
		http.Error(w, "classifying backdrops failed", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// invalidateBackdropSources drops the artist's display memo after a local
// fanart write (#2882 S2b). The memo's local-twin flags describe the folder as
// it was when classified, so any write that bypasses the platform write seam
// (delete, upload, revert, fix) must call this. Nil-safe: some routers are
// built without a publisher.
func (r *Router) invalidateBackdropSources(artistID string) {
	if r.publisher != nil {
		r.publisher.InvalidateBackdropSources(artistID)
	}
}

// violationArtistID resolves the artist a violation belongs to, for the fix and
// undo handlers (which know only the violation id). Call it BEFORE the
// mutation, so the invalidation after it needs no second lookup that could
// fail. "" means unresolvable; the caller then has nothing to invalidate.
func (r *Router) violationArtistID(ctx context.Context, violationID string) string {
	if r.ruleService == nil {
		return ""
	}
	rv, err := r.ruleService.GetViolationByID(ctx, violationID)
	if err != nil || rv == nil {
		r.logger.Warn("resolving violation artist; backdrop-sources memo will not be invalidated for this change",
			slog.String("violation_id", violationID))
		return ""
	}
	return rv.ArtistID
}

// parseBackdropSourcesRefresh reads the optional refresh query parameter.
// Only an absent parameter (use the memo) and refresh=1 (bypass and replace
// it) are valid; every other value is a 400. A malformed value must never
// silently become "use the memo": the operator asked for something the
// endpoint does not speak, so it is refused rather than guessed at.
func parseBackdropSourcesRefresh(w http.ResponseWriter, req *http.Request) (bool, bool) {
	// Parse RawQuery directly: URL.Query() silently drops a malformed pair
	// (refresh=%ZZ), which would read as "absent" and serve the memo.
	query, err := url.ParseQuery(req.URL.RawQuery)
	if err != nil {
		http.Error(w, "refresh must be 1 or omitted", http.StatusBadRequest)
		return false, false
	}
	raw, present := query["refresh"]
	if !present {
		return false, true
	}
	if len(raw) == 1 && raw[0] == "1" {
		return true, true
	}
	http.Error(w, "refresh must be 1 or omitted", http.StatusBadRequest)
	return false, false
}

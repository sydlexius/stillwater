package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sydlexius/stillwater/internal/artist"
	"github.com/sydlexius/stillwater/internal/connection"
	"github.com/sydlexius/stillwater/internal/connection/emby"
	"github.com/sydlexius/stillwater/internal/connection/jellyfin"
	"github.com/sydlexius/stillwater/internal/filesystem"
	"github.com/sydlexius/stillwater/internal/i18n"
	img "github.com/sydlexius/stillwater/internal/image"
	templates "github.com/sydlexius/stillwater/web/templates"
)

// backdropClient can fetch artist detail (including backdrop count) and
// download individual backdrop images from a media platform.
type backdropClient interface {
	connection.ArtistStateGetter
	GetArtistBackdrop(ctx context.Context, artistID string, index int) ([]byte, string, error)
}

// newBackdropClient instantiates a backdropClient for the given connection type.
func (r *Router) newBackdropClient(conn *connection.Connection) (backdropClient, error) {
	switch conn.Type {
	case connection.TypeEmby:
		return emby.New(conn.URL, conn.APIKey, conn.GetPlatformUserID(), r.logger), nil
	case connection.TypeJellyfin:
		return jellyfin.New(conn.URL, conn.APIKey, conn.GetPlatformUserID(), r.logger), nil
	default:
		return nil, fmt.Errorf("connection type %q does not support backdrop operations", conn.Type)
	}
}

// platformBackdropItem represents a single backdrop available on a platform.
type platformBackdropItem struct {
	Index int `json:"index"`
	// ThumbnailURL ends in ?sha256=<SHA256> when SHA256 is set, so the proxy
	// serves only the image that was hashed.
	ThumbnailURL string `json:"thumbnail_url"`
	// SHA256 is the lowercase hex sha256 of the full-size image at this index
	// when the listing was built. The assign action echoes it back so a shifted
	// index is refused instead of copying a different picture (#3701). Empty
	// when the image could not be fetched; such a tile cannot be assigned.
	SHA256 string `json:"sha256,omitempty"`
	// SHA256Unavailable is true when the fetch for the hash failed, so API
	// callers can tell that apart from a server too old to send sha256.
	SHA256Unavailable bool `json:"sha256_unavailable,omitempty"`
}

// backdropHashConcurrency bounds the full-size downloads in flight per
// connection while the listing hashes them.
const backdropHashConcurrency = 4

// sha256HexRe matches a lowercase hex sha256 digest.
var sha256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// platformBackdropConnection represents a connection and its available backdrops.
type platformBackdropConnection struct {
	ConnectionID   string                 `json:"connection_id"`
	ConnectionName string                 `json:"connection_name"`
	ConnectionType string                 `json:"connection_type"`
	Backdrops      []platformBackdropItem `json:"backdrops"`
}

// handlePlatformBackdrops lists available backdrops from all connected platforms.
// GET /api/v1/artists/{id}/platform-backdrops
func (r *Router) handlePlatformBackdrops(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		r.logger.Warn("getting artist for backdrop listing",
			slog.String("artist_id", artistID),
			slog.String("error", err.Error()))
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}

	platformIDs, err := r.artistService.GetPlatformIDs(req.Context(), a.ID)
	if err != nil {
		r.logger.Error("fetching platform IDs for backdrop listing",
			slog.String("artist_id", artistID),
			slog.String("error", err.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch platform mappings"})
		return
	}

	var connections []platformBackdropConnection
	for _, pid := range platformIDs {
		conn, connErr := r.connectionService.GetByID(req.Context(), pid.ConnectionID)
		if connErr != nil {
			r.logger.Warn("skipping connection for backdrop listing",
				slog.String("connection_id", pid.ConnectionID),
				slog.String("error", connErr.Error()))
			continue
		}
		if !conn.Enabled || conn.Status != "ok" {
			continue
		}

		client, clientErr := r.newBackdropClient(conn)
		if clientErr != nil {
			r.logger.Warn("skipping connection for backdrop listing",
				slog.String("connection_id", conn.ID),
				slog.String("type", conn.Type),
				slog.String("error", clientErr.Error()))
			continue
		}

		state, stateErr := client.GetArtistDetail(req.Context(), pid.PlatformArtistID)
		if stateErr != nil {
			r.logger.Warn("fetching artist detail for backdrop listing",
				slog.String("connection_id", conn.ID),
				slog.String("platform_artist_id", pid.PlatformArtistID),
				slog.String("error", stateErr.Error()))
			continue
		}

		if state.BackdropCount == 0 {
			continue
		}

		backdrops := make([]platformBackdropItem, state.BackdropCount)
		for i := range state.BackdropCount {
			backdrops[i] = platformBackdropItem{
				Index:        i,
				ThumbnailURL: fmt.Sprintf("/api/v1/artists/%s/platform-backdrops/%s/%d/thumbnail", a.ID, conn.ID, i),
			}
		}
		r.hashPlatformBackdrops(req.Context(), client, conn.ID, pid.PlatformArtistID, backdrops)

		connections = append(connections, platformBackdropConnection{
			ConnectionID:   conn.ID,
			ConnectionName: conn.Name,
			ConnectionType: conn.Type,
			Backdrops:      backdrops,
		})
	}

	if connections == nil {
		connections = []platformBackdropConnection{}
	}

	if isHTMXRequest(req) {
		// Compute next available fanart slot for the assign button.
		primary := r.getActiveFanartPrimary(req.Context())
		discovered, discoverErr := img.DiscoverFanart(req.Context(), r.imageDir(a), primary)
		if discoverErr != nil && !errors.Is(discoverErr, os.ErrNotExist) {
			r.logger.Error("discovering fanart for backdrop listing",
				slog.String("artist_id", a.ID),
				slog.String("error", discoverErr.Error()))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to determine next fanart slot"})
			return
		}
		nextSlot := len(discovered) // 0 when dir does not exist

		var templConns []templates.PlatformBackdropConnectionData
		for _, c := range connections {
			tc := templates.PlatformBackdropConnectionData{
				ConnectionID:   c.ConnectionID,
				ConnectionName: c.ConnectionName,
				ConnectionType: c.ConnectionType,
			}
			for _, bd := range c.Backdrops {
				tc.Backdrops = append(tc.Backdrops, templates.PlatformBackdropItemData{
					Index:        bd.Index,
					ThumbnailURL: bd.ThumbnailURL,
					NextSlot:     nextSlot,
					SHA256:       bd.SHA256,
				})
			}
			templConns = append(templConns, tc)
		}
		renderTempl(w, req, templates.PlatformBackdropsPanel(a.ID, templConns))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"connections": connections})
}

// hashPlatformBackdrops sets SHA256, or SHA256Unavailable, on every item,
// where items[i] is backdrop index i. Each goroutine writes only its own
// element, so no lock is needed and the order stays stable.
func (r *Router) hashPlatformBackdrops(ctx context.Context, client backdropClient, connID, platformArtistID string, items []platformBackdropItem) {
	// A buffered channel as a semaphore: the send blocks while the limit is
	// reached, and each goroutine frees its place when done.
	sem := make(chan struct{}, backdropHashConcurrency)
	var wg sync.WaitGroup
	for i := range items {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			// Once the request is canceled, start no further downloads (ones
			// in flight are aborted through ctx).
			digest := ""
			if ctx.Err() == nil {
				digest = r.hashPlatformBackdrop(ctx, client, connID, platformArtistID, i)
			}
			items[i].SHA256 = digest
			items[i].SHA256Unavailable = digest == ""
			if digest != "" {
				items[i].ThumbnailURL += "?sha256=" + digest
			}
		})
	}
	wg.Wait()
}

// hashPlatformBackdrop returns the lowercase hex sha256 of the full-size image
// at index, or "" when it cannot be fetched. No platform backdrop hash is
// stored, so each image is downloaded at listing time. The thumbnail proxy is a
// separate request that downloads it again; nothing is shared or cached. The
// thumbnail URL carries this digest and the proxy checks that download against it.
func (r *Router) hashPlatformBackdrop(ctx context.Context, client backdropClient, connID, platformArtistID string, index int) string {
	data, _, err := client.GetArtistBackdrop(ctx, platformArtistID, index)
	if err != nil {
		r.logger.Warn("hashing platform backdrop for listing",
			slog.String("connection_id", connID),
			slog.Int("index", index),
			slog.String("error", err.Error()))
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// handlePlatformBackdropThumbnail proxies a platform backdrop image through
// Stillwater so browser requests do not need platform API keys.
// GET /api/v1/artists/{id}/platform-backdrops/{connectionId}/{index}/thumbnail
//
// The optional sha256 query parameter (the listing sets it) makes the bytes
// conditional: served only on a match, else 412 (the same status the assign
// action gives a changed image). Only such a verified response
// is cacheable; an index alone does not identify an image, so everything else,
// errors included, is no-store (#3701).
func (r *Router) handlePlatformBackdropThumbnail(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}
	connID, ok := RequirePathParam(w, req, "connectionId")
	if !ok {
		return
	}
	indexStr := req.PathValue("index")
	index, err := strconv.Atoi(indexStr)
	if err != nil || index < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid backdrop index"})
		return
	}
	// Has, not non-empty: ?sha256= is malformed, never the unverified path.
	wantDigest, verify := "", req.URL.Query().Has("sha256")
	if verify {
		wantDigest = req.URL.Query().Get("sha256")
		if !sha256HexRe.MatchString(wantDigest) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "sha256 must be 64 lowercase hex characters"})
			return
		}
	}

	// Look up the platform artist ID for this connection.
	platformArtistID, err := r.artistService.GetPlatformID(req.Context(), artistID, connID)
	if err != nil {
		r.logger.Error("looking up platform ID for backdrop thumbnail",
			slog.String("artist_id", artistID),
			slog.String("connection_id", connID),
			slog.String("error", err.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to look up platform mapping"})
		return
	}
	if platformArtistID == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no platform mapping for this connection"})
		return
	}

	conn, err := r.connectionService.GetByID(req.Context(), connID)
	if err != nil {
		r.logger.Error("getting connection for backdrop thumbnail",
			slog.String("connection_id", connID),
			slog.String("error", err.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load connection"})
		return
	}

	client, err := r.newBackdropClient(conn)
	if err != nil {
		r.logger.Error("creating backdrop client", slog.String("connection_id", connID), slog.String("error", err.Error()))
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported connection type"})
		return
	}

	data, contentType, err := client.GetArtistBackdrop(req.Context(), platformArtistID, index)
	if err != nil {
		r.logger.Warn("proxying platform backdrop",
			slog.String("connection_id", connID),
			slog.String("platform_artist_id", platformArtistID),
			slog.Int("index", index),
			slog.String("error", err.Error()))
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to fetch backdrop from platform"})
		return
	}

	if verify {
		if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != wantDigest {
			writeJSON(w, http.StatusPreconditionFailed, map[string]string{"error": "backdrop changed since the list was loaded; reload the list"})
			return
		}
		w.Header().Set("Cache-Control", "private, max-age=3600")
	}

	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// handleFanartSlotAssign assigns a platform backdrop to a specific local fanart slot.
// POST /api/v1/artists/{id}/images/fanart/{slot}/assign
func (r *Router) handleFanartSlotAssign(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}
	if !r.gateImageWrite(w, req) {
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		r.logger.Warn("getting artist for slot assign",
			slog.String("artist_id", artistID),
			slog.String("error", err.Error()))
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}
	if !r.requireImageDir(w, req, a) {
		return
	}

	slotStr := req.PathValue("slot")
	slot, err := strconv.Atoi(slotStr)
	if err != nil || slot < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid slot index"})
		return
	}

	var body struct {
		ConnectionID  string `json:"connection_id"`
		PlatformIndex int    `json:"platform_index"`
		// SHA256 is required: it is the sha256 of the image the operator saw.
		SHA256 string `json:"sha256"`
	}
	if !DecodeJSON(w, req, &body) {
		return
	}
	if body.ConnectionID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "connection_id is required"})
		return
	}
	if body.PlatformIndex < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "platform_index must be non-negative"})
		return
	}

	// Required rather than optional: a missing sha would silently restore the
	// position-only behavior this guard exists to remove (#3701).
	if !sha256HexRe.MatchString(body.SHA256) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "sha256 must be 64 lowercase hex characters"})
		return
	}

	// Validate slot density: reject gaps (slot must be <= current count).
	primary := r.getActiveFanartPrimary(req.Context())
	kodi := r.isKodiNumbering(req.Context())
	existing, discoverErr := img.DiscoverFanart(req.Context(), r.imageDir(a), primary)
	if discoverErr != nil && !errors.Is(discoverErr, os.ErrNotExist) {
		r.logger.Error("discovering fanart for slot assign",
			slog.String("artist_id", artistID),
			slog.String("error", discoverErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read fanart directory"})
		return
	}
	if slot > len(existing) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("slot %d would create a gap (current count: %d)", slot, len(existing)),
		})
		return
	}

	// Look up platform artist ID and download the backdrop.
	platformArtistID, err := r.artistService.GetPlatformID(req.Context(), artistID, body.ConnectionID)
	if err != nil {
		r.logger.Error("looking up platform ID for slot assign",
			slog.String("artist_id", artistID),
			slog.String("connection_id", body.ConnectionID),
			slog.String("error", err.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to look up platform mapping"})
		return
	}
	if platformArtistID == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no platform mapping for this connection"})
		return
	}

	conn, err := r.connectionService.GetByID(req.Context(), body.ConnectionID)
	if err != nil {
		r.logger.Error("getting connection for slot assign",
			slog.String("connection_id", body.ConnectionID),
			slog.String("error", err.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to load connection"})
		return
	}

	client, err := r.newBackdropClient(conn)
	if err != nil {
		r.logger.Error("creating backdrop client for slot assign", slog.String("connection_id", body.ConnectionID), slog.String("error", err.Error()))
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported connection type"})
		return
	}

	data, _, err := client.GetArtistBackdrop(req.Context(), platformArtistID, body.PlatformIndex)
	if err != nil {
		r.logger.Error("downloading platform backdrop for slot assign",
			slog.String("artist_id", artistID),
			slog.String("connection_id", body.ConnectionID),
			slog.Int("platform_index", body.PlatformIndex),
			slog.String("error", err.Error()))
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to download backdrop from platform"})
		return
	}

	// Positive match: only proceed if the bytes now at this index are the ones
	// the operator saw. A shifted index (image added or removed on the server
	// since render) yields different bytes, so refuse before writing anything.
	if sum := sha256.Sum256(data); hex.EncodeToString(sum[:]) != body.SHA256 {
		r.logger.Warn("platform backdrop changed since render; assign refused",
			slog.String("artist_id", artistID),
			slog.String("connection_id", body.ConnectionID),
			slog.Int("platform_index", body.PlatformIndex))
		// 412, not 409: 409 on this endpoint means "writes paused" and carries
		// the structured ConflictWriteBlock body clients key off (#3704).
		writeJSON(w, http.StatusPreconditionFailed, map[string]string{
			"error": i18n.TFromCtx(req.Context()).T("image.msg_assign_backdrop_changed"),
		})
		return
	}

	// Convert WebP to JPG/PNG if needed.
	converted, _, convErr := img.ConvertFormat(bytes.NewReader(data))
	if convErr != nil {
		r.logger.Error("converting backdrop format",
			slog.String("artist_id", artistID),
			slog.String("error", convErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to process image format"})
		return
	}

	targetName := img.FanartFilename(primary, slot, kodi)
	dir := r.imageDir(a)

	assignMeta := &img.ExifMeta{Source: conn.Type, Fetched: time.Now().UTC(), Mode: "user"}
	// Assigning a backdrop to a slot OVERWRITES whatever image is already there
	// (slot 0 is the primary backdrop), so it must back up and roll back (#2413).
	//
	// #2622: routed through saveFanartSlotChecked for the #2540 cross-artist
	// collision check. This is the highest-severity of the three slot writes,
	// because the bytes come FROM the connected platform -- which is where the
	// pollution this seam exists to catch actually lives. It writes the CONVERTED
	// bytes, so those are what the verdict hashes.
	// A save that fails mid-way can still have touched the folder (its
	// rollback is best-effort), so invalidate on every exit from here on.
	defer r.invalidateBackdropSources(a.ID)
	_, saveErr := r.saveFanartSlotChecked(req.Context(), r.newImageWriteScope(a), dir, []string{targetName}, converted, assignMeta)
	if saveErr != nil {
		r.logger.Error("saving backdrop to slot",
			slog.String("artist_id", artistID),
			slog.Int("slot", slot),
			slog.String("error", saveErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save image"})
		return
	}
	r.enforceCacheLimitIfNeeded(req.Context(), a)

	r.updateArtistFanartCount(req.Context(), a)

	// Sync all fanart to connected platforms.
	syncCtx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
	defer cancel()
	syncWarnings := r.publisher.SyncAllFanartToPlatforms(syncCtx, a)

	r.logger.Info("assigned platform backdrop to fanart slot",
		slog.String("artist_id", artistID),
		slog.String("connection_id", body.ConnectionID),
		slog.Int("platform_index", body.PlatformIndex),
		slog.Int("slot", slot))

	if isHTMXRequest(req) {
		setSyncWarningTrigger(w, syncWarnings)
		w.Header().Set("HX-Refresh", "true")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "assigned",
		"slot":          slot,
		"count":         a.FanartCount,
		"sync_warnings": syncWarnings,
	})
}

// handleFanartSlotDelete deletes a single local fanart slot and renumbers remaining files.
// DELETE /api/v1/artists/{id}/images/fanart/{slot}
func (r *Router) handleFanartSlotDelete(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}
	// Destructive (deletes bytes): fail CLOSED if the gate cannot be evaluated.
	if !r.gateImageWriteStrict(w, req) {
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		r.logger.Warn("getting artist for slot delete",
			slog.String("artist_id", artistID),
			slog.String("error", err.Error()))
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}
	if !r.requireImageDir(w, req, a) {
		return
	}

	slotStr := req.PathValue("slot")
	slot, err := strconv.Atoi(slotStr)
	if err != nil || slot < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid slot index"})
		return
	}

	primary := r.getActiveFanartPrimary(req.Context())
	kodi := r.isKodiNumbering(req.Context())
	paths, discoverErr := img.DiscoverFanart(req.Context(), r.imageDir(a), primary)
	if discoverErr != nil {
		r.logger.Error("discovering fanart for slot delete",
			slog.String("artist_id", artistID),
			slog.String("error", discoverErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read fanart directory"})
		return
	}

	if slot >= len(paths) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("slot %d is out of range (count: %d)", slot, len(paths)),
		})
		return
	}

	// #2712: mark the operator's delete intent before the unlink, so a push that
	// was already in flight when this request arrived declines to restore what is
	// being deleted. The marker is keyed by (dir, "fanart") with NO slot
	// component: this handler renumbers survivors a few lines down, so a slot
	// index is not a stable identity for the file an in-flight push is verifying
	// (see MarkDeleteIntent for the worked case).
	//
	// It does NOT self-suppress this handler's own SyncAllFanartToPlatforms call
	// below: that push takes its snapshot AFTER this line runs, so its snapAt is
	// later than the marker and DeleteIntentAfter's "recorded at or after snapAt"
	// test is false for it.
	img.MarkDeleteIntent(r.imageDir(a), "fanart")
	// A failed delete or renumber can still have changed the folder: drop the
	// backdrop-sources memo on every exit from here on.
	defer r.invalidateBackdropSources(a.ID)

	deleted := filepath.Base(paths[slot])
	// The removal recorder hashes the file before unlinking it and records the
	// deletion on the fanart-removal ledger afterwards, unless another local
	// image file still holds the same bytes (#3175 S2c). The record never
	// fails the operator's delete: a missing record only means a platform copy
	// will not be cleaned up automatically.
	if removeErr := r.fanartRemovals.RemoveFanartRecorded(req.Context(), r.imageDir(a), a.ID, paths[slot], r.fileRemover.Remove, nil); removeErr != nil {
		r.logger.Error("deleting fanart slot",
			slog.String("artist_id", artistID),
			slog.Int("slot", slot),
			slog.String("path", paths[slot]),
			slog.String("error", removeErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to delete fanart file"})
		return
	}

	r.logger.Info("deleted fanart slot",
		slog.String("artist_id", artistID),
		slog.Int("slot", slot),
		slog.String("file", deleted))

	// Collect survivors and renumber.
	survivors := make([]string, 0, len(paths)-1)
	for i, p := range paths {
		if i != slot {
			survivors = append(survivors, p)
		}
	}

	// RenumberFanart zeroes the STORED geometry through the invalidator, but it
	// only sees an artist ID -- the *Artist below still carries the old value,
	// and the Update a few lines down would write it straight back over the
	// zero (writeAll keeps a non-zero incoming width). Clear both (#2713).
	artist.ClearGeometryFields(a, "fanart")

	var renumberWarning string
	if renumberErr := img.RenumberFanart(req.Context(), r.artistService, a.ID, r.imageDir(a), primary, survivors, kodi); renumberErr != nil {
		r.logger.Warn("renumbering fanart after slot delete",
			slog.String("artist_id", artistID),
			slog.String("error", renumberErr.Error()))
		renumberWarning = "fanart files could not be renumbered; gallery order may be incorrect"
	}

	r.updateArtistFanartCount(req.Context(), a)

	// Only sync to platforms if renumbering succeeded -- pushing misindexed
	// fanart would corrupt platform galleries too.
	var syncWarnings []string
	if renumberWarning == "" {
		syncCtx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
		defer cancel()
		syncWarnings = r.publisher.SyncAllFanartToPlatforms(syncCtx, a)
	} else {
		renumberWarning += ", platform sync skipped"
		syncWarnings = append(syncWarnings, renumberWarning)
	}

	if isHTMXRequest(req) {
		setSyncWarningTrigger(w, syncWarnings)
		w.Header().Set("HX-Refresh", "true")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "deleted",
		"deleted":       deleted,
		"count":         a.FanartCount,
		"sync_warnings": syncWarnings,
	})
}

// handleFanartReorder reorders local fanart files according to a given permutation.
// POST /api/v1/artists/{id}/images/fanart/reorder
//
//nolint:gocognit // Permutation validation (range-check, dup-check, length-match) interleaved with two-phase rename (stage to .tmp, then commit) and rollback-on-partial-failure; the rollback ordering only makes sense in the linear form.
func (r *Router) handleFanartReorder(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}
	// Reorder renames on-disk fanart files (destructive, no backup), so it must
	// fail CLOSED if the conflict gate cannot be evaluated - matching slot-delete
	// and batch-delete. A fail-open gate-eval error could otherwise fall through
	// into the staged rename and mutate ordering anyway (CR #1839).
	if !r.gateImageWriteStrict(w, req) {
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		r.logger.Warn("getting artist for fanart reorder",
			slog.String("artist_id", artistID),
			slog.String("error", err.Error()))
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}
	if !r.requireImageDir(w, req, a) {
		return
	}

	var body struct {
		Order []int `json:"order"`
	}
	if !DecodeJSON(w, req, &body) {
		return
	}

	primary := r.getActiveFanartPrimary(req.Context())
	kodi := r.isKodiNumbering(req.Context())
	paths, discoverErr := img.DiscoverFanart(req.Context(), r.imageDir(a), primary)
	if discoverErr != nil {
		r.logger.Error("discovering fanart for reorder",
			slog.String("artist_id", artistID),
			slog.String("error", discoverErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read fanart directory"})
		return
	}

	if len(body.Order) != len(paths) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("order length %d does not match fanart count %d", len(body.Order), len(paths)),
		})
		return
	}

	// Validate permutation: all indices present, no duplicates.
	if !isValidPermutation(body.Order) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "order must be a valid permutation of indices"})
		return
	}

	dir := r.imageDir(a)

	// Every rename below moves a different FILE into a slot, and both the
	// stored image hashes and the stored geometry are keyed by slot -- so from
	// this point on they describe files their slots no longer hold. Left stale,
	// the exact-duplicate fixer reads two slots as byte-identical and deletes
	// artwork that is not a copy of anything, and the image rules measure a
	// picture that has moved elsewhere (#2713).
	//
	// This handler permutes the files itself rather than calling
	// image.RenumberFanart, so it does not inherit that function's compile-time
	// invalidation gate and has to do the same job by hand -- for BOTH facts.
	// The defers cover the rollback paths too: those are best-effort, so a
	// failed reorder cannot promise the original slot-to-file mapping was
	// restored.
	// Invalidation must happen on EVERY exit, including the rollback paths --
	// those are best-effort, so a failed reorder cannot promise the original
	// slot-to-file mapping was restored, and the stored per-slot facts are
	// suspect either way.
	//
	// It cannot be a bare defer, though. A defer runs after the response has
	// been written, so a failure detected there can only reach the log and
	// never the operator, and handleFanartSlotDelete already surfaces its
	// equivalent renumber failure as a warning. So: one idempotent closure,
	// called INLINE on the success path (where its result can still be put in
	// the response) and by the defer on every early return (where the log is
	// genuinely all that is left). The sync.Once keeps a double call harmless.
	var (
		invalidateOnce    sync.Once
		invalidateWarning string
	)
	invalidateSlotFacts := func() {
		invalidateOnce.Do(func() {
			// The files moved (or a rollback may have left them half-moved):
			// the backdrop-sources memo describes the old folder either way.
			r.invalidateBackdropSources(a.ID)
			if hashErr := r.invalidateFanartHashes(req.Context(), a.ID); hashErr != nil {
				invalidateWarning = "stored image fingerprints could not be refreshed; duplicate detection may be inaccurate until the next scan"
			}
			if geomErr := r.invalidateFanartGeometry(req.Context(), a.ID); geomErr != nil {
				if invalidateWarning != "" {
					invalidateWarning += "; "
				}
				invalidateWarning += "stored image dimensions could not be refreshed; image rules may judge the previous ordering until the next scan"
			}
		})
	}
	defer invalidateSlotFacts()

	// Phase 1: stage all files to temporary names to avoid collisions.
	type stagedFile struct {
		tmpPath     string
		originalExt string
	}
	staged := make([]stagedFile, len(paths))
	for i, srcIdx := range body.Order {
		ext := filepath.Ext(paths[srcIdx])
		tmpName := fmt.Sprintf("fanart_reorder_%d%s.tmp", i, ext)
		tmpPath := filepath.Join(dir, tmpName)
		// Remove any leftover temp file from a previous crashed operation.
		if removeErr := r.fileRemover.Remove(tmpPath); removeErr != nil && !os.IsNotExist(removeErr) {
			r.logger.Error("clearing stale temp file for reorder",
				slog.String("artist_id", artistID),
				slog.String("path", tmpPath),
				slog.String("error", removeErr.Error()))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to clear stale temp file"})
			return
		}
		filesystem.TraceFSWrite("Rename(reorder-stage)", tmpPath, 0)
		if renameErr := os.Rename(paths[srcIdx], tmpPath); renameErr != nil {
			r.logger.Error("staging fanart for reorder",
				slog.String("artist_id", artistID),
				slog.String("from", paths[srcIdx]),
				slog.String("to", tmpPath),
				slog.String("error", renameErr.Error()))
			// Best-effort rollback of already-staged files.
			var rollbackIncomplete bool
			for rollback := range i {
				if rbErr := os.Rename(staged[rollback].tmpPath, paths[body.Order[rollback]]); rbErr != nil {
					rollbackIncomplete = true
					r.logger.Error("rollback: restoring staged file",
						slog.String("from", staged[rollback].tmpPath),
						slog.String("to", paths[body.Order[rollback]]),
						slog.String("error", rbErr.Error()))
				}
			}
			errMsg := "failed to reorder fanart files"
			if rollbackIncomplete {
				errMsg = "failed to reorder fanart files; rollback incomplete, a rescan may be needed"
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": errMsg})
			return
		}
		staged[i] = stagedFile{tmpPath: tmpPath, originalExt: ext}
	}

	// Phase 2: rename staged files to final names. On failure, attempt to
	// roll back all files to their original paths so the artist directory is
	// not left in a half-reordered state.
	type finalizedFile struct {
		finalPath string
		tmpPath   string
	}
	var finalized []finalizedFile
	var phase2Err error
	for i, sf := range staged {
		newName := img.FanartFilename(primary, i, kodi)
		newBase := strings.TrimSuffix(newName, filepath.Ext(newName))
		finalName := newBase + sf.originalExt
		finalPath := filepath.Join(dir, finalName)
		filesystem.TraceFSWrite("Rename(reorder-finalize)", finalPath, 0)
		if renameErr := os.Rename(sf.tmpPath, finalPath); renameErr != nil {
			r.logger.Error("applying fanart reorder",
				slog.String("artist_id", artistID),
				slog.String("from", sf.tmpPath),
				slog.String("to", finalPath),
				slog.String("error", renameErr.Error()))
			phase2Err = renameErr
			break
		}
		finalized = append(finalized, finalizedFile{finalPath: finalPath, tmpPath: sf.tmpPath})
	}
	if phase2Err != nil {
		// Best-effort rollback: move finalized files back to tmp, then
		// restore all tmp files to their original paths.
		var rollbackIncomplete bool
		for _, ff := range finalized {
			if rbErr := os.Rename(ff.finalPath, ff.tmpPath); rbErr != nil {
				rollbackIncomplete = true
				r.logger.Error("rollback: reverting finalized file",
					slog.String("from", ff.finalPath),
					slog.String("to", ff.tmpPath),
					slog.String("error", rbErr.Error()))
			}
		}
		for i, sf := range staged {
			srcIdx := body.Order[i]
			if rbErr := os.Rename(sf.tmpPath, paths[srcIdx]); rbErr != nil {
				rollbackIncomplete = true
				r.logger.Error("rollback: restoring original file",
					slog.String("from", sf.tmpPath),
					slog.String("to", paths[srcIdx]),
					slog.String("error", rbErr.Error()))
			}
		}
		errMsg := "failed to finalize fanart reorder"
		if rollbackIncomplete {
			errMsg = "failed to finalize fanart reorder; rollback incomplete, a rescan may be needed"
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": errMsg})
		return
	}

	r.updateArtistFanartCount(req.Context(), a)

	// Sync reordered fanart to connected platforms.
	syncCtx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
	defer cancel()
	syncWarnings := r.publisher.SyncAllFanartToPlatforms(syncCtx, a)

	// Run it here rather than leaving it to the defer, so a failure is still
	// reportable. The files have already moved; this is the last point at
	// which the operator can be told the derived data did not keep up.
	invalidateSlotFacts()
	if invalidateWarning != "" {
		syncWarnings = append(syncWarnings, invalidateWarning)
	}

	r.logger.Info("reordered fanart",
		slog.String("artist_id", artistID),
		slog.Int("count", len(paths)))

	if isHTMXRequest(req) {
		setSyncWarningTrigger(w, syncWarnings)
		w.Header().Set("HX-Refresh", "true")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "reordered",
		"count":         a.FanartCount,
		"sync_warnings": syncWarnings,
	})
}

// invalidateFanartHashes marks the artist's stored fanart hashes unknown, so the
// next duplicate evaluation re-derives them from the files actually on disk.
//
// A failure here is logged rather than surfaced: the file operation it follows
// has already committed, and failing the request would not undo it. It is logged
// at Error, not Debug, because a stale hash is what lets the exact-duplicate
// fixer delete a distinct image -- if this is failing, that is worth seeing.
func (r *Router) invalidateFanartHashes(ctx context.Context, artistID string) error {
	if err := r.fanartInvalidator.InvalidateImageHashes(ctx, artistID, "fanart"); err != nil {
		r.logger.Error("invalidating fanart hashes after reordering files",
			slog.String("artist_id", artistID),
			slog.String("error", err.Error()))
		return err
	}
	return nil
}

// invalidateFanartGeometry zeroes the artist's stored fanart dimensions, so the
// next reader measures the files actually on disk.
//
// It is the geometry half of invalidateFanartHashes and exists for the same
// reason: width/height are per-slot columns that a reorder makes describe the
// wrong file. A failure is logged rather than surfaced, on the same grounds --
// the renames have already committed and failing the request would not undo
// them. Error level, not Debug, because a stale dimension is what makes the
// image rules flag artwork that is fine (#2713).
func (r *Router) invalidateFanartGeometry(ctx context.Context, artistID string) error {
	if err := r.fanartInvalidator.InvalidateImageGeometry(ctx, artistID, "fanart"); err != nil {
		r.logger.Error("invalidating fanart geometry after reordering files",
			slog.String("artist_id", artistID),
			slog.String("error", err.Error()))
		return err
	}
	return nil
}

// isValidPermutation checks that order is a valid permutation of [0, len(order)).
func isValidPermutation(order []int) bool {
	n := len(order)
	if n == 0 {
		return false
	}
	seen := make([]bool, n)
	for _, idx := range order {
		if idx < 0 || idx >= n || seen[idx] {
			return false
		}
		seen[idx] = true
	}
	return true
}

package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sydlexius/stillwater/internal/artist"
	"github.com/sydlexius/stillwater/internal/connection"
	"github.com/sydlexius/stillwater/internal/connection/emby"
	"github.com/sydlexius/stillwater/internal/connection/jellyfin"
	"github.com/sydlexius/stillwater/internal/event"
	"github.com/sydlexius/stillwater/internal/i18n"
	img "github.com/sydlexius/stillwater/internal/image"
	"github.com/sydlexius/stillwater/internal/provider"
	"github.com/sydlexius/stillwater/internal/provider/aiblock"
	"github.com/sydlexius/stillwater/internal/version"
	"github.com/sydlexius/stillwater/web/templates"
)

const (
	maxUploadSize = 25 << 20 // 25 MB
	fetchTimeout  = 30 * time.Second
)

// imageDir returns the directory where images for this artist should be stored
// and served from. If the artist has a filesystem path (from a local library scan),
// that path is used. Otherwise, a managed cache directory under the data volume
// is returned so that platform-sourced images can be saved and served without
// requiring direct filesystem access to the music library.
func (r *Router) imageDir(a *artist.Artist) string {
	if a.Path != "" {
		return a.Path
	}
	if r.imageCacheDir != "" && a.ID != "" {
		return filepath.Join(r.imageCacheDir, a.ID)
	}
	return ""
}

// requireArtistPath checks that the artist has a filesystem path.
// Use for NFO and other filesystem operations that need a.Path.
func (r *Router) requireArtistPath(w http.ResponseWriter, req *http.Request, a *artist.Artist) bool {
	if a.Path == "" {
		writeError(w, req, http.StatusUnprocessableEntity,
			"filesystem operations are not available for this artist (library has no path configured)")
		return false
	}
	return true
}

// requireImageDir checks that the artist has an image directory (either a
// filesystem path or a cache dir). Use for image operations.
func (r *Router) requireImageDir(w http.ResponseWriter, req *http.Request, a *artist.Artist) bool {
	dir := r.imageDir(a)
	if dir == "" {
		writeError(w, req, http.StatusUnprocessableEntity,
			"no image directory available for this artist (no filesystem path or cache configured)")
		return false
	}
	// Ensure directory exists (cache dirs may not exist yet).
	if a.Path == "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			writeError(w, req, http.StatusInternalServerError, "failed to create image directory")
			return false
		}
	}
	return true
}

// validImageTypes is the set of accepted image type values.
var validImageTypes = map[string]bool{
	"thumb": true, "fanart": true, "logo": true, "banner": true,
}

// validContentTypes maps MIME types to accepted image formats.
var validContentTypes = map[string]bool{
	"image/jpeg": true,
	"image/png":  true,
	"image/webp": true,
}

// imageSyncBehavior selects which platform-sync call (if any) finalizeImageSave
// performs for a given call site.
type imageSyncBehavior int

const (
	// syncNone skips platform sync entirely (upload's fanart-append branch).
	// NOT because platforms only support a single backdrop -- they don't:
	// Emby and Jellyfin both keep a numbered backdrop list and
	// uploadFanartSet (#3125) pushes every slot by index without
	// duplicating. The real reason is narrower: SyncImageToPlatforms only
	// ever discovers ONE local file (the primary), so calling it here would
	// re-push the primary the peer already has, not the new numbered
	// variant this append just saved.
	syncNone imageSyncBehavior = iota
	// syncSingle syncs the single saved imageType via SyncImageToPlatforms.
	syncSingle
	// syncAllFanart syncs the full fanart set via SyncAllFanartToPlatforms.
	syncAllFanart
)

// imagePublishOrder selects whether finalizeImageSave publishes the
// ArtistUpdated event before or after rule reevaluation. This MUST be set
// per call site rather than hardcoded: three of the four post-save tails
// publish before RunForArtist runs, but handleImageFetch's fanart-append
// branch publishes after, so SSE/event-bus consumers there observe the
// update only once violations have been recalculated. Homogenizing this
// order would silently change when consumers see the update. See #1552.
type imagePublishOrder int

const (
	publishBeforeRuleEval imagePublishOrder = iota
	publishAfterRuleEval
)

// imageSaveFinalization captures the behavioral variations between the four
// post-save tails (upload primary/fanart-append, fetch primary/fanart-append)
// that finalizeImageSave consolidates.
type imageSaveFinalization struct {
	// isHTMX selects the response shape: 204 + HX-Refresh when true, a JSON
	// body otherwise. Upload has no HTMX path and always passes false.
	isHTMX bool
	// syncBehavior selects the platform-sync call, if any.
	syncBehavior imageSyncBehavior
	// isFanartAppend selects the flag/count update: append branches only
	// bump the fanart count, primary-save branches set the image-type flag
	// (and additionally bump the fanart count when imageType == "fanart").
	isFanartAppend bool
	// publishOrder selects whether the ArtistUpdated event is published
	// before or after rule reevaluation. See imagePublishOrder.
	publishOrder imagePublishOrder
	// savedFanartSlot, when non-nil, is the exact fanart slot index the save
	// targeted (the per-slot Crop/Fetch controls, #2281). finalizeImageSave
	// uses it as the auto-lock target (#2533) instead of deriving one, so a
	// per-slot edit locks the slot it actually wrote rather than slot 0. Nil
	// for single-slot types (thumb/logo/banner -> slot 0) and for fanart
	// append (the appended file lands at FanartCount-1).
	savedFanartSlot *int
	// setTriggerOnJSON controls whether the JSON (non-HTMX) response path
	// also calls setSyncWarningTrigger before writing the body. The HTMX
	// response path always sets the trigger (its 204 body carries no
	// warnings, so the header is the only way to surface them client-side).
	setTriggerOnJSON bool
}

// finalizeImageSave runs the shared post-save tail common to
// handleImageUpload and handleImageFetch: cache-limit enforcement, flag/count
// updates, event publication, health-cache invalidation, rule reevaluation,
// platform sync, and response writing. The four call sites differ only in
// the dimensions captured by opts; see imageSaveFinalization and #1552.
func (r *Router) finalizeImageSave(ctx context.Context, w http.ResponseWriter, a *artist.Artist, imageType string, saved []string, opts imageSaveFinalization) {
	r.enforceCacheLimitIfNeeded(ctx, a)

	if opts.isFanartAppend {
		r.updateArtistFanartCount(ctx, a)
	} else {
		r.updateArtistImageFlag(ctx, a, imageType)
		if imageType == "fanart" {
			r.updateArtistFanartCount(ctx, a)
		}
	}

	// #2533: a hand-saved image is operator intent -- auto-lock its slot before
	// rule re-evaluation runs below, so the rule-engine carve-out
	// (Pipeline.imageSlotProtected) reliably suppresses the same-request
	// auto-fix that would otherwise clobber the just-saved crop. This is also
	// what durably protects the slot from later nightly sweeps. Best-effort:
	// a lock failure is logged but must not fail the save (consistent with the
	// other supplementary post-save calls here). Slot resolution: an explicit
	// per-slot fanart edit (#2281) carries its target slot in savedFanartSlot;
	// a fanart append lands at the highest slot (FanartCount-1 after the recount
	// above); every other save targets slot 0.
	lockSlot := 0
	switch {
	case opts.savedFanartSlot != nil:
		lockSlot = *opts.savedFanartSlot
	case opts.isFanartAppend && a.FanartCount > 0:
		lockSlot = a.FanartCount - 1
	}
	if err := r.artistService.SetImageLockBySlot(ctx, a.ID, imageType, lockSlot, true); err != nil {
		r.logger.Warn("auto-locking saved image slot",
			slog.String("artist_id", a.ID),
			slog.String("image_type", imageType),
			slog.Int("slot", lockSlot),
			slog.String("error", err.Error()))
	}

	// Record per-slot provenance for the file this request actually wrote
	// (#2564).
	//
	// The primary-save branch above already covers slot 0 via
	// setArtistImageFlag, which rediscovers the primary on disk and records it.
	// What it cannot cover is a write that does NOT target the primary: a fanart
	// append, and the per-slot Crop/Fetch edit (#2281). Those two were the only
	// writers of slot >0 and NEITHER recorded provenance at all -- the append
	// branch routes to updateArtistFanartCount, which never records, and the
	// per-slot edit fell through to setArtistImageFlag, which re-recorded the
	// untouched PRIMARY and left the edited slot alone.
	//
	// The result was that slots 1+ never received a phash. UpsertAll creates
	// their rows with empty provenance columns and then deliberately preserves
	// those columns on every rescan, so the emptiness was permanent rather than
	// transient. A per-slot phash reader over such a row finds nothing and
	// concludes the artist is clean because it had no data to judge -- a false
	// green inside a tool whose whole job is detecting corruption.
	//
	// The slot is the one resolved above for the auto-lock: it is the same
	// write, so it is the same slot by construction, and deriving it twice
	// would invite the two derivations to disagree.
	if len(saved) > 0 && (opts.isFanartAppend || opts.savedFanartSlot != nil) {
		r.recordImageProvenance(ctx, a.ID, imageType, filepath.Join(r.imageDir(a), saved[0]), lockSlot)
	}

	publish := func() {
		if r.eventBus != nil {
			r.eventBus.Publish(event.Event{
				Type: event.ArtistUpdated,
				Data: map[string]any{"artist_id": a.ID},
			})
		}
	}

	// Publish event and invalidate cache before platform sync (which can take
	// up to 30s) so health scores update within the 5-second target -- except
	// where opts.publishOrder says otherwise (see imagePublishOrder).
	if opts.publishOrder == publishBeforeRuleEval {
		publish()
	}
	r.InvalidateHealthCache()
	// Re-evaluate rules after a successful image write so image-related
	// violations (missing thumbnail, fanart count, etc.) auto-clear in auto
	// mode without waiting for the next scheduled scan. See #1028.
	r.runRulesAfterRefresh(ctx, a)
	if opts.publishOrder == publishAfterRuleEval {
		publish()
	}

	var warnings []string
	switch opts.syncBehavior {
	case syncSingle:
		syncCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		warnings = r.publisher.SyncImageToPlatforms(syncCtx, a, imageType)
	case syncAllFanart:
		syncCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		warnings = r.publisher.SyncAllFanartToPlatforms(syncCtx, a)
	case syncNone:
		warnings = []string{}
	}

	if opts.isHTMX {
		setSyncWarningTrigger(w, warnings)
		w.Header().Set("HX-Refresh", "true")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if opts.setTriggerOnJSON {
		setSyncWarningTrigger(w, warnings)
	}

	resp := map[string]any{
		"status":        "ok",
		"saved":         saved,
		"type":          imageType,
		"sync_warnings": warnings,
	}
	if imageType == "fanart" {
		resp["count"] = a.FanartCount
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleImageUpload handles multipart file uploads for artist images.
// POST /api/v1/artists/{id}/images/upload
func (r *Router) handleImageUpload(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}
	if !r.gateImageWrite(w, req) {
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}
	if !r.requireImageDir(w, req, a) {
		return
	}

	if err := req.ParseMultipartForm(maxUploadSize); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "request too large or invalid multipart form"})
		return
	}

	imageType := req.FormValue("type")
	if !validImageTypes[imageType] {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid image type, must be: thumb, fanart, logo, banner"})
		return
	}

	file, header, err := req.FormFile("file")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "missing file field"})
		return
	}
	defer file.Close() //nolint:errcheck // Close error not actionable on cleanup

	ct := header.Header.Get("Content-Type")
	if !validContentTypes[ct] {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("unsupported content type: %s", ct)})
		return
	}

	data, err := io.ReadAll(io.LimitReader(file, maxUploadSize+1))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read uploaded file"})
		return
	}
	if len(data) > maxUploadSize {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "file exceeds 25MB limit"})
		return
	}

	// Check whether the image dimensions match the slot's required aspect ratio.
	// If mismatched, return the image data to the client for cropping instead of
	// saving. As on the fetch path, this is a 200 that did NOT save -- the client
	// must branch on needs_crop (#2415).
	skipCrop := req.URL.Query().Get("skip_crop") == "true"
	if !skipCrop {
		w2, h2, dimErr := img.GetDimensions(bytes.NewReader(data))
		if dimErr == nil {
			geo := img.CheckGeometry(w2, h2, imageType)
			if geo.NeedsCrop {
				// An upload carries no fanart slot, hence the nil slot.
				r.logNeedsCropShortCircuit(artistID, imageType, geo, nil)
				encoded := base64.StdEncoding.EncodeToString(data)
				detectedCT := http.DetectContentType(data)
				if detectedCT == "application/octet-stream" && ct != "" {
					detectedCT = ct
				}
				dataURI := "data:" + detectedCT + ";base64," + encoded
				writeJSON(w, http.StatusOK, map[string]any{
					"status":         "needs_crop",
					"needs_crop":     true,
					"required_ratio": geo.RequiredRatio,
					"actual_ratio":   geo.ActualRatio,
					"width":          geo.Width,
					"height":         geo.Height,
					"image_data":     dataURI,
					"type":           imageType,
					"append":         imageType == "fanart" && a.FanartExists,
				})
				return
			}
		}
	}

	if imageType == "fanart" {
		// Every fanart write below (append, slot, overwrite) can leave the folder
		// changed even when it then fails, so drop the memo on every exit.
		defer r.invalidateBackdropSources(a.ID)
	}

	// User uploads always get "user" source provenance.
	uploadMeta := &img.ExifMeta{Source: artist.ImageSourceUser, Fetched: time.Now().UTC(), Mode: "user"}

	// Fanart: append as next numbered file when fanart already exists.
	if imageType == "fanart" && a.FanartExists {
		saved, saveErr := r.processAndAppendFanart(req.Context(), r.newImageWriteScope(a), r.imageDir(a), data, uploadMeta)
		if saveErr != nil {
			r.logger.Error("appending fanart upload", "artist_id", artistID, "error", saveErr)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save image"})
			return
		}
		// Skip platform sync for fanart appends. This is NOT because platforms
		// only support a single backdrop image -- they don't: Emby and Jellyfin
		// both keep a numbered backdrop list and uploadFanartSet (#3125) pushes
		// every slot by index without duplicating. The real reason is narrower:
		// SyncImageToPlatforms only ever discovers ONE local file (the primary,
		// via findExistingImage), so calling it here would re-push the primary
		// fanart.jpg the peer already has, not the new variant (fanart2.jpg
		// etc.) this append just saved. Syncing the newly appended slot requires
		// SyncAllFanartToPlatforms (the indexed full-set sync), which this
		// handler does not invoke.
		r.finalizeImageSave(req.Context(), w, a, imageType, saved, imageSaveFinalization{
			isHTMX:         false,
			syncBehavior:   syncNone,
			isFanartAppend: true,
			publishOrder:   publishBeforeRuleEval,
		})
		return
	}

	saved, err := r.processAndSaveImage(req.Context(), r.newImageWriteScope(a), r.imageDir(a), imageType, data, uploadMeta)
	if err != nil {
		r.logger.Error("saving uploaded image", "artist_id", artistID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save image"})
		return
	}
	r.finalizeImageSave(req.Context(), w, a, imageType, saved, imageSaveFinalization{
		isHTMX:           false,
		syncBehavior:     syncSingle,
		isFanartAppend:   false,
		publishOrder:     publishBeforeRuleEval,
		setTriggerOnJSON: true,
	})
}

// fanartSlotError distinguishes a bad-request (invalid/out-of-range slot)
// from a server error (directory read failure) so callers can map it to the
// right HTTP status (#2281 QOL #48).
type fanartSlotError struct {
	status int
	msg    string
}

func (e *fanartSlotError) Error() string { return e.msg }

// validateFanartSlot checks an explicit fanart slot against the current
// on-disk set: it must reference an existing slot (no gaps), because this is
// an edit of a saved backdrop (crop/fetch-replace), not a way to create one.
// Shared by handleImageCrop and handleImageFetch's slot branches.
func (r *Router) validateFanartSlot(ctx context.Context, dir string, slot int) *fanartSlotError {
	primary := r.getActiveFanartPrimary(ctx)
	existing, discoverErr := img.DiscoverFanart(ctx, dir, primary)
	if discoverErr != nil && !errors.Is(discoverErr, os.ErrNotExist) {
		r.logger.Error("discovering fanart for slot validation", slog.String("dir", dir), slog.String("error", discoverErr.Error()))
		return &fanartSlotError{status: http.StatusInternalServerError, msg: "failed to read fanart directory"}
	}
	if slot < 0 || slot >= len(existing) {
		return &fanartSlotError{status: http.StatusBadRequest, msg: "invalid fanart slot"}
	}
	return nil
}

// handleImageCropFanartSlot saves a crop result to an explicit fanart slot
// (#2281 QOL #48: FanartManagementGallery's per-slot Crop control), preserving
// existing provenance for that specific file when present -- mirrors the
// non-slot recrop-of-primary path below. Writes the HTTP response itself.
func (r *Router) handleImageCropFanartSlot(w http.ResponseWriter, req *http.Request, a *artist.Artist, artistID string, slot int, imgData []byte) {
	dir := r.imageDir(a)
	if slotErr := r.validateFanartSlot(req.Context(), dir, slot); slotErr != nil {
		writeJSON(w, slotErr.status, map[string]string{"error": slotErr.msg})
		return
	}

	primary := r.getActiveFanartPrimary(req.Context())
	kodiNumbering := r.isKodiNumbering(req.Context())
	targetName := img.FanartFilename(primary, slot, kodiNumbering)
	slotMeta := &img.ExifMeta{Source: artist.ImageSourceUser}
	if existingPath, found := img.FindExistingImage(req.Context(), dir, []string{targetName}); found {
		if existingMeta, readErr := img.ReadProvenance(existingPath); readErr == nil && existingMeta != nil {
			slotMeta = existingMeta
		}
	}
	slotMeta.Fetched = time.Now().UTC()
	slotMeta.Mode = "user"
	slotMeta.DHash = "" // Force recomputation from the cropped image data.

	// #2622: routed through saveFanartSlotChecked for the #2540 cross-artist
	// collision check. imgData is written RAW here -- this path has no
	// ConvertFormat step of its own (the crop already produced encoded bytes) --
	// so imgData is exactly what the verdict must hash and what lands on disk.
	saved, saveErr := r.saveFanartSlotChecked(req.Context(), r.newImageWriteScope(a), dir, []string{targetName}, imgData, slotMeta)
	if saveErr != nil {
		r.logger.Error("saving cropped fanart slot",
			slog.String("artist_id", artistID), slog.Int("slot", slot), slog.String("error", saveErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save image"})
		return
	}
	r.finalizeImageSave(req.Context(), w, a, "fanart", saved, imageSaveFinalization{
		isHTMX:          false,
		syncBehavior:    syncAllFanart,
		isFanartAppend:  false,
		publishOrder:    publishBeforeRuleEval,
		savedFanartSlot: &slot,
	})
}

// handleImageFetchFanartSlot saves a fetched image to an explicit fanart slot
// (#2281 QOL #48: FanartManagementGallery's per-slot Fetch/Replace control).
// Unlike the crop counterpart, it does not preserve prior provenance -- this
// mirrors the non-slot fetch path below, which always builds fresh metadata
// rather than reading back the file it is about to overwrite. Writes the HTTP
// response itself.
//
// #2331 CR-1: the caller (handleImageFetch) validates the slot BEFORE the
// slow network fetch, so re-validate here, immediately before the write --
// the fanart set can change (reorder, delete, another save) during the
// network round-trip, and a stale slot number must not silently land on the
// wrong (or now out-of-range) file. handleImageCropFanartSlot does not need
// this: it is synchronous with no network call between its own validation
// and its write.
func (r *Router) handleImageFetchFanartSlot(w http.ResponseWriter, req *http.Request, a *artist.Artist, artistID string, slot int, data []byte, imageURL string) {
	dir := r.imageDir(a)
	if slotErr := r.validateFanartSlot(req.Context(), dir, slot); slotErr != nil {
		writeJSON(w, slotErr.status, map[string]string{"error": slotErr.msg})
		return
	}

	primary := r.getActiveFanartPrimary(req.Context())
	kodiNumbering := r.isKodiNumbering(req.Context())
	targetName := img.FanartFilename(primary, slot, kodiNumbering)
	slotMeta := &img.ExifMeta{Source: artist.ImageSourceUser, Fetched: time.Now().UTC(), URL: imageURL, Mode: "user"}

	// #2622: routed through saveFanartSlotChecked for the #2540 cross-artist
	// collision check. NOTE the byte selection: unlike every other fanart write in
	// this file, this path saves the RAW fetched data and never calls
	// ConvertFormat. So data -- not a conversion of it -- is both what the verdict
	// hashes and what lands on disk, because the helper takes a single slice and
	// uses it for both.
	saved, saveErr := r.saveFanartSlotChecked(req.Context(), r.newImageWriteScope(a), dir, []string{targetName}, data, slotMeta)
	if saveErr != nil {
		r.logger.Error("saving fetched fanart slot",
			slog.String("artist_id", artistID), slog.Int("slot", slot), slog.String("error", saveErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save image"})
		return
	}
	r.finalizeImageSave(req.Context(), w, a, "fanart", saved, imageSaveFinalization{
		isHTMX:          isHTMXRequest(req),
		syncBehavior:    syncAllFanart,
		isFanartAppend:  false,
		publishOrder:    publishBeforeRuleEval,
		savedFanartSlot: &slot,
	})
}

// validateImageFetchInput checks the fetch request's url/type before any
// network or filesystem work. Returns a zero status/empty message on success;
// otherwise the HTTP status and generic error message the caller should
// write. Extracted from handleImageFetch to keep its cognitive complexity
// down (gocognit).
func validateImageFetchInput(ctx context.Context, imageURL, imageType string) (status int, errMsg string) {
	if imageURL == "" {
		return http.StatusBadRequest, "url is required"
	}
	if !validImageTypes[imageType] {
		return http.StatusBadRequest, "invalid image type, must be: thumb, fanart, logo, banner"
	}
	if !strings.HasPrefix(imageURL, "http://") && !strings.HasPrefix(imageURL, "https://") {
		return http.StatusBadRequest, "url must start with http:// or https://"
	}
	if isPrivateURL(ctx, imageURL) {
		return http.StatusBadRequest, "url points to a private or reserved address"
	}
	return 0, ""
}

// logNeedsCropShortCircuit records that an image save was short-circuited for
// cropping rather than written to disk (#2415).
//
// This is the one image-save outcome that used to log nothing at all, which is
// exactly the outcome most worth logging: the response is a 200, so an operator
// reading access logs (or a client that ignores the needs_crop flag) sees a
// success while nothing was saved. Info level, because a short-circuit is a
// normal, expected outcome -- the silence was the defect, not the branch.
func (r *Router) logNeedsCropShortCircuit(artistID, imageType string, geo img.GeometryResult, slot *int) {
	attrs := []any{
		slog.String("artist_id", artistID),
		slog.String("type", imageType),
		slog.Float64("required_ratio", geo.RequiredRatio),
		slog.Float64("actual_ratio", geo.ActualRatio),
		slog.Int("width", geo.Width),
		slog.Int("height", geo.Height),
	}
	if slot != nil {
		attrs = append(attrs, slog.Int("slot", *slot))
	}
	r.logger.Info("image not saved: aspect ratio needs cropping", attrs...)
}

// fetchRespondIfNeedsCrop writes the needs_crop JSON response when the
// fetched image's aspect ratio does not match the target slot, and reports
// whether it did so (the caller must return immediately when true). Extracted
// from handleImageFetch to keep its cognitive complexity down (gocognit).
func (r *Router) fetchRespondIfNeedsCrop(w http.ResponseWriter, artistID string, imageType string, data []byte, fanartExists bool, slot *int) bool {
	w2, h2, dimErr := img.GetDimensions(bytes.NewReader(data))
	if dimErr != nil {
		return false
	}
	geo := img.CheckGeometry(w2, h2, imageType)
	if !geo.NeedsCrop {
		return false
	}
	r.logNeedsCropShortCircuit(artistID, imageType, geo, slot)
	format, _, _ := img.DetectFormat(bytes.NewReader(data))
	var mimeType string
	switch format {
	case img.FormatPNG:
		mimeType = "image/png"
	case img.FormatWebP:
		mimeType = "image/webp"
	default:
		mimeType = "image/jpeg"
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	resp := map[string]any{
		"status":         "needs_crop",
		"needs_crop":     true,
		"required_ratio": geo.RequiredRatio,
		"actual_ratio":   geo.ActualRatio,
		"width":          geo.Width,
		"height":         geo.Height,
		"image_data":     "data:" + mimeType + ";base64," + encoded,
		"type":           imageType,
		"append":         imageType == "fanart" && fanartExists,
	}
	// #2281: thread the slot through so the follow-up crop POST persists to
	// the same slot this fetch originated from. #2331 Copilot-1: slot is only
	// meaningful for fanart -- echoing it for another type would misleadingly
	// imply a per-slot save is possible there (the actual per-slot WRITE path
	// is already correctly gated on imageType == "fanart" elsewhere; this
	// gate keeps the needs_crop response's contract consistent with that).
	if slot != nil && imageType == "fanart" {
		resp["slot"] = *slot
	}
	writeJSON(w, http.StatusOK, resp)
	return true
}

// handleImageFetch fetches an image from a URL and saves it for the artist.
// POST /api/v1/artists/{id}/images/fetch
func (r *Router) handleImageFetch(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}
	if !r.gateImageWrite(w, req) {
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}
	if !r.requireImageDir(w, req, a) {
		return
	}

	imageURL, imageType, slot, err := extractImageFetchParams(req)
	if err != nil {
		r.logger.Debug("invalid image fetch request body",
			slog.String("artist_id", artistID),
			slog.String("error", err.Error()))
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
		return
	}

	if status, msg := validateImageFetchInput(req.Context(), imageURL, imageType); msg != "" {
		writeJSON(w, status, map[string]string{"error": msg})
		return
	}

	if imageType == "fanart" {
		// Covers the append and the explicit-slot branches, on every exit.
		defer r.invalidateBackdropSources(a.ID)
	}

	// #2281 QOL #48: an explicit fanart slot must already exist (no gaps) --
	// fail fast before the network fetch below. slot is only meaningful for
	// fanart; a slot on any other type is ignored (extractImageFetchParams
	// does not gate on type).
	if imageType == "fanart" && slot != nil {
		if slotErr := r.validateFanartSlot(req.Context(), r.imageDir(a), *slot); slotErr != nil {
			writeJSON(w, slotErr.status, map[string]string{"error": slotErr.msg})
			return
		}
	}

	data, err := r.fetchImageFromURL(req.Context(), imageURL)
	if err != nil {
		// #3223 review round 3, C1: an SVG result is EXPECTED and user-
		// actionable -- Google's ic:trans (transparent) filter, applied by
		// the logo/banner deep links this issue added, returns SVG results
		// alongside raster ones as a matter of course, so this branch fires
		// in normal operation, not just on a real fault. Logging it at Warn
		// (the level below, kept for every OTHER fetch failure) would put an
		// expected outcome in the log at the same severity as a genuine
		// upstream problem. Checked BEFORE the Warn call (not after, as the
		// first cut of this fix had it) so the Warn never fires for this
		// case at all. Debug, matching this same handler's existing
		// convention for a client-caused, already-actionable error
		// (extractImageFetchParams's "invalid image fetch request body"
		// case a few lines above) -- there is no Info-level precedent in
		// this file for a rejected fetch attempt, and Debug is the better
		// fit anyway: an operator does not need this in normal logs, only
		// when actively debugging the fetch path.
		//
		// #3223 review round 2, F1: an SVG result is a distinct, actionable
		// case, not a generic upstream failure -- Stillwater's decode
		// pipeline has no SVG decoder. 422 Unprocessable Entity (not 415
		// Unsupported Media Type): the request reached the server fine and
		// the URL was fetched successfully -- the fetched CONTENT is what
		// this server cannot process, which is exactly what 422 means (RFC
		// 9110 15.5.21) and matches this codebase's existing convention for
		// "well-formed request, semantically unusable payload" (e.g. the
		// logo-trim-produced-no-usable-image case a few hundred lines below,
		// and handlers_artist_duplicates.go). 415 is reserved here for a
		// request whose Content-Type/media envelope itself is rejected
		// before any processing is attempted (see parseProviderKeyInput),
		// which is not this case: the upstream response's Content-Type is
		// not trusted at all (fetchImageFromURL's validContentTypes check
		// only logs a mismatch), so the decision is made from the sniffed
		// body, not a header.
		if errors.Is(err, img.ErrSVGUnsupported) {
			r.logger.Debug("fetching image from URL: SVG unsupported", "url", imageURL, "error", err)
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"error": i18n.TFromCtx(req.Context()).T("image.msg_fetch_svg_unsupported"),
			})
			return
		}
		r.logger.Warn("fetching image from URL", "url", imageURL, "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to fetch image"})
		return
	}

	// Check geometry before saving. If the aspect ratio does not match the slot
	// requirement, return the fetched image data for client-side cropping
	// INSTEAD OF SAVING. The response is a 200, so every caller must branch on
	// needs_crop; treating a 2xx as "saved" is wrong on this path.
	//
	// #2415: the previous comment here claimed the compare-panel Save button
	// "opts out explicitly via ?skip_crop=true on its hx-post URL". It does
	// not, and never did -- no UI surface sends skip_crop (grep: the string
	// appears in no .templ file). Every UI surface instead handles needs_crop
	// by opening the crop modal, which is the correct UX: an aspect mismatch is
	// a geometry fact, independent of whether the user already eyeballed the
	// image in the compare panel. skip_crop=true remains a documented
	// programmatic opt-out (see openapi.yaml) for API callers that genuinely
	// want a forced save at the source aspect ratio; it has no UI sender.
	skipCrop := req.URL.Query().Get("skip_crop") == "true"
	if !skipCrop && r.fetchRespondIfNeedsCrop(w, artistID, imageType, data, a.FanartExists, slot) {
		return
	}

	fetchMeta := &img.ExifMeta{Source: artist.ImageSourceUser, Fetched: time.Now().UTC(), URL: imageURL, Mode: "user"}

	// #2281 QOL #48: an explicit fanart slot replaces that specific saved
	// backdrop (already validated to exist, above), taking priority over the
	// append-next default below.
	if imageType == "fanart" && slot != nil {
		r.handleImageFetchFanartSlot(w, req, a, artistID, *slot, data, imageURL)
		return
	}

	// Fanart: append as next numbered file when fanart already exists.
	if imageType == "fanart" && a.FanartExists {
		saved, saveErr := r.processAndAppendFanart(req.Context(), r.newImageWriteScope(a), r.imageDir(a), data, fetchMeta)
		if saveErr != nil {
			r.logger.Error("appending fanart image", "artist_id", artistID, "error", saveErr)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save image"})
			return
		}
		// NOTE: unlike the other three post-save tails, this branch publishes
		// ArtistUpdated AFTER rule reevaluation (publishAfterRuleEval), not
		// before. Do not "fix" this to match the others -- see
		// imagePublishOrder and #1552.
		r.finalizeImageSave(req.Context(), w, a, imageType, saved, imageSaveFinalization{
			isHTMX:         isHTMXRequest(req),
			syncBehavior:   syncAllFanart,
			isFanartAppend: true,
			publishOrder:   publishAfterRuleEval,
		})
		return
	}

	saved, err := r.processAndSaveImage(req.Context(), r.newImageWriteScope(a), r.imageDir(a), imageType, data, fetchMeta)
	if err != nil {
		r.logger.Error("saving fetched image", "artist_id", artistID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save image"})
		return
	}
	r.finalizeImageSave(req.Context(), w, a, imageType, saved, imageSaveFinalization{
		isHTMX:         isHTMXRequest(req),
		syncBehavior:   syncSingle,
		isFanartAppend: false,
		publishOrder:   publishBeforeRuleEval,
	})
}

// handleImageStage downloads a remote provider image and returns it as a
// base64 data: URI, without saving anything (#2281 QOL #47). A provider image
// (e.g. Discogs) loaded directly into Cropper.js taints the canvas under the
// browser's same-origin policy, so the client stages it through this
// same-origin round-trip first; a data: URI never taints the canvas. This
// mirrors the existing needs_crop response shape but is otherwise a pure
// read: it does not save to disk, touch backups, publish events, or run
// rules. Reuses the same URL-scheme allowlist, isPrivateURL SSRF guard, and
// fetchImageFromURL helper as handleImageFetch.
// POST /api/v1/artists/{id}/images/stage
func (r *Router) handleImageStage(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}

	if _, err := r.artistService.GetByID(req.Context(), artistID); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}

	var body struct {
		URL  string `json:"url"`
		Type string `json:"type"`
	}
	if !DecodeJSON(w, req, &body) {
		return
	}

	if !validImageTypes[body.Type] {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid image type, must be: thumb, fanart, logo, banner"})
		return
	}
	if body.URL == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url is required"})
		return
	}
	if !strings.HasPrefix(body.URL, "http://") && !strings.HasPrefix(body.URL, "https://") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url must start with http:// or https://"})
		return
	}
	if isPrivateURL(req.Context(), body.URL) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "url points to a private or reserved address"})
		return
	}

	data, err := r.fetchImageFromURL(req.Context(), body.URL)
	if err != nil {
		r.logger.Warn("staging image from URL", slog.String("url", body.URL), slog.String("error", err.Error()))
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "failed to fetch image"})
		return
	}

	// fetchImageFromURL already validated the bytes decode as a supported
	// image (returning the 502 above on failure), so a second error here is
	// unreachable for the SAME data -- DetectFormat is deterministic and was
	// already run successfully inside fetchImageFromURL. Re-run only to learn
	// the format for the data: URI mime type (mirrors handleImageFetch's
	// needs_crop branch, which does the same after its own fetchImageFromURL
	// call); the error is intentionally discarded rather than handled as a
	// second unreachable branch.
	format, _, _ := img.DetectFormat(bytes.NewReader(data))
	var mimeType string
	switch format {
	case img.FormatPNG:
		mimeType = "image/png"
	case img.FormatWebP:
		mimeType = "image/webp"
	default:
		mimeType = "image/jpeg"
	}

	encoded := base64.StdEncoding.EncodeToString(data)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "ok",
		"image_data": "data:" + mimeType + ";base64," + encoded,
		"type":       body.Type,
	})
}

// handleImageSearch searches for images from all providers for an artist.
// GET /api/v1/artists/{id}/images/search?type=thumb
func (r *Router) handleImageSearch(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}

	// Validate sort before any provider fetch/probe work so bad requests
	// fail fast with 400 rather than after expensive upstream calls.
	sortBy, ok := validateSortParam(w, req, allowedImageSearchSort)
	if !ok {
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}

	if a.MusicBrainzID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "artist has no MusicBrainz ID, cannot search providers"})
		return
	}

	result, err := r.orchestrator.FetchImages(req.Context(), a.MusicBrainzID, a.ProviderIDMap())
	if err != nil {
		r.logger.Error("fetching images from providers", "artist_id", artistID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to fetch images from providers"})
		return
	}

	images := result.Images
	typeFilter := req.URL.Query().Get("type")
	if typeFilter != "" {
		var filtered []provider.ImageResult
		for _, im := range images {
			if string(im.Type) == typeFilter {
				filtered = append(filtered, im)
			}
		}
		images = filtered
	}

	// Probe dimensions for images that have none (e.g., Fanart.tv)
	images = r.probeImageDimensions(req.Context(), images)

	sortImageResults(images, sortBy)

	// Return HTML for HTMX requests, JSON for API requests
	if isHTMXRequest(req) {
		if typeFilter == "fanart" {
			renderTempl(w, req, templates.FanartSearchResults(artistID, images, sortBy, result.ImageProviderStatuses))
		} else {
			renderTempl(w, req, templates.ImageSearchResults(artistID, images, sortBy, a.FanartExists, result.ImageProviderStatuses))
		}
		return
	}

	// provider_statuses reports what actually happened per provider: queried,
	// skipped (and why), or errored (with a scrubbed message). "errors" carries
	// only the failures, so on its own it cannot distinguish a provider that was
	// never asked from one that was asked and found nothing -- which is the
	// invisibility this endpoint is being fixed for. An API client gets the same
	// facts the UI banner shows.
	writeJSON(w, http.StatusOK, map[string]any{
		"images":            images,
		"errors":            result.Errors,
		"provider_statuses": result.ImageProviderStatuses,
	})
}

// validWebSearchImageTypes is the set of image types supported by web search.
var validWebSearchImageTypes = map[string]bool{
	"thumb": true, "fanart": true, "logo": true, "banner": true,
}

// webSearchStatus computes the "status" field (#3229): "unavailable" only
// when at least one enabled provider was attempted, every one errored, and
// zero images came back. A partial failure (some errored, others returned
// images) stays "ok" -- unavailable_providers still names the failed ones,
// separately. No enabled providers also stays "ok" with an empty grid
// (pre-existing, out of scope).
func webSearchStatus(attempted, errored, imageCount int) string {
	if attempted > 0 && errored == attempted && imageCount == 0 {
		return "unavailable"
	}
	return "ok"
}

// unavailableProviderStrings converts the errored-provider names into the
// internal-id strings unavailable_providers carries. Always non-nil so the
// JSON field is never null.
func unavailableProviderStrings(names []provider.ProviderName) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		out = append(out, string(n))
	}
	return out
}

// webSearchStatusAndProviders combines the two above and pins the invariant
// a call site could get wrong: the providers list is UNCONDITIONAL on the
// status verdict -- a partial failure (status "ok") must still report the
// provider that failed, not drop it because the overall search "succeeded".
// Extracted so that invariant is unit-testable without needing production's
// single-registered-provider registry (#3229 review, I1).
func webSearchStatusAndProviders(attempted int, erroredNames []provider.ProviderName, imageCount int) (status string, unavailableProviders []string) {
	status = webSearchStatus(attempted, len(erroredNames), imageCount)
	unavailableProviders = unavailableProviderStrings(erroredNames)
	return status, unavailableProviders
}

// handleWebImageSearch queries enabled web search providers for artist images.
// GET /api/v1/artists/{id}/images/websearch?type=thumb
func (r *Router) handleWebImageSearch(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}

	sortBy, ok := validateSortParam(w, req, allowedImageSearchSort)
	if !ok {
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}

	typeFilter := req.URL.Query().Get("type")
	if typeFilter == "" || !validWebSearchImageTypes[typeFilter] {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "type is required (thumb, fanart, logo, banner)"})
		return
	}

	imageType := provider.ImageType(typeFilter)

	// Per-user "Filter AI images" preference (#2310). Default and read-error
	// fallback are both true (filter); getUserBoolPreference logs a read error.
	filterAI := r.getUserBoolPreference(req.Context(), PrefFilterAIImages, true)

	// Snapshot the AI blocklist up front so a provider that can filter before
	// its own result cap (#3309) and the post-loop pass use the same list.
	// Matcher and status come from ONE snapshot, so the reported state always
	// describes the list that actually filtered.
	aiMatcher, aiStatus := aiblock.Snapshot()
	aiFilter := webSearchAIFilterResult{Applied: filterAI, ListLoaded: aiStatus.Loaded, Disabled: aiStatus.Disabled}

	var (
		allImages        []provider.ImageResult
		attempted        int
		ddgEnabled       bool
		unavailableNames []provider.ProviderName
		anyInjected      bool
	)
	for _, p := range r.webSearchRegistry.All() {
		enabled, err := r.providerSettings.IsWebSearchEnabled(req.Context(), p.Name())
		if err != nil {
			r.logger.Warn("checking web search enabled state failed",
				slog.String("provider", string(p.Name())),
				slog.String("error", err.Error()))
			continue
		}
		if !enabled {
			continue
		}
		attempted++
		if p.Name() == provider.NameDuckDuckGo {
			ddgEnabled = true
		}
		var images []provider.ImageResult
		if fp, ok := p.(provider.FilteringWebImageProvider); ok && filterAI {
			// Filter before the provider's cap so blocked hits do not use up
			// slots (#3309); its removals count toward ai_filter.removed.
			var removed int
			images, removed, err = fp.SearchImagesFiltered(req.Context(), a.Name, imageType, aiMatcher.Filter)
			aiFilter.Removed += removed
		} else {
			images, err = p.SearchImages(req.Context(), a.Name, imageType)
		}
		if err != nil {
			if req.Context().Err() != nil {
				// The client went away (canceled/deadline exceeded) mid-search.
				// That is the caller giving up, not the provider being down, so
				// it must not count toward the unavailable verdict -- even
				// though the response computed below is written to a client
				// that is no longer there to read it.
				continue
			}
			r.logger.Warn("web image search failed",
				slog.String("provider", string(p.Name())),
				slog.String("artist", a.Name),
				slog.String("error", err.Error()),
				provider.CauseAttr(req.Context()))
			unavailableNames = append(unavailableNames, p.Name())
			if errors.Is(err, provider.ErrInjectedFailure) {
				anyInjected = true
			}
			continue
		}
		allImages = append(allImages, images...)
	}

	// Stillwater-side AI filter: drop results hosted on sites from the
	// community AI-image blocklist, which is downloaded at startup and
	// refreshed daily (cmd/stillwater installs the store). It runs after the
	// provider returned, so it never alters what a provider sends, and only
	// when the preference is on. Until a list has loaded the matcher is empty
	// and removes nothing. Matcher and status come from ONE snapshot, so the
	// reported state always describes the list that actually filtered.
	// Results from a provider that already filtered pass through here
	// removing nothing more, so the counts do not double up.
	if filterAI {
		var removed int
		allImages, removed = aiMatcher.Filter(allImages)
		aiFilter.Removed += removed
	}

	// Normalize http:// URLs to https:// so they satisfy the img-src CSP
	// directive ("img-src 'self' data: https:"). Known web-search providers
	// already serve content over TLS; this is a defensive upgrade applied at
	// the single accumulation point rather than per-provider.
	for i := range allImages {
		allImages[i].URL = ensureHTTPS(allImages[i].URL)
	}

	// Drop unreachable / non-image / undecodable results before they render as
	// broken tiles (#1833). Runs before the status verdict on purpose: an
	// all-culled set from a provider that answered is an empty "ok" result,
	// and webSearchStatus only reports "unavailable" when every provider
	// ERRORED, which cannot be caused by culling.
	allImages = r.cullBrokenImageResults(req.Context(), allImages)

	sortImageResults(allImages, sortBy)

	status, unavailableProviders := webSearchStatusAndProviders(attempted, unavailableNames, len(allImages))

	// X-Stillwater-Websearch-Injected-Failure lets a test harness distinguish
	// SW_FORCE_PROVIDER_ERROR fault injection (internal/provider/injection.go)
	// from a genuine live outage, without a server-side log path the harness
	// may not have (tests/a11y/helpers/seed-websearch-unavailable.js asserts
	// it; #3229 review M5/C1). Only set when ShouldInjectFailure fired, which
	// requires SW_FORCE_PROVIDER_ERROR -- refused on a release build
	// (cmd/stillwater/main.go), though NOT on a nightly/dev build, so this can
	// still appear outside a real release.
	if anyInjected {
		w.Header().Set("X-Stillwater-Websearch-Injected-Failure", "true")
	}

	if isHTMXRequest(req) {
		renderTempl(w, req, templates.WebImageSearchResults(artistID, allImages, sortBy, a.FanartExists, status, unavailableNames,
			templates.WebSearchAIFilter{Show: ddgEnabled, Filtered: filterAI, ListLoaded: aiFilter.ListLoaded, Disabled: aiFilter.Disabled, ImageType: typeFilter}))
		return
	}

	images := allImages
	if images == nil {
		images = []provider.ImageResult{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"images":                images,
		"status":                status,
		"unavailable_providers": unavailableProviders,
		"ai_filter":             aiFilter,
	})
}

// webSearchAIFilterResult reports the "Filter AI images" outcome (#2310) to
// API callers, so "filtered, nothing matched" is distinguishable from "no list
// loaded, nothing was filtered". Applied is the caller's preference; Removed
// counts results the blocklist dropped (always 0 when not applied or when no
// list is loaded); Disabled means the operator turned the download off.
type webSearchAIFilterResult struct {
	Applied    bool `json:"applied"`
	ListLoaded bool `json:"list_loaded"`
	Disabled   bool `json:"disabled"`
	Removed    int  `json:"removed"`
}

// handleImageCrop accepts base64-encoded image data, optionally applies a server-side crop
// when coordinates are provided, saves the result, then syncs it to all configured platform
// connections. Sync failures are returned as non-blocking warnings in the response.
// POST /api/v1/artists/{id}/images/crop
func (r *Router) handleImageCrop(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}
	if !r.gateImageWrite(w, req) {
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}
	if !r.requireImageDir(w, req, a) {
		return
	}

	var body struct {
		ImageData string `json:"image_data"` // base64-encoded image (optionally with data URI prefix)
		Type      string `json:"type"`
		X         int    `json:"x"`
		Y         int    `json:"y"`
		Width     int    `json:"width"`
		Height    int    `json:"height"`
		Append    bool   `json:"append"`
		// Slot is the explicit fanart slot to overwrite (#2281 QOL #48: crop
		// on any saved backdrop, not just the primary). Omitting it (nil)
		// preserves the pre-#2281 canonical-slot/append behavior below.
		Slot *int `json:"slot,omitempty"`
	}
	if !DecodeJSON(w, req, &body) {
		return
	}

	if !validImageTypes[body.Type] {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid image type"})
		return
	}
	if body.Type == "fanart" {
		// Covers the append and the explicit-slot branches, on every exit.
		defer r.invalidateBackdropSources(a.ID)
	}
	if body.ImageData == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "image_data is required"})
		return
	}

	// Strip data URI prefix if present: "data:image/png;base64,..."
	b64Data := body.ImageData
	if idx := strings.Index(b64Data, ","); idx != -1 {
		b64Data = b64Data[idx+1:]
	}

	imgData, err := base64.StdEncoding.DecodeString(b64Data)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid base64 image data"})
		return
	}

	// Apply server-side crop if coordinates are provided
	if body.Width > 0 && body.Height > 0 {
		cropped, _, cropErr := img.Crop(bytes.NewReader(imgData), body.X, body.Y, body.Width, body.Height)
		if cropErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("crop failed: %v", cropErr)})
			return
		}
		imgData = cropped
	}

	// #2281 QOL #48: an explicit fanart slot targets a specific saved backdrop
	// (FanartManagementGallery's per-slot Crop control), taking priority over
	// the Append branch below. The slot must already exist (no gaps): this is
	// an edit of a saved backdrop, not a way to append a new one.
	if body.Type == "fanart" && body.Slot != nil {
		r.handleImageCropFanartSlot(w, req, a, artistID, *body.Slot, imgData)
		return
	}

	// Fanart: append as next numbered file when the client signals an "add
	// fanart" crop and a primary already exists, mirroring upload's append
	// branch (syncNone). fetch's append branch uses syncAllFanart instead;
	// reconciling fanart-append sync behavior across upload/fetch/crop is
	// tracked in #2317. Otherwise fall through to the provenance-preserving
	// single-slot overwrite (recrop-of-primary and all non-fanart types).
	if body.Type == "fanart" && a.FanartExists && body.Append {
		appendMeta := &img.ExifMeta{Source: artist.ImageSourceUser, Mode: "user", Fetched: time.Now().UTC()}
		saved, saveErr := r.processAndAppendFanart(req.Context(), r.newImageWriteScope(a), r.imageDir(a), imgData, appendMeta)
		if saveErr != nil {
			r.logger.Error("appending cropped fanart", "artist_id", artistID, "error", saveErr)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save image"})
			return
		}
		r.finalizeImageSave(req.Context(), w, a, body.Type, saved, imageSaveFinalization{
			isHTMX:         false,
			syncBehavior:   syncNone,
			isFanartAppend: true,
			publishOrder:   publishBeforeRuleEval,
		})
		return
	}

	// Preserve existing provenance metadata if present, updating the timestamp.
	// Skipped for the append branch above, which never uses cropMeta.
	var cropMeta *img.ExifMeta
	patterns := r.getActiveNamingConfig(req.Context(), body.Type)
	if filePath, found := img.FindExistingImage(req.Context(), r.imageDir(a), patterns); found {
		if existing, readErr := img.ReadProvenance(filePath); readErr == nil && existing != nil {
			cropMeta = existing
		} else if readErr != nil {
			r.logger.Debug("could not read existing provenance for crop, using fresh metadata",
				slog.String("artist_id", artistID), slog.String("path", filePath), slog.String("error", readErr.Error()))
		}
	}
	if cropMeta == nil {
		cropMeta = &img.ExifMeta{Source: artist.ImageSourceUser}
	}
	cropMeta.Fetched = time.Now().UTC()
	cropMeta.Mode = "user"
	cropMeta.DHash = "" // Force recomputation from the cropped image data.

	saved, err := r.processAndSaveImage(req.Context(), r.newImageWriteScope(a), r.imageDir(a), body.Type, imgData, cropMeta)
	if err != nil {
		r.logger.Error("saving cropped image", "artist_id", artistID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save image"})
		return
	}
	r.finalizeImageSave(req.Context(), w, a, body.Type, saved, imageSaveFinalization{
		isHTMX:         false,
		syncBehavior:   syncSingle,
		isFanartAppend: false,
		publishOrder:   publishBeforeRuleEval,
	})
}

// saveOrRestoreResult is the outcome of saveSingleSlotWithRollback: either the
// save succeeded (Saved set, SaveErr nil), or it failed and the helper
// automatically attempted to restore the pre-edit backup so a save-failure
// window can never leave the canonical image genuinely absent (#2339).
type saveOrRestoreResult struct {
	// Saved is the list of filenames written, set only when the save itself
	// succeeded.
	Saved []string
	// SaveErr is the original img.Save failure. Nil means the save succeeded
	// and the other fields are zero.
	SaveErr error
	// RestoreErr is set when the rollback attempt (img.RestoreSingleSlot)
	// itself failed after SaveErr, i.e. the worst case: neither the edit nor
	// the restore landed and manual recovery may be needed. Nil (with SaveErr
	// non-nil) means the rollback succeeded and the original is back in place.
	RestoreErr error
}

// saveSingleSlotWithRollback saves data for a single-slot image type
// (thumb/logo/banner) and, if the save fails, automatically restores the
// pre-edit backup written by an earlier BackupSingleSlot call so a save
// failure never leaves the artist without an image (#2339). Callers must have
// already backed up the original; fanart (multi-slot, no single-slot backup)
// must not use this helper.
func (r *Router) saveSingleSlotWithRollback(dir, imageType string, naming []string, useSymlinks bool, meta *img.ExifMeta, data []byte) saveOrRestoreResult {
	saved, err := img.Save(dir, imageType, data, naming, useSymlinks, meta, r.logger)
	if err == nil {
		return saveOrRestoreResult{Saved: saved}
	}
	// The save failed after a successful backup: restore the original rather
	// than leaving the canonical file missing or half-written. Pass a nil meta
	// so RestoreSingleSlot re-derives fresh provenance from the restored
	// bytes, matching handleImageRevert's convention.
	if restoreErr := img.RestoreSingleSlot(dir, imageType, naming, useSymlinks, nil, r.logger); restoreErr != nil {
		return saveOrRestoreResult{SaveErr: err, RestoreErr: restoreErr}
	}
	return saveOrRestoreResult{SaveErr: err}
}

// saveFanartSlotProtected is the API-side entry to the protected fanart write.
//
// The backup/save/rollback policy itself lives in img.SaveSlotProtected, next to the
// BackupSlot and RestoreSlot primitives it is built from, so that callers outside this
// package (the rule engine, which is package-level and cannot call a Router method)
// reach the SAME chokepoint rather than growing a second copy of it.
//
// What this wrapper adds is the one thing that is genuinely the Router's: registering
// the paths the save is about to touch with the filesystem watcher, so the watcher can
// tell Stillwater's own writes apart from an external editor's. The registration spans
// the rollback too -- a restore rewrites the same paths.
//
// useSymlinks is resolved from the active platform profile, the same single source of
// truth every other Router save/restore call site reads, instead of the literal false
// that used to be hardcoded inside the chokepoint (#2446). Save disables symlinking for
// fanart regardless of the flag, so this resolves to the same on-disk result today; it
// passes the value it MEANS rather than one that happens to agree.
func (r *Router) saveFanartSlotProtected(ctx context.Context, dir string, naming []string, data []byte, meta *img.ExifMeta) ([]string, error) {
	if r.expectedWrites != nil {
		expectedPaths := img.ExpectedPaths(dir, naming)
		r.expectedWrites.AddAll(expectedPaths)
		defer r.expectedWrites.RemoveAll(expectedPaths)
	}
	_, useSymlinks := r.getActiveNamingAndSymlinks(ctx, "fanart")
	return img.SaveSlotProtected(ctx, dir, "fanart", naming, data, useSymlinks, meta, r.logger)
}

// processAndSaveImage processes image data (convert format, optimize) and saves it.
// For logos, transparent borders are automatically trimmed before saving.
// meta is optional EXIF provenance metadata to embed in the saved image.
// scope carries the #2565 cross-artist collision check; it may be nil, which
// disables the check (fail-open) without affecting the write.
func (r *Router) processAndSaveImage(ctx context.Context, scope *imageWriteScope, dir string, imageType string, data []byte, meta *img.ExifMeta) ([]string, error) {
	converted, _, err := img.ConvertFormat(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("converting format: %w", err)
	}

	// Logos: trim transparent borders so the image renders without padding.
	if imageType == "logo" {
		if trimmed, _, trimErr := img.TrimAlpha(bytes.NewReader(converted), 10); trimErr == nil {
			converted = trimmed
		}
	}

	naming, useSymlinks := r.getActiveNamingAndSymlinks(ctx, imageType)

	// Non-destructive: keep a one-deep peer-inert backup of the current canonical
	// image before we overwrite it, so the edit is revertible (#1837).
	// BackupSingleSlot probes strictly (#1161): a transient stat error or a
	// backup-write failure returns an error and we ABORT the destructive save, so the
	// source-of-truth original is never overwritten without a recoverable backup.
	//
	// THIS APPLIES TO FANART TOO. It used to be excluded here on the reasoning that
	// "fanart is multi-slot (a new slot is appended elsewhere)" -- but this is the
	// OVERWRITE path. Appending is a different function (processAndAppendFanart),
	// called earlier in the handler. So the one operation that can destroy a primary
	// backdrop was the only one skipping the safety net (#2413).
	//
	// And it does destroy it. The loss is a DELETE, not an overwrite, which is why the
	// atomic write never protected anyone: img.Save calls CleanupConflictingFormats,
	// which REMOVES the other format of the same slot before writing. Overwrite a
	// fanart.png with JPEG data and the canonical name becomes fanart.jpg, so the
	// original fanart.png is deleted outright -- and if the write then fails, the
	// artwork is gone with nothing to put back.
	// FANART TAKES THE SLOT-SCOPED PATH. It is MULTI-slot, and BackupSingleSlot's
	// prune is one-deep PER TYPE -- it deletes every file in .sw-backup/fanart/ except
	// the one it just wrote. So backing the PRIMARY up through it would DESTROY every
	// numbered slot's backup, silently disarming the protection for fanart1.jpg,
	// fanart2.jpg and the rest. One image type, one backup mechanism.
	if imageType == "fanart" {
		// #2565 NOTIFY-ONLY, FANART ONLY. The cross-artist registry holds fanart
		// rows exclusively, so the check is scoped to this branch: a thumb, logo or
		// banner overwrite has nothing to compare against and must not pay for a
		// whole-library scan. The verdict is decided here from the converted bytes
		// and HELD until saveFanartSlotProtected confirms the write.
		collisionResult := scope.collisionVerdict(ctx, converted)

		saved, saveErr := r.saveFanartSlotProtected(ctx, dir, naming, converted, meta)
		if saveErr != nil {
			return nil, fmt.Errorf("saving fanart to %s: %w", dir, saveErr)
		}
		if len(saved) == 0 {
			// No file on disk means no artwork for a back-out fix to act on, so
			// this is a failed write for notification purposes.
			return nil, fmt.Errorf("saving fanart: produced no files in %s", dir)
		}
		// Write confirmed -- safe to announce. See notifyCollision.
		scope.notifyCollision(ctx, collisionResult)
		return saved, nil
	}

	if bErr := img.BackupSingleSlot(ctx, dir, imageType, naming); bErr != nil {
		return nil, fmt.Errorf("backing up original before overwrite (aborting destructive save): %w", bErr)
	}

	// Register expected write paths so the filesystem watcher can
	// distinguish Stillwater's own writes from external ones.
	if r.expectedWrites != nil {
		expectedPaths := img.ExpectedPaths(dir, naming)
		r.expectedWrites.AddAll(expectedPaths)
		defer r.expectedWrites.RemoveAll(expectedPaths)
	}

	// Route through the shared helper so a save failure after the successful backup
	// above triggers an automatic rollback instead of silently leaving the canonical
	// image missing (#2339).
	//
	// Fanart is no longer carved out. The old branch here called img.Save directly
	// with no rollback, justified by "a failed append leaves the primary untouched
	// (append writes a new numbered file)" -- append-path reasoning in the OVERWRITE
	// path. A failed fanart overwrite does NOT leave the primary untouched: the
	// conflicting-format cleanup has already deleted it (#2413).
	res := r.saveSingleSlotWithRollback(dir, imageType, naming, useSymlinks, meta, converted)
	if res.SaveErr != nil {
		// A first-ever upload for this slot has no prior original, so the
		// earlier BackupSingleSlot call was a no-op and RestoreSingleSlot
		// correctly finds nothing to restore (os.ErrNotExist). That is not
		// a failed rollback -- nothing was lost -- so it must not surface
		// as the "manual recovery may be needed" message.
		if res.RestoreErr != nil && !errors.Is(res.RestoreErr, os.ErrNotExist) {
			return nil, fmt.Errorf("saving image failed and automatic restore also failed (manual recovery may be needed): %w (restore: %w)", res.SaveErr, res.RestoreErr)
		}
		return nil, fmt.Errorf("saving image failed: %w", res.SaveErr)
	}
	return res.Saved, nil
}

// getActiveNamingConfig returns the filenames for the given image type from the
// active platform profile. Returns the full array so that image saves write
// copies for every configured filename.
// getActiveProfileName returns the name of the currently active platform profile
// (e.g. "Kodi", "Emby", "Jellyfin"). Returns empty string if no profile is active.
func (r *Router) getActiveProfileName(ctx context.Context) string {
	if r.platformService == nil {
		return ""
	}
	profile, err := r.platformService.GetActive(ctx)
	if err != nil || profile == nil {
		return ""
	}
	return profile.Name
}

func (r *Router) getActiveNamingConfig(ctx context.Context, imageType string) []string {
	names, _ := r.getActiveNamingAndSymlinks(ctx, imageType)
	return names
}

// getActiveNamingAndSymlinks returns the filenames for the given image type and
// the UseSymlinks flag from the active platform profile.
func (r *Router) getActiveNamingAndSymlinks(ctx context.Context, imageType string) ([]string, bool) {
	if r.platformService == nil {
		return img.FileNamesForType(img.DefaultFileNames, imageType), false
	}
	profile, err := r.platformService.GetActive(ctx)
	if err != nil || profile == nil {
		return img.FileNamesForType(img.DefaultFileNames, imageType), false
	}
	names := profile.ImageNaming.NamesForType(imageType)
	if len(names) == 0 {
		return img.FileNamesForType(img.DefaultFileNames, imageType), profile.UseSymlinks
	}
	return names, profile.UseSymlinks
}

// isPrivateURL returns true if the URL's hostname resolves to a loopback,
// private, link-local, or unspecified IP address.
func isPrivateURL(ctx context.Context, rawURL string) bool {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return true
	}
	host := parsed.Hostname()
	resolver := net.DefaultResolver
	addrs, err := resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return true
	}
	for _, addr := range addrs {
		ip := addr.IP
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
			ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			return true
		}
	}
	return false
}

// fetchImageFromURL downloads an image from the given URL with timeout and size limits.
// The supplied ctx is honored for request cancellation (e.g. when the caller's
// HTTP request is canceled); SSRF protection is enforced by the configured
// ssrfClient transport regardless of ctx.
func (r *Router) fetchImageFromURL(ctx context.Context, rawURL string) ([]byte, error) {
	client := r.ssrfClient

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	// Wikimedia Commons blocks requests without a proper User-Agent.
	req.Header.Set("User-Agent", version.UserAgent("Stillwater", "https://github.com/sydlexius/stillwater"))

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // Close error not actionable on HTTP response cleanup

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, fmt.Errorf("server returned %d", resp.StatusCode)
	}

	ct := resp.Header.Get("Content-Type")
	if !validContentTypes[ct] {
		r.logger.Debug("non-image content type from URL, will detect from data",
			slog.String("content_type", ct))
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxUploadSize+1))
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}
	if len(data) > maxUploadSize {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, fmt.Errorf("image exceeds 25MB limit")
	}

	if _, _, err := img.DetectFormat(bytes.NewReader(data)); err != nil {
		// #3223 review round 5, K1: DetectFormat only sniffs a bounded
		// svgSniffWindow (512 bytes) prefix of data, so a genuinely-SVG
		// document whose root element is pushed past that window by an
		// unusually long comment or DOCTYPE (see
		// TestDetectFormat_SVG_LongCommentExceedsWindow) is reported as the
		// GENERIC unrecognized-format error here, not ErrSVGUnsupported --
		// even though data itself is the complete fetched body, already
		// size-bounded to maxUploadSize (25MB, handlers_image.go:36, checked
		// just above). Re-running the SAME tokenizer (img.LooksLikeSVG, the
		// exported entry point to DetectFormat's own looksLikeSVG -- no
		// second implementation) over the WHOLE body recovers exactly that
		// case. DetectFormat's bounded sniff is deliberately left as-is:
		// this full-body pass only runs on the rare path where it has
		// already given up, not on every fetch.
		if !errors.Is(err, img.ErrSVGUnsupported) && img.LooksLikeSVG(data) {
			return nil, fmt.Errorf("downloaded file is not a valid image: %w", img.ErrSVGUnsupported)
		}
		// %w preserves img.ErrSVGUnsupported through this wrap so the caller
		// (handleImageFetch) can distinguish "it's an SVG" from a generic
		// unrecognized format via errors.Is and return a specific,
		// actionable message instead of the generic 502 (#3223 review round
		// 2, F1).
		return nil, fmt.Errorf("downloaded file is not a valid image: %w", err)
	}

	return data, nil
}

// probeImageDimensions probes remote images that are missing dimensions.
// It runs probes concurrently with a cap on parallelism.
func (r *Router) probeImageDimensions(ctx context.Context, images []provider.ImageResult) []provider.ImageResult {
	const maxConcurrent = 5

	// Find indices that need probing
	var needProbe []int
	for i := range images {
		if images[i].Width == 0 && images[i].Height == 0 {
			needProbe = append(needProbe, i)
		}
	}
	if len(needProbe) == 0 {
		return images
	}

	type probeResult struct {
		idx    int
		width  int
		height int
	}

	results := make(chan probeResult, len(needProbe))
	sem := make(chan struct{}, maxConcurrent)

	for _, idx := range needProbe {
		sem <- struct{}{}
		go func(i int) {
			defer func() { <-sem }()
			// Use the Router's ssrfClient so that tests can substitute a loopback-
			// capable client and production traffic uses the SSRF-safe transport.
			info, err := img.ProbeRemoteImageWithClient(ctx, images[i].URL, r.ssrfClient)
			if err != nil {
				r.logger.Debug("probing remote image dimensions",
					slog.String("url", images[i].URL),
					slog.String("error", err.Error()))
				return
			}
			results <- probeResult{idx: i, width: info.Width, height: info.Height}
		}(idx)
	}

	// Wait for all goroutines to finish
	for range maxConcurrent {
		sem <- struct{}{}
	}
	close(results)

	for pr := range results {
		images[pr.idx].Width = pr.width
		images[pr.idx].Height = pr.height
	}

	return images
}

// sortImageResults sorts images by the given criterion. Valid values are
// "likes" (descending, then resolution), "resolution" (descending, then
// likes). An empty or unrecognized value defaults to "likes".
func sortImageResults(images []provider.ImageResult, sortBy string) {
	switch sortBy {
	case "resolution":
		sort.Slice(images, func(i, j int) bool {
			areaI := images[i].Width * images[i].Height
			areaJ := images[j].Width * images[j].Height
			if areaI != areaJ {
				return areaI > areaJ
			}
			return images[i].Likes > images[j].Likes
		})
	default: // "likes" or empty
		sort.Slice(images, func(i, j int) bool {
			if images[i].Likes != images[j].Likes {
				return images[i].Likes > images[j].Likes
			}
			areaI := images[i].Width * images[i].Height
			areaJ := images[j].Width * images[j].Height
			return areaI > areaJ
		})
	}
}

// setArtistImageFlag sets the image existence, low-resolution, and placeholder flags and persists them.
// When exists is true the image file is probed for dimensions and a LQIP placeholder is generated.
// After persisting, provenance metadata (phash, source, file format, mtime) is read from the
// image file and recorded in the artist_images table.
// When exists is false all flags and the placeholder are cleared.
//
//nolint:gocognit // Probes file existence then conditionally derives dimensions, low-res flag, placeholder, phash, source format, and mtime; each step's error handling is local to its concern and splitting would just shuffle the conditionals across helpers.
func (r *Router) setArtistImageFlag(ctx context.Context, a *artist.Artist, imageType string, exists bool) {
	var lowRes bool
	var placeholder string
	var resolvedPath string // path to the image file on disk, used for provenance readback
	if exists {
		patterns := r.getActiveNamingConfig(ctx, imageType)
		if filePath, found := img.FindExistingImage(ctx, r.imageDir(a), patterns); found {
			if f, openErr := os.Open(filePath); openErr == nil { //nolint:gosec // path from trusted naming patterns
				resolvedPath = filePath
				defer f.Close() //nolint:errcheck // Close error not actionable on cleanup
				w, h, dimErr := img.GetDimensions(f)
				if dimErr != nil {
					r.logger.Warn("reading image dimensions",
						slog.String("artist_id", a.ID),
						slog.String("image_type", imageType),
						slog.String("error", dimErr.Error()))
				}
				lowRes = img.IsLowResolution(w, h, imageType)
				if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
					r.logger.Warn("seeking image file for placeholder",
						slog.String("artist_id", a.ID),
						slog.String("image_type", imageType),
						slog.String("error", seekErr.Error()))
				} else {
					ph, phErr := img.GeneratePlaceholder(f, imageType)
					if phErr != nil {
						r.logger.Warn("generating image placeholder",
							slog.String("artist_id", a.ID),
							slog.String("image_type", imageType),
							slog.String("error", phErr.Error()))
					} else {
						placeholder = ph
					}
				}
			} else {
				r.logger.Warn("opening image file",
					slog.String("artist_id", a.ID),
					slog.String("image_type", imageType),
					slog.String("path", filePath),
					slog.String("error", openErr.Error()))
			}
		}
	}

	switch imageType {
	case "thumb":
		a.ThumbExists = exists
		a.ThumbLowRes = lowRes
		if placeholder != "" || !exists {
			a.ThumbPlaceholder = placeholder
		}
	case "fanart":
		a.FanartExists = exists
		a.FanartLowRes = lowRes
		if placeholder != "" || !exists {
			a.FanartPlaceholder = placeholder
		}
	case "logo":
		a.LogoExists = exists
		a.LogoLowRes = lowRes
		if placeholder != "" || !exists {
			a.LogoPlaceholder = placeholder
		}
	case "banner":
		a.BannerExists = exists
		a.BannerLowRes = lowRes
		if placeholder != "" || !exists {
			a.BannerPlaceholder = placeholder
		}
	}

	if err := r.persistImageFlag(ctx, a, imageType, exists); err != nil {
		r.logger.Warn("setting artist image flag",
			slog.String("artist_id", a.ID),
			slog.String("image_type", imageType),
			slog.String("error", err.Error()))
		return
	}

	// Record provenance evidence (phash, source, file format, write timestamp)
	// from the saved image file. This is supplementary data -- failures here are
	// logged as warnings but do not affect the image save operation.
	//
	// Slot 0 is correct here and not an assumption: resolvedPath comes from
	// FindExistingImage over getActiveNamingConfig, which only ever yields the
	// PRIMARY filename (never a numbered fanart variant), and the primary is
	// DiscoverFanart ordinal 0 by definition. Writes that target a non-primary
	// slot never reach this function; finalizeImageSave records those against
	// their real slot (#2564).
	if resolvedPath != "" {
		r.recordImageProvenanceSlot0(ctx, a.ID, imageType, resolvedPath)
	}
}

// persistImageFlag writes the artist row, then states a CLEARED flag to the
// image registry outright.
//
// The second step is load-bearing because Update is declarative: it acts only
// on the slots the Artist names (issue #2635), and extractImageMetadata emits
// no row at all for a type whose Exists, LowRes, and Placeholder are all
// empty. An exists=false call would therefore leave the stored row still
// reading exists_flag=1, with the UI showing artwork that is gone. This used
// to work only as a side effect of the shared write path deleting every absent
// slot -- the behavior that destroyed the registry.
//
// It clears the flag rather than deleting the row: this caller probed one
// image type and learned only that its file is missing, which is grounds for
// marking the slot empty, not for discarding the row's provenance. Slot 0 is
// correct for the same reason documented at the provenance call in
// setArtistImageFlag.
func (r *Router) persistImageFlag(ctx context.Context, a *artist.Artist, imageType string, exists bool) error {
	// #3078: image flags are observed on disk, not supplied by anyone.
	if err := r.artistService.Update(artist.ContextWithProducer(ctx, artist.ProducerFilesystem), a); err != nil {
		return err
	}
	if exists {
		return nil
	}
	return r.artistService.ClearImageFlag(ctx, a.ID, imageType, 0)
}

// updateArtistImageFlag sets the image existence flag to true and persists it.
func (r *Router) updateArtistImageFlag(ctx context.Context, a *artist.Artist, imageType string) {
	r.setArtistImageFlag(ctx, a, imageType, true)
}

// recordImageProvenanceSlot0 records provenance for a file known to occupy slot
// 0. Single-slot types (thumb/logo/banner) have no other slot, and a fanart
// write that targets the primary name is slot 0 by definition: DiscoverFanart
// always sorts the primary to ordinal 0.
func (r *Router) recordImageProvenanceSlot0(ctx context.Context, artistID, imageType, filePath string) {
	r.recordImageProvenance(ctx, artistID, imageType, filePath, 0)
}

// recordImageProvenance reads Stillwater provenance metadata and file mtime from
// the image at filePath, then records the phash, source, file format, and write
// timestamp against the artist_images row for slotIndex. Errors are logged as
// warnings -- this is supplementary evidence collection and must not fail the
// image save.
//
// slotIndex is the DiscoverFanart ordinal, matching what every other per-slot
// writer keys on (see imageDupRowPath in internal/rule/image_duplicates.go). It
// used to be hard-coded to 0 here, which was correct only because every caller
// at the time wrote the primary. It is now a parameter because the callers that
// write a NON-primary slot -- a fanart append, and the per-slot Crop/Fetch edit
// (#2281) -- must record against the slot they actually wrote. Passing 0 for
// those would aim the UPDATE at another slot's row: with no slot-0 row it
// silently matches nothing, and with one it stamps a DIFFERENT file's phash and
// content hash onto slot 0. Both outcomes are worse than useless to a per-slot
// phash reader, which is why this is a parameter rather than a default (#2564).
func (r *Router) recordImageProvenance(ctx context.Context, artistID, imageType, filePath string, slotIndex int) {
	log := r.logger.With(
		slog.String("artist_id", artistID),
		slog.String("image_type", imageType),
		slog.String("path", filePath),
		slog.Int("slot_index", slotIndex),
	)

	d := img.CollectProvenance(filePath, log)
	if d.IsEmpty() {
		log.Warn("no provenance data collected, skipping update")
		return
	}
	if err := r.artistService.UpdateImageProvenance(ctx, artistID, imageType, slotIndex, d.PHash, d.ContentHash, d.Source, d.FileFormat, d.LastWrittenAt, d.Width, d.Height); err != nil {
		log.Warn("recording image provenance",
			slog.String("error", err.Error()))
	}
}

// handleServeImage serves a local artist image file from disk.
// GET /api/v1/artists/{id}/images/{type}/file
func (r *Router) handleServeImage(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}

	imageType := req.PathValue("type")
	if !validImageTypes[imageType] {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid image type"})
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}

	dir := r.imageDir(a)
	if dir == "" {
		http.NotFound(w, req)
		return
	}

	patterns := r.getActiveNamingConfig(req.Context(), imageType)
	// Directory-verifying strict variant: a non-ENOENT stat error, or the
	// image directory itself being missing (e.g. an unmounted library share
	// or cache volume), must NOT clear the exists_flag. Plain
	// FindExistingImageStrict would collapse a missing dir into the same
	// clean "not found" shape as "dir present, file genuinely absent" and
	// clear a flag for artwork this request never actually got to look at
	// -- this is the destructive path measured in #2686. See also #1161 for
	// the original non-ENOENT stat-error guard this extends.
	filePath, found, statErr := img.FindExistingImageStrictVerifyDir(req.Context(), dir, patterns)
	if statErr != nil {
		r.logger.Warn("serve image: stat error probing artist dir; preserving exists_flag",
			slog.String("artist_id", a.ID),
			slog.String("image_type", imageType),
			slog.String("error", statErr.Error()))
		http.NotFound(w, req)
		return
	}
	if !found && imageType == "fanart" {
		// The primary-file probe only knows the active profile's primary name.
		// A folder holding just a numbered run (backdrop2.jpg..) has no such
		// file but still holds fanart, and slot 0 is the first one resolved
		// (#3456). Ask the same question the maintenance passes ask before
		// declaring the slot empty. An error preserves the flag, like statErr.
		fbPath, fbFound, fbErr := resolveFirstFanart(req.Context(), dir)
		if fbErr != nil {
			// A canceled request is the client leaving, not a fault.
			if req.Context().Err() == nil {
				r.logger.Warn("serve image: cannot resolve fanart in artist dir; preserving exists_flag",
					slog.String("artist_id", a.ID),
					slog.String("error", fbErr.Error()))
			}
			http.NotFound(w, req)
			return
		}
		if fbFound {
			filePath, found = fbPath, true
		}
	}
	if !found {
		// If the DB flag says the image exists but the file is genuinely gone
		// (every probe returned ENOENT), clear the stale flag so subsequent UI
		// renders show a placeholder instead of a broken image tag. Best-effort.
		if imageExistsFlag(a, imageType) {
			// context.WithoutCancel propagates request-scoped values (trace
			// IDs, logging context) while detaching cancellation so the
			// goroutine survives after the response is written. Matches the
			// pattern in handlers_conflict / handlers_fix / handlers_refresh.
			//
			// dir and patterns are handed on so the goroutine can CORROBORATE
			// this probe before destroying anything (#2634). The probe above is
			// a single instant, and a file that has not landed YET is
			// indistinguishable at that instant from one that was deleted.
			go r.clearImageFlagAsync(context.WithoutCancel(req.Context()), a.ID, imageType, dir, patterns)
		}
		http.NotFound(w, req)
		return
	}

	// no-cache: browser must revalidate before reusing. http.ServeFile sets
	// ETag/Last-Modified from the file mtime, so an unchanged file returns
	// 304 Not Modified with no data transfer, while a replaced image is
	// served fresh on the very next request (including a normal F5 reload).
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFile(w, req, filePath)
}

// imageExistsFlag returns the value of the exists flag for the given image
// type on the artist model. Returns false for unknown image types.
func imageExistsFlag(a *artist.Artist, imageType string) bool {
	switch imageType {
	case "thumb":
		return a.ThumbExists
	case "fanart":
		return a.FanartExists
	case "logo":
		return a.LogoExists
	case "banner":
		return a.BannerExists
	default:
		return false
	}
}

// staleFlagCorroborationDelay is how long clearImageFlagAsync waits before
// re-probing the artist directory (#2634).
//
// It is a var so a test can shrink it; production keeps the real delay because
// the whole point is to outlast a write that is landing right now.
//
// The value is chosen against what it has to cover, not as a round number: the
// racing write is a local rename(2) that has already returned to its caller by
// the time the serve request runs, so the residual window is metadata
// visibility, measured in milliseconds even on a network mount. 750ms is a
// large multiple of that. The cost of waiting is nil -- this goroutine already
// outlives the response and nothing blocks on it -- while the cost of waiting
// too briefly is the bug: a flag cleared under artwork that exists.
var staleFlagCorroborationDelay = 750 * time.Millisecond

// clearImageFlagAsync clears the exists_flag for a stale image entry in a
// background goroutine that outlives the HTTP request. The caller is
// expected to pass context.WithoutCancel(req.Context()) so request-scoped
// values still propagate. A panic in the dependency
// (artistService.ClearImageFlag) or in our log emission must not crash the
// process: this background path is intentionally best-effort, so we recover,
// log structurally at slog.Error, and let the next serve request re-attempt
// the cleanup. The recovered panic value is included as a string attribute
// so operators can correlate the log with later artist-state confusion
// (e.g. a UI still showing a broken-image tile).
//
// CORROBORATION (#2634). The serve handler's probe is a single instant, and at
// that instant a file that has not landed YET looks exactly like a file that was
// deleted. The handler treated the ambiguous case as proof of deletion, so the
// GET the UI fires immediately after a successful fetch would clear the flag for
// the artwork that fetch had just written: the image vanished from the UI, the
// rules read the slot as empty, and a second fetch was needed to make it stick.
//
// The existing guard did not cover this and could not. It refuses to clear on a
// non-ENOENT stat error or a missing directory -- a probe FAILURE. This is a
// probe that succeeded and returned a truthful "not there" about a moment that
// had already passed.
//
// So this path now waits and probes AGAIN, in the goroutine, off the request. If
// the second probe finds the file, the first was early rather than authoritative
// and nothing is cleared. Two independent observations separated in time are the
// cheapest evidence that distinguishes "gone" from "not yet", and the read path
// pays nothing for it: the caller already spawned this goroutine and does not
// wait on it.
//
// The clear is also suppressed while the path is in the expected-writes set,
// which is the direct, non-timing-based answer whenever the racing writer is
// Stillwater itself: that writer registers every path it is about to touch, so
// an intersection is positive proof a write is in flight against this very slot.
// It is deliberately NOT the only guard -- an external writer registers nothing,
// and a write that has finished registering but not yet become visible needs the
// re-probe -- but where it applies it is exact rather than probabilistic.
//
// dir and patterns are the same values the serve handler probed with, passed
// through rather than re-derived, so the second probe asks the identical
// question of the identical location. Re-deriving them here would let a naming
// config change between the two probes turn a corroboration into a comparison of
// two different questions.
func (r *Router) clearImageFlagAsync(ctx context.Context, artistID, imageType, dir string, patterns []string) {
	defer func() {
		if rec := recover(); rec != nil {
			r.logger.Error("panic in clearImageFlagAsync",
				slog.String("artist_id", artistID),
				slog.String("image_type", imageType),
				slog.Any("panic", rec))
		}
	}()

	if !r.corroborateImageAbsence(ctx, artistID, imageType, dir, patterns) {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := r.artistService.ClearImageFlag(ctx, artistID, imageType, 0); err != nil {
		r.logger.Warn("failed to clear stale image flag",
			slog.String("artist_id", artistID),
			slog.String("image_type", imageType),
			slog.String("error", err.Error()))
		return
	}
	r.logger.Info("cleared stale image flag",
		slog.String("artist_id", artistID),
		slog.String("image_type", imageType))
}

// corroborateImageAbsence reports whether the serve handler's "file not found"
// verdict still holds after a delay, and is therefore safe to act on (#2634).
// It returns false -- meaning DO NOT clear -- for every outcome that is not a
// positive, corroborated absence.
//
// The default direction here is deliberate and is the whole safety property.
// This gates a DESTRUCTIVE action, so it is a positive allow-list: the flag is
// cleared only when this function has affirmative evidence the file is gone.
// Every other answer (a write in flight, a stat error, a file that showed up on
// the second look, a canceled context) declines. Inverting that -- clearing
// unless something proves the file is present -- would restore exactly the bug
// this fixes, because "no proof of presence" is the state a not-yet-visible
// write is in.
func (r *Router) corroborateImageAbsence(ctx context.Context, artistID, imageType, dir string, patterns []string) bool {
	log := r.logger.With(
		slog.String("artist_id", artistID),
		slog.String("image_type", imageType))

	// Exact answer first, where one is available: if Stillwater's own writer has
	// registered any of this slot's candidate paths, a write is in flight
	// against it right now and the absence is provably premature.
	if r.expectedWrites != nil && dir != "" && len(patterns) > 0 {
		for _, p := range img.ExpectedPaths(dir, patterns) {
			if r.expectedWrites.IsExpected(p) {
				log.Info("not clearing image flag: a write to this slot is in flight",
					slog.String("path", p))
				return false
			}
		}
	}

	// Without the probe inputs there is nothing to corroborate against, and an
	// uncorroborated clear is the bug. Decline rather than fall back to the old
	// single-probe behavior.
	if dir == "" || len(patterns) == 0 {
		log.Warn("not clearing image flag: no directory or naming patterns to re-probe with")
		return false
	}

	select {
	case <-ctx.Done():
		// The caller passes context.WithoutCancel, so reaching here means a
		// genuine shutdown. Declining is correct: an un-cleared flag is
		// self-correcting on the next serve, a wrongly-cleared one is not.
		log.Info("not clearing image flag: context ended before the absence could be corroborated")
		return false
	case <-time.After(staleFlagCorroborationDelay):
	}

	_, found, statErr := img.FindExistingImageStrictVerifyDir(ctx, dir, patterns)
	if statErr != nil {
		log.Warn("not clearing image flag: stat error on the corroborating probe",
			slog.String("error", statErr.Error()))
		return false
	}
	if !found && imageType == "fanart" {
		// Same widened question as the serve handler's first look (#3456): a
		// numbered-only folder is not an absence, and an unresolvable folder
		// is not one either.
		_, fbFound, fbErr := resolveFirstFanart(ctx, dir)
		if fbErr != nil {
			if ctx.Err() == nil {
				log.Warn("not clearing image flag: cannot resolve fanart on the corroborating probe",
					slog.String("error", fbErr.Error()))
			}
			return false
		}
		found = fbFound
	}
	if found {
		// This is the #2634 case caught in the act. It is recorded at Info
		// rather than Debug because it is the evidence that the guard is doing
		// work, and an operator diagnosing "my image flickers" needs to see it.
		log.Info("not clearing image flag: the file was present on the corroborating probe (the first look was early)")
		return false
	}
	return true
}

// resolveFirstFanart answers "does this folder hold any fanart, and which file
// is slot 0" with the SAME rule the maintenance scan and restore passes use
// (ResolveFanart over the default naming set), so a request path can never
// clear a flag those passes consider valid (#3456). The primary-file probe the
// handlers run first only knows the active profile's primary name and misses a
// folder holding just a numbered run such as backdrop2.jpg..backdrop4.jpg.
//
// found=false with a nil error is a positive "looked, no fanart" and is the only
// outcome that licenses clearing. Any error (unreadable or missing directory,
// cancellation) means "could not look" and must leave the flag alone.
func resolveFirstFanart(ctx context.Context, dir string) (path string, found bool, err error) {
	names, err := img.ResolveFanartNames(nil)
	if err != nil {
		return "", false, err
	}
	_, paths, err := img.ResolveFanart(ctx, dir, names)
	if err != nil {
		return "", false, err
	}
	if len(paths) == 0 {
		return "", false, nil
	}
	return paths[0], true, nil
}

// handleImageInfo returns metadata about a local artist image (dimensions, file size).
// GET /api/v1/artists/{id}/images/{type}/info
func (r *Router) handleImageInfo(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}

	imageType := req.PathValue("type")
	if !validImageTypes[imageType] {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid image type"})
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}

	dir := r.imageDir(a)
	if dir == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "image not found"})
		return
	}

	patterns := r.getActiveNamingConfig(req.Context(), imageType)
	filePath, found := img.FindExistingImage(req.Context(), dir, patterns)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "image not found"})
		return
	}

	stat, err := os.Stat(filePath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to stat image"})
		return
	}

	var width, height int
	f, err := os.Open(filePath) //nolint:gosec // path is constructed from trusted patterns
	if err == nil {
		defer func() { _ = f.Close() }()
		var dimErr error
		width, height, dimErr = img.GetDimensions(f)
		if dimErr != nil {
			r.logger.Warn("reading image dimensions for info",
				slog.String("artist_id", artistID),
				slog.String("image_type", imageType),
				slog.String("path", filePath),
				slog.String("error", dimErr.Error()))
		}
	} else {
		r.logger.Warn("opening image for info",
			slog.String("artist_id", artistID),
			slog.String("image_type", imageType),
			slog.String("path", filePath),
			slog.String("error", err.Error()))
	}

	if isHTMXRequest(req) {
		renderTempl(w, req, templates.ImageInfoBadge(width, height, stat.Size()))
		return
	}

	// backup_exists lets the UI conditionally surface a "Revert" affordance for
	// single-slot kinds (thumb/logo/banner): true when a one-deep .sw-backup
	// original is present. Fanart is multi-slot and has no single-slot backup,
	// so it is always false here (#1336 cross-plan delta, #1837).
	backupExists := imageType != "fanart" && img.HasBackup(dir, imageType)

	writeJSON(w, http.StatusOK, map[string]any{
		"type":          imageType,
		"filename":      filepath.Base(filePath),
		"width":         width,
		"height":        height,
		"size":          stat.Size(),
		"modified":      stat.ModTime().UTC().Format(time.RFC3339),
		"backup_exists": backupExists,
	})
}

// handleDeleteImage deletes a local artist image file.
// DELETE /api/v1/artists/{id}/images/{type}
//
//nolint:gocognit // Fanart delete is a distinct branch that walks every numbered variant before invoking platform-side delete; the regular-image branch uses #1161 strict-stat semantics so a transient stat error preserves the exists_flag. Each branch's response shape (HTMX preview-card vs JSON) is API contract.
func (r *Router) handleDeleteImage(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}

	imageType := req.PathValue("type")
	if !validImageTypes[imageType] {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid image type"})
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}
	if !r.requireImageDir(w, req, a) {
		return
	}

	// For fanart, delete ALL numbered variants as well.
	if imageType == "fanart" {
		primary := r.getActiveFanartPrimary(req.Context())
		fanartPaths, fanartErr := img.DiscoverFanart(req.Context(), r.imageDir(a), primary)
		if fanartErr != nil {
			r.logger.Error("discovering fanart for delete",
				slog.String("artist_id", artistID),
				slog.String("error", fanartErr.Error()))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read fanart directory"})
			return
		}
		// #2712: record the operator's INTENT before the first unlink, so a push
		// that is already in flight for this artist's fanart declines to "repair"
		// what the operator is deliberately throwing away. Marking BEFORE the
		// filesystem is touched is the load-bearing part: a marker written after
		// the unlink leaves a window where the file is gone and the intent is
		// invisible, which is the original bug merely narrowed.
		img.MarkDeleteIntent(r.imageDir(a), imageType)
		defer r.invalidateBackdropSources(a.ID) // a partial delete still changed the folder

		var deleted []string
		var removeFailed bool
		// ONE shared recording budget for the whole delete-all (#3175 S2c F3).
		recBudget := r.newRemovalBudget()
		for _, p := range fanartPaths {
			if err := r.fanartRemovals.RemoveFanartRecorded(req.Context(), r.imageDir(a), a.ID, p, r.fileRemover.Remove, recBudget); err == nil {
				deleted = append(deleted, filepath.Base(p))
				r.logger.Info("deleted fanart", slog.String("path", p))
			} else {
				removeFailed = true
				r.logger.Warn("failed to delete fanart",
					slog.String("path", p),
					slog.String("error", err.Error()))
			}
		}
		// Also clean up the standard naming config patterns (alternate names)
		patterns := r.getActiveNamingConfig(req.Context(), imageType)
		patternDeleted, patternFailed := deleteImageFiles(req.Context(), r.fanartRemovals, a.ID, r.imageDir(a), r.fileRemover, patterns, r.logger, recBudget)
		deleted = append(deleted, patternDeleted...)
		if patternFailed {
			removeFailed = true
		}
		r.updateArtistFanartCount(req.Context(), a)
		if r.eventBus != nil {
			r.eventBus.Publish(event.Event{
				Type: event.ArtistUpdated,
				Data: map[string]any{"artist_id": a.ID},
			})
		}
		r.InvalidateHealthCache()
		fanartWarnings := make([]string, 0)
		if removeFailed {
			fanartWarnings = append(fanartWarnings, "some fanart files could not be deleted from disk")
		}
		if len(deleted) > 0 && !removeFailed {
			fanartWarnings = append(fanartWarnings, r.deleteImageFromPlatforms(req.Context(), a, imageType)...)
		}
		if isHTMXRequest(req) {
			setSyncWarningTrigger(w, fanartWarnings)
			renderTempl(w, req, templates.ImagePreviewCard(a.ID, imageType, false, imageTypeLabel(imageType), 0))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status":        "deleted",
			"deleted":       deleted,
			"sync_warnings": fanartWarnings,
		})
		return
	}

	// #2712: same intent marker on the single-slot path (thumb/logo/banner),
	// written before any unlink for the same reason as the fanart branch above.
	img.MarkDeleteIntent(r.imageDir(a), imageType)

	patterns := r.getActiveNamingConfig(req.Context(), imageType)
	// Single-slot types are never fanart: nil recorder, nothing recorded.
	deleted, deleteFailed := deleteImageFiles(req.Context(), nil, a.ID, r.imageDir(a), r.fileRemover, patterns, r.logger, nil)

	// Directory-verifying strict variant: only clear the exists_flag when
	// dir was confirmed present and every probe inside it returned ENOENT
	// (file genuinely gone). A transient stat error, or the directory itself
	// having vanished between the delete attempt above and this check
	// (e.g. the library share unmounted mid-request), means we cannot
	// confirm absence and must leave the flag alone. See #1161 and #2686.
	if _, found, statErr := img.FindExistingImageStrictVerifyDir(req.Context(), r.imageDir(a), patterns); statErr != nil {
		r.logger.Warn("delete image: post-delete stat error; preserving exists_flag",
			slog.String("artist_id", a.ID),
			slog.String("image_type", imageType),
			slog.String("error", statErr.Error()))
	} else if !found {
		r.clearArtistImageFlag(req.Context(), a, imageType)
	}
	if r.eventBus != nil {
		r.eventBus.Publish(event.Event{
			Type: event.ArtistUpdated,
			Data: map[string]any{"artist_id": a.ID},
		})
	}
	r.InvalidateHealthCache()
	warnings := make([]string, 0)
	if deleteFailed {
		warnings = append(warnings, "some image files could not be deleted from disk")
	}
	if len(deleted) > 0 && !deleteFailed {
		warnings = append(warnings, r.deleteImageFromPlatforms(req.Context(), a, imageType)...)
	}

	if isHTMXRequest(req) {
		setSyncWarningTrigger(w, warnings)
		renderTempl(w, req, templates.ImagePreviewCard(a.ID, imageType, false, imageTypeLabel(imageType), 0))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "deleted",
		"deleted":       deleted,
		"sync_warnings": warnings,
	})
}

// clearArtistImageFlag sets the image existence flag to false and persists it.
func (r *Router) clearArtistImageFlag(ctx context.Context, a *artist.Artist, imageType string) {
	r.setArtistImageFlag(ctx, a, imageType, false)
}

// platformDeleteTimeout bounds one platform image delete. Package variable only
// so a test can shrink it.
var platformDeleteTimeout = 30 * time.Second

// deleteImageFromPlatforms removes the image from every platform connection that
// has a stored artist ID mapping. Errors are logged and returned as warning
// strings so the caller can surface them to the client. The local operation
// already succeeded, so failures here are non-fatal.
func (r *Router) deleteImageFromPlatforms(ctx context.Context, a *artist.Artist, imageType string) []string {
	warnings := make([]string, 0)

	platformIDs, err := r.artistService.GetPlatformIDs(ctx, a.ID)
	if err != nil {
		r.logger.Error("getting platform IDs for image delete sync", "artist_id", a.ID, "type", imageType, "error", err)
		warnings = append(warnings, "platform delete sync skipped: failed to load platform mappings")
		return warnings
	}
	if len(platformIDs) == 0 {
		return warnings
	}

	for _, pid := range platformIDs {
		conn, connErr := r.connectionService.GetByID(ctx, pid.ConnectionID)
		if connErr != nil {
			r.logger.Error("getting connection for image delete sync", "connection_id", pid.ConnectionID, "error", connErr)
			warnings = append(warnings, truncateWarning(fmt.Sprintf("connection %s: failed to load", pid.ConnectionID)))
			continue
		}
		if !conn.Enabled {
			r.logger.Debug("skipping disabled connection for image delete sync", "connection", conn.Name, "type", imageType)
			continue
		}

		var deleter connection.ImageDeleter
		switch conn.Type {
		case connection.TypeEmby:
			deleter = emby.New(conn.URL, conn.APIKey, conn.GetPlatformUserID(), r.logger)
		case connection.TypeJellyfin:
			deleter = jellyfin.New(conn.URL, conn.APIKey, conn.GetPlatformUserID(), r.logger)
		default:
			r.logger.Warn("unsupported connection type for image delete sync", "type", conn.Type)
			warnings = append(warnings, truncateWarning(fmt.Sprintf("%s: unsupported connection type %q", conn.Name, conn.Type)))
			continue
		}

		// A backdrop delete serializes with the perceptual prune and the phash
		// repair on this (connection, platform artist) pair (#3138); other
		// types have no indices and skip the lock. One target at a time: the
		// lock is released (deferred inside the closure, so a panic in the
		// client cannot leak it) before the loop moves to the next connection.
		// The delete budget starts AFTER the lock is won, so time spent waiting
		// behind a long prune is not charged to it.
		lockTarget := imageType == "fanart"
		if lockTarget && r.publisher == nil {
			r.logger.Error("publisher not wired; fanart platform delete skipped", "artist", a.Name, "connection", conn.Name)
			warnings = append(warnings, truncateWarning(fmt.Sprintf("%s (%s): image delete unavailable", conn.Name, conn.Type)))
			continue
		}
		var delErr error
		func() {
			if lockTarget {
				defer r.publisher.LockBackdropTarget(pid.ConnectionID, pid.PlatformArtistID)()
			}
			tctx, cancel := context.WithTimeout(ctx, platformDeleteTimeout)
			defer cancel()
			delErr = deleter.DeleteImage(tctx, pid.PlatformArtistID, imageType)
		}()
		if delErr != nil {
			r.logger.Error("deleting image from platform", "artist", a.Name, "connection", conn.Name, "type", imageType, "error", delErr)
			warnings = append(warnings, truncateWarning(fmt.Sprintf("%s (%s): image delete failed", conn.Name, conn.Type)))
		}
	}
	return warnings
}

const (
	maxWarningRunes = 200
	maxHeaderBytes  = 1000
)

// setSyncWarningTrigger encodes sync warnings as an HX-Trigger header so the
// HTMX frontend can display them as non-blocking toast notifications.
// Truncation is applied in two stages: first, this function caps each warning
// at maxWarningRunes runes. Second, if the full JSON payload still exceeds
// maxHeaderBytes, all individual messages are replaced with a single summary
// count string. Both limits prevent HTTP 431 (Request Header Fields Too Large)
// errors from intermediary proxies.
func setSyncWarningTrigger(w http.ResponseWriter, warnings []string) {
	if len(warnings) == 0 {
		return
	}
	truncated := make([]string, len(warnings))
	for i, msg := range warnings {
		if runes := []rune(msg); len(runes) > maxWarningRunes {
			truncated[i] = string(runes[:maxWarningRunes]) + " (truncated)"
		} else {
			truncated[i] = msg
		}
	}
	// The two json.Marshal calls in this function are guaranteed to succeed:
	// map[string][]string contains no values that json.Marshal rejects.
	// Errors are intentionally ignored.
	data, _ := json.Marshal(map[string][]string{"syncWarning": truncated})
	if len(data) > maxHeaderBytes {
		data, _ = json.Marshal(map[string][]string{
			"syncWarning": {fmt.Sprintf("%d platform sync warnings (see server log for details)", len(warnings))},
		})
	}
	w.Header().Set("HX-Trigger", string(data))
}

// truncateWarning caps a warning string at maxWarningRunes so that platform
// error messages (which may embed full HTTP response bodies) cannot inflate
// JSON response bodies or HX-Trigger headers to unreasonable sizes.
func truncateWarning(msg string) string {
	if runes := []rune(msg); len(runes) > maxWarningRunes {
		return string(runes[:maxWarningRunes]) + " (truncated)"
	}
	return msg
}

// deleteImageFiles removes all matching image files from a directory and returns deleted filenames
// and whether any removal failed. For each pattern, it also probes alternate extensions
// (.jpg, .jpeg, .png) to catch cases where the saved format differs from the configured name.
// Patterns are trusted naming conventions. Files that do not exist are not counted as failures.
//
// A non-nil rec records each successful unlink on the fanart-removal ledger
// (#3175 S2c); a non-nil budget bounds the batch's total hashing and recording
// time, after which files are still deleted but not recorded.
func deleteImageFiles(ctx context.Context, rec *img.FanartRemovalRecorder, artistID, dir string, remover FileRemover, patterns []string, logger *slog.Logger, budget *img.RemovalBudget) (deleted []string, failed bool) {
	remove := func(p string) error {
		if rec != nil {
			return rec.RemoveFanartRecorded(ctx, dir, artistID, p, remover.Remove, budget)
		}
		return remover.Remove(p)
	}
	for _, pattern := range patterns {
		p := filepath.Join(dir, pattern)
		if err := remove(p); err == nil {
			logger.Info("deleted image file", slog.String("path", p))
			deleted = append(deleted, pattern)
		} else if !errors.Is(err, os.ErrNotExist) {
			failed = true
			logger.Warn("failed to delete image file",
				slog.String("path", p),
				slog.String("error", err.Error()))
		}
		// Also try alternate extensions in case format diverged from config.
		base := strings.TrimSuffix(pattern, filepath.Ext(pattern))
		for _, ext := range []string{".jpg", ".jpeg", ".png"} {
			if ext == filepath.Ext(pattern) {
				continue
			}
			alt := base + ext
			altPath := filepath.Join(dir, alt)
			if err := remove(altPath); err == nil {
				logger.Info("deleted image file (alt ext)", slog.String("path", altPath))
				deleted = append(deleted, alt)
			} else if !errors.Is(err, os.ErrNotExist) {
				failed = true
				logger.Warn("failed to delete image file (alt ext)",
					slog.String("path", altPath),
					slog.String("error", err.Error()))
			}
		}
	}
	return deleted, failed
}

// extractImageFetchParams reads the URL and type from an image fetch request.
// Supports both form-encoded (HTMX) and JSON payloads (API clients).
// Provider image types (hdlogo, widethumb, background) are normalized to their
// base types (logo, thumb, fanart) for filesystem naming.
// extractImageFetchParams returns the requested URL, normalized image type,
// and an optional fanart slot (#2281 QOL #48: per-slot fetch/replace). slot is
// nil when omitted, preserving the pre-#2281 append-next/overwrite-primary
// behavior in the caller.
func extractImageFetchParams(req *http.Request) (string, string, *int, error) {
	var rawURL, rawType string
	var slot *int
	if strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") {
		var body struct {
			URL  string `json:"url"`
			Type string `json:"type"`
			Slot *int   `json:"slot,omitempty"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return "", "", nil, fmt.Errorf("invalid request body: %w", err)
		}
		rawURL, rawType, slot = body.URL, body.Type, body.Slot
	} else {
		rawURL, rawType = req.FormValue("url"), req.FormValue("type")
		if slotStr := req.FormValue("slot"); slotStr != "" {
			// #2331 CR-3: a malformed slot must error, matching the JSON
			// branch's decode-failure behavior above. Silently dropping it
			// (falling back to slot=nil, i.e. the append/overwrite-primary
			// default) would let a typo'd slot ("1O") silently take the
			// wrong action instead of surfacing the mistake.
			n, err := strconv.Atoi(slotStr)
			if err != nil {
				return "", "", nil, fmt.Errorf("invalid slot: %w", err)
			}
			slot = &n
		}
	}
	return rawURL, normalizeImageType(rawType), slot, nil
}

// normalizeImageType maps provider-specific image types to the base types
// used by the filesystem naming system.
func normalizeImageType(t string) string {
	switch t {
	case "hdlogo":
		return "logo"
	case "widethumb":
		return "thumb"
	case "background":
		return "fanart"
	default:
		return t
	}
}

// degenerateTrimReason validates the output of img.TrimAlpha before it is
// allowed anywhere near backup/save, returning a non-empty reason string when
// the data is unusable (empty, or does not decode to a positive-dimension
// image), or "" when it is valid.
//
// TrimAlpha does not currently return empty bytes with a nil error (it
// re-encodes and returns the full original when no visible pixels are
// found), so this guard is defensive: it protects handleLogoTrim from ever
// touching disk with a degenerate result even if that invariant changes
// later (#2339).
func degenerateTrimReason(data []byte) string {
	if len(data) == 0 {
		return "empty trimmed image"
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		// Reason strings are server-log-only (the caller passes this to slog and
		// returns a static client message); keep it a descriptive phrase,
		// consistent with the other reasons here, rather than a raw error dump.
		return fmt.Sprintf("trimmed image did not decode: %v", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return fmt.Sprintf("invalid trimmed image dimensions (%dx%d)", cfg.Width, cfg.Height)
	}
	return ""
}

// handleLogoTrim trims the transparent border from an artist's existing logo.
// POST /api/v1/artists/{id}/images/logo/trim
func (r *Router) handleLogoTrim(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}
	if !r.gateImageWrite(w, req) {
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}
	if !r.requireImageDir(w, req, a) {
		return
	}

	patterns := r.getActiveNamingConfig(req.Context(), "logo")
	filePath, found := img.FindExistingImage(req.Context(), r.imageDir(a), patterns)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "logo not found"})
		return
	}

	// Read the logo under the REQUEST context, bounded at MaxDecodeBytes
	// (#2934; the bound itself is #2620, same defect class as #2618).
	//
	// Two properties, both load-bearing, and this one helper is where they are
	// jointly guaranteed:
	//
	// CANCELLATION. FindExistingImage above already honors req.Context(), so
	// the inline os.Open + io.ReadAll this replaces was the one step of the
	// handler a dead mount could wedge FOREVER -- with the request's own
	// cancellation unable to reach it, because Go cannot interrupt an in-flight
	// read(2) on a regular file. See readio.go for the goroutine-race mechanism
	// that returns control to the caller anyway.
	//
	// SIZE. The PATH is trusted -- it comes from FindExistingImage over naming
	// patterns -- but the file's CONTENTS are not sized by us: this is an
	// operator-supplied library directory, and an arbitrarily large file
	// sitting in one used to be read whole into memory right here, on a
	// REQUEST-reachable path. Go has no allocation-failure path, so an
	// over-budget allocation is a fatal runtime error rather than an error
	// value: under a container memory limit that is a SIGKILL and a restart
	// loop, not something this handler could recover from.
	//
	// The over-size boundary now lives in exactly one place. readFileBounded
	// reads ONE BYTE PAST MaxDecodeBytes and reports ErrImageTooLarge itself,
	// so the "exactly at the limit is fine, one byte over is not" comparison is
	// no longer restated here where it could drift. Getting that +1 wrong is
	// not a rounding error: without it an oversized file reads exactly
	// MaxDecodeBytes, the reader returns a clean EOF, and a TRUNCATED PREFIX
	// gets trimmed and SAVED OVER the original as though it were the whole
	// logo. The 413-vs-500 split below is preserved because ErrImageTooLarge is
	// a sentinel the caller can still distinguish from a genuine I/O fault.
	data, readErr := img.ReadImageFileBounded(req.Context(), filePath)
	if readErr != nil {
		if errors.Is(readErr, img.ErrImageTooLarge) {
			r.logger.Error("logo exceeds the decode bound; trim aborted before any read of the full file",
				slog.String("artist_id", artistID),
				slog.String("path", filePath),
				slog.Int64("max_bytes", img.MaxDecodeBytes),
				slog.String("error", readErr.Error()))
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "logo exceeds 25MB limit; not trimmed"})
			return
		}
		r.logger.Error("reading logo for trim",
			slog.String("artist_id", artistID),
			slog.String("path", filePath),
			slog.String("error", readErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read logo"})
		return
	}

	trimmed, _, err := img.TrimAlpha(bytes.NewReader(data), 10)
	if err != nil {
		r.logger.Error("trimming logo alpha", "artist_id", artistID, "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to trim logo"})
		return
	}

	// Degeneracy guard (#2339): TrimAlpha does not currently return empty
	// bytes with a nil error (it re-encodes and returns the full original
	// when no visible pixels are found), but this is a cheap defensive check
	// against that class of bug: reject a trim result that is empty or does
	// not decode to a valid positive-dimension image BEFORE touching backup
	// or save, so the canonical original is never disturbed by a degenerate
	// result. No success-implying HX-Trigger is set on this path.
	if reason := degenerateTrimReason(trimmed); reason != "" {
		r.logger.Error("logo trim produced a degenerate result; aborting before backup/save",
			slog.String("artist_id", artistID), slog.String("reason", reason))
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "logo trim produced no usable image; original kept"})
		return
	}

	// Preserve existing provenance metadata if present, updating the rule and timestamp.
	var trimMeta *img.ExifMeta
	if existing, readErr := img.ReadProvenance(filePath); readErr == nil && existing != nil {
		trimMeta = existing
		trimMeta.Rule = "logo_trim_api"
	} else {
		trimMeta = &img.ExifMeta{Rule: "logo_trim_api"}
	}
	trimMeta.Fetched = time.Now().UTC()
	trimMeta.Mode = "user"
	trimMeta.DHash = "" // Force recomputation from the trimmed image data.

	// Non-destructive: preserve the pre-trim original (#1837). On a backup
	// failure (transient stat error or write error) ABORT the trim with 500 and
	// do NOT call Save, so the original logo is never destroyed without a
	// recoverable backup.
	if bErr := img.BackupSingleSlot(req.Context(), r.imageDir(a), "logo", patterns); bErr != nil {
		r.logger.Error("backing up logo before trim; aborting",
			slog.String("artist_id", artistID), slog.String("error", bErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to preserve pre-trim original; trim aborted"})
		return
	}

	_, useSymlinks := r.getActiveNamingAndSymlinks(req.Context(), "logo")
	res := r.saveSingleSlotWithRollback(r.imageDir(a), "logo", patterns, useSymlinks, trimMeta, trimmed)
	if res.SaveErr != nil {
		if res.RestoreErr != nil {
			// Worst case: the save failed AND the automatic rollback also
			// failed. Neither the trim nor the original landed cleanly, so
			// this must never be silent (#2339).
			r.logger.Error("saving trimmed logo failed and automatic restore also failed; manual recovery may be needed",
				slog.String("artist_id", artistID),
				slog.String("save_error", res.SaveErr.Error()),
				slog.String("restore_error", res.RestoreErr.Error()))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save trimmed logo and automatic recovery also failed; manual recovery may be needed"})
			return
		}
		r.logger.Error("saving trimmed logo failed; original restored",
			slog.String("artist_id", artistID), slog.String("error", res.SaveErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to save trimmed logo; original restored"})
		return
	}
	r.enforceCacheLimitIfNeeded(req.Context(), a)

	r.updateArtistImageFlag(req.Context(), a, "logo")
	if r.eventBus != nil {
		r.eventBus.Publish(event.Event{
			Type: event.ArtistUpdated,
			Data: map[string]any{"artist_id": a.ID},
		})
	}
	r.InvalidateHealthCache()

	syncCtx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
	defer cancel()
	warnings := r.publisher.SyncImageToPlatforms(syncCtx, a, "logo")

	if isHTMXRequest(req) {
		setSyncWarningTrigger(w, warnings)
		w.Header().Set("HX-Refresh", "true")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"sync_warnings": warnings,
	})
}

// handleImageRevert restores the most recent pre-edit original for a single-slot
// kind (thumb/logo/banner) from the peer-inert backup in the .sw-backup subdir,
// or drops the newest derived fanart slot for the multi-slot fanart kind. It is a
// write, so it goes through the conflict gate. #1837.
// POST /api/v1/artists/{id}/images/{type}/revert
func (r *Router) handleImageRevert(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}
	// Destructive (drops the newest fanart slot or rebuilds over the canonical):
	// fail CLOSED if the gate cannot be evaluated.
	if !r.gateImageWriteStrict(w, req) {
		return
	}

	imageType := req.PathValue("type")
	if !validImageTypes[imageType] {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid image type"})
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}
	if !r.requireImageDir(w, req, a) {
		return
	}
	dir := r.imageDir(a)

	if imageType == "fanart" {
		// Multi-slot: revert == drop the newest derived slot (highest index),
		// leaving the original slot 0 intact. 404 when only the original exists.
		primary := r.getActiveFanartPrimary(req.Context())
		paths, discErr := img.DiscoverFanart(req.Context(), dir, primary)
		if discErr != nil {
			r.logger.Error("discovering fanart for revert", slog.String("artist_id", artistID), slog.String("error", discErr.Error()))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read fanart directory"})
			return
		}
		if len(paths) < 2 {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no derived fanart slot to revert"})
			return
		}
		newest := paths[len(paths)-1]

		// #2712: mark the operator's delete intent BEFORE the unlink, so a push
		// that was already in flight when this request arrived declines to
		// restore the slot being dropped. Revert is the operator asking for this
		// file to be gone, exactly as the four delete handlers are, and it was
		// the one operator-triggered unlink in this package that recorded
		// nothing (#3015).
		//
		// The marker is keyed by (dir, "fanart") with NO slot component. It has
		// to be: dropping the newest slot leaves the survivors contiguous here,
		// but updateArtistFanartCount and the next renumber make a slot index an
		// unstable identity for whatever file an in-flight push is verifying
		// (see MarkDeleteIntent for the worked case).
		//
		// It does NOT self-suppress this handler's own push. revertSideEffects
		// -> SyncAllFanartToPlatforms runs strictly after this line and stamps
		// its snapAt at ITS function entry, so that snapAt is later than this
		// marker and DeleteIntentAfter's "recorded at or after snapAt" test is
		// false for it. TestHandleImageRevert_OwnPushIsNotSelfSuppressed pins
		// that ordering rather than leaving it to this comment.
		img.MarkDeleteIntent(dir, imageType)
		defer r.invalidateBackdropSources(a.ID) // a failed drop may still have changed the folder

		if rmErr := r.fanartRemovals.RemoveFanartRecorded(req.Context(), dir, a.ID, newest, r.fileRemover.Remove, nil); rmErr != nil {
			r.logger.Error("dropping derived fanart slot", slog.String("artist_id", artistID), slog.String("path", newest), slog.String("error", rmErr.Error()))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to revert fanart"})
			return
		}
		r.updateArtistFanartCount(req.Context(), a)
		warnings := r.revertSideEffects(req.Context(), a, imageType)
		writeJSON(w, http.StatusOK, map[string]any{"status": "reverted", "type": imageType, "count": a.FanartCount, "sync_warnings": warnings})
		return
	}

	// Single-slot: restore the original from its one-deep backup. RestoreSingleSlot
	// routes the backup bytes through img.Save so ALL configured names + symlinks
	// are rebuilt and the post-edit format (e.g. a jpg written over a png crop)
	// is cleaned up. The backup is keyed by image TYPE, so a format-changing edit
	// is still revertible (#1837).
	naming, useSymlinks := r.getActiveNamingAndSymlinks(req.Context(), imageType)
	if restoreErr := img.RestoreSingleSlot(dir, imageType, naming, useSymlinks, nil, r.logger); restoreErr != nil {
		if os.IsNotExist(restoreErr) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no backup to revert"})
			return
		}
		r.logger.Error("reverting single-slot image", slog.String("artist_id", artistID), slog.String("type", imageType), slog.String("error", restoreErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to revert image"})
		return
	}
	// DB bookkeeping (exists flag, low-res, placeholder) is intentionally
	// best-effort on the revert path: setArtistImageFlag logs any Update failure
	// at Warn and the on-disk file is already the source of truth, so a stale
	// flag self-heals on the next scan. This matches every other image write
	// path; we do not fail the revert on a DB hiccup (#1837, F7).
	r.updateArtistImageFlag(req.Context(), a, imageType)
	warnings := r.revertSideEffects(req.Context(), a, imageType)
	writeJSON(w, http.StatusOK, map[string]any{"status": "reverted", "type": imageType, "sync_warnings": warnings})
}

// revertSideEffects performs the post-write bookkeeping shared by both revert
// branches: cache eviction, event publish, health invalidation, rule re-eval,
// and platform sync of the now-canonical image. It RETURNS the platform-sync
// warnings so both revert responses can surface them under "sync_warnings",
// matching every other write path (#1837).
func (r *Router) revertSideEffects(ctx context.Context, a *artist.Artist, imageType string) []string {
	r.enforceCacheLimitIfNeeded(ctx, a)
	if r.eventBus != nil {
		r.eventBus.Publish(event.Event{Type: event.ArtistUpdated, Data: map[string]any{"artist_id": a.ID}})
	}
	r.InvalidateHealthCache()
	r.runRulesAfterRefresh(ctx, a)
	syncCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if imageType == "fanart" {
		return r.publisher.SyncAllFanartToPlatforms(syncCtx, a)
	}
	return r.publisher.SyncImageToPlatforms(syncCtx, a, imageType)
}

// ensureHTTPS rewrites an http:// URL to https:// for CSP compatibility.
// URLs already using https://, data: URIs, and any other scheme are returned
// unchanged. Only the scheme prefix is replaced; path, host, and query are
// preserved exactly.
func ensureHTTPS(u string) string {
	if strings.HasPrefix(u, "http://") {
		return "https://" + u[len("http://"):]
	}
	return u
}

// imageTypeLabel returns a human-readable label for an image type.
func imageTypeLabel(imageType string) string {
	switch imageType {
	case "thumb":
		return "Thumbnail"
	case "fanart":
		return "Fanart"
	case "logo":
		return "Logo"
	case "banner":
		return "Banner"
	default:
		return imageType
	}
}

// getActiveFanartPrimary returns the primary fanart filename from the active
// platform profile.
func (r *Router) getActiveFanartPrimary(ctx context.Context) string {
	if r.platformService == nil {
		// #3175 S2c fix F5: an unwired platform service used to nil-panic.
		return img.PrimaryFileName(img.DefaultFileNames, "fanart")
	}
	profile, err := r.platformService.GetActive(ctx)
	if err != nil || profile == nil {
		return img.PrimaryFileName(img.DefaultFileNames, "fanart")
	}
	name := profile.ImageNaming.PrimaryName("fanart")
	if name == "" {
		return img.PrimaryFileName(img.DefaultFileNames, "fanart")
	}
	return name
}

// fanartNamesStrict returns EVERY fanart filename that could name this
// artist's fanart, in preference order, and surfaces a profile lookup failure
// instead of papering over it.
//
// getActiveFanartPrimary substitutes the built-in defaults when GetActive
// errors, which is fine for the read-only callers that only need a name to
// display or to write a new file under. It is not fine for enumeration. An
// enumeration's count is a positive claim about what exists, and a guessed
// convention that misses produces a confident zero against a directory full of
// artwork. Refusing is the only safe answer to "we could not determine the
// naming convention" (#2635).
func (r *Router) fanartNamesStrict(ctx context.Context) ([]string, error) {
	profile, err := r.platformService.GetActive(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolving active platform profile: %w", err)
	}
	var configured []string
	if profile != nil {
		configured = profile.ImageNaming.NamesForType("fanart")
	}
	// The profile-names-UNION-defaults resolution (profile first, case-insensitive
	// dedup, empty-result-is-an-error) is shared with the rule engine via
	// img.ResolveFanartNames so the two never disagree about one directory; the
	// active-profile lookup and its error propagation stay here because they are
	// platform-coupled.
	return img.ResolveFanartNames(configured)
}

// isKodiNumbering returns true if the active platform profile uses Kodi-style
// fanart numbering (fanart1.jpg, fanart2.jpg) instead of the Emby/Jellyfin
// convention (backdrop2.jpg, backdrop3.jpg).
func (r *Router) isKodiNumbering(ctx context.Context) bool {
	profile, err := r.platformService.GetActive(ctx)
	if err != nil || profile == nil {
		return false
	}
	return strings.EqualFold(profile.ID, "kodi")
}

// processAndAppendFanart processes image data and saves it as the next
// numbered fanart file. Returns the saved filenames.
// meta is optional EXIF provenance metadata to embed in the saved image.
// scope carries the #2565 cross-artist collision check; it may be nil, which
// disables the check (fail-open) without affecting the write.
func (r *Router) processAndAppendFanart(ctx context.Context, scope *imageWriteScope, dir string, data []byte, meta *img.ExifMeta) ([]string, error) {
	converted, _, err := img.ConvertFormat(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("converting format: %w", err)
	}

	// #2565 NOTIFY-ONLY: decide the cross-artist collision verdict HERE, while the
	// converted bytes are in hand, but HOLD it. It is announced further down, only
	// once img.Save has confirmed the file exists -- see notifyCollision for why
	// the ordering is load-bearing.
	collisionResult := scope.collisionVerdict(ctx, converted)

	primary := r.getActiveFanartPrimary(ctx)
	kodi := r.isKodiNumbering(ctx)
	maxIdx, err := img.MaxFanartIndex(ctx, dir, primary)
	if err != nil {
		return nil, fmt.Errorf("scanning fanart: %w", err)
	}
	nextIndex := img.NextFanartIndex(maxIdx, kodi)
	nextName := img.FanartFilename(primary, nextIndex, kodi)

	// Register expected write paths so the filesystem watcher can
	// distinguish Stillwater's own writes from external ones.
	if r.expectedWrites != nil {
		expectedPaths := img.ExpectedPaths(dir, []string{nextName})
		r.expectedWrites.AddAll(expectedPaths)
		defer r.expectedWrites.RemoveAll(expectedPaths)
	}

	saved, err := img.Save(dir, "fanart", converted, []string{nextName}, false, meta, r.logger)
	if err != nil {
		return nil, fmt.Errorf("saving: %w", err)
	}
	if len(saved) == 0 {
		// Save reported success but produced no file. Treat this as a failed write
		// rather than a silent success: the collision notification below must never
		// fire for artwork that is not on disk.
		return nil, fmt.Errorf("saving: produced no files in %s", dir)
	}

	// The save is confirmed (no error, at least one file written), so the image the
	// collision was detected on genuinely exists. Only now is it correct to raise
	// the notification, whose durable half carries a back-out auto-fix. The append
	// itself was never blocked -- this runs after the write, not instead of it.
	scope.notifyCollision(ctx, collisionResult)

	return saved, nil
}

// updateArtistFanartCount discovers fanart files and updates both the exists
// flag and count on the artist record.
func (r *Router) updateArtistFanartCount(ctx context.Context, a *artist.Artist) {
	names, namesErr := r.fanartNamesStrict(ctx)
	if namesErr != nil {
		r.logger.Error("resolving fanart naming convention for count update; skipping DB update",
			slog.String("artist_id", a.ID),
			slog.String("error", namesErr.Error()))
		return
	}
	_, existing, discoverErr := img.ResolveFanart(ctx, r.imageDir(a), names)
	if discoverErr != nil {
		r.logger.Warn("discovering fanart for count update; skipping DB update",
			slog.String("artist_id", a.ID),
			slog.String("error", discoverErr.Error()))
		return
	}
	count := len(existing)

	// Compute the new values into locals and publish them to the artist only
	// once the DB has accepted them. Callers of this function go on to serve
	// a.FanartCount in their response body, so mutating the struct before the
	// Update made a REJECTED write observable to the API as though it had
	// succeeded -- the client saw a count the database refused (#2635).
	lowRes := false
	if count > 0 {
		if f, err := os.Open(existing[0]); err == nil {
			w, h, dimErr := img.GetDimensions(f)
			_ = f.Close()
			if dimErr != nil {
				r.logger.Warn("reading fanart dimensions",
					slog.String("artist_id", a.ID),
					slog.String("path", existing[0]),
					slog.String("error", dimErr.Error()))
			}
			lowRes = img.IsLowResolution(w, h, "fanart")
		} else {
			r.logger.Warn("opening primary fanart for dimension check",
				slog.String("artist_id", a.ID),
				slog.String("path", existing[0]),
				slog.String("error", err.Error()))
		}
	}

	// Update reads the fields off the struct, so they have to be set before the
	// call and restored if it fails.
	priorExists, priorCount, priorLowRes := a.FanartExists, a.FanartCount, a.FanartLowRes
	a.FanartExists = count > 0
	a.FanartCount = count
	a.FanartLowRes = lowRes

	if err := r.artistService.Update(artist.ContextWithProducer(ctx, artist.ProducerFilesystem), a); err != nil {
		a.FanartExists, a.FanartCount, a.FanartLowRes = priorExists, priorCount, priorLowRes
		r.logger.Warn("updating fanart count",
			slog.String("artist_id", a.ID),
			slog.String("error", err.Error()))
	}
}

// handleFanartList returns metadata for all fanart images of an artist.
// GET /api/v1/artists/{id}/images/fanart/list
func (r *Router) handleFanartList(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}

	primary := r.getActiveFanartPrimary(req.Context())
	paths, discoverErr := img.DiscoverFanart(req.Context(), r.imageDir(a), primary)
	if discoverErr != nil {
		r.logger.Error("discovering fanart for gallery",
			slog.String("artist_id", artistID),
			slog.String("error", discoverErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read fanart directory"})
		return
	}

	items := make([]templates.FanartGalleryItem, 0, len(paths))
	for i, p := range paths {
		item := templates.FanartGalleryItem{Index: i, Filename: filepath.Base(p)}
		if stat, statErr := os.Stat(p); statErr == nil {
			item.Size = stat.Size()
		} else {
			r.logger.Warn("stat fanart for gallery",
				slog.String("artist_id", artistID),
				slog.String("path", p),
				slog.String("error", statErr.Error()))
		}
		if f, openErr := os.Open(p); openErr == nil { //nolint:gosec // path from discovery
			w, h, dimErr := img.GetDimensions(f)
			_ = f.Close()
			if dimErr != nil {
				r.logger.Warn("reading fanart dimensions for gallery",
					slog.String("artist_id", artistID),
					slog.String("path", p),
					slog.String("error", dimErr.Error()))
			}
			item.Width = w
			item.Height = h
		} else {
			r.logger.Warn("opening fanart for gallery",
				slog.String("artist_id", artistID),
				slog.String("path", p),
				slog.String("error", openErr.Error()))
		}
		items = append(items, item)
	}

	if isHTMXRequest(req) {
		if req.URL.Query().Get("management") == "true" {
			renderTempl(w, req, templates.FanartManagementGallery(artistID, items))
		} else {
			renderTempl(w, req, templates.FanartGallery(artistID, items, r.getActiveProfileName(req.Context())))
		}
		return
	}

	writeJSON(w, http.StatusOK, items)
}

// handleServeFanartByIndex serves a specific fanart image by 0-based index.
// GET /api/v1/artists/{id}/images/fanart/{index}/file
func (r *Router) handleServeFanartByIndex(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}

	indexStr := req.PathValue("index")
	index, err := strconv.Atoi(indexStr)
	if err != nil || index < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid index"})
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}

	primary := r.getActiveFanartPrimary(req.Context())
	paths, discoverErr := img.DiscoverFanart(req.Context(), r.imageDir(a), primary)
	if discoverErr != nil {
		r.logger.Error("discovering fanart for serve",
			slog.String("artist_id", artistID),
			slog.String("error", discoverErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read fanart directory"})
		return
	}
	if index >= len(paths) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "fanart index out of range"})
		return
	}

	// Prevent conditional 304 responses for fanart-by-index URLs.
	// After a reorder, os.Rename preserves mtime, so a promoted image
	// may have an older mtime than what the browser cached for this
	// index, causing http.ServeFile to return a stale 304. Stripping
	// the conditional headers forces ServeFile to always send content;
	// no-store prevents the browser from caching the response.
	req.Header.Del("If-Modified-Since")
	req.Header.Del("If-None-Match")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, req, paths[index])
}

// handleFanartBatchDelete deletes selected fanart by indices and re-numbers
// remaining files to close gaps.
// DELETE /api/v1/artists/{id}/images/fanart/batch
func (r *Router) handleFanartBatchDelete(w http.ResponseWriter, req *http.Request) {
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
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}
	if !r.requireImageDir(w, req, a) {
		return
	}

	var body struct {
		Indices []int `json:"indices"`
	}
	if !DecodeJSON(w, req, &body) {
		return
	}
	if len(body.Indices) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no indices specified"})
		return
	}

	primary := r.getActiveFanartPrimary(req.Context())
	kodi := r.isKodiNumbering(req.Context())
	paths, discoverErr := img.DiscoverFanart(req.Context(), r.imageDir(a), primary)
	if discoverErr != nil {
		r.logger.Error("discovering fanart for batch delete",
			slog.String("artist_id", artistID),
			slog.String("error", discoverErr.Error()))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to read fanart directory"})
		return
	}

	// Build set of indices to delete
	deleteSet := make(map[int]bool, len(body.Indices))
	for _, idx := range body.Indices {
		if idx >= 0 && idx < len(paths) {
			deleteSet[idx] = true
		}
	}

	// #2712: mark the operator's delete intent before the first unlink. The key
	// is (dir, type) with no slot component precisely because this handler
	// renumbers survivors afterwards -- see MarkDeleteIntent's doc comment for
	// why a per-slot marker would let the repair resurrect a deleted backdrop
	// under a shifted filename.
	img.MarkDeleteIntent(r.imageDir(a), "fanart")
	defer r.invalidateBackdropSources(a.ID) // a partial delete still changed the folder

	// Delete the selected files
	var deleted []string
	var removeFailed bool
	// ONE shared recording budget for the whole batch (#3175 S2c fix F3).
	recBudget := r.newRemovalBudget()
	for idx := range deleteSet {
		if err := r.fanartRemovals.RemoveFanartRecorded(req.Context(), r.imageDir(a), a.ID, paths[idx], r.fileRemover.Remove, recBudget); err == nil {
			deleted = append(deleted, filepath.Base(paths[idx]))
			r.logger.Info("deleted fanart",
				slog.String("artist_id", artistID),
				slog.String("file", paths[idx]))
		} else {
			removeFailed = true
			r.logger.Warn("failed to delete fanart",
				slog.String("artist_id", artistID),
				slog.String("path", paths[idx]),
				slog.String("error", err.Error()))
		}
	}

	// Collect surviving files in order
	var survivors []string
	for i, p := range paths {
		if !deleteSet[i] {
			survivors = append(survivors, p)
		}
	}

	// Re-number survivors sequentially. Skip when some deletes failed --
	// renaming survivors while un-deleted files still occupy their original
	// names risks overwriting data.
	var renumberWarning bool
	if removeFailed {
		renumberWarning = true
		r.logger.Warn("skipping fanart renumber due to failed deletes",
			slog.String("artist_id", artistID))
	} else if renumberErr := func() error {
		// See handlers_backdrop.go: the stored zero is undone by the caller's
		// own stale struct unless both are cleared (#2713).
		artist.ClearGeometryFields(a, "fanart")
		return img.RenumberFanart(req.Context(), r.artistService, a.ID, r.imageDir(a), primary, survivors, kodi)
	}(); renumberErr != nil {
		renumberWarning = true
		r.logger.Warn("renumbering fanart after batch delete",
			slog.String("artist_id", artistID),
			slog.String("error", renumberErr.Error()))
	}

	r.updateArtistFanartCount(req.Context(), a)
	if r.eventBus != nil {
		r.eventBus.Publish(event.Event{
			Type: event.ArtistUpdated,
			Data: map[string]any{"artist_id": a.ID},
		})
	}
	r.InvalidateHealthCache()

	// Only sync to platforms if renumbering succeeded -- pushing misindexed
	// fanart would corrupt platform galleries too.
	var syncWarnings []string
	if !renumberWarning {
		syncCtx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
		defer cancel()
		syncWarnings = r.publisher.SyncAllFanartToPlatforms(syncCtx, a)
	}

	warnings := make([]string, 0)
	if removeFailed {
		warnings = append(warnings, "some fanart files could not be deleted from disk")
	}
	if renumberWarning {
		warnings = append(warnings, "fanart files could not be renumbered; gallery order may be incorrect, platform sync skipped")
	}
	warnings = append(warnings, syncWarnings...)

	if isHTMXRequest(req) {
		setSyncWarningTrigger(w, warnings)
		w.Header().Set("HX-Refresh", "true")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "deleted",
		"deleted":       deleted,
		"count":         a.FanartCount,
		"sync_warnings": warnings,
	})
}

// handleFanartBatchFetch downloads multiple URLs and saves them as additional fanart.
// POST /api/v1/artists/{id}/images/fanart/fetch-batch
func (r *Router) handleFanartBatchFetch(w http.ResponseWriter, req *http.Request) {
	artistID, ok := RequirePathParam(w, req, "id")
	if !ok {
		return
	}
	if !r.gateImageWrite(w, req) {
		return
	}

	a, err := r.artistService.GetByID(req.Context(), artistID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "artist not found"})
		return
	}
	if !r.requireImageDir(w, req, a) {
		return
	}

	var body struct {
		URLs []string `json:"urls"`
	}
	if !DecodeJSON(w, req, &body) {
		return
	}
	if len(body.URLs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no urls specified"})
		return
	}

	// Deduplicate URLs before checking the limit so that duplicate-heavy
	// payloads are not rejected unnecessarily.
	seen := make(map[string]bool, len(body.URLs))
	var unique []string
	for _, u := range body.URLs {
		if !seen[u] {
			seen[u] = true
			unique = append(unique, u)
		}
	}
	body.URLs = unique

	const maxBatchURLs = 20
	if len(body.URLs) > maxBatchURLs {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("too many urls (max %d)", maxBatchURLs)})
		return
	}

	// #2565: ONE collision scope for the whole batch. The identity index it builds
	// lazily is a WHOLE-LIBRARY scan, and this loop pushes up to maxBatchURLs
	// images through it -- creating a scope per image would repeat that scan for
	// every URL. Hoisting it here is what makes the once-per-scope contract
	// (design-2540.md section 4) hold on the batch path.
	collisionScope := r.newImageWriteScope(a)
	defer r.invalidateBackdropSources(a.ID) // any image of the batch may have landed

	var allSaved []string
	var errMsgs []string
	for _, u := range body.URLs {
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			errMsgs = append(errMsgs, fmt.Sprintf("invalid url: %s", u))
			continue
		}
		if isPrivateURL(req.Context(), u) {
			errMsgs = append(errMsgs, fmt.Sprintf("private/reserved address: %s", u))
			continue
		}
		data, fetchErr := r.fetchImageFromURL(req.Context(), u)
		if fetchErr != nil {
			r.logger.Warn("fetching fanart image", "url", u, "error", fetchErr)
			errMsgs = append(errMsgs, fmt.Sprintf("fetch failed: %s", u))
			continue
		}
		batchMeta := &img.ExifMeta{Source: artist.ImageSourceUser, Fetched: time.Now().UTC(), URL: u, Mode: "user"}
		saved, saveErr := r.processAndAppendFanart(req.Context(), collisionScope, r.imageDir(a), data, batchMeta)
		if saveErr != nil {
			r.logger.Error("saving fanart image", "url", u, "error", saveErr)
			errMsgs = append(errMsgs, fmt.Sprintf("save failed: %s", u))
			continue
		}
		allSaved = append(allSaved, saved...)
	}

	if len(allSaved) > 0 {
		r.enforceCacheLimitIfNeeded(req.Context(), a)
	}
	r.updateArtistFanartCount(req.Context(), a)
	if r.eventBus != nil {
		r.eventBus.Publish(event.Event{
			Type: event.ArtistUpdated,
			Data: map[string]any{"artist_id": a.ID},
		})
	}
	r.InvalidateHealthCache()

	// Sync all fanart to connected platforms (synchronous with timeout).
	var syncWarnings []string
	if len(allSaved) > 0 {
		syncCtx, cancel := context.WithTimeout(req.Context(), 30*time.Second)
		defer cancel()
		syncWarnings = r.publisher.SyncAllFanartToPlatforms(syncCtx, a)
	}

	if isHTMXRequest(req) {
		setSyncWarningTrigger(w, syncWarnings)
		w.Header().Set("HX-Refresh", "true")
		w.WriteHeader(http.StatusNoContent)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":        "ok",
		"saved":         allSaved,
		"errors":        errMsgs,
		"count":         a.FanartCount,
		"sync_warnings": syncWarnings,
	})
}

// handleRandomBackdrop serves a random artist fanart file for the ambient
// backdrop feature. It queries all artists with exists_flag=1 in random order,
// serves the first one whose file is actually present on disk, and clears the
// flag for every stale entry it encounters along the way. This self-heals the
// DB so that exists_flag=1 stays accurate without a separate cleanup pass.
// GET /api/v1/images/random-backdrop
//
//nolint:gocognit // Each failure path (query, scan, rows iteration, lookup, stat, flag clear) needs its own request-canceled check so a hung-up client is not logged as a fault; extracting them would hide the per-path ordering.
func (r *Router) handleRandomBackdrop(w http.ResponseWriter, req *http.Request) {
	// Resolve naming patterns before opening the rows cursor. Drain the cursor
	// into a slice before doing per-artist lookups so that the single-connection
	// pool is never held by two concurrent queries.
	patterns := r.getActiveNamingConfig(req.Context(), "fanart")

	rows, err := r.db.QueryContext(req.Context(),
		`SELECT artist_id FROM artist_images
		 WHERE image_type = 'fanart' AND slot_index = 0 AND exists_flag = 1
		 ORDER BY RANDOM()`)
	if err != nil {
		// A client that hung up is not a server error (see the loop below).
		// database/sql also closes the Rows when the request context ends
		// after this call returns, so rows.Scan and rows.Err() below can
		// surface the cancellation too and carry the same check.
		if req.Context().Err() != nil {
			return
		}
		r.logger.Error("random backdrop query failed", slog.String("error", err.Error()))
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	defer func() {
		if err := rows.Close(); err != nil {
			r.logger.Warn("random backdrop rows close failed", slog.String("error", err.Error()))
		}
	}()

	var artistIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			if req.Context().Err() != nil {
				return
			}
			r.logger.Error("random backdrop scan failed", slog.String("error", err.Error()))
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
		artistIDs = append(artistIDs, id)
	}
	if err := rows.Err(); err != nil {
		if req.Context().Err() != nil {
			return
		}
		r.logger.Error("random backdrop iteration failed", slog.String("error", err.Error()))
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	for _, artistID := range artistIDs {
		a, err := r.artistService.GetByID(req.Context(), artistID)
		if err != nil {
			// A canceled request (tab closed, request aborted) is a normal
			// event, not a server fault: stop walking the pool instead of
			// logging one warning per remaining artist. The request context
			// is checked rather than the error type so that any error the
			// cancellation produces is treated the same way. The query,
			// scan and iteration paths return on the same check, the flag-clear
			// path breaks on it, and the stat path skips its Warn on it.
			if req.Context().Err() != nil {
				break
			}
			r.logger.Warn("random backdrop artist lookup failed",
				slog.String("artist_id", artistID),
				slog.String("error", err.Error()))
			continue
		}

		dir := r.imageDir(a)
		if dir == "" {
			continue
		}

		// Directory-verifying strict variant: only clear the exists_flag when
		// dir was confirmed to exist AND every probe inside it returned
		// ENOENT. A transient stat error, or dir itself being missing (e.g.
		// an unmounted library share mid-rotation), must skip this artist
		// without touching the flag -- see #1161 for the stat-error guard
		// and #2686 for the missing-directory extension.
		filePath, found, statErr := img.FindExistingImageStrictVerifyDir(req.Context(), dir, patterns)
		if statErr != nil {
			// A canceled request is not a filesystem fault. After a cancel the
			// next lookup fails and ends the loop. This cancel case is not
			// exercised by a test (no seam lands a cancel inside the stat).
			if req.Context().Err() == nil {
				r.logger.Warn("random backdrop: stat error probing artist dir; preserving exists_flag",
					slog.String("artist_id", a.ID),
					slog.String("error", statErr.Error()))
			}
			continue
		}
		if !found {
			// The primary probe misses a numbered-only folder (backdrop2.jpg..)
			// that the maintenance passes count as valid fanart. Resolve it with
			// their rule and serve slot 0 rather than clearing (#3456). An error
			// means "could not look": preserve the flag and move on.
			fbPath, fbFound, fbErr := resolveFirstFanart(req.Context(), dir)
			if fbErr != nil {
				if req.Context().Err() == nil {
					r.logger.Warn("random backdrop: cannot resolve fanart in artist dir; preserving exists_flag",
						slog.String("artist_id", a.ID),
						slog.String("error", fbErr.Error()))
				}
				continue
			}
			if fbFound {
				filePath, found = fbPath, true
			}
		}
		if !found {
			// File is genuinely gone despite exists_flag=1; clear the stale flag and keep looking.
			if err := r.artistService.ClearImageFlag(req.Context(), a.ID, "fanart", 0); err != nil {
				if req.Context().Err() != nil {
					break
				}
				r.logger.Warn("failed to clear stale backdrop flag",
					slog.String("artist_id", a.ID),
					slog.String("error", err.Error()))
			} else {
				r.logger.Info("cleared stale backdrop flag", slog.String("artist_id", a.ID))
			}
			continue
		}

		// no-store: the backing file changes on each call, so the browser
		// must not cache the response at all. http.ServeContent with a zero
		// modtime suppresses ETag and Last-Modified so no conditional
		// request can produce a stale 304.
		f, err := os.Open(filePath) //nolint:gosec // path from img.FindExistingImage, not user input
		if err != nil {
			r.logger.Warn("random backdrop open failed",
				slog.String("artist_id", a.ID),
				slog.String("path", filePath),
				slog.String("error", err.Error()))
			continue
		}
		w.Header().Set("Cache-Control", "no-store")
		http.ServeContent(w, req, filepath.Base(filePath), time.Time{}, f)
		if err := f.Close(); err != nil {
			r.logger.Warn("random backdrop file close failed",
				slog.String("artist_id", a.ID),
				slog.String("path", filePath),
				slog.String("error", err.Error()))
		}
		return
	}

	// No valid fanart found (pool empty or all entries were stale).
	http.NotFound(w, req)
}

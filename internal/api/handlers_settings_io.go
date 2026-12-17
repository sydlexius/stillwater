package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/sydlexius/stillwater/internal/api/middleware"
	"github.com/sydlexius/stillwater/internal/settingsio"
)

const maxImportSize = 10 << 20 // 10 MB

func (r *Router) handleSettingsExport(w http.ResponseWriter, req *http.Request) {
	if r.settingsIOService == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "settings export not available"})
		return
	}

	// Read passphrase from POST body (form-encoded or JSON)
	var passphrase string
	ct := req.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		var body struct {
			Passphrase string `json:"passphrase"`
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request body"})
			return
		}
		passphrase = body.Passphrase
	} else {
		if err := req.ParseForm(); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid form data"})
			return
		}
		passphrase = req.FormValue("passphrase")
	}

	if passphrase == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "passphrase is required"})
		return
	}

	envelope, err := r.settingsIOService.Export(req.Context(), passphrase)
	if err != nil {
		r.logger.Error("settings export failed", "error", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "export failed"})
		return
	}

	filename := fmt.Sprintf("stillwater-settings-%s.json", time.Now().UTC().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	// Headers are already flushed at this point so we cannot change the status,
	// but a mid-stream encode failure leaves the client with a truncated file
	// and silent 200. Log it so operators can correlate broken downloads.
	if err := json.NewEncoder(w).Encode(envelope); err != nil {
		r.logger.Error("settings export encode failed", "error", err)
	}
}

// parseSettingsImportRequest extracts the envelope, passphrase, and
// admin-fallback opt-in (#1283) from a JSON or multipart import request. A
// non-empty msg means the request was rejected with the returned status.
func parseSettingsImportRequest(req *http.Request) (envelope settingsio.Envelope, passphrase string, adminFallbackTokens bool, status int, msg string) {
	if strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") {
		// Direct JSON body with passphrase field
		body, err := io.ReadAll(io.LimitReader(req.Body, maxImportSize+1))
		if err != nil {
			return envelope, "", false, http.StatusBadRequest, "reading request body"
		}
		if len(body) > maxImportSize {
			return envelope, "", false, http.StatusRequestEntityTooLarge, "file exceeds 10MB limit"
		}

		// Expect {"passphrase": "...", "envelope": {...}}
		var payload struct {
			Passphrase          string              `json:"passphrase"`
			Envelope            settingsio.Envelope `json:"envelope"`
			AdminFallbackTokens bool                `json:"admin_fallback_tokens"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return envelope, "", false, http.StatusBadRequest, "invalid JSON"
		}
		return payload.Envelope, payload.Passphrase, payload.AdminFallbackTokens, 0, ""
	}

	// Multipart form upload
	if err := req.ParseMultipartForm(maxImportSize); err != nil {
		return envelope, "", false, http.StatusBadRequest, "request too large or invalid multipart form"
	}

	passphrase = req.FormValue("passphrase")
	// HTML checkboxes submit "on" when checked; accept the common
	// truthy variants so a JSON-style form value (some HTMX form
	// helpers emit "true") is interpreted the same way.
	switch req.FormValue("admin_fallback_tokens") {
	case "1", "true", "on":
		adminFallbackTokens = true
	}

	file, _, err := req.FormFile("file")
	if err != nil {
		return envelope, "", false, http.StatusBadRequest, "missing file field"
	}
	defer file.Close() //nolint:errcheck // Close error not actionable on cleanup

	data, err := io.ReadAll(io.LimitReader(file, maxImportSize+1))
	if err != nil {
		return envelope, "", false, http.StatusBadRequest, "reading uploaded file"
	}
	if len(data) > maxImportSize {
		return envelope, "", false, http.StatusRequestEntityTooLarge, "file exceeds 10MB limit"
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return envelope, "", false, http.StatusBadRequest, "invalid JSON in uploaded file"
	}
	return envelope, passphrase, adminFallbackTokens, 0, ""
}

func (r *Router) handleSettingsImport(w http.ResponseWriter, req *http.Request) {
	// HTMX does not swap on non-2xx by default, so for HX requests every error
	// path must respond with 200 plus a red HTML fragment -- otherwise the
	// #import-result div stays empty and the failure is silent. JSON callers
	// still get the real status code.
	writeImportErr := func(status int, msg string) {
		if req.Header.Get("HX-Request") == "true" {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<div class="text-sm text-red-600 dark:text-red-400">%s</div>`, html.EscapeString(msg)) //nolint:errcheck // Best-effort write to HTTP response; client disconnect mid-write is not actionable
			return
		}
		writeJSON(w, status, map[string]string{"error": msg})
	}

	if r.settingsIOService == nil {
		writeImportErr(http.StatusServiceUnavailable, "settings import not available")
		return
	}

	envelope, passphrase, adminFallbackTokens, status, msg := parseSettingsImportRequest(req)
	if msg != "" {
		writeImportErr(status, msg)
		return
	}

	if passphrase == "" {
		writeImportErr(http.StatusBadRequest, "passphrase is required")
		return
	}

	// Resolve the importing admin from the session so admin-fallback (if
	// requested) has a valid user_id to reassign tokens to. The settings
	// import endpoint is admin-only via middleware, so a missing user id
	// here means the request bypassed the auth chain -- treat that as a
	// hard refusal rather than silently disabling the fallback.
	importingAdminID := middleware.UserIDFromContext(req.Context())
	if adminFallbackTokens && importingAdminID == "" {
		writeImportErr(http.StatusUnauthorized, "admin-fallback requires an authenticated session")
		return
	}

	result, err := r.settingsIOService.ImportWithOptions(req.Context(), &envelope, passphrase, settingsio.ImportOptions{
		AdminFallbackTokens:  adminFallbackTokens,
		ImportingAdminUserID: importingAdminID,
	})
	if err != nil {
		r.logger.Error("settings import failed", "error", err)
		// Build a safe user-facing message: never expose raw internal errors.
		// The passphrase/AES-GCM failure is the one case where a specific hint
		// is more helpful than a generic message; everything else uses a generic
		// "import failed" string so internal details do not leak to clients.
		// Distinguish client errors (400) from internal apply failures (500) so
		// monitoring and the client can tell them apart. Wrong passphrase and
		// unsupported envelope version are both caused by what the client sent.
		var clientMsg string
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, settingsio.ErrWrongPassphrase):
			clientMsg = "Import failed: incorrect passphrase or corrupted backup file"
			status = http.StatusBadRequest
		case errors.Is(err, settingsio.ErrUnsupportedVersion):
			clientMsg = "Import failed: this backup file uses an unsupported format version"
			status = http.StatusBadRequest
		default:
			clientMsg = "Import failed: see server logs for details"
		}
		writeImportErr(status, clientMsg)
		return
	}
	// The import rewrites rule rows (config, mode, enabled) directly.
	r.invalidateRuleCaches()

	if req.Header.Get("HX-Request") == "true" {
		w.Header().Set("Content-Type", "text/html")
		// Append users + token-reassignment counts only when non-zero so the
		// happy path stays compact for instances that don't exercise the
		// cross-instance restore code path.
		extras := ""
		if result.UsersImported > 0 {
			extras += fmt.Sprintf(" %d users recreated.", result.UsersImported)
		}
		if result.OwnershipReassigned > 0 {
			extras += fmt.Sprintf(" %d API tokens reassigned to the importing admin.", result.OwnershipReassigned)
		}
		fragment := fmt.Sprintf(
			// green-800 in light, not green-600: green-600 measured 3.19:1 on the
			// light settings pane, under the 4.5:1 AA floor for this small text.
			// Same pair as the setup restore summary (handlers_setup_restore.go:141).
			`<div class="text-sm text-green-800 dark:text-green-400">`+
				`Import complete: %d settings, %d connections, %d profiles, %d webhooks, %d provider keys, %d priorities,`+
				` %d rules, %d scraper configs, %d preferences.%s`+
				`</div>`,
			result.Settings, result.Connections, result.Profiles, result.Webhooks, result.ProviderKeys, result.Priorities,
			result.Rules, result.ScraperConfigs, result.UserPreferences, extras,
		) + importDropWarning(result)
		w.Write([]byte(fragment)) //nolint:errcheck // Best-effort write to HTTP response; client disconnect mid-write is not actionable
		return
	}

	writeJSON(w, http.StatusOK, result)
}

// maxShownRejectedKeys bounds how many rejected setting keys the summary names;
// the rest are reported as a count so the fragment stays short.
const maxShownRejectedKeys = 10

// importDropWarning renders an amber notice listing every row the import
// dropped, skipped or rejected (#3012), so a partial restore cannot read as a
// complete one. It returns "" when nothing was dropped, leaving the summary
// unchanged. It carries no live region of its own: the swap target
// (#import-result, #setup-restore-result) is the polite live region, and a
// nested role="status" would announce the notice twice. Rejected key names
// come from the uploaded file (untrusted), so each is HTML-escaped before it
// is written into the fragment.
func importDropWarning(result *settingsio.ImportResult) string {
	// "Label: N" reads correctly for 1 and for many, so no plural handling.
	var items []string
	add := func(n int, label string) {
		if n > 0 {
			items = append(items, fmt.Sprintf("%s: %d", label, n))
		}
	}
	if result.SettingsRejected > 0 {
		item := fmt.Sprintf("Settings rejected as invalid: %d", result.SettingsRejected)
		shown := result.SettingsRejectedKeys
		if len(shown) > maxShownRejectedKeys {
			shown = shown[:maxShownRejectedKeys]
		}
		if len(shown) > 0 {
			esc := make([]string, len(shown))
			for i, k := range shown {
				esc[i] = html.EscapeString(k)
			}
			item += " (" + strings.Join(esc, ", ")
			if more := result.SettingsRejected - len(shown); more > 0 {
				item += fmt.Sprintf(" and %d more", more)
			}
			item += ")"
		}
		items = append(items, item)
	}
	add(result.SettingsRenamedDropped, "Settings discarded because the file also carried the current name")
	add(result.LibrariesSkipped, "Libraries skipped")
	add(result.APITokensSkipped, "API tokens skipped")
	add(result.RulesSkipped, "Rules skipped (unknown to this version or invalid)")
	add(result.ScraperConfigsSkipped, "Scraper configs skipped (no scope)")
	add(result.UserPreferencesSkipped, "User preferences skipped (user not found on this instance)")
	add(result.UsersSkipped, "Users skipped (no username)")
	add(result.ConnectionFeaturesIgnored, "Connection feature settings ignored (not supported by that connection type)")
	if len(items) == 0 {
		return ""
	}
	return `<div data-import-drops class="mt-2 rounded-lg border border-amber-300 dark:border-amber-700 bg-amber-50 dark:bg-amber-900/20 px-3 py-2 text-sm text-amber-800 dark:text-amber-200">` +
		`Import completed with dropped rows:<ul class="list-disc pl-5">` +
		"<li>" + strings.Join(items, "</li><li>") + "</li></ul></div>"
}

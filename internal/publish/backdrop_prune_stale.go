// Package publish -- backdrop_prune_stale.go
// The stale-tail tier of the platform backdrop prune (#3175): the pure rules.
//
// The problem: on Emby a full-set push only uploads (it replaces slot i and
// never deletes), so when the LAST local fanart file goes away the platform
// keeps it as a tail slot beyond the local count. Deleting "everything beyond
// the local count" would also delete images an operator added in the Emby UI,
// so the tier uses a positive allow-list instead: a tail slot is a candidate
// only when the push ledger (internal/pushledger) shows Stillwater wrote
// exactly those bytes to this platform item. Everything else beyond the local
// count is only COUNTED (PlatformBackdropPruneResult.StaleUnproven).
//
// The tier plans and reports; it never deletes (see ErrStaleTailLiveUnsupported).
package publish

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/sydlexius/stillwater/internal/artist"
	"github.com/sydlexius/stillwater/internal/connection"
	img "github.com/sydlexius/stillwater/internal/image"
	"github.com/sydlexius/stillwater/internal/library"
)

// PruneTierStale marks a slot beyond the local count that the push ledger
// shows Stillwater pushed, byte for byte (#3175). Its plan entries have no
// survivor (Survivor is -1): nothing replaces them, the platform simply stops
// holding an image that is no longer local.
const PruneTierStale = "stale"

// Policy-skip reasons added by the stale tier (see also PruneSkip* in
// backdrop_prune.go).
const (
	// PruneSkipFullResyncPlatform: Jellyfin. It ignores the upload index, so the
	// index reasoning here is meaningless, and its push already deletes and
	// re-uploads the whole set every sync (which removes the tail).
	PruneSkipFullResyncPlatform = "full_resync_platform"
	// PruneSkipNotConverged: the platform's first n slots are not byte-for-byte
	// the local files, so a push is incomplete or an operator edited a slot.
	PruneSkipNotConverged = "not_converged"
	// PruneSkipPartialMount: fewer fanart files are visible on disk than the
	// database records. A weak extra check; see staleLocalFor.
	PruneSkipPartialMount = "partial_mount"
	// PruneSkipSharedFilesystem: the library may be a shared filesystem, where
	// Emby can bind library files to the item and an API delete could unlink a
	// file on disk (#3151). "suspected", "confirmed" and any unrecognized value
	// land here.
	PruneSkipSharedFilesystem = "shared_filesystem"
	// PruneSkipSharedFilesystemUnknown: the library's status is empty (not yet
	// evaluated). Nothing in production writes "none" yet (only "suspected"; the
	// default is empty), so today every normal library lands here. Fails closed,
	// with its own reason so "unknown" never reads as "shared".
	PruneSkipSharedFilesystemUnknown = "shared_filesystem_unknown"
)

// localSlot is the sha256 of one local fanart file, in push order (slot i is
// the file the push uploads at platform index i). ok is false when the file
// could not be hashed: an unknown, never a match.
type localSlot struct {
	hash [32]byte
	ok   bool
}

// staleTailInput is everything detectStaleTail judges. All of it must come from
// COMPLETE reads: the caller passes nothing on an error or a partial read.
type staleTailInput struct {
	platform [][32]byte          // sha256 of every platform slot, by index
	local    []localSlot         // local files in push order; len(local) is n
	anyLocal map[[32]byte]bool   // hashes of local fanart under the active and default names
	pushed   map[[32]byte]bool   // hashes the ledger shows Stillwater pushed here
	existing []redundantBackdrop // entries the exact/perceptual tiers already plan
}

// staleTailResult is detectStaleTail's verdict.
type staleTailResult struct {
	candidates []redundantBackdrop // Tier stale, Survivor -1, descending by Index
	kept       []redundantBackdrop // existing, minus entries that relied on a candidate
	unproven   int                 // tail slots Stillwater cannot show it pushed
	converged  bool                // false: no candidates, the target is out of sync
}

// detectStaleTail is the pure heart of the tier. Every filter below can only
// REMOVE candidates; nothing widens the set, so an error or an unknown can
// never turn into a delete.
//
// A tail slot i is a candidate only if ALL hold:
//  1. i >= n = len(local). An unreadable local slot still counts toward n, so
//     an error RAISES n and shrinks the tail.
//  2. The target is converged: platform[j] == local[j] for every j < n.
//  3. The ledger shows Stillwater pushed those bytes.
//  4. The bytes are not any local fanart file: the active profile's names and
//     the built-in defaults (not extrafanart/, and not names only an inactive
//     profile uses). A copy of an in-range platform slot is covered too: after
//     rule 2 every in-range hash is a local hash.
//  5. No other planned entry relies on slot i as its survivor, and the exact or
//     perceptual tier has not already claimed i (see below).
//
// A candidate is NOT proof that the image was deliberately removed locally. It
// says only that Stillwater pushed these bytes once and they are no longer
// local; a file lost to a bad mount or a failed disk looks the same. Live
// deletes (a later slice) must therefore first require a recorded Stillwater
// delete of the file.
//
// An index claimed by the exact or perceptual tier stays under that tier: it is
// neither a candidate nor counted. If such an entry's SURVIVOR is a candidate,
// the entry is dropped from kept and its slot counted unproven: planning both
// would delete a slot together with the copy another entry points at.
func detectStaleTail(in staleTailInput) staleTailResult {
	n := len(in.local)
	unchanged := staleTailResult{kept: in.existing}
	// n == 0 means the local set is unknown, not empty: "no local files" must
	// never read as "everything is tail".
	if n == 0 || len(in.platform) < n {
		return unchanged
	}
	localSet := make(map[[32]byte]bool, n+len(in.anyLocal))
	for h := range in.anyLocal {
		localSet[h] = true
	}
	for j := 0; j < n; j++ {
		// An unreadable slot cannot be shown equal to the platform's, so the
		// target is not converged. Fail closed.
		if !in.local[j].ok || in.platform[j] != in.local[j].hash {
			return unchanged
		}
		localSet[in.local[j].hash] = true
	}
	claimed := make(map[int]bool, len(in.existing))
	for _, rb := range in.existing {
		claimed[rb.Index] = true
	}
	res := staleTailResult{converged: true}
	isCandidate := make(map[int]bool)
	for i := n; i < len(in.platform); i++ {
		h := in.platform[i]
		if claimed[i] || localSet[h] {
			continue
		}
		if !in.pushed[h] {
			res.unproven++
			continue
		}
		isCandidate[i] = true
		res.candidates = append(res.candidates, redundantBackdrop{Index: i, Hash: h, Survivor: -1, Tier: PruneTierStale})
	}
	sortRedundantDescending(res.candidates)
	for _, rb := range in.existing {
		if isCandidate[rb.Survivor] {
			res.unproven++
			continue
		}
		res.kept = append(res.kept, rb)
	}
	return res
}

// FanartPushReader reads back what FanartPushLedger recorded. *pushledger.Ledger
// implements both; it is a separate interface so the write side's existing
// fakes need not grow a method. SetFanartPushLedger picks it up.
type FanartPushReader interface {
	Hashes(ctx context.Context, connectionID, serverURL, platformArtistID string) ([]string, error)
}

// staleGate returns the freshly loaded artist when the stale tier should run on
// this target, or nil. Why it did not is recorded in result: Skipped for a
// policy decision, Failures for an error. The artist-level checks repeat for
// each Emby target (a few cheap reads); addPruneSkip keeps their skips from
// being listed once per target.
func (p *Publisher) staleGate(ctx context.Context, a *artist.Artist, pid artist.PlatformID, conn *connection.Connection, scope PlatformBackdropPruneScope, result *PlatformBackdropPruneResult) *artist.Artist {
	if !scope.StaleTail {
		return nil
	}
	if !connection.SupportsIndexedBackdropReplace(conn.Type) {
		addPruneSkip(result, a.ID, pid.ConnectionID, PruneSkipFullResyncPlatform)
		return nil
	}
	fresh, err := p.staleArtistChecks(ctx, a)
	if err != nil {
		recordStaleDecline(p, result, a.ID, "", err)
		return nil
	}
	return fresh
}

// recordStaleDecline files a *pruneSkipError under Skipped and any other error
// under Failures. connID is "" for an artist-wide decision.
func recordStaleDecline(p *Publisher, result *PlatformBackdropPruneResult, artistID, connID string, err error) {
	var skip *pruneSkipError
	if errors.As(err, &skip) {
		addPruneSkip(result, artistID, connID, skip.reason)
		p.logger.Debug("platform backdrop prune: stale tier skipped",
			slog.String("artist_id", artistID), slog.String("reason", skip.reason))
		return
	}
	// The artist-level checks repeat for every Emby target, so the same failure
	// would otherwise be listed once per target.
	f := PlatformBackdropPruneFailure{ArtistID: artistID, ConnectionID: connID, Err: err.Error()}
	if !slices.Contains(result.Failures, f) {
		result.Failures = append(result.Failures, f)
	}
	p.logger.Warn("platform backdrop prune: stale tier failed",
		slog.String("artist_id", artistID), slog.String("connection_id", connID), slog.String("error", err.Error()))
}

// addPruneSkip records a policy skip once: the perceptual tier may already have
// recorded the same artist-level reason (a locked artist).
func addPruneSkip(result *PlatformBackdropPruneResult, artistID, connID, reason string) {
	sk := PlatformBackdropPruneSkip{ArtistID: artistID, ConnectionID: connID, Reason: reason}
	for _, have := range result.Skipped {
		if have == sk {
			return
		}
	}
	result.Skipped = append(result.Skipped, sk)
}

// reloadForStale reloads the artist and applies the checks that need only the
// artist row: a wired lookup, a found artist, not locked, and a library path.
// A *pruneSkipError declines by policy; any other error is a failure. A doubt
// is never a "yes".
func (p *Publisher) reloadForStale(ctx context.Context, artistID string) (*artist.Artist, error) {
	if p.artistGetter == nil {
		return nil, errors.New("stale tier skipped: artist lookup not wired")
	}
	fresh, err := p.artistGetter.GetByID(ctx, artistID, artist.HydrateOpts{})
	if err != nil {
		return nil, fmt.Errorf("stale tier skipped: reloading artist: %w", err)
	}
	if fresh == nil {
		return nil, errors.New("stale tier skipped: artist not found")
	}
	if fresh.Locked {
		return nil, &pruneSkipError{PruneSkipLockedArtist, "stale tier skipped: artist is locked"}
	}
	// An artist with no path has no library folder to check or read. This is
	// answered first: the library lookup of an empty path says nothing.
	if fresh.Path == "" {
		return nil, &pruneSkipError{PruneSkipNoLocalFolder, "stale tier skipped: artist has no library folder"}
	}
	return fresh, nil
}

// staleArtistChecks reloads the artist and applies the checks that need no
// platform or local read, including the library lookup. It runs before the
// target lock, so the lookup can wait there without blocking a writer;
// planStaleTail calls reloadForStale again under the lock before planning.
// S3 must re-check the lock before each delete, since a run can outlast it.
func (p *Publisher) staleArtistChecks(ctx context.Context, a *artist.Artist) (*artist.Artist, error) {
	fresh, err := p.reloadForStale(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	// Shared filesystem: Emby can bind library files to the item, and an API
	// delete there can unlink a file on disk (#3151). Not being able to look is
	// a FAILURE; looking and not finding a definite "none" is a skip. An empty
	// status means "not yet evaluated" (library.Library.SharedFSStatus), so it
	// is unknown, not safe. (Library.IsSharedFS and the duplicate rule treat it
	// as not shared; this tier is stricter on purpose because it deletes.)
	if p.libraryService == nil {
		return nil, errors.New("stale tier skipped: library lookup not wired")
	}
	lib, err := p.libraryService.FindForArtistPath(ctx, fresh.Path)
	if err != nil {
		return nil, fmt.Errorf("stale tier skipped: looking up the artist's library: %w", err)
	}
	if lib == nil {
		return nil, errors.New("stale tier skipped: no library owns the artist's folder")
	}
	switch lib.SharedFSStatus {
	case library.SharedFSNone:
	case "":
		return nil, &pruneSkipError{PruneSkipSharedFilesystemUnknown, "stale tier skipped: library's shared-filesystem status is unknown"}
	default:
		return nil, &pruneSkipError{PruneSkipSharedFilesystem, "stale tier skipped: library is, or may be, a shared filesystem"}
	}
	return fresh, nil
}

// staleFanartNames returns the active profile's primary fanart name (the
// naming the push uses, so slot order matches) and the names treated as local:
// the profile's plus the built-in defaults (not names only an inactive profile
// uses). Unlike getActiveFanartPrimary, a
// profile read error is returned, not swallowed into the default: a wrong
// convention would misclassify local files as not local.
func (p *Publisher) staleFanartNames(ctx context.Context) (primary string, all []string, err error) {
	primary = img.PrimaryFileName(img.DefaultFileNames, "fanart")
	var configured []string
	if p.platformService != nil { // unwired means defaults, as elsewhere
		profile, gErr := p.platformService.GetActive(ctx)
		if gErr != nil {
			return "", nil, fmt.Errorf("reading the active platform profile: %w", gErr)
		}
		if profile != nil {
			configured = profile.ImageNaming.NamesForType("fanart")
			if n := profile.ImageNaming.PrimaryName("fanart"); n != "" {
				primary = n
			}
		}
	}
	all, err = img.ResolveFanartNames(configured)
	return primary, all, err
}

// discoverNamedFanart lists one naming convention's files. A package variable
// only so a test can fail the second and later listings; nothing else assigns it.
var discoverNamedFanart = img.DiscoverFanart

// hashLocalFanart hashes one local file. A package variable only so a test can
// make a read fail with a stalled-mount refusal; nothing else assigns it.
var hashLocalFanart = img.HashFile

// readStaleLocal reads the artist's local fanart for one target. It runs inside
// pruneOneTarget (via planStaleTail), under the target lock and after the
// platform scan, so a file that lands while the target waits is part of what is
// judged.
// It returns the push-order slots and the hashes of fanart under the active
// profile's names and the built-in defaults (not extrafanart/, and not names
// only an inactive profile uses), or a
// *pruneSkipError / error to decline. noTail reports that the platform holds no
// slot beyond the local count, so nothing needs hashing.
func (p *Publisher) readStaleLocal(ctx context.Context, a *artist.Artist, total int) (slots []localSlot, anyLocal map[[32]byte]bool, noTail bool, err error) {
	primary, names, err := p.staleFanartNames(ctx)
	if err != nil {
		return nil, nil, false, err
	}
	// ImageDir is the artist's folder, or the managed image cache when it has
	// none (as the perceptual tier reads it); "" when neither exists.
	dir := p.ImageDir(a)
	paths, err := p.discoverFanartFolder(ctx, dir, primary, "stale")
	if err != nil {
		return nil, nil, false, err
	}
	if total <= len(paths) {
		return nil, nil, true, nil
	}
	recorded, err := p.fanartProtection(ctx, a.ID, "stale")
	if err != nil {
		return nil, nil, false, err
	}
	// PARTIAL-MOUNT GUARD, a weak extra check only. Fewer files visible than the
	// database records looks like a mount that came up short. It does NOT prove
	// that nothing in Stillwater removed the files: the scanner deletes a row as
	// soon as its file is missing on a scan, so after one scan the guard passes
	// whatever the cause (#3175 review). Only a recorded Stillwater delete can
	// show a removal was deliberate.
	if len(paths) < recorded {
		return nil, nil, false, &pruneSkipError{PruneSkipPartialMount, fmt.Sprintf("stale tier skipped: %d fanart file(s) visible, %d recorded", len(paths), recorded)}
	}
	byPath := make(map[string]localSlot)
	// An ordinary read failure makes that one file unreadable (the whole target
	// is then refused below). A cancellation or a stalled mount (the process-wide
	// stalled-read cap) says every REMAINING read would fail too, so it aborts at
	// once as an error, not as "unreadable files".
	hashOf := func(fp string) (localSlot, error) {
		if s, ok := byPath[fp]; ok {
			return s, nil
		}
		h, hErr := hashLocalFanart(ctx, fp, false)
		if distrust := img.ReadFailureDistrustsLoop(ctx, hErr); distrust != nil {
			return localSlot{}, fmt.Errorf("stale tier: reading local fanart: %w", distrust)
		}
		sum, ok := hexTo32(h.Content)
		byPath[fp] = localSlot{hash: sum, ok: hErr == nil && ok}
		return byPath[fp], nil
	}
	slots = make([]localSlot, len(paths))
	for i, fp := range paths {
		if slots[i], err = hashOf(fp); err != nil {
			return nil, nil, false, err
		}
	}
	anyLocal = make(map[[32]byte]bool)
	for _, name := range names {
		named, dErr := discoverNamedFanart(ctx, dir, name)
		if dErr != nil {
			return nil, nil, false, fmt.Errorf("stale tier skipped: listing local fanart: %w", dErr)
		}
		for _, fp := range named {
			s, hErr := hashOf(fp)
			if hErr != nil {
				return nil, nil, false, hErr
			}
			if s.ok {
				anyLocal[s.hash] = true
			}
		}
	}
	unreadable := 0
	for _, s := range byPath {
		if !s.ok {
			unreadable++
		}
	}
	if unreadable > 0 {
		return nil, nil, false, &pruneSkipError{PruneSkipUnreadableLocal, fmt.Sprintf("stale tier skipped: %d local fanart file(s) could not be hashed", unreadable)}
	}
	return slots, anyLocal, false, nil
}

// hexTo32 decodes a sha256 hex digest; ok is false for anything else.
func hexTo32(h string) (sum [32]byte, ok bool) {
	b, err := hex.DecodeString(h)
	if err != nil || len(b) != len(sum) {
		return sum, false
	}
	copy(sum[:], b)
	return sum, true
}

// planStaleTail adds the stale tier's candidates to the target's existing
// (exact and perceptual) plan and returns the union, descending by index. It
// runs under the target lock and reloads the artist first, so a lock set while
// the target waited still holds. Any decline returns the existing plan
// unchanged, so the tier can only add entries on a fully successful read.
func (p *Publisher) planStaleTail(ctx context.Context, a *artist.Artist, conn *connection.Connection, pid artist.PlatformID, scan backdropScan, result *PlatformBackdropPruneResult) []redundantBackdrop {
	decline := func(err error) []redundantBackdrop {
		recordStaleDecline(p, result, a.ID, pid.ConnectionID, err)
		return scan.redundant
	}
	// Re-check the artist under the target lock. A locked artist is recorded
	// artist-wide, exactly as staleGate records it (empty connection id, once).
	fresh, err := p.reloadForStale(ctx, a.ID)
	if err != nil {
		var skip *pruneSkipError
		if errors.As(err, &skip) && skip.reason == PruneSkipLockedArtist {
			recordStaleDecline(p, result, a.ID, "", err)
			return scan.redundant
		}
		return decline(err)
	}
	a = fresh
	// A missing ledger is a wiring bug, reported as a failure so it can never
	// pass for a clean "no tail" answer.
	if p.pushReader == nil {
		p.staleLedgerNilOnce.Do(func() {
			p.logger.Error("fanart push ledger not wired; the stale tier cannot prove provenance")
		})
		return decline(errors.New("stale tier: push ledger not wired"))
	}
	slots, anyLocal, noTail, err := p.readStaleLocal(ctx, a, scan.total)
	if err != nil {
		return decline(err)
	}
	if noTail {
		return scan.redundant
	}
	// The ledger is keyed by the server URL the bytes were pushed to: look up
	// with the connection's CURRENT url, exactly as the push recorded it. After a
	// URL edit this finds nothing, which is the safe side.
	//
	// S3 (live deletes) MUST add a live server-identity check before any delete:
	// a different server placed at the SAME URL is not detected by the ledger.
	hexes, err := p.pushReader.Hashes(ctx, pid.ConnectionID, conn.URL, pid.PlatformArtistID)
	if err != nil {
		return decline(fmt.Errorf("stale tier: reading the push ledger: %w", err))
	}
	pushed := make(map[[32]byte]bool, len(hexes))
	for _, h := range hexes {
		if sum, ok := hexTo32(h); ok { // a malformed row proves nothing
			pushed[sum] = true
		}
	}
	res := detectStaleTail(staleTailInput{platform: scan.hashes, local: slots, anyLocal: anyLocal, pushed: pushed, existing: scan.redundant})
	if !res.converged {
		addPruneSkip(result, a.ID, pid.ConnectionID, PruneSkipNotConverged)
		return scan.redundant
	}
	// S3: a perceptual run followed by a stale run (separate runs) can delete
	// both copies a single combined plan would have kept one of. Live deletes
	// must not let two runs reach that end state.
	result.StaleUnproven += res.unproven
	out := append(append([]redundantBackdrop(nil), res.kept...), res.candidates...)
	sortRedundantDescending(out)
	return out
}

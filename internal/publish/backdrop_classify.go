// Package publish -- backdrop_classify.go
//
// Read-only classification of one artist's platform backdrops (#2882 S2b), the
// backend for the "Check media servers" panel. DISPLAY only: nothing here
// deletes, overwrites or authorizes anything (see the memo's rules).
package publish

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/sydlexius/stillwater/internal/artist"
)

// classifyReasonLocalUnreadable is the undetermined reason when local fanart
// state cannot be read for a cause that is not a PruneSkip* policy skip (image
// rows or the folder listing failed). PruneSkipUnreadableLocal means a found
// file could not be hashed.
const classifyReasonLocalUnreadable = "local_state_unreadable"

// classifyErrorServerUnreadable is the ONLY text a read failure puts in a
// response; raw errors, URLs and credentials stay in the log.
const classifyErrorServerUnreadable = "the media server could not be read"

// classifyPassTimeout bounds one shared classification pass. A var, not a
// const, solely so tests can shorten it; production never reassigns it.
var classifyPassTimeout = 2 * time.Minute

// classifyJoinedHook, when set (tests only), runs in each caller right after it
// has registered on the artist's shared pass.
var classifyJoinedHook func()

// InvalidateBackdropSources drops the artist's memoized classification. Local
// fanart writes (upload, delete, revert) never reach a platform, so they cannot
// use the backdrop-write observer; their handlers call this instead.
func (p *Publisher) InvalidateBackdropSources(artistID string) {
	p.classifyMemo.invalidateArtist(artistID)
}

// ClassifyPlatformBackdrops reports, for each enabled healthy connection the
// artist is mapped to, what backdrops the server holds and how they relate to
// the local folder. It reuses the prune's own scan, fingerprint, twin-set and
// survivor code, so the "would be pruned" labels are the prune's verdicts.
//
// A display-only memo serves the result for classifyMemoTTL; refresh bypasses
// and replaces it (see backdropClassifyMemo). An unknown artist wraps
// artist.ErrNotFound (the 404); no mapped connection is an empty list; one
// failing connection is reported on its row and hides no other. Callers share
// one pass per artist on its own bounded context (classifyPassTimeout), so a
// caller that leaves ends only its own wait.
//
// The stale-tail tier (#3175) is not reported: would_prune covers the exact and
// perceptual tiers only, so S3 must not assume full parity with the prune.
func (p *Publisher) ClassifyPlatformBackdrops(ctx context.Context, artistID string, refresh bool) (BackdropSourcesResult, error) {
	if p == nil || p.artistService == nil || p.connectionService == nil || p.artistGetter == nil {
		return BackdropSourcesResult{}, fmt.Errorf("classify platform backdrops: publisher not fully wired")
	}
	if artistID == "" {
		return BackdropSourcesResult{}, fmt.Errorf("classify platform backdrops: artist id is required")
	}
	// The artist must exist before any platform I/O (unknown id: the 404).
	a, err := p.artistGetter.GetByID(ctx, artistID, artist.HydrateOpts{})
	if err != nil {
		return BackdropSourcesResult{}, fmt.Errorf("classify platform backdrops: loading artist %s: %w", artistID, err)
	}
	if a == nil {
		return BackdropSourcesResult{}, fmt.Errorf("classify platform backdrops: loading artist %s: %w", artistID, artist.ErrNotFound)
	}
	if !refresh {
		if result, ok := p.classifyMemo.get(artistID, time.Now()); ok {
			return result, nil
		}
	}
	// Callers for one artist share a pass. It must not die with whichever
	// caller started it, so it has its own timeout; each caller stops waiting
	// when its own ctx ends.
	ch := p.classifySF.DoChan("classify:"+artistID, func() (any, error) {
		passCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), classifyPassTimeout)
		defer cancel()
		return p.classifyBackdrops(passCtx, a)
	})
	if classifyJoinedHook != nil {
		classifyJoinedHook()
	}
	select {
	case <-ctx.Done():
		return BackdropSourcesResult{}, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return BackdropSourcesResult{}, res.Err
		}
		return res.Val.(BackdropSourcesResult), nil
	}
}

// classifyBackdrops is one fresh pass. It opens a memo flight so a write that
// lands during the pass is detected, and stores the result unless it errored
// or raced a write.
func (p *Publisher) classifyBackdrops(ctx context.Context, a *artist.Artist) (BackdropSourcesResult, error) {
	pids, err := p.artistService.GetPlatformIDs(ctx, a.ID)
	if err != nil {
		return BackdropSourcesResult{}, fmt.Errorf("classify platform backdrops: platform ids for %s: %w", a.ID, err)
	}
	result := BackdropSourcesResult{Connections: []BackdropSourceConnection{}}
	if len(pids) == 0 {
		// No mapped connection: an empty list, not an error (nothing is memoized).
		return result, nil
	}
	targets := make([]string, 0, len(pids))
	for _, pid := range pids {
		targets = append(targets, backdropTargetKey(pid.ConnectionID, pid.PlatformArtistID))
	}
	// Close the memo flight on every exit; only an error-free result is stored
	// (an error is an invitation to retry, not an answer worth caching).
	flight := p.classifyMemo.begin(a.ID, targets)
	var store *BackdropSourcesResult
	defer func() { p.classifyMemo.finish(a.ID, flight, store, time.Now()) }()

	// The twin set (sha256 of every local fanart file) and the fail-closed skips,
	// exactly as the prune's own detection builds them.
	var opts perceptualPruneOpts
	twinsKnown := false
	undetermined := ""
	if a.Locked {
		// As the prune: a locked artist's artwork is operator-owned, so the
		// perceptual tier stays off.
		undetermined = PruneSkipLockedArtist
	} else {
		var optsErr error
		opts, optsErr = p.perceptualOptsFor(ctx, a)
		if optsErr != nil {
			if ctx.Err() != nil {
				return BackdropSourcesResult{}, ctx.Err()
			}
			var skip *pruneSkipError
			if errors.As(optsErr, &skip) {
				undetermined = skip.reason
			} else {
				undetermined = classifyReasonLocalUnreadable
			}
			p.logger.Warn("backdrop classification: local fanart state unavailable; connections will be undetermined",
				slog.String("artist_id", a.ID), slog.String("error", optsErr.Error()))
		} else {
			// Zero tolerance means the default, the same the API prune path uses.
			opts.Tolerance = 0
			twinsKnown = true
		}
	}

	opts.CollectMetadata = true // phash and size for every readable slot, locked or not
	if err := p.classifyConnections(ctx, a, pids, opts, twinsKnown, undetermined, &result); err != nil {
		return BackdropSourcesResult{}, err
	}
	if !result.HasError() {
		store = &result
	}
	return result, nil
}

// classifyConnections fills result's Connections, one per usable connection.
// A connection-level failure lands as a ClassifyStateError entry and the loop
// continues, so one dead server never hides the others.
func (p *Publisher) classifyConnections(ctx context.Context, a *artist.Artist, pids []artist.PlatformID, opts perceptualPruneOpts, twinsKnown bool, undetermined string, result *BackdropSourcesResult) error {
	for _, pid := range pids {
		row := BackdropSourceConnection{
			ConnectionID: pid.ConnectionID, PlatformArtistID: pid.PlatformArtistID,
			Slots: []BackdropSourceSlot{}, // [] on the wire, never null
		}
		// failed reports this connection as unreadable. The raw error stays in
		// the log; the response gets the fixed message so URLs and credentials
		// can never leak through it.
		failed := func(detail string, err error) {
			p.logger.Error("backdrop classification: "+detail+"; reporting the connection as failed",
				slog.String("artist_id", a.ID), slog.String("connection_id", pid.ConnectionID), slog.String("error", err.Error()))
			row.State, row.Error = ClassifyStateError, classifyErrorServerUnreadable
			result.Connections = append(result.Connections, row)
		}
		conn, connErr := p.connectionService.GetByID(ctx, pid.ConnectionID)
		if connErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failed("connection could not be loaded", connErr)
			continue
		}
		if !conn.Enabled || conn.Status != "ok" {
			continue // not a target for the display either
		}
		client := backdropPruneClientFactory(conn, p.logger)
		if client == nil {
			continue // unsupported connection type, as the prune skips it
		}
		row.Connection, row.ConnectionType = conn.Name, conn.Type
		// The prune skips a connection without image write: slots get no verdict.
		row.PruneEnabled = conn.GetFeatureImageWrite()
		// Scan under the per-target lock (quiet: no write is announced), so a
		// concurrent write either finishes first or waits; the memo's dirty flag
		// then refuses to store this result.
		unlock, lockErr := p.lockPhashTargetQuietCtx(ctx, pid.ConnectionID, pid.PlatformArtistID)
		if lockErr != nil {
			return lockErr // the pass deadline ended the wait for a writer
		}
		scan, scanErr := scanBackdrops(ctx, client, pid.PlatformArtistID, opts)
		unlock()
		if scanErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !errors.Is(scanErr, errArtistAbsentOnPlatform) {
				failed("could not read the platform", scanErr)
				continue
			}
			// The platform has no such item: that is an answer, not an error.
			scan = backdropScan{}
		}
		if scan.perceptualErr != nil {
			// A slot could not be decoded: as the prune does, the perceptual
			// verdicts are dropped; the exact tier and twin claims still hold.
			p.logger.Warn("backdrop classification: a backdrop could not be decoded; perceptual verdicts dropped for the connection",
				slog.String("artist_id", a.ID), slog.String("connection", conn.Name), slog.String("error", scan.perceptualErr.Error()))
		}
		rows, rowsErr := classifySlots(ctx, client, pid, scan, opts, twinsKnown, row.PruneEnabled)
		if rowsErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failed("reading a slot failed", rowsErr)
			continue
		}
		row.State, row.Backdrops, row.Slots = ClassifyStateDetermined, scan.total, rows
		if !twinsKnown {
			row.State, row.SkipReason = ClassifyStateUndetermined, undetermined
		}
		result.Connections = append(result.Connections, row)
	}
	return nil
}

// classifySlots turns one scan into display rows; the verdicts are the scan's
// own redundant list (the perceptual tier only when it ran), and are withheld
// when the prune does not act on the connection.
func classifySlots(ctx context.Context, client backdropPruneClient, pid artist.PlatformID, scan backdropScan, opts perceptualPruneOpts, twinsKnown, pruneEnabled bool) ([]BackdropSourceSlot, error) {
	if scan.total == 1 {
		// scanBackdrops skips fetching when there is nothing to compare (no
		// hashes for total <= 1), but the display still needs the slot's hash:
		// read it through the same client and fill the scan in.
		data, _, err := client.GetArtistBackdrop(ctx, pid.PlatformArtistID, 0)
		if err != nil {
			return nil, fmt.Errorf("fetching backdrop 0: %w", err)
		}
		content := sha256.Sum256(data)
		scan.hashes, scan.sizes = [][32]byte{content}, []int{len(data)}
		if fp, fpErr := fingerprintBackdrop(0, data, content, opts.LocalTwins); fpErr == nil {
			scan.fingerprints = []backdropFingerprint{fp}
		}
	}
	verdict := make(map[int]redundantBackdrop, len(scan.redundant))
	for _, rb := range scan.redundant {
		verdict[rb.Index] = rb
	}
	fpByIndex := make(map[int]backdropFingerprint, len(scan.fingerprints))
	for _, fp := range scan.fingerprints {
		fpByIndex[fp.index] = fp
	}
	rows := make([]BackdropSourceSlot, 0, scan.total)
	for i := 0; i < scan.total; i++ {
		row := BackdropSourceSlot{
			Index:     i,
			SHA256:    hex.EncodeToString(scan.hashes[i][:]),
			ByteSize:  scan.sizes[i],
			LocalTwin: twinClaim(twinsKnown, opts, scan.hashes[i]),
		}
		if fp, ok := fpByIndex[i]; ok {
			fillSlotFingerprint(&row, fp)
		}
		if rb, ok := verdict[i]; ok && pruneEnabled {
			survivor := rb.Survivor
			row.WouldPrune, row.PruneTier, row.SurvivorIndex = true, rb.Tier, &survivor
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// classifyLockPoll is how often lockPhashTargetQuietCtx retries a held target.
const classifyLockPoll = 10 * time.Millisecond

// lockPhashTargetQuietCtx is lockPhashTargetQuiet for a reader with a deadline:
// the same per-target mutex (so it serializes with every writer exactly as the
// blocking form does, and no writer's locking changes), acquired by polling
// TryLock so ctx can end the wait. A sync.Mutex cannot be waited on with a
// ctx. The poll is not FIFO-fair against writers parked in Lock, which is fine
// for a display-only reader. A lock won after ctx ended is released and ctx.Err()
// returned; on any error it holds nothing.
func (p *Publisher) lockPhashTargetQuietCtx(ctx context.Context, connectionID, platformArtistID string) (func(), error) {
	m, _ := p.phashTargetLocks.LoadOrStore(backdropTargetKey(connectionID, platformArtistID), &sync.Mutex{})
	mu := m.(*sync.Mutex)
	tick := time.NewTicker(classifyLockPoll)
	defer tick.Stop()
	for !mu.TryLock() {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
	// A ready ticker can win the select against a ready deadline, and a free
	// mutex succeeds at once: either way the lock was taken after expiry, so
	// give it back rather than start a scan past the deadline.
	if err := ctx.Err(); err != nil {
		mu.Unlock()
		return nil, err
	}
	return mu.Unlock, nil
}

// twinClaim reports whether the local folder holds content. Null, never false,
// when the twin set could not be built.
func twinClaim(twinsKnown bool, opts perceptualPruneOpts, content [32]byte) *bool {
	if !twinsKnown {
		return nil
	}
	t := opts.LocalTwins[content]
	return &t
}

// fillSlotFingerprint copies the decoded metadata of one fetched slot into its
// display row.
func fillSlotFingerprint(row *BackdropSourceSlot, fp backdropFingerprint) {
	ph := strconv.FormatUint(fp.phash, 16)
	row.PHash = &ph
	row.Width = &fp.width
	row.Height = &fp.height
}

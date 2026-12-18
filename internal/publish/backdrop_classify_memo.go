// Package publish -- backdrop_classify_memo.go
//
// The result types and the display-only memo behind the platform backdrop
// classification (#2882 S2b). The classifier itself (backdrop_classify.go)
// fills these in and consults the memo; nothing here touches a platform.
package publish

import (
	"sync"
	"time"
)

// Connection states for BackdropSourceConnection.State.
const (
	// ClassifyStateDetermined: the twin set is known, so every slot's
	// local_twin is a real true or false and both prune tiers ran.
	ClassifyStateDetermined = "determined"
	// ClassifyStateUndetermined: the local twin set could not be built (see
	// SkipReason), so every slot's local_twin is null and only the exact tier
	// ran. Never read as "no twins": the honest answer is "cannot classify".
	ClassifyStateUndetermined = "undetermined"
	// ClassifyStateError: the server could not be read at all. There are no
	// slots. A UI must never present this as "no backdrops".
	ClassifyStateError = "error"
)

// classifyMemoTTL is how long one artist's memoized classification is served
// before the next request re-reads the servers. A var, not a const, solely so
// tests can shrink it; production never reassigns it.
var classifyMemoTTL = 10 * time.Minute

// classifyMemoMaxEntries bounds the memo: at most this many artists are
// memoized at once. A classification beyond the cap is still answered, it is
// just not stored, so a runaway operator script cannot grow the memo without
// limit. Display-only, so dropping entries costs only a re-fetch.
const classifyMemoMaxEntries = 512

// BackdropSourcesResult is the classification of one artist's platform
// backdrops. It is display-only; no destructive path may consult it.
type BackdropSourcesResult struct {
	Connections []BackdropSourceConnection `json:"connections"`
}

// HasError reports whether any connection could not be read. A result with an
// error is never memoized: an error state is an invitation to retry, not an
// answer worth caching.
func (r BackdropSourcesResult) HasError() bool {
	for i := range r.Connections {
		if r.Connections[i].State == ClassifyStateError {
			return true
		}
	}
	return false
}

// BackdropSourceConnection is one platform connection's classification for the
// artist.
type BackdropSourceConnection struct {
	ConnectionID     string `json:"connection_id"`
	Connection       string `json:"connection"`
	ConnectionType   string `json:"connection_type"`
	PlatformArtistID string `json:"platform_artist_id"`
	// PruneEnabled is whether the platform prune acts on this connection (its
	// image-write feature is on). When false the slots carry no prune verdict
	// at all, because the prune would never run here.
	PruneEnabled bool `json:"prune_enabled"`
	// State is one of the ClassifyState* constants. On ClassifyStateError the
	// Slots are empty and Error names the fixed, client-safe cause. On
	// ClassifyStateUndetermined SkipReason names a PruneSkip* constant or
	// classifyReasonLocalUnreadable.
	State string `json:"state"`
	// SkipReason is set only when State is ClassifyStateUndetermined.
	SkipReason string `json:"skip_reason,omitempty"`
	// Error is set only when State is ClassifyStateError, and is always the
	// fixed text, never a raw system error.
	Error string `json:"error,omitempty"`
	// Backdrops is the number of slots read from the server (0 on an error).
	Backdrops int                  `json:"backdrops"`
	Slots     []BackdropSourceSlot `json:"slots"`
}

// BackdropSourceSlot is one server backdrop at its slot index.
type BackdropSourceSlot struct {
	Index int `json:"index"`
	// SHA256 is the lowercase hex sha256 of the bytes the server holds at this
	// index. The thumbnail route's ?sha256= parameter takes this value.
	SHA256 string `json:"sha256"`
	// PHash is the perceptual hash (hex) of the fetched bytes. Null when the
	// image could not be decoded.
	PHash *string `json:"phash,omitempty"`
	// Width and Height are the decoded pixel dimensions; null when the image
	// could not be decoded.
	Width  *int `json:"width,omitempty"`
	Height *int `json:"height,omitempty"`
	// ByteSize is the encoded byte length the server served.
	ByteSize int `json:"byte_size"`
	// LocalTwin: true when the artist's local folder holds these exact bytes,
	// false when it does not, and null when that cannot be determined (the
	// connection is undetermined). Null is deliberately NOT false.
	LocalTwin *bool `json:"local_twin"`
	// WouldPrune: the prune would delete this slot. Computed by the same
	// dedupBackdropIndices / perceptualRedundantAt / preferSurvivor the prune
	// runs, at the default tolerance, so this label cannot disagree with the
	// "No duplicate images" rule's dry run.
	WouldPrune bool `json:"would_prune"`
	// PruneTier is PruneTierExact or PruneTierPerceptual when WouldPrune is
	// true, empty otherwise.
	PruneTier string `json:"prune_tier,omitempty"`
	// SurvivorIndex is the detection-time slot that would be kept when
	// WouldPrune is true, null otherwise.
	SurvivorIndex *int `json:"survivor_index,omitempty"`
}

// backdropClassifyMemo is the display-only, per-artist memo behind
// ClassifyPlatformBackdrops: the latest error-free classification, served for
// classifyMemoTTL so a repeat click costs no platform I/O.
//
// IT MAY NEVER AUTHORIZE AN ACTION. Every destructive endpoint re-reads the
// platform at action time; this memo only labels tiles, so a stale entry can
// mislabel a tile but can never make anything be deleted or overwritten.
//
// WRITE INVALIDATION. Every Stillwater backdrop writer announces its target
// through the publisher's backdropWriteObserver seam (NewPlatformDupSweep
// installs the composite observer). invalidateTarget drops every stored entry
// resting on the target and marks any classification still running against it
// as dirty, so a result that raced the write is never stored.
//
// LOCAL CHANGES. Local fanart uploads and deletes never touch a platform, so
// they cannot use that seam; the handlers that make them call
// Publisher.InvalidateBackdropSources, which lands in invalidateArtist. NOT
// COVERED: an operator editing the artist folder by hand and a platform
// mapping that moved. Those leave labels stale until the entry ages out; the
// endpoint's ?refresh=1 forces a fresh pass.
//
// ANY LATER DESTRUCTIVE ACTION MUST RECOMPUTE THE LOCAL TWINS ITSELF, at
// action time. A memoized local_twin can be stale and is only ever a label.
//
// BOUNDED at classifyMemoMaxEntries artists; at the cap, entries past their TTL
// are swept first, and only then is a result answered but not stored. Safe for concurrent use: the mutex guards the maps
// only and is never held across I/O.
type backdropClassifyMemo struct {
	mu       sync.Mutex
	entries  map[string]backdropClassifyEntry   // by artist ID
	inflight map[string]*backdropClassifyFlight // by artist ID
}

type backdropClassifyEntry struct {
	result   BackdropSourcesResult
	storedAt time.Time
	targets  map[string]bool // backdropTargetKey of every target read
}

// backdropClassifyFlight is one classification pass that is running now.
type backdropClassifyFlight struct {
	targets map[string]bool
	dirty   bool // a backdrop write landed on one of targets during the pass
}

func newBackdropClassifyMemo() *backdropClassifyMemo {
	return &backdropClassifyMemo{
		entries:  map[string]backdropClassifyEntry{},
		inflight: map[string]*backdropClassifyFlight{},
	}
}

// begin registers a running pass over targets (backdropTargetKey values).
// finish must be called with the returned flight.
func (m *backdropClassifyMemo) begin(artistID string, targets []string) *backdropClassifyFlight {
	f := &backdropClassifyFlight{targets: make(map[string]bool, len(targets))}
	for _, t := range targets {
		f.targets[t] = true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if prev, ok := m.inflight[artistID]; ok {
		// The new flight displaces prev in the map, so a later write would
		// dirty only the new one. Dirty prev now: its result can never be
		// proven free of a write it can no longer see.
		prev.dirty = true
	}
	m.inflight[artistID] = f
	return f
}

// finish closes the flight and stores result unless the pass raced a write
// (dirty, including a flight a later begin displaced), result is nil or
// carries an error connection (never memoized), or the memo is full. It is
// ALWAYS called to close a begin, store or not, so a flight cannot linger. It
// reports whether the entry was stored.
func (m *backdropClassifyMemo) finish(artistID string, f *backdropClassifyFlight, result *BackdropSourcesResult, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inflight[artistID] == f {
		delete(m.inflight, artistID)
	}
	if result == nil || result.HasError() || f.dirty {
		return false
	}
	if _, exists := m.entries[artistID]; !exists && len(m.entries) >= classifyMemoMaxEntries {
		// Full. Entries past their TTL are dead weight (get would drop them on
		// the next read), so sweep them before refusing a fresh result.
		for id, e := range m.entries {
			if now.Sub(e.storedAt) >= classifyMemoTTL {
				delete(m.entries, id)
			}
		}
		if len(m.entries) >= classifyMemoMaxEntries {
			return false
		}
	}
	m.entries[artistID] = backdropClassifyEntry{result: *result, storedAt: now, targets: f.targets}
	return true
}

// get returns the artist's memoized classification while it is fresh. An
// aged-out entry is dropped, not served.
func (m *backdropClassifyMemo) get(artistID string, now time.Time) (BackdropSourcesResult, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[artistID]
	if !ok {
		return BackdropSourcesResult{}, false
	}
	if now.Sub(e.storedAt) >= classifyMemoTTL {
		delete(m.entries, artistID)
		return BackdropSourcesResult{}, false
	}
	return e.result, true
}

// invalidateTarget is the write observer's memo half: it drops every stored
// entry that rests on the target and dirties every running pass that reads it.
// The scan is bounded (classifyMemoMaxEntries entries, a handful of flights).
func (m *backdropClassifyMemo) invalidateTarget(connectionID, platformArtistID string) {
	key := backdropTargetKey(connectionID, platformArtistID)
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, e := range m.entries {
		if e.targets[key] {
			delete(m.entries, id)
		}
	}
	for _, f := range m.inflight {
		if f.targets[key] {
			f.dirty = true
		}
	}
}

// invalidateArtist drops the artist's stored entry and dirties its running
// pass, for a local change (a fanart upload or delete) that moves the twin
// labels without any platform write.
func (m *backdropClassifyMemo) invalidateArtist(artistID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, artistID)
	if f, ok := m.inflight[artistID]; ok {
		f.dirty = true
	}
}

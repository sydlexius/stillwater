package publish

import (
	"fmt"
	"testing"
	"time"
)

// --- the memo on its own ---

func storeMemo(m *backdropClassifyMemo, id string, targets []string, at time.Time) bool {
	result := &BackdropSourcesResult{Connections: []BackdropSourceConnection{{State: ClassifyStateDetermined}}}
	return m.finish(id, m.begin(id, targets), result, at)
}

// TestBackdropClassifyMemo_TTLAndBound pins the TTL boundary (dropped, not
// served) and the entry cap (a classification beyond it is not stored).
func TestBackdropClassifyMemo_TTLAndBound(t *testing.T) {
	at := time.Unix(1000, 0)
	m := newBackdropClassifyMemo()
	if !storeMemo(m, "a1", []string{"t1"}, at) {
		t.Fatal("the first store was refused")
	}
	got, ok := m.get("a1", at.Add(classifyMemoTTL-1))
	if !ok || len(got.Connections) != 1 || got.Connections[0].State != ClassifyStateDetermined {
		t.Fatalf("an entry inside the TTL must be served as stored; got %+v ok=%v", got, ok)
	}
	if _, ok := m.get("a1", at.Add(classifyMemoTTL)); ok {
		t.Fatal("an entry at the TTL boundary must be dropped, not served")
	}

	full := newBackdropClassifyMemo()
	for i := 0; i < classifyMemoMaxEntries; i++ {
		if !storeMemo(full, fmt.Sprintf("a%d", i), []string{"t"}, at) {
			t.Fatalf("entry %d was refused before the cap", i)
		}
	}
	if storeMemo(full, "overflow", []string{"t"}, at) {
		t.Fatal("a classification beyond the cap must not be stored")
	}
	if !storeMemo(full, "a0", []string{"t"}, at) {
		t.Fatal("replacing an existing entry at the cap must still work")
	}
	// Once every entry has aged out, a full memo must make room, not refuse.
	if !storeMemo(full, "overflow", []string{"t"}, at.Add(classifyMemoTTL)) {
		t.Fatal("a full memo of expired entries must sweep them and store the new result")
	}
	if len(full.entries) != 1 {
		t.Fatalf("entries after the sweep = %d, want only the new one", len(full.entries))
	}
}

// TestBackdropClassifyMemo_Invalidation: a write to a target an entry rests on
// drops it (and only it), and a write during a flight refuses the store.
func TestBackdropClassifyMemo_Invalidation(t *testing.T) {
	at := time.Unix(1000, 0)
	m := newBackdropClassifyMemo()
	storeMemo(m, "a1", []string{backdropTargetKey("c1", "p1")}, at)
	storeMemo(m, "a2", []string{backdropTargetKey("c2", "p2")}, at)

	m.invalidateTarget("c1", "p1")
	if _, ok := m.get("a1", at); ok {
		t.Fatal("a write to a target the entry rests on must drop it")
	}
	if _, ok := m.get("a2", at); !ok {
		t.Fatal("a write to another artist's target dropped this entry")
	}

	f := m.begin("a1", []string{backdropTargetKey("c1", "p1")})
	m.invalidateTarget("c1", "p1")
	if m.finish("a1", f, &BackdropSourcesResult{}, at) {
		t.Fatal("stored a result that raced a write")
	}
	if len(m.inflight) != 0 {
		t.Fatal("the flight was left open")
	}
}

// TestBackdropClassifyMemo_InvalidateArtist: a local change drops that artist's
// entry (only), and a pass running when it lands is refused at store time.
func TestBackdropClassifyMemo_InvalidateArtist(t *testing.T) {
	at := time.Unix(1000, 0)
	m := newBackdropClassifyMemo()
	storeMemo(m, "a1", []string{"t1"}, at)
	storeMemo(m, "a2", []string{"t2"}, at)

	m.invalidateArtist("a1")
	if _, ok := m.get("a1", at); ok {
		t.Fatal("a local change must drop the artist's entry")
	}
	if _, ok := m.get("a2", at); !ok {
		t.Fatal("a local change to one artist dropped another's entry")
	}

	f := m.begin("a1", []string{"t1"})
	m.invalidateArtist("a1")
	if m.finish("a1", f, &BackdropSourcesResult{}, at) {
		t.Fatal("stored a result that raced a local change")
	}
}

// TestBackdropClassifyMemo_DisplacedFlightIsDirtied: a second pass for the same
// artist displaces the first in the flight map, so a write landing afterwards
// must still refuse the first pass's result.
func TestBackdropClassifyMemo_DisplacedFlightIsDirtied(t *testing.T) {
	at := time.Unix(1000, 0)
	m := newBackdropClassifyMemo()
	target := backdropTargetKey("c1", "p1")
	a := m.begin("a1", []string{target})
	b := m.begin("a1", []string{target}) // displaces a
	m.invalidateTarget("c1", "p1")

	if m.finish("a1", a, &BackdropSourcesResult{}, at) {
		t.Fatal("a displaced flight stored a result that raced a write")
	}
	if _, ok := m.get("a1", at); ok {
		t.Fatal("the displaced flight's result is in the memo")
	}
	if m.finish("a1", b, &BackdropSourcesResult{}, at) {
		t.Fatal("the current flight stored a result that raced a write")
	}
	if len(m.inflight) != 0 {
		t.Fatal("a flight was left open")
	}
}

// TestBackdropClassifyMemo_ErrorResultIsNotStored: a result carrying an error
// connection is answered but never memoized, even from a clean flight.
func TestBackdropClassifyMemo_ErrorResultIsNotStored(t *testing.T) {
	at := time.Unix(1000, 0)
	m := newBackdropClassifyMemo()
	bad := &BackdropSourcesResult{Connections: []BackdropSourceConnection{
		{State: ClassifyStateDetermined}, {State: ClassifyStateError},
	}}
	if m.finish("a1", m.begin("a1", []string{"t1"}), bad, at) {
		t.Fatal("stored a result with an error connection")
	}
	if _, ok := m.get("a1", at); ok {
		t.Fatal("an error result was served from the memo")
	}
	// Precondition: the same clean flight stores a result without the error.
	good := &BackdropSourcesResult{Connections: []BackdropSourceConnection{{State: ClassifyStateDetermined}}}
	if !m.finish("a1", m.begin("a1", []string{"t1"}), good, at) {
		t.Fatal("precondition failed: a clean result was not stored")
	}
}

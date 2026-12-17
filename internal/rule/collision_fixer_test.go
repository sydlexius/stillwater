package rule

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/sydlexius/stillwater/internal/artist"
)

// fakeCollisionRemediator records how RemediatePHashMismatches was invoked and
// returns a canned result/error, so the fixer's destructive-path contract can be
// asserted on the inputs (right artist, NOT dry-run) rather than a nil error.
type fakeCollisionRemediator struct {
	calls  int
	gotID  string
	gotDry bool
	gotTol float64
	result PHashRemediateResult
	err    error
}

func (f *fakeCollisionRemediator) RemediatePHashMismatches(_ context.Context, scope PHashMismatchScope, opts PHashRemediateOpts) (PHashRemediateResult, error) {
	f.calls++
	f.gotID = scope.ArtistID
	f.gotTol = scope.Tolerance
	f.gotDry = opts.DryRun
	return f.result, f.err
}

func TestCollisionFixer_CanFix(t *testing.T) {
	f := NewCrossArtistBackdropCollisionFixer(slog.Default())
	if !f.CanFix(&Violation{RuleID: RuleCrossArtistBackdropCollision}) {
		t.Error("CanFix should be true for the collision rule id")
	}
	for _, other := range []string{RuleImageDuplicate, RuleImageDuplicateExact, RuleFanartExists, ""} {
		if f.CanFix(&Violation{RuleID: other}) {
			t.Errorf("CanFix should be false for rule id %q", other)
		}
	}
	if f.CanFix(nil) {
		t.Error("CanFix(nil) should be false")
	}
}

func TestCollisionFixer_Fix_BacksOutForRightArtist_NotDryRun(t *testing.T) {
	rem := &fakeCollisionRemediator{
		result: PHashRemediateResult{OpID: "op-123", SlotsRemoved: 2},
	}
	f := NewCrossArtistBackdropCollisionFixer(slog.Default())
	f.SetRemediator(rem)

	a := &artist.Artist{ID: "artist-42", Name: "Dest"}
	res, err := f.Fix(context.Background(), a, &Violation{RuleID: RuleCrossArtistBackdropCollision})
	if err != nil {
		t.Fatalf("Fix returned error: %v", err)
	}

	// Assert the DESTRUCTIVE call actually happened, for the RIGHT artist, and
	// was NOT a dry run (a dry run would report success while removing nothing).
	if rem.calls != 1 {
		t.Fatalf("remediator called %d times, want 1", rem.calls)
	}
	if rem.gotID != "artist-42" {
		t.Errorf("remediated artist %q, want artist-42", rem.gotID)
	}
	if rem.gotDry {
		t.Error("remediation ran in dry-run mode; must commit (DryRun:false)")
	}
	// Tolerance 0 selects the detector's own vetted default. Passing a bogus
	// non-zero tolerance into a path that DELETES files is the failure mode this
	// guards: a too-low value would widen the deletion set.
	if rem.gotTol != 0 {
		t.Errorf("scope.Tolerance = %v, want 0 (defer to the detector default)", rem.gotTol)
	}

	// Assert the result mapping: SlotsRemoved>0 -> Fixed, count carried through.
	if !res.Fixed {
		t.Error("Fixed should be true when slots were removed")
	}
	if res.SlotsRemoved != 2 {
		t.Errorf("SlotsRemoved = %d, want 2", res.SlotsRemoved)
	}
	if res.RuleID != RuleCrossArtistBackdropCollision {
		t.Errorf("RuleID = %q, want the collision rule", res.RuleID)
	}
}

// TestCollisionFixer_Fix_PlatformFailuresAreReported: the local removal stands,
// but the message must say media servers may still hold the picture, and must
// not echo any failure text.
func TestCollisionFixer_Fix_PlatformFailuresAreReported(t *testing.T) {
	const secret = "https://emby.example/Items/42?api_key=SECRET"
	rem := &fakeCollisionRemediator{result: PHashRemediateResult{
		OpID: "op-9", SlotsRemoved: 1,
		PlatformFailures: []PHashPlatformFailure{{ArtistID: "a1", FileName: "/lib/a1/fanart2.jpg", ConnectionID: "c1", Error: secret}},
	}}
	f := NewCrossArtistBackdropCollisionFixer(slog.Default())
	f.SetRemediator(rem)

	res, err := f.Fix(context.Background(), &artist.Artist{ID: "a1"}, &Violation{RuleID: RuleCrossArtistBackdropCollision})
	if err != nil {
		t.Fatalf("Fix returned error: %v", err)
	}
	if !res.Fixed {
		t.Fatal("precondition: the local removal happened, so Fixed must be true")
	}
	if !strings.Contains(res.Message, "local copy was removed, but media servers may still hold the picture") {
		t.Errorf("message does not warn about the media servers: %q", res.Message)
	}
	for _, leak := range []string{secret, "SECRET", "/lib/a1", "fanart2.jpg", "c1"} {
		if strings.Contains(res.Message, leak) {
			t.Errorf("message leaks %q: %q", leak, res.Message)
		}
	}

	// A clean run must keep its plain message.
	rem.result.PlatformFailures = nil
	res, _ = f.Fix(context.Background(), &artist.Artist{ID: "a1"}, &Violation{RuleID: RuleCrossArtistBackdropCollision})
	if strings.Contains(res.Message, "media servers") {
		t.Errorf("clean run must not warn: %q", res.Message)
	}
}

// A look-alike left on a server is not a failure but is still said, by count only.
func TestCollisionFixer_Fix_PlatformLeftIsReported(t *testing.T) {
	rem := &fakeCollisionRemediator{result: PHashRemediateResult{
		OpID: "op-9", SlotsRemoved: 1,
		PlatformLeft: []PHashPlatformLeft{{ArtistID: "a1", ConnectionID: "c1", SHA256: "abc"}},
	}}
	f := NewCrossArtistBackdropCollisionFixer(slog.Default())
	f.SetRemediator(rem)

	res, err := f.Fix(context.Background(), &artist.Artist{ID: "a1"}, &Violation{RuleID: RuleCrossArtistBackdropCollision})
	if err != nil {
		t.Fatalf("Fix returned error: %v", err)
	}
	if !strings.Contains(res.Message, "1 similar picture(s) on media servers were left in place because their content could not be verified against the quarantined files") {
		t.Errorf("message does not mention the left picture: %q", res.Message)
	}
	if strings.Contains(res.Message, "abc") || strings.Contains(res.Message, "c1") {
		t.Errorf("message leaks the digest or connection id: %q", res.Message)
	}
}

func TestCollisionFixer_Fix_ZeroRemoved_IsTerminalDismissed(t *testing.T) {
	rem := &fakeCollisionRemediator{result: PHashRemediateResult{OpID: "op-0", SlotsRemoved: 0}}
	f := NewCrossArtistBackdropCollisionFixer(slog.Default())
	f.SetRemediator(rem)

	res, err := f.Fix(context.Background(), &artist.Artist{ID: "a1"}, &Violation{RuleID: RuleCrossArtistBackdropCollision})
	if err != nil {
		t.Fatalf("Fix returned error: %v", err)
	}
	if res.Fixed {
		t.Error("Fixed must be false when nothing was removed: no artwork was backed out")
	}
	if res.SlotsRemoved != 0 {
		t.Errorf("SlotsRemoved = %d, want 0", res.SlotsRemoved)
	}
	// The load-bearing assertion. A successful run that removed nothing is a
	// FINAL answer -- the remediation re-detects from the live library, so
	// clicking Fix again can only repeat it. Neither-Fixed-nor-Dismissed leaves
	// the queue entry open forever behind a Fix button that does nothing.
	if !res.Dismissed {
		t.Error("zero-removal result is neither Fixed nor Dismissed: the violation would stick " +
			"in the Action Queue permanently with a no-op Fix button")
	}
	if res.Message == "" {
		t.Error("terminal result needs a message explaining why nothing was backed out")
	}
}

func TestCollisionFixer_Fix_UnwiredRemediator_FailsLoudly(t *testing.T) {
	f := NewCrossArtistBackdropCollisionFixer(slog.Default())
	// No SetRemediator: a wiring defect must error, not silently no-op on a
	// destructive-recovery path.
	_, err := f.Fix(context.Background(), &artist.Artist{ID: "a"}, &Violation{RuleID: RuleCrossArtistBackdropCollision})
	if err == nil {
		t.Fatal("Fix with an unwired remediator must return an error")
	}
}

func TestCollisionFixer_Fix_PropagatesRemediatorError(t *testing.T) {
	rem := &fakeCollisionRemediator{err: errors.New("quarantine failed")}
	f := NewCrossArtistBackdropCollisionFixer(slog.Default())
	f.SetRemediator(rem)

	_, err := f.Fix(context.Background(), &artist.Artist{ID: "a"}, &Violation{RuleID: RuleCrossArtistBackdropCollision})
	if err == nil {
		t.Fatal("Fix must propagate the remediator error")
	}
}

package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
)

// quarantineFixture writes a source file and returns its path. The quarantine
// primitive is byte-level and format-agnostic -- it copies whatever it is given
// -- so these tests deliberately use arbitrary bytes rather than JPEGs. Using a
// real image here would test the image decoder, not the copy/manifest contract,
// and would hide a regression that mangled non-JPEG artwork.
func quarantineFixture(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing fixture %s: %v", name, err)
	}
	return path
}

// TestQuarantineImage_CopiesBytesLeavingSourceInPlace pins the ordering the
// whole feature's crash-safety rests on: the bytes are COPIED somewhere durable
// and the original is left alone, so a crash between quarantine and removal
// leaves the artwork readable from both places rather than neither.
func TestQuarantineImage_CopiesBytesLeavingSourceInPlace(t *testing.T) {
	dir := t.TempDir()
	src := quarantineFixture(t, dir, "fanart2.jpg", "polluted-bytes")

	entry := RepairEntry{
		ArtistID: "art-1", ArtistName: "Artist One", ImageType: "fanart",
		SlotIndex: 1, FileName: "fanart2.jpg", PHash: "abc123",
		MatchedArtistID: "art-2", MatchedArtistName: "Artist Two", Similarity: 0.97,
	}
	if err := QuarantineImage(context.Background(), dir, "op-one", src, entry); err != nil {
		t.Fatalf("QuarantineImage: %v", err)
	}

	// The source must still be there. QuarantineImage is a copy, never a move.
	if _, err := os.Stat(src); err != nil {
		t.Errorf("source must be left in place by quarantine: %v", err)
	}

	m, err := ReadRepairManifest(context.Background(), dir, "op-one")
	if err != nil {
		t.Fatalf("ReadRepairManifest: %v", err)
	}
	if m == nil || len(m.Entries) != 1 {
		t.Fatalf("expected 1 manifest entry, got %+v", m)
	}
	got := m.Entries[0]
	if got.PHash != "abc123" || got.MatchedArtistID != "art-2" || got.Similarity != 0.97 {
		t.Errorf("manifest lost the removal evidence: %+v", got)
	}
	if got.SlotIndex != 1 {
		t.Errorf("manifest must record the original slot as provenance, got %d", got.SlotIndex)
	}
	if got.QuarantinedAt.IsZero() {
		t.Error("manifest entry must carry a quarantine timestamp")
	}

	data, err := RepairEntryBytes(context.Background(), dir, "op-one", got)
	if err != nil {
		t.Fatalf("RepairEntryBytes: %v", err)
	}
	if string(data) != "polluted-bytes" {
		t.Errorf("quarantined bytes = %q, want the exact removed bytes", data)
	}
}

// TestQuarantineImage_RejectsTraversingOpID proves the op-id sanitizer fails
// closed. The op id is joined into a filesystem path, so an id carrying a
// separator or ".." would let a caller steer writes out of the .sw-repair
// subtree and into the artist's live artwork -- or anywhere else.
func TestQuarantineImage_RejectsTraversingOpID(t *testing.T) {
	dir := t.TempDir()
	src := quarantineFixture(t, dir, "fanart.jpg", "bytes")

	for _, opID := range []string{
		"../escape", "..", "a/b", "a\\b", ".hidden", "UPPER", "op_underscore",
		"", "-leading", "trailing-", "double--hyphen",
		strings.Repeat("a", maxRepairOpIDLen+1),
	} {
		t.Run(opID, func(t *testing.T) {
			err := QuarantineImage(context.Background(), dir, opID, src, RepairEntry{FileName: "fanart.jpg"})
			if err == nil {
				t.Fatalf("op id %q must be rejected, got nil error", opID)
			}
			if !strings.Contains(err.Error(), "invalid repair op id") {
				t.Errorf("expected an op-id rejection, got: %v", err)
			}
		})
	}

	// Nothing may have been created outside the temp dir's repair root.
	if _, err := os.Stat(filepath.Join(dir, RepairDirName)); !os.IsNotExist(err) {
		t.Errorf("a rejected op id must not create a repair dir; stat err = %v", err)
	}
}

// treeSnapshot returns every path under root, so a test can assert that a
// rejected call wrote NOTHING ANYWHERE rather than merely that it returned an
// error. An error-only assertion passes even when the bytes already landed --
// including outside the directory they were meant for.
func treeSnapshot(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	if err := filepath.Walk(root, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return relErr
		}
		paths = append(paths, rel)
		return nil
	}); err != nil {
		t.Fatalf("walking %s: %v", root, err)
	}
	sort.Strings(paths)
	return paths
}

// TestQuarantineImage_RejectsAnEntryThatCannotDescribeARecoverableImage pins the
// entry validation.
//
// The manifest is the durable record a restore reads back, and these two fields
// are load-bearing: a FileName with no usable basename names no format (and,
// persisted raw, carries directory components a consumer joining it onto a path
// would resolve outside the artist dir), and a negative slot is provenance that
// lies. Neither is checked anywhere else.
//
// SCOPE -- READ THIS BEFORE ADDING A CASE: a traversing FileName does NOT escape
// the op dir, with or without this validation. repairStoredName reduces it to a
// basename before the slot prefix, so "../../evil.jpg" quarantines to
// "000-evil.jpg" inside the op dir -- measured, with a planted bystander left
// untouched. These cases pin a guard against a FUTURE consumer that joins the
// PERSISTED FileName onto a directory; they do not pin a live escape, and no
// case here should be written as though they did.
func TestQuarantineImage_RejectsAnEntryThatCannotDescribeARecoverableImage(t *testing.T) {
	for _, tc := range []struct {
		name    string
		entry   RepairEntry
		wantErr string
	}{
		{"traversing file name", RepairEntry{SlotIndex: 0, FileName: "../../evil.jpg"}, "is not a bare basename"},
		{"directory components", RepairEntry{SlotIndex: 0, FileName: "sub/dir/fanart.jpg"}, "is not a bare basename"},
		{"absolute path", RepairEntry{SlotIndex: 0, FileName: "/etc/fanart.jpg"}, "is not a bare basename"},
		{"dot file name", RepairEntry{SlotIndex: 0, FileName: "."}, "names no file"},
		{"parent file name", RepairEntry{SlotIndex: 0, FileName: ".."}, "names no file"},
		{"separator file name", RepairEntry{SlotIndex: 0, FileName: "/"}, "names no file"},
		{"empty file name", RepairEntry{SlotIndex: 0, FileName: ""}, "empty file name"},
		{"negative slot", RepairEntry{SlotIndex: -1, FileName: "fanart.jpg"}, "negative slot index"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The artist dir sits under a root holding a bystander, so the
			// snapshot would catch a write that escaped upward as well as one
			// that landed where it should not.
			root := t.TempDir()
			dir := filepath.Join(root, "artist")
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatalf("creating artist dir: %v", err)
			}
			src := quarantineFixture(t, dir, "fanart.jpg", "artwork-bytes")
			quarantineFixture(t, root, "evil.jpg", "bystander-original")

			before := treeSnapshot(t, root)

			err := QuarantineImage(context.Background(), dir, "op-invalid", src, tc.entry)
			if err == nil {
				t.Fatalf("entry %+v must be rejected, got nil error -- the caller would now delete its original", tc.entry)
			}
			if !strings.Contains(err.Error(), "invalid repair entry") || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("expected an entry rejection mentioning %q, got: %v", tc.wantErr, err)
			}

			// The assertion that matters: nothing was written ANYWHERE. An
			// error return alone would pass even if the bytes had escaped.
			if after := treeSnapshot(t, root); !slices.Equal(before, after) {
				t.Errorf("a rejected entry must write nothing;\n before = %v\n after  = %v", before, after)
			}
			if b, readErr := os.ReadFile(filepath.Join(root, "evil.jpg")); readErr != nil || string(b) != "bystander-original" {
				t.Errorf("a rejected entry must not touch a bystander file, got %q (err %v)", b, readErr)
			}
		})
	}
}

// TestRepairStoredName_CollapsesPathComponentsBeforeThePrefix is a REGRESSION
// guard on the property that actually contains the quarantine write, and it is
// deliberately a unit test of repairStoredName rather than of QuarantineImage.
//
// validateRepairEntry now rejects a non-basename FileName before QuarantineImage
// writes anything, so an end-to-end test could no longer reach this code path
// and would pin the validation instead -- leaving the containment itself
// untested. But repairStoredName is STILL reached with unvalidated input, via
// storedNameOf, for entries read back from a hand-edited manifest. This is what
// keeps that path inside the op dir.
//
// The ordering is the subtle part and the reason this exists: filepath.Base runs
// BEFORE the "%03d-" prefix is applied. Reverse them and you get "000-../../x",
// which escapes. That is the mistake this test is here to catch.
func TestRepairStoredName_CollapsesPathComponentsBeforeThePrefix(t *testing.T) {
	for _, tc := range []struct{ fileName, want string }{
		{"fanart.jpg", "000-fanart.jpg"},
		{"../../evil.jpg", "000-evil.jpg"},
		{"../../../etc/passwd", "000-passwd"},
		{"sub/dir/fanart.jpg", "000-fanart.jpg"},
		{"/etc/passwd", "000-passwd"},
	} {
		t.Run(tc.fileName, func(t *testing.T) {
			got := repairStoredName(0, tc.fileName)
			if got != tc.want {
				t.Errorf("repairStoredName(0, %q) = %q, want %q", tc.fileName, got, tc.want)
			}
			// The real contract behind the string comparison: the result is a
			// bare name that cannot steer a join out of the op dir.
			if filepath.Base(got) != got {
				t.Errorf("stored name %q is not a bare basename -- it would escape the op dir", got)
			}
			if filepath.IsAbs(got) || strings.Contains(got, "..") {
				t.Errorf("stored name %q retains traversal material", got)
			}
		})
	}
}

// TestQuarantineImage_SameBasenameAcrossSlotsDoesNotClobber pins the stored-name
// namespacing. Two slots can share an original basename (a renumber in flight, a
// platform alias), and a flat name-keyed store would silently overwrite the
// first slot's bytes with the second's -- destroying one artwork while
// reporting two quarantined.
func TestQuarantineImage_SameBasenameAcrossSlotsDoesNotClobber(t *testing.T) {
	dir := t.TempDir()
	srcA := quarantineFixture(t, dir, "a.jpg", "slot-one-bytes")
	srcB := quarantineFixture(t, dir, "b.jpg", "slot-two-bytes")

	if err := QuarantineImage(context.Background(), dir, "op-two", srcA, RepairEntry{SlotIndex: 1, FileName: "fanart.jpg"}); err != nil {
		t.Fatalf("quarantining slot 1: %v", err)
	}
	if err := QuarantineImage(context.Background(), dir, "op-two", srcB, RepairEntry{SlotIndex: 2, FileName: "fanart.jpg"}); err != nil {
		t.Fatalf("quarantining slot 2: %v", err)
	}

	m, err := ReadRepairManifest(context.Background(), dir, "op-two")
	if err != nil {
		t.Fatalf("ReadRepairManifest: %v", err)
	}
	if len(m.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(m.Entries))
	}
	if m.Entries[0].StoredName == m.Entries[1].StoredName {
		t.Fatalf("entries sharing a basename must get distinct stored names, both = %q", m.Entries[0].StoredName)
	}

	first, err := RepairEntryBytes(context.Background(), dir, "op-two", m.Entries[0])
	if err != nil {
		t.Fatalf("reading entry 0: %v", err)
	}
	second, err := RepairEntryBytes(context.Background(), dir, "op-two", m.Entries[1])
	if err != nil {
		t.Fatalf("reading entry 1: %v", err)
	}
	if string(first) != "slot-one-bytes" || string(second) != "slot-two-bytes" {
		t.Errorf("bytes clobbered: entry0=%q entry1=%q", first, second)
	}
}

// TestConsumeRepairEntry_DropsEntryAndCleansUpWhenEmptied covers the restore
// side's bookkeeping, including the idempotent no-op that lets a retried restore
// reach a clean end state instead of failing on the second attempt.
func TestConsumeRepairEntry_DropsEntryAndCleansUpWhenEmptied(t *testing.T) {
	dir := t.TempDir()
	srcA := quarantineFixture(t, dir, "a.jpg", "aaa")
	srcB := quarantineFixture(t, dir, "b.jpg", "bbb")
	if err := QuarantineImage(context.Background(), dir, "op-three", srcA, RepairEntry{SlotIndex: 1, FileName: "a.jpg"}); err != nil {
		t.Fatalf("quarantining a: %v", err)
	}
	if err := QuarantineImage(context.Background(), dir, "op-three", srcB, RepairEntry{SlotIndex: 2, FileName: "b.jpg"}); err != nil {
		t.Fatalf("quarantining b: %v", err)
	}

	m, err := ReadRepairManifest(context.Background(), dir, "op-three")
	if err != nil {
		t.Fatalf("ReadRepairManifest: %v", err)
	}
	first, second := m.Entries[0], m.Entries[1]

	if err := ConsumeRepairEntry(context.Background(), dir, "op-three", first); err != nil {
		t.Fatalf("consuming first: %v", err)
	}
	m, err = ReadRepairManifest(context.Background(), dir, "op-three")
	if err != nil {
		t.Fatalf("re-reading manifest: %v", err)
	}
	if len(m.Entries) != 1 || m.Entries[0].StoredName != second.StoredName {
		t.Fatalf("expected only the second entry to remain, got %+v", m.Entries)
	}
	// The consumed entry's bytes are gone; the survivor's are not.
	if _, err := RepairEntryBytes(context.Background(), dir, "op-three", first); err == nil {
		t.Error("consumed entry's bytes must be removed")
	}
	if _, err := RepairEntryBytes(context.Background(), dir, "op-three", second); err != nil {
		t.Errorf("surviving entry's bytes must remain: %v", err)
	}

	// Consuming again is a no-op, not an error: restore is idempotent.
	if err := ConsumeRepairEntry(context.Background(), dir, "op-three", first); err != nil {
		t.Errorf("re-consuming a gone entry must be a no-op, got: %v", err)
	}

	if err := ConsumeRepairEntry(context.Background(), dir, "op-three", second); err != nil {
		t.Fatalf("consuming second: %v", err)
	}
	// Last entry gone -> the op dir and the repair root are cleaned up, so a
	// fully-restored library carries no empty scaffolding.
	if _, err := os.Stat(filepath.Join(dir, RepairDirName, "op-three")); !os.IsNotExist(err) {
		t.Errorf("emptied op dir must be removed; stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, RepairDirName)); !os.IsNotExist(err) {
		t.Errorf("emptied repair root must be removed; stat err = %v", err)
	}
}

// TestQuarantineImage_VanishedSourceErrorsWithoutRecordingAnEntry pins the
// crash-consistency property the manifest rests on: it must never advertise an
// entry whose bytes are not there.
//
// The source can genuinely disappear between detection and quarantine (another
// repair path, a scan, a user). If that produced a manifest entry anyway, every
// later read of the operation would fail on an entry nobody can serve, and a
// restore would report a failure for artwork that was never taken.
func TestQuarantineImage_VanishedSourceErrorsWithoutRecordingAnEntry(t *testing.T) {
	dir := t.TempDir()
	src := quarantineFixture(t, dir, "present.jpg", "bytes")
	if err := QuarantineImage(context.Background(), dir, "op-four", src, RepairEntry{SlotIndex: 0, FileName: "present.jpg"}); err != nil {
		t.Fatalf("seeding a real entry: %v", err)
	}

	err := QuarantineImage(context.Background(), dir, "op-four", filepath.Join(dir, "gone.jpg"), RepairEntry{SlotIndex: 1, FileName: "gone.jpg"})
	if err == nil {
		t.Fatal("quarantining a vanished source must error")
	}
	if !strings.Contains(err.Error(), "gone.jpg") {
		t.Errorf("the error must name the missing file, got: %v", err)
	}

	m, mErr := ReadRepairManifest(context.Background(), dir, "op-four")
	if mErr != nil {
		t.Fatalf("ReadRepairManifest: %v", mErr)
	}
	if len(m.Entries) != 1 || m.Entries[0].FileName != "present.jpg" {
		t.Errorf("a failed quarantine must record no entry, manifest holds %+v", m.Entries)
	}
}

// TestConsumeRepairEntry_KeepsRepairRootWhileAnotherOpHoldsEntries pins that
// emptying one operation never tears the root out from under a concurrent one.
// Losing the root would orphan the other op's quarantined artwork.
func TestConsumeRepairEntry_KeepsRepairRootWhileAnotherOpHoldsEntries(t *testing.T) {
	dir := t.TempDir()
	srcA := quarantineFixture(t, dir, "a.jpg", "aaa")
	srcB := quarantineFixture(t, dir, "b.jpg", "bbb")
	if err := QuarantineImage(context.Background(), dir, "op-alpha", srcA, RepairEntry{SlotIndex: 0, FileName: "a.jpg"}); err != nil {
		t.Fatalf("quarantining into op-alpha: %v", err)
	}
	if err := QuarantineImage(context.Background(), dir, "op-beta", srcB, RepairEntry{SlotIndex: 0, FileName: "b.jpg"}); err != nil {
		t.Fatalf("quarantining into op-beta: %v", err)
	}

	m, err := ReadRepairManifest(context.Background(), dir, "op-alpha")
	if err != nil {
		t.Fatalf("ReadRepairManifest: %v", err)
	}
	// Emptying op-alpha removes its own dir but must leave the root, because
	// op-beta still lives under it.
	if err := ConsumeRepairEntry(context.Background(), dir, "op-alpha", m.Entries[0]); err != nil {
		t.Fatalf("consuming op-alpha's only entry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, RepairDirName, "op-alpha")); !os.IsNotExist(err) {
		t.Errorf("the emptied op dir must be removed; stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, RepairDirName)); err != nil {
		t.Fatalf("the repair root must survive while another op holds entries: %v", err)
	}
	beta, err := ReadRepairManifest(context.Background(), dir, "op-beta")
	if err != nil || beta == nil || len(beta.Entries) != 1 {
		t.Fatalf("op-beta must be intact, got %+v (err %v)", beta, err)
	}
	data, err := RepairEntryBytes(context.Background(), dir, "op-beta", beta.Entries[0])
	if err != nil || string(data) != "bbb" {
		t.Errorf("op-beta's bytes must survive, got %q (err %v)", data, err)
	}
}

// TestReadRepairManifest_MalformedIsAnErrorNotAnEmptyManifest pins the
// fail-loudly contract. Returning an empty manifest over unreadable JSON would
// report "nothing to restore" while the bytes sit recoverable on disk -- a
// false-green in the one path that exists to recover data.
func TestReadRepairManifest_MalformedIsAnErrorNotAnEmptyManifest(t *testing.T) {
	dir := t.TempDir()
	opDir := filepath.Join(dir, RepairDirName, "op-bad")
	if err := os.MkdirAll(opDir, 0o755); err != nil {
		t.Fatalf("creating op dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(opDir, repairManifestName), []byte("{not json"), 0o644); err != nil {
		t.Fatalf("writing malformed manifest: %v", err)
	}

	m, err := ReadRepairManifest(context.Background(), dir, "op-bad")
	if err == nil {
		t.Fatalf("a malformed manifest must be an error, got manifest %+v", m)
	}
	if !strings.Contains(err.Error(), "decoding repair manifest") {
		t.Errorf("expected a decode error naming the manifest, got: %v", err)
	}
}

// TestReadRepairManifest_MissingOpIsNotAnError distinguishes "no such operation"
// from "broken operation": the former is an ordinary empty result, the latter is
// the error above.
func TestReadRepairManifest_MissingOpIsNotAnError(t *testing.T) {
	dir := t.TempDir()
	m, err := ReadRepairManifest(context.Background(), dir, "op-absent")
	if err != nil {
		t.Fatalf("a missing op must not error: %v", err)
	}
	if m != nil {
		t.Errorf("a missing op must yield a nil manifest, got %+v", m)
	}
}

// TestListRepairOps_SkipsIdsThisPackageCouldNotHaveWritten proves the listing
// never hands an unsanitized directory name back to a caller that would join it
// into a path.
func TestListRepairOps_SkipsIdsThisPackageCouldNotHaveWritten(t *testing.T) {
	dir := t.TempDir()
	src := quarantineFixture(t, dir, "fanart.jpg", "bytes")
	if err := QuarantineImage(context.Background(), dir, "op-legit", src, RepairEntry{SlotIndex: 0, FileName: "fanart.jpg"}); err != nil {
		t.Fatalf("QuarantineImage: %v", err)
	}
	// A directory nothing in this package could have created.
	if err := os.MkdirAll(filepath.Join(dir, RepairDirName, "Not_Valid"), 0o755); err != nil {
		t.Fatalf("creating rogue dir: %v", err)
	}

	ops, err := ListRepairOps(dir)
	if err != nil {
		t.Fatalf("ListRepairOps: %v", err)
	}
	if len(ops) != 1 || ops[0] != "op-legit" {
		t.Errorf("ListRepairOps = %v, want only [op-legit]", ops)
	}
}

// TestSetRepairEntryPlatformTargets_RecordsOntoTheMatchingEntry pins the wiring
// gap this closes: a slot is quarantined (and its manifest entry written)
// BEFORE the platform delete runs, so the platform items the backdrop was
// deleted from can only be recorded afterward, and a restore reads them to know
// where to re-upload. The entry is matched by stored name, and the targets are
// identity (connection + platform artist id), never an ordinal.
func TestSetRepairEntryPlatformTargets_RecordsOntoTheMatchingEntry(t *testing.T) {
	dir := t.TempDir()
	src := quarantineFixture(t, dir, "fanart2.jpg", "polluted-bytes")
	entry := RepairEntry{SlotIndex: 1, FileName: "fanart2.jpg", PHash: "abc123"}
	if err := QuarantineImage(context.Background(), dir, "op-one", src, entry); err != nil {
		t.Fatalf("QuarantineImage: %v", err)
	}

	targets := []RepairPlatformTarget{
		{ConnectionID: "conn-emby", PlatformArtistID: "emby-42"},
		{ConnectionID: "conn-jf", PlatformArtistID: "jf-99"},
	}
	// Match by the same fields the caller (the rule pipeline) holds: it does not
	// know the derived StoredName, so pass an entry describing the slot.
	if err := SetRepairEntryPlatformTargets(context.Background(), dir, "op-one", RepairEntry{SlotIndex: 1, FileName: "fanart2.jpg"}, targets); err != nil {
		t.Fatalf("SetRepairEntryPlatformTargets: %v", err)
	}

	m, err := ReadRepairManifest(context.Background(), dir, "op-one")
	if err != nil {
		t.Fatalf("ReadRepairManifest: %v", err)
	}
	if m == nil || len(m.Entries) != 1 {
		t.Fatalf("expected 1 entry, got %+v", m)
	}
	got := m.Entries[0].PlatformTargets
	if len(got) != 2 || got[0] != targets[0] || got[1] != targets[1] {
		t.Errorf("platform targets not recorded: %+v", got)
	}
	// The rest of the entry is untouched (this is a targeted field update).
	if m.Entries[0].PHash != "abc123" || m.Entries[0].SlotIndex != 1 {
		t.Errorf("update must not disturb the rest of the entry: %+v", m.Entries[0])
	}
}

// TestSetRepairEntryPlatformTargets_EmptyTargetsIsANoOp asserts an empty target
// set never rewrites the manifest: there is nothing to record, and a rewrite
// would only churn the file.
func TestSetRepairEntryPlatformTargets_EmptyTargetsIsANoOp(t *testing.T) {
	dir := t.TempDir()
	src := quarantineFixture(t, dir, "fanart.jpg", "bytes")
	entry := RepairEntry{SlotIndex: 0, FileName: "fanart.jpg"}
	if err := QuarantineImage(context.Background(), dir, "op-one", src, entry); err != nil {
		t.Fatalf("QuarantineImage: %v", err)
	}
	if err := SetRepairEntryPlatformTargets(context.Background(), dir, "op-one", entry, nil); err != nil {
		t.Fatalf("empty targets must be a clean no-op, got: %v", err)
	}
	m, _ := ReadRepairManifest(context.Background(), dir, "op-one")
	if m == nil || len(m.Entries) != 1 || len(m.Entries[0].PlatformTargets) != 0 {
		t.Errorf("empty targets must not add any: %+v", m)
	}
}

// TestSetRepairEntryPlatformTargets_NoMatchingEntryIsAnError: the caller
// records targets right after its own removal, so a missing entry means the
// restore targets were NOT saved. Returning nil there made lost targets look
// saved (it was once a benign no-op, mirroring ConsumeRepairEntry); the
// manifest must stay untouched.
func TestSetRepairEntryPlatformTargets_NoMatchingEntryIsAnError(t *testing.T) {
	dir := t.TempDir()
	src := quarantineFixture(t, dir, "fanart.jpg", "bytes")
	if err := QuarantineImage(context.Background(), dir, "op-one", src, RepairEntry{SlotIndex: 0, FileName: "fanart.jpg"}); err != nil {
		t.Fatalf("QuarantineImage: %v", err)
	}
	// A slot the manifest does not carry.
	err := SetRepairEntryPlatformTargets(context.Background(), dir, "op-one",
		RepairEntry{SlotIndex: 7, FileName: "nope.jpg"},
		[]RepairPlatformTarget{{ConnectionID: "c", PlatformArtistID: "p"}})
	if err == nil {
		t.Error("a non-matching entry must be an error: the targets were not saved")
	}
	m, _ := ReadRepairManifest(context.Background(), dir, "op-one")
	if m == nil || len(m.Entries) != 1 || len(m.Entries[0].PlatformTargets) != 0 {
		t.Errorf("no entry should have been modified: %+v", m)
	}
}

// TestSetRepairEntryPlatformTargets_MissingManifestIsAnError: no manifest for
// the operation likewise means nothing was saved.
func TestSetRepairEntryPlatformTargets_MissingManifestIsAnError(t *testing.T) {
	dir := t.TempDir()
	if m, err := ReadRepairManifest(context.Background(), dir, "op-none"); err != nil || m != nil {
		t.Fatalf("precondition: no manifest must exist, got %+v, %v", m, err)
	}
	err := SetRepairEntryPlatformTargets(context.Background(), dir, "op-none",
		RepairEntry{SlotIndex: 0, FileName: "fanart.jpg"},
		[]RepairPlatformTarget{{ConnectionID: "c", PlatformArtistID: "p"}})
	if err == nil {
		t.Error("a missing manifest must be an error: the targets were not saved")
	}
}

// TestSetRepairEntryPlatformTargets_RejectsATraversingOpID pins that the op-id
// sanitizer guards this mutator too, before any path is joined.
func TestSetRepairEntryPlatformTargets_RejectsATraversingOpID(t *testing.T) {
	dir := t.TempDir()
	err := SetRepairEntryPlatformTargets(context.Background(), dir, "../escape",
		RepairEntry{SlotIndex: 0, FileName: "fanart.jpg"},
		[]RepairPlatformTarget{{ConnectionID: "c", PlatformArtistID: "p"}})
	if err == nil {
		t.Fatal("a traversing op id must be rejected")
	}
}

// TestQuarantineImageVerified_RefusesChangedSource: a swapped file is refused.
func TestQuarantineImageVerified_RefusesChangedSource(t *testing.T) {
	dir := t.TempDir()
	src := quarantineFixture(t, dir, "fanart2.jpg", "verified-bytes")
	sum := sha256.Sum256([]byte("verified-bytes"))
	want := hex.EncodeToString(sum[:])
	if err := os.WriteFile(src, []byte("swapped-bytes"), 0o644); err != nil { // swapped after verification
		t.Fatal(err)
	}
	entry := RepairEntry{SlotIndex: 1, FileName: "fanart2.jpg"}
	if err := QuarantineImageVerified(context.Background(), dir, "op-swap", src, entry, want); !errors.Is(err, ErrQuarantineSourceChanged) {
		t.Fatalf("err = %v, want ErrQuarantineSourceChanged", err)
	}
	if m, _ := ReadRepairManifest(context.Background(), dir, "op-swap"); m != nil && len(m.Entries) != 0 {
		t.Errorf("a refused quarantine must store nothing: %+v", m)
	}
}

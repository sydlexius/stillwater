package rule

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// swapRestoreLink installs fn as the restore link call for one test (no t.Parallel).
func swapRestoreLink(t *testing.T, fn func(oldname, newname string) error) {
	t.Helper()
	orig := restoreLink
	restoreLink = fn
	t.Cleanup(func() { restoreLink = orig })
}

// swapSlot makes the pHash back-out see fanart2.jpg change after verification,
// so its tomb must be rolled back; occupy also takes the path right after staging.
func swapSlot(t *testing.T, p *Pipeline, occupy bool) {
	t.Helper()
	p.stageHook = func(point, path string) {
		switch {
		case filepath.Base(path) != "fanart2.jpg":
		case point == "before_rename":
			writeAt(t, path, pollutionJPEG(t, 9))
		case point == "after_rename" && occupy:
			writeAt(t, path, pollutionJPEG(t, 8))
		}
	}
}

// TestRestoreTomb_NewWriterAfterOccupancyCheckIsNotOverwritten lets another
// writer create the original path at the last moment before the restore. The
// writer's bytes must survive, the tomb keeps the swapped bytes, and the artist
// rolls back with a failure. A check-then-rename restore overwrites the file.
func TestRestoreTomb_NewWriterAfterOccupancyCheckIsNotOverwritten(t *testing.T) {
	p, db := newPHashRepairPipeline(t)
	dirA := seedTwoPollutedLibrary(t, db)
	swapSlot(t, p, false)
	swapRestoreLink(t, func(oldname, newname string) error {
		if filepath.Base(newname) == "fanart2.jpg" {
			writeAt(t, newname, pollutionJPEG(t, 8))
		}
		return os.Link(oldname, newname)
	})
	res := remediateA(t, p, PHashRemediateOpts{})
	if res.Failures != 1 || res.SlotsRemoved != 0 {
		t.Fatalf("failures=%d removed=%d, want 1 and 0", res.Failures, res.SlotsRemoved)
	}
	fileHolds(t, dirA, "fanart2.jpg", 8)
	fileHolds(t, dirA, "fanart2.jpg"+phashTombSuffix, 9)
}

// TestRestoreTomb_LinkUnsupportedFallsBackToRename covers filesystems that
// cannot hard-link (SMB, exFAT): the rollback must still restore the file, and
// must still refuse an occupied path.
func TestRestoreTomb_LinkUnsupportedFallsBackToRename(t *testing.T) {
	noLink := func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.ENOTSUP}
	}
	t.Run("restores by rename", func(t *testing.T) {
		p, db := newPHashRepairPipeline(t)
		dirA := seedTwoPollutedLibrary(t, db)
		swapSlot(t, p, false)
		swapRestoreLink(t, noLink)
		res := remediateA(t, p, PHashRemediateOpts{})
		if res.SlotsRemoved != 1 || res.SlotsSkipped != 1 || res.Failures != 0 {
			t.Fatalf("removed=%d skipped=%d failures=%d, want 1, 1, 0", res.SlotsRemoved, res.SlotsSkipped, res.Failures)
		}
		fileHolds(t, dirA, "fanart2.jpg", 9)
	})
	t.Run("still refuses an occupied path", func(t *testing.T) {
		p, db := newPHashRepairPipeline(t)
		dirA := seedTwoPollutedLibrary(t, db)
		swapSlot(t, p, true)
		swapRestoreLink(t, noLink)
		res := remediateA(t, p, PHashRemediateOpts{})
		if res.Failures != 1 || res.SlotsRemoved != 0 {
			t.Fatalf("failures=%d removed=%d, want 1 and 0", res.Failures, res.SlotsRemoved)
		}
		fileHolds(t, dirA, "fanart2.jpg", 8)
		fileHolds(t, dirA, "fanart2.jpg"+phashTombSuffix, 9)
	})
}

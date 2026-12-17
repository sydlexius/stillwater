package rule

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	img "github.com/sydlexius/stillwater/internal/image"
)

// linkErr is what a link call returns when it fails with errno e.
func linkErr(e syscall.Errno) func(oldname, newname string) error {
	return func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: e}
	}
}

// restoreRun makes fanart2.jpg change after verification, so its tomb must be
// rolled back (occupy also takes the path right after staging), with the given
// link and no-replace rename calls (nil keeps the real one; no t.Parallel).
func restoreRun(t *testing.T, occupy bool, link, rename func(a, b string) error) (string, PHashRemediateResult) {
	t.Helper()
	p, db := newPHashRepairPipeline(t)
	dirA := seedTwoPollutedLibrary(t, db)
	p.stageHook = func(point, path string) {
		switch {
		case filepath.Base(path) != "fanart2.jpg":
		case point == "before_rename":
			writeAt(t, path, pollutionJPEG(t, 9))
		case point == "after_rename" && occupy:
			writeAt(t, path, pollutionJPEG(t, 8))
		}
	}
	origLink, origRename := restoreLink, restoreRename
	t.Cleanup(func() { restoreLink, restoreRename = origLink, origRename })
	if link != nil {
		restoreLink = link
	}
	if rename != nil {
		restoreRename = rename
	}
	return dirA, remediateA(t, p, PHashRemediateOpts{})
}

// writerThen returns a link or rename call that first lets another writer
// create the destination, then runs the real call: the last-moment race.
func writerThen(t *testing.T, real func(a, b string) error) func(a, b string) error {
	return func(a, b string) error {
		if filepath.Base(b) == "fanart2.jpg" {
			writeAt(t, b, pollutionJPEG(t, 8))
		}
		return real(a, b)
	}
}

// TestRestoreTomb_NewWriterAfterOccupancyCheckIsNotOverwritten lets another
// writer create the original path at the last moment before the link. The
// writer's bytes survive, the tomb keeps the swapped bytes, and the artist rolls
// back with a failure. A check-then-rename restore overwrites the file.
func TestRestoreTomb_NewWriterAfterOccupancyCheckIsNotOverwritten(t *testing.T) {
	dirA, res := restoreRun(t, false, writerThen(t, os.Link), nil)
	if res.Failures != 1 || res.SlotsRemoved != 0 {
		t.Fatalf("failures=%d removed=%d, want 1 and 0", res.Failures, res.SlotsRemoved)
	}
	fileHolds(t, dirA, "fanart2.jpg", 8)
	fileHolds(t, dirA, "fanart2.jpg"+phashTombSuffix, 9)
}

// TestRestoreTomb_WithoutHardLinks covers filesystems that cannot link (SMB,
// exFAT) or refuse it: the rollback goes through the atomic no-replace rename
// and never overwrites. Variants are 9 (swapped bytes), 8 (a new writer's), and
// -1 (no file).
func TestRestoreTomb_WithoutHardLinks(t *testing.T) {
	noRename := func(a, b string) error { return errors.ErrUnsupported }
	cases := []struct {
		name             string
		occupy           bool
		link, rename     func(a, b string) error
		removed, skipped int
		failures         int
		orig, tomb       int
	}{
		{"path free: restored by the real rename", false, linkErr(syscall.ENOTSUP), nil, 1, 1, 0, 9, -1},
		{"EPERM from the link: restored", false, linkErr(syscall.EPERM), nil, 1, 1, 0, 9, -1},
		{"path occupied: refused", true, linkErr(syscall.ENOTSUP), nil, 0, 0, 1, 8, 9},
		{"writer just before the rename: not overwritten", false, linkErr(syscall.ENOTSUP), writerThen(t, img.RenameNoReplace), 0, 0, 1, 8, 9},
		{"no atomic rename either: tomb kept, nothing lost", false, linkErr(syscall.ENOTSUP), noRename, 0, 0, 1, -1, 9},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dirA, res := restoreRun(t, tc.occupy, tc.link, tc.rename)
			if res.SlotsRemoved != tc.removed || res.SlotsSkipped != tc.skipped || res.Failures != tc.failures {
				t.Fatalf("removed=%d skipped=%d failures=%d, want %d, %d, %d", res.SlotsRemoved, res.SlotsSkipped,
					res.Failures, tc.removed, tc.skipped, tc.failures)
			}
			for name, variant := range map[string]int{"fanart2.jpg": tc.orig, "fanart2.jpg" + phashTombSuffix: tc.tomb} {
				if variant >= 0 {
					fileHolds(t, dirA, name, variant)
				} else if _, err := os.Lstat(filepath.Join(dirA, name)); !os.IsNotExist(err) {
					t.Errorf("%s should be absent: %v", name, err)
				}
			}
		})
	}
}

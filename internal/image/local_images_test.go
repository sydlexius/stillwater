package image

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// writeFanartFile writes a distinct fanart fixture file in dir.
func writeFanartFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("writing %s: %v", name, err)
	}
}

// TestListLocalImages_ListsEveryImageName covers the F1 core: every regular
// image file in the artist folder, whatever its name or extension casing,
// plus the extrafanart subfolder, with followed sizes.
func TestListLocalImages_ListsEveryImageName(t *testing.T) {
	dir := t.TempDir()
	writeFanartFile(t, dir, "fanart.jpg", "aaa")
	writeFanartFile(t, dir, "folder.JPG", "bbbb")
	writeFanartFile(t, dir, "stray.jpeg", "ccccc")
	writeFanartFile(t, dir, "notes.txt", "not-an-image")
	writeFanartFile(t, dir, ".hidden.png", "dotfile")
	if err := os.MkdirAll(filepath.Join(dir, "extrafanart"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFanartFile(t, dir, filepath.Join("extrafanart", "more.png"), "dddddd")

	got, _, err := ListLocalImages(context.Background(), dir, false)
	if err != nil {
		t.Fatalf("ListLocalImages: %v", err)
	}
	var names []string
	for _, f := range got {
		names = append(names, filepath.Base(f.Path))
	}
	sort.Strings(names)
	want := []string{".hidden.png", "fanart.jpg", "folder.JPG", "more.png", "stray.jpeg"}
	if len(names) != len(want) {
		t.Fatalf("names = %v, want %v (notes.txt excluded)", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("names = %v, want %v", names, want)
		}
	}
}

// TestListLocalImages_DoubtAborts: a missing artist directory or a dangling
// symlink aborts the listing instead of returning a partial list.
func TestListLocalImages_DoubtAborts(t *testing.T) {
	ctx := context.Background()
	if _, _, err := ListLocalImages(ctx, filepath.Join(t.TempDir(), "absent"), false); err == nil {
		t.Error("a missing artist directory must be an error, not an empty list")
	}
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "gone.jpg"), filepath.Join(dir, "dangling.jpg")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, _, err := ListLocalImages(ctx, dir, false); err == nil {
		t.Error("a dangling symlink must be doubt (error), not silently skipped")
	}
}

// TestHeldLocally_SizesFirst: only files whose size equals a candidate's are
// read (the read seam counts), and a same-size file with other bytes does not
// match.
func TestHeldLocally_SizesFirst(t *testing.T) {
	dir := t.TempDir()
	writeFanartFile(t, dir, "fanart.jpg", "aaa")    // size 3: never read
	writeFanartFile(t, dir, "other.jpg", "bbbbbbb") // size 7, the match

	reads := 0
	orig := removalReadFile
	removalReadFile = func(ctx context.Context, path string) ([]byte, error) {
		reads++
		return readFileBounded(ctx, path)
	}
	t.Cleanup(func() { removalReadFile = orig })

	held, _, err := HeldLocally(context.Background(), dir, []HashSize{
		{Size: 7, Hash: ContentHash([]byte("bbbbbbb"))},
		{Size: 7, Hash: ContentHash([]byte("zzzzzzz"))}, // same size, other bytes
	}, false)
	if err != nil || !held[0] || held[1] {
		t.Fatalf("held = %v (err %v), want [true false]", held, err)
	}
	if reads != 1 {
		t.Errorf("read %d files, want 1 (only the equal-size file may be read)", reads)
	}
}

// TestHeldLocally_HiddenExtrafanartCopyCounts (fix N5): a dotfile inside
// extrafanart/ still holds the returned bytes, so it must count as a survivor
// in BOTH modes: lenient (the scan keeps the record) and strict (the recorder
// writes none).
func TestHeldLocally_HiddenExtrafanartCopyCounts(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "extrafanart"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeFanartFile(t, dir, filepath.Join("extrafanart", ".restored.JPG"), "restored-bytes")
	cand := []HashSize{{Size: int64(len("restored-bytes")), Hash: ContentHash([]byte("restored-bytes"))}}

	for _, lenient := range []bool{false, true} {
		held, _, err := HeldLocally(context.Background(), dir, cand, lenient)
		if err != nil || len(held) != 1 || !held[0] {
			t.Errorf("lenient=%v: held = %v (err %v), want [true]: a hidden extrafanart copy still holds the bytes", lenient, held, err)
		}
	}
}

// TestHeldLocally_ReadErrorOnEqualSizeFile (fix N5): a READ failure (not a stat
// failure, and independent of file modes, so it holds when CI runs as root).
// Lenient mode reports the unreadable file as skipped and still finds another
// readable match; strict mode returns the error.
func TestHeldLocally_ReadErrorOnEqualSizeFile(t *testing.T) {
	dir := t.TempDir()
	writeFanartFile(t, dir, "locked.jpg", "same-size-1") // read fails
	writeFanartFile(t, dir, "back.jpg", "same-size-2")   // the readable match
	cand := []HashSize{{Size: 11, Hash: ContentHash([]byte("same-size-2"))}}

	errSentinel := errors.New("sentinel read failure")
	orig := removalReadFile
	removalReadFile = func(ctx context.Context, path string) ([]byte, error) {
		if filepath.Base(path) == "locked.jpg" {
			return nil, errSentinel
		}
		return readFileBounded(ctx, path)
	}
	t.Cleanup(func() { removalReadFile = orig })

	held, skipped, err := HeldLocally(context.Background(), dir, cand, true)
	if err != nil || len(held) != 1 || !held[0] {
		t.Fatalf("lenient: held = %v (err %v), want [true] despite the unreadable file", held, err)
	}
	if len(skipped) != 1 || skipped[0] != "locked.jpg" {
		t.Errorf("lenient skipped = %v, want [locked.jpg]", skipped)
	}
	if _, _, err := HeldLocally(context.Background(), dir, cand, false); !errors.Is(err, errSentinel) {
		t.Errorf("strict err = %v, want the sentinel read error", err)
	}
}

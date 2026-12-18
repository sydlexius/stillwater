package image

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// LocalImage is one regular image file in an artist folder's root or extrafanart/.
type LocalImage struct {
	Path string
	Size int64 // of the file itself, following symlinks
}

// ListLocalImages enumerates every image file in an artist folder's root and
// its extrafanart/ subfolder (the only backdrop locations the platforms read;
// other subfolders are not listed), so a caller deciding whether removed bytes
// are still local compares against the REAL population instead of only the
// fanart-named slots
// DiscoverFanart matches (#3175 S2c fix F1): every regular .jpg/.jpeg/.png
// (case-insensitive) directly in dir whatever its name, plus the image files
// of the extrafanart subfolder Stillwater treats as fanart storage. Hidden
// files count too: any extra survivor only means fewer records, the safe side.
//
// Symlinks are followed (os.Stat). STRICT mode (lenient false): doubt aborts
// with an error rather than a partial list ("do not record"). LENIENT mode is
// for the scan-time clear (fix N1): unstattable files and an unreadable
// extrafanart folder are skipped and returned by name. Failing to read dir
// itself always aborts. ctx bounds each directory read (#2689).
func ListLocalImages(ctx context.Context, dir string, lenient bool) (files []LocalImage, skipped []string, err error) {
	entries, err := readDirCtx(ctx, dir)
	if err != nil {
		return nil, nil, fmt.Errorf("reading artist directory %s: %w", dir, err)
	}
	paths := imagePaths(dir, entries)
	subdir, err := listExtraFanartImages(ctx, dir)
	if err != nil {
		if !lenient {
			return nil, nil, err
		}
		skipped = append(skipped, "extrafanart")
	}
	for _, p := range append(paths, subdir...) {
		info, statErr := os.Stat(p) // follows symlinks; a dangling one is doubt
		if statErr != nil {
			if !lenient {
				return nil, nil, fmt.Errorf("stating %s: %w", filepath.Base(p), statErr)
			}
			skipped = append(skipped, filepath.Base(p))
			continue
		}
		if info.Mode().IsRegular() {
			files = append(files, LocalImage{Path: p, Size: info.Size()})
		}
	}
	return files, skipped, nil
}

// listExtraFanartImages lists the image files of dir's extrafanart subfolder,
// HIDDEN ones included (a dotfile there still holds bytes that came back, so
// it must count as a survivor). ListArtworkSubdirFiles skips dotfiles
// for its other callers, so this local listing keeps that helper unchanged.
// An absent folder is an empty result; any other read error is returned.
func listExtraFanartImages(ctx context.Context, dir string) ([]string, error) {
	sub := filepath.Join(dir, "extrafanart")
	entries, err := readDirCtx(ctx, sub)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading artwork subdirectory %s: %w", sub, err)
	}
	return imagePaths(sub, entries), nil
}

// imagePaths returns the non-directory .jpg/.jpeg/.png entries (any case,
// hidden files included) as paths under dir.
func imagePaths(dir string, entries []os.DirEntry) []string {
	var paths []string
	for _, entry := range entries {
		switch strings.ToLower(filepath.Ext(entry.Name())) {
		case ".jpg", ".jpeg", ".png":
			if !entry.IsDir() {
				paths = append(paths, filepath.Join(dir, entry.Name()))
			}
		}
	}
	return paths
}

// removalReadFile reads a file's bytes for a removal decision (the recorder's
// pre-unlink hash and HeldLocally's size-first compares). A variable so a test
// can substitute a slow reader.
var removalReadFile = readFileBounded

// HashSize is one candidate pair: the sha256 hex of some bytes and the size
// those bytes had. The size is the cheap pre-filter: only local files of
// exactly that size are ever read and hashed.
type HashSize struct {
	Size int64
	Hash string
}

// HeldLocally reports, for each candidate, whether any local image under dir
// holds exactly those bytes. The directory is listed ONCE and a file is read
// only when its size equals some candidate's. Strict mode: any listing, stat,
// or read error is returned with no results ("could not tell" = do not record,
// #3175 S2c fix F1). Lenient mode (fix N1, the scan-time clear): entries it
// cannot stat or read are skipped and returned by name and every hash it did
// see is reported; clearing on bytes actually observed is always safe.
func HeldLocally(ctx context.Context, dir string, candidates []HashSize, lenient bool) (held []bool, skipped []string, err error) {
	files, skipped, err := ListLocalImages(ctx, dir, lenient)
	if err != nil {
		return nil, nil, err
	}
	wantedSize := make(map[int64]bool, len(candidates))
	for _, c := range candidates {
		wantedSize[c.Size] = true
	}
	present := make(map[string]bool, len(files))
	for _, f := range files {
		if !wantedSize[f.Size] {
			continue
		}
		data, err := removalReadFile(ctx, f.Path)
		if err != nil {
			if !lenient {
				return nil, nil, fmt.Errorf("reading %s to compare: %w", filepath.Base(f.Path), err)
			}
			skipped = append(skipped, filepath.Base(f.Path))
			continue
		}
		present[ContentHash(data)] = true
	}
	held = make([]bool, len(candidates))
	for i, c := range candidates {
		held[i] = present[c.Hash]
	}
	return held, skipped, nil
}

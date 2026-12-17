package image

import (
	"fmt"
	"path/filepath"
)

// RenameNoReplace atomically renames src to dst, failing with an error that
// satisfies errors.Is(err, fs.ErrExist) instead of replacing a file at dst. It
// reuses the primitive behind the extra-fanart move (renameat2 RENAME_NOREPLACE
// on Linux, RENAME_EXCL on macOS). Any other error means nothing was renamed
// (no atomic no-replace rename here, or a real failure): never retry with
// os.Rename, which overwrites.
func RenameNoReplace(src, dst string) error {
	srcFd, err := openDirFd(filepath.Dir(src), false)
	if err != nil {
		return fmt.Errorf("opening %s for a no-replace rename: %w", filepath.Dir(src), err)
	}
	defer closeFd(srcFd)
	dstFd, err := openDirFd(filepath.Dir(dst), false)
	if err != nil {
		return fmt.Errorf("opening %s for a no-replace rename: %w", filepath.Dir(dst), err)
	}
	defer closeFd(dstFd)
	return renameNoReplace(srcFd, filepath.Base(src), dstFd, filepath.Base(dst))
}

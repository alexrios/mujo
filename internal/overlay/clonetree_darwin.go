//go:build darwin

package overlay

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func checkCloneFS(srcClean, parent string) error {
	var srcFS, dstFS unix.Statfs_t
	if err := unix.Statfs(srcClean, &srcFS); err != nil {
		return fmt.Errorf("clonetree statfs %s: %w", srcClean, err)
	}
	if err := unix.Statfs(parent, &dstFS); err != nil {
		return fmt.Errorf("clonetree statfs %s: %w", parent, err)
	}
	srcType := string(bytes.TrimRight(srcFS.Fstypename[:], "\x00"))
	dstType := string(bytes.TrimRight(dstFS.Fstypename[:], "\x00"))
	if srcType != "apfs" || dstType != "apfs" {
		return fmt.Errorf("%w: APFS is required for CoW clone (src=%q, dst=%q)", ErrCoWUnsupported, srcType, dstType)
	}

	var srcSt, dstSt unix.Stat_t
	if err := unix.Stat(srcClean, &srcSt); err != nil {
		return fmt.Errorf("clonetree stat %s: %w", srcClean, err)
	}
	if err := unix.Stat(parent, &dstSt); err != nil {
		return fmt.Errorf("clonetree stat %s: %w", parent, err)
	}
	if srcSt.Dev != dstSt.Dev {
		return fmt.Errorf("%w: src %s and dst %s are on different APFS volumes (%w)", ErrCoWUnsupported, srcClean, parent, unix.EXDEV)
	}

	return nil
}

func cloneTree(srcClean, dstClean string, _ os.FileInfo) error {
	if err := unix.Clonefile(srcClean, dstClean, unix.CLONE_NOFOLLOW); err != nil {
		if errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
			return fmt.Errorf("%w: clonefile %s -> %s: %w", ErrCoWUnsupported, srcClean, dstClean, err)
		}
		return fmt.Errorf("clonetree clonefile %s -> %s: %w", srcClean, dstClean, err)
	}
	return nil
}

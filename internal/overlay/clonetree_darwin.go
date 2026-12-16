//go:build darwin

package overlay

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// CloneTree creates a copy-on-write clone of directory src at dst using APFS clonefile(2).
// Returns ErrCoWUnsupported if src or dst is not on APFS or if they reside on different volumes.
func CloneTree(src, dst string) error {
	if src == "" || dst == "" {
		return fmt.Errorf("clonetree: src and dst are required")
	}
	srcClean, err := filepath.Abs(src)
	if err != nil {
		return fmt.Errorf("clonetree abs src %s: %w", src, err)
	}
	dstClean, err := filepath.Abs(dst)
	if err != nil {
		return fmt.Errorf("clonetree abs dst %s: %w", dst, err)
	}

	srcInfo, err := os.Stat(srcClean)
	if err != nil {
		return fmt.Errorf("clonetree stat %s: %w", srcClean, err)
	}
	if !srcInfo.IsDir() {
		return fmt.Errorf("clonetree: source %s is not a directory", srcClean)
	}
	if _, err := os.Lstat(dstClean); err == nil {
		return fmt.Errorf("clonetree: destination %s already exists: %w", dstClean, os.ErrExist)
	}

	parent := filepath.Dir(dstClean)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("clonetree mkdir %s: %w", parent, err)
	}

	var srcFS, dstFS unix.Statfs_t
	if err := unix.Statfs(srcClean, &srcFS); err != nil {
		return fmt.Errorf("clonetree statfs %s: %w", srcClean, err)
	}
	if err := unix.Statfs(parent, &dstFS); err != nil {
		return fmt.Errorf("clonetree statfs %s: %w", parent, err)
	}
	srcType := fsTypeName(srcFS.Fstypename[:])
	dstType := fsTypeName(dstFS.Fstypename[:])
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
		return fmt.Errorf("%w: src %s and dst %s are on different APFS volumes (%w)", ErrCoWUnsupported, srcClean, dstClean, unix.EXDEV)
	}

	if err := unix.Clonefile(srcClean, dstClean, 0); err != nil {
		if errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
			return fmt.Errorf("%w: clonefile %s -> %s: %w", ErrCoWUnsupported, srcClean, dstClean, err)
		}
		return fmt.Errorf("clonetree clonefile %s -> %s: %w", srcClean, dstClean, err)
	}
	return nil
}

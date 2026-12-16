//go:build darwin

package overlay

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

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
	if err := restoreHardlinks(srcClean, dstClean); err != nil {
		_ = RemoveAllForce(dstClean)
		return err
	}
	return nil
}

// Recursive APFS clones give each name its own inode. Reconnect siblings
// inside the clone, never linking a cloned file back to the source.
func restoreHardlinks(src, dst string) error {
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()
	seen := make(map[[2]uint64]string)
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		if st.Nlink < 2 {
			return nil
		}
		name, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		key := [2]uint64{uint64(st.Dev), st.Ino}
		first, ok := seen[key]
		if !ok {
			seen[key] = name
			return nil
		}
		dir := filepath.Dir(name)
		parent, err := root.Stat(dir)
		if err != nil {
			return err
		}
		mode := parent.Mode()
		if mode.Perm()&0700 != 0700 {
			if err := root.Chmod(dir, mode|0700); err != nil {
				return err
			}
		}
		if err := root.Remove(name); err != nil {
			return err
		}
		if err := root.Link(first, name); err != nil {
			return err
		}
		if mode.Perm()&0700 != 0700 {
			return root.Chmod(dir, mode)
		}
		return nil
	})
}

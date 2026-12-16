package cas

import (
	"bytes"
	"os"

	"golang.org/x/sys/unix"
)

// APFS needs a new destination path. A cache entry represents file data
// only, so never publish a clone with the source's extended attributes.
func cloneCachePath(src, dst string, mode uint32) bool {
	if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW|unix.CLONE_NOOWNERCOPY); err != nil {
		return false
	}
	info, err := os.Lstat(dst)
	if err != nil || !info.Mode().IsRegular() || cleanCacheClone(dst, mode) != nil {
		_ = os.Remove(dst)
		return false
	}
	return true
}

func cleanCacheClone(path string, mode uint32) error {
	size, err := unix.Llistxattr(path, nil)
	if err != nil {
		return err
	}
	if size > 0 {
		names := make([]byte, size)
		n, err := unix.Llistxattr(path, names)
		if err != nil {
			return err
		}
		if err := os.Chmod(path, 0600); err != nil {
			return err
		}
		for name := range bytes.SplitSeq(names[:n], []byte{0}) {
			if len(name) > 0 {
				if err := unix.Lremovexattr(path, string(name)); err != nil {
					return err
				}
			}
		}
	}
	return os.Chmod(path, posixToFileMode(mode))
}

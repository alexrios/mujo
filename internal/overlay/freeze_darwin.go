package overlay

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// CloneOrCopyFile clones a regular file to a new path or copies it when
// cloning is unavailable. CloneTree and workspace bases remain strict CoW.
func CloneOrCopyFile(src, dst string, mode os.FileMode) (bool, uint64, error) {
	err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW|unix.CLONE_NOOWNERCOPY)
	if err == nil {
		if err = os.Chmod(dst, mode.Perm()); err != nil {
			_ = os.Remove(dst)
			return false, 0, err
		}
		return true, 0, nil
	}
	if !errors.Is(err, unix.EXDEV) && !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EPERM) {
		return false, 0, err
	}
	in, err := os.OpenFile(src, os.O_RDONLY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return false, 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return false, 0, err
	}
	n, err := io.Copy(out, in)
	if e := out.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = copyUserXattrs(src, dst)
	}
	if err == nil {
		err = os.Chmod(dst, mode.Perm())
	}
	if err != nil {
		_ = os.Remove(dst)
		return false, 0, err
	}
	return false, uint64(n), nil
}

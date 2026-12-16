//go:build darwin

package cas

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

var cloneTmpSeq atomic.Uint64

func cloneFile(src, dst string, mode os.FileMode) error {
	tmp := filepath.Join(filepath.Dir(dst), fmt.Sprintf(".clone.tmp.%d.%d", os.Getpid(), cloneTmpSeq.Add(1)))
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()

	err := unix.Clonefile(src, tmp, unix.CLONE_NOOWNERCOPY)
	if err == nil {
		if xerr := stripAllXattrs(tmp); xerr != nil {
			_ = os.Remove(tmp)
			if cerr := copyFileToPath(src, tmp, mode); cerr != nil {
				return cerr
			}
		} else if cerr := os.Chmod(tmp, mode.Perm()); cerr != nil {
			return cerr
		}
	} else {
		if !errors.Is(err, unix.EXDEV) && !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EPERM) {
			return err
		}
		if cerr := copyFileToPath(src, tmp, mode); cerr != nil {
			return cerr
		}
	}

	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func cloneFileFromCache(cached string, _ int, _ bool, _, dst string, mode uint32) bool {
	return cloneFile(cached, dst, os.FileMode(mode)) == nil
}

func stripAllXattrs(path string) error {
	sz, err := unix.Llistxattr(path, nil)
	if err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
			return nil
		}
		return err
	}
	if sz <= 0 {
		return nil
	}
	buf := make([]byte, sz)
	n, err := unix.Llistxattr(path, buf)
	if err != nil {
		return err
	}
	if n <= 0 {
		return nil
	}
	madeWritable := false
	for _, rawName := range bytes.Split(buf[:n], []byte{0}) {
		if len(rawName) == 0 {
			continue
		}
		name := string(rawName)
		if err := unix.Lremovexattr(path, name); err != nil {
			if errors.Is(err, unix.ENOATTR) {
				continue
			}
			if errors.Is(err, unix.EACCES) && !madeWritable {
				if cerr := os.Chmod(path, 0o600); cerr != nil {
					return cerr
				}
				madeWritable = true
				if rerr := unix.Lremovexattr(path, name); rerr != nil && !errors.Is(rerr, unix.ENOATTR) {
					return rerr
				}
				continue
			}
			return err
		}
	}
	return nil
}

func copyFileToPath(src, dst string, mode os.FileMode) error {
	sf, err := os.Open(src)
	if err != nil {
		return err
	}
	defer sf.Close()

	df, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode.Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(df, sf); err != nil {
		_ = df.Close()
		return err
	}
	if err := df.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, mode.Perm())
}

//go:build darwin

package overlay

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

var overlayCloneTmpSeq atomic.Uint64

func tryReflinkOrCopy(src, dst string, mode os.FileMode) (reflinked bool, bytesCopied uint64, err error) {
	tmp := filepath.Join(filepath.Dir(dst), fmt.Sprintf(".freeze.tmp.%d.%d", os.Getpid(), overlayCloneTmpSeq.Add(1)))
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()

	err = unix.Clonefile(src, tmp, unix.CLONE_NOOWNERCOPY)
	if err == nil {
		if cerr := os.Chmod(tmp, mode.Perm()); cerr != nil {
			return false, 0, cerr
		}
		if rerr := os.Rename(tmp, dst); rerr != nil {
			return false, 0, rerr
		}
		cleanup = false
		return true, 0, nil
	}
	if !errors.Is(err, unix.EXDEV) && !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EINVAL) && !errors.Is(err, unix.EPERM) {
		return false, 0, err
	}

	sf, err := os.Open(src)
	if err != nil {
		return false, 0, err
	}
	defer sf.Close()

	df, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode.Perm())
	if err != nil {
		return false, 0, err
	}
	n, copyErr := io.Copy(df, sf)
	closeErr := df.Close()
	if copyErr != nil {
		return false, 0, copyErr
	}
	if closeErr != nil {
		return false, 0, closeErr
	}
	if cerr := os.Chmod(tmp, mode.Perm()); cerr != nil {
		return false, 0, cerr
	}
	if rerr := os.Rename(tmp, dst); rerr != nil {
		return false, 0, rerr
	}
	cleanup = false
	return false, uint64(n), nil
}

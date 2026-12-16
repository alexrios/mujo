//go:build linux

package overlay

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

func tryReflinkOrCopy(src, dst string, mode os.FileMode) (reflinked bool, bytesCopied uint64, err error) {
	sf, err := os.Open(src)
	if err != nil {
		return false, 0, err
	}
	defer sf.Close()

	df, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode.Perm())
	if err != nil {
		return false, 0, err
	}

	if err := unix.IoctlFileClone(int(df.Fd()), int(sf.Fd())); err == nil {
		_ = df.Close()
		_ = os.Chmod(dst, mode.Perm())
		return true, 0, nil
	}

	n, copyErr := io.Copy(df, sf)
	closeErr := df.Close()
	if copyErr != nil {
		return false, 0, copyErr
	}
	if closeErr != nil {
		return false, 0, closeErr
	}
	_ = os.Chmod(dst, mode.Perm())
	return false, uint64(n), nil
}

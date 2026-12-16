//go:build linux

package cas

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

func cloneFile(srcPath, dstPath string, targetMode os.FileMode) error {
	sf, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	df, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, targetMode)
	if err != nil {
		sf.Close()
		return err
	}
	if err := unix.IoctlFileClone(int(df.Fd()), int(sf.Fd())); err != nil {
		_, _ = io.Copy(df, sf)
	}
	sf.Close()
	_ = df.Close()
	_ = os.Chmod(dstPath, targetMode)
	return nil
}

func cloneFileFromCache(cached string, dirFD int, hasDirFD bool, baseName, dst string, mode uint32) bool {
	sf, err := os.Open(cached)
	if err != nil {
		return false
	}
	defer sf.Close()

	var df *os.File
	if hasDirFD {
		fd, oerr := unix.Openat(dirFD, baseName, unix.O_WRONLY|unix.O_CREAT|unix.O_TRUNC|unix.O_CLOEXEC, mode)
		if oerr == nil {
			df = os.NewFile(uintptr(fd), dst)
		}
	} else {
		df, _ = os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(mode))
	}
	if df == nil {
		return false
	}
	if err := unix.IoctlFileClone(int(df.Fd()), int(sf.Fd())); err != nil {
		_, _ = io.Copy(df, sf)
	}
	_ = df.Close()
	if (mode&processUmask) != 0 || (mode&0o7000) != 0 {
		_ = os.Chmod(dst, os.FileMode(mode))
	}
	return true
}

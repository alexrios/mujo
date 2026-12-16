package overlay

import (
	"bytes"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/sys/unix"
)

func copyUserXattrs(src, dst string) error {
	sz, err := unix.Llistxattr(src, nil)
	if err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENODATA) {
			return nil
		}
		return fmt.Errorf("listxattr %s: %w", src, err)
	}
	if sz <= 0 {
		return nil
	}
	buf := make([]byte, sz)
	n, err := unix.Llistxattr(src, buf)
	if err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENODATA) {
			return nil
		}
		return fmt.Errorf("listxattr %s: %w", src, err)
	}
	if n <= 0 {
		return nil
	}
	for _, rawName := range bytes.Split(buf[:n], []byte{0}) {
		if len(rawName) == 0 {
			continue
		}
		name := string(rawName)
		if !strings.HasPrefix(name, "user.") || strings.HasPrefix(name, "user.overlay.") {
			continue
		}
		vsz, err := unix.Lgetxattr(src, name, nil)
		if err != nil {
			if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
				continue
			}
			return fmt.Errorf("getxattr %s (%s): %w", src, name, err)
		}
		if vsz < 0 {
			continue
		}
		vbuf := make([]byte, vsz)
		if vsz > 0 {
			vn, err := unix.Lgetxattr(src, name, vbuf)
			if err != nil {
				if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
					continue
				}
				return fmt.Errorf("getxattr %s (%s): %w", src, name, err)
			}
			vbuf = vbuf[:vn]
		}
		if err := unix.Lsetxattr(dst, name, vbuf, 0); err != nil {
			if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
				continue
			}
			return fmt.Errorf("setxattr %s (%s): %w", dst, name, err)
		}
	}
	return nil
}

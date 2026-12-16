//go:build linux || darwin

package cas

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

type RawExtent struct {
	Offset uint64
	Length uint64
}

// DetectSparseExtents probes a regular file using SEEK_DATA / SEEK_HOLE.
// Returns (extents, true) when the file actually has sparse holes, or (nil, false)
// for normal dense files.
func DetectSparseExtents(f *os.File, size uint64, blocks int64) ([]RawExtent, bool) {
	if size == 0 {
		return nil, false
	}
	// Fast path: if allocated disk blocks cover the logical size, it is not sparse.
	if blocks*512 >= int64(size) {
		return nil, false
	}
	fd := int(f.Fd())
	var extents []RawExtent
	var off int64
	end := int64(size)
	for off < end {
		dataStart, err := unix.Seek(fd, off, unix.SEEK_DATA)
		if err != nil {
			if errors.Is(err, unix.ENXIO) {
				// Trailing hole to EOF
				break
			}
			// Filesystem does not support SEEK_DATA
			return nil, false
		}
		if dataStart >= end {
			break
		}
		holeStart, err := unix.Seek(fd, dataStart, unix.SEEK_HOLE)
		if err != nil {
			return nil, false
		}
		if holeStart > end {
			holeStart = end
		}
		if holeStart > dataStart {
			extents = append(extents, RawExtent{
				Offset: uint64(dataStart),
				Length: uint64(holeStart - dataStart),
			})
		}
		off = holeStart
	}
	// Reset file offset
	_, _ = unix.Seek(fd, 0, unix.SEEK_SET)
	// Confirm it is genuinely sparse (not one full [0, size) extent)
	if len(extents) == 1 && extents[0].Offset == 0 && extents[0].Length == size {
		return nil, false
	}
	return extents, true
}

// ReadUserXattrs captures `user.*` extended attributes (base64-encoded),
// explicitly excluding internal OverlayFS markers (`user.overlay.*`, `trusted.overlay.*`).
func ReadUserXattrs(path string) map[string]string {
	sz, err := unix.Llistxattr(path, nil)
	if err != nil || sz <= 0 {
		return nil
	}
	buf := make([]byte, sz)
	n, err := unix.Llistxattr(path, buf)
	if err != nil || n <= 0 {
		return nil
	}
	var out map[string]string
	for _, rawName := range bytes.Split(buf[:n], []byte{0}) {
		if len(rawName) == 0 {
			continue
		}
		name := string(rawName)
		if !strings.HasPrefix(name, "user.") || strings.HasPrefix(name, "user.overlay.") {
			continue
		}
		vsz, err := unix.Lgetxattr(path, name, nil)
		if err != nil || vsz < 0 {
			continue
		}
		vbuf := make([]byte, vsz)
		if vsz > 0 {
			vn, err := unix.Lgetxattr(path, name, vbuf)
			if err != nil {
				continue
			}
			vbuf = vbuf[:vn]
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[name] = base64.StdEncoding.EncodeToString(vbuf)
	}
	return out
}

// WriteUserXattrs restores `user.*` extended attributes on path.
func WriteUserXattrs(path string, xattrs map[string]string) error {
	for name, b64 := range xattrs {
		if !strings.HasPrefix(name, "user.") || strings.HasPrefix(name, "user.overlay.") {
			continue
		}
		val, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return err
		}
		if err := unix.Lsetxattr(path, name, val, 0); err != nil {
			// Ignore ENOTSUP/EOPNOTSUPP on filesystems without xattr support
			if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) {
				continue
			}
			return err
		}
	}
	return nil
}

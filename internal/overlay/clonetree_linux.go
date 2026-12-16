//go:build linux

package overlay

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

var cloneTreeProbeSeq atomic.Uint64

func isCoWUnsupportedErrno(err error) bool {
	return errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EXDEV) ||
		errors.Is(err, unix.EINVAL)
}

// probeFICLONE verifies that the filesystem hosting dir supports FICLONE reflinks
// by cloning a single 4 KiB temporary file. Never falls back to data copy.
func probeFICLONE(dir string) error {
	seq := cloneTreeProbeSeq.Add(1)
	srcPath := filepath.Join(dir, fmt.Sprintf(".mujo-cow-src-%d-%d", os.Getpid(), seq))
	dstPath := filepath.Join(dir, fmt.Sprintf(".mujo-cow-dst-%d-%d", os.Getpid(), seq))

	sf, err := os.OpenFile(srcPath, os.O_CREATE|os.O_RDWR|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("clonetree probe create src: %w", err)
	}
	defer func() {
		_ = sf.Close()
		_ = os.Remove(srcPath)
	}()

	var block [4096]byte
	block[0] = 1
	if _, err := sf.Write(block[:]); err != nil {
		return fmt.Errorf("clonetree probe write: %w", err)
	}

	df, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("clonetree probe create dst: %w", err)
	}
	defer func() {
		_ = df.Close()
		_ = os.Remove(dstPath)
	}()

	if err := unix.IoctlFileClone(int(df.Fd()), int(sf.Fd())); err != nil {
		if isCoWUnsupportedErrno(err) {
			return fmt.Errorf("%w: filesystem at %s does not support FICLONE reflink (%w)", ErrCoWUnsupported, dir, err)
		}
		return fmt.Errorf("clonetree FICLONE probe at %s: %w", dir, err)
	}
	return nil
}

func copyUserXattrsLinux(src, dst string) error {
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

func posixModeBits(info os.FileInfo) uint32 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint32(st.Mode & 0o7777)
	}
	return uint32(info.Mode().Perm())
}

func cloneRegularFileCoW(src, dst string, modeBits uint32) error {
	sf, err := os.Open(src)
	if err != nil {
		return err
	}
	defer sf.Close()

	// Create owner-writable first so xattrs can be written before final chmod (e.g. 0444).
	df, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, os.FileMode(modeBits&0o777)|0o600)
	if err != nil {
		return err
	}
	if err := unix.IoctlFileClone(int(df.Fd()), int(sf.Fd())); err != nil {
		_ = df.Close()
		_ = os.Remove(dst)
		if isCoWUnsupportedErrno(err) {
			return fmt.Errorf("%w: FICLONE %s -> %s: %w", ErrCoWUnsupported, src, dst, err)
		}
		return fmt.Errorf("FICLONE %s -> %s: %w", src, dst, err)
	}
	if err := df.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	if err := copyUserXattrsLinux(src, dst); err != nil {
		return err
	}
	return unix.Chmod(dst, modeBits)
}

// CloneTree creates a copy-on-write clone of directory src at dst using FICLONE
// reflinks (Btrfs including cross-subvolume, XFS with reflink=1, etc.). Never
// silently falls back to data copy: returns ErrCoWUnsupported on ext4, tmpfs,
// cross-filesystem paths, or any non-CoW filesystem.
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

	// Reject cloning a directory into itself BEFORE creating any parent directories
	// (matches Darwin clonefile EINVAL).
	srcReal := evalExistingPrefix(srcClean)
	dstReal := evalExistingPrefix(dstClean)
	if rel, rerr := filepath.Rel(srcReal, dstReal); rerr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("clonetree: destination %s cannot be inside source %s (%w)", dstClean, srcClean, unix.EINVAL)
	}

	parent := filepath.Dir(dstClean)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("clonetree mkdir %s: %w", parent, err)
	}

	if err := probeFICLONE(parent); err != nil {
		return err
	}

	srcModeBits := posixModeBits(srcInfo)
	if err := os.Mkdir(dstClean, os.FileMode(srcModeBits&0o777)|0o700); err != nil {
		return fmt.Errorf("clonetree mkdir %s: %w", dstClean, err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = RemoveAllForce(dstClean)
		}
	}()

	type dirRec struct {
		rel      string
		src      string
		dst      string
		modeBits uint32
	}
	type fileRec struct {
		src      string
		dst      string
		modeBits uint32
	}
	type symRec struct {
		src    string
		dst    string
		target string
	}
	type fifoRec struct {
		src      string
		dst      string
		modeBits uint32
	}

	dirs := []dirRec{{rel: "", src: srcClean, dst: dstClean, modeBits: srcModeBits}}
	var files []fileRec
	var syms []symRec
	var fifos []fifoRec
	var hardlinks [][2]string
	seenInodes := make(map[[2]uint64]string)

	stack := []string{""}
	for len(stack) > 0 {
		relDir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		srcDir := srcClean
		dstDir := dstClean
		if relDir != "" {
			srcDir = filepath.Join(srcClean, relDir)
			dstDir = filepath.Join(dstClean, relDir)
		}
		entries, err := os.ReadDir(srcDir)
		if err != nil {
			return fmt.Errorf("clonetree readdir %s: %w", srcDir, err)
		}
		for _, de := range entries {
			name := de.Name()
			relPath := name
			if relDir != "" {
				relPath = filepath.Join(relDir, name)
			}
			srcPath := filepath.Join(srcDir, name)
			dstPath := filepath.Join(dstDir, name)

			info, err := os.Lstat(srcPath)
			if err != nil {
				return fmt.Errorf("clonetree lstat %s: %w", srcPath, err)
			}
			mode := info.Mode()
			modeBits := posixModeBits(info)
			if info.IsDir() {
				if err := os.Mkdir(dstPath, os.FileMode(modeBits&0o777)|0o700); err != nil {
					return fmt.Errorf("clonetree mkdir %s: %w", dstPath, err)
				}
				dirs = append(dirs, dirRec{rel: filepath.ToSlash(relPath), src: srcPath, dst: dstPath, modeBits: modeBits})
				stack = append(stack, relPath)
			} else if mode&os.ModeSymlink != 0 {
				target, err := os.Readlink(srcPath)
				if err != nil {
					return err
				}
				syms = append(syms, symRec{src: srcPath, dst: dstPath, target: target})
			} else if mode.IsRegular() {
				if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
					key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
					if firstDst, exists := seenInodes[key]; exists {
						hardlinks = append(hardlinks, [2]string{firstDst, dstPath})
						continue
					}
					seenInodes[key] = dstPath
				}
				files = append(files, fileRec{src: srcPath, dst: dstPath, modeBits: modeBits})
			} else if mode&os.ModeNamedPipe != 0 {
				fifos = append(fifos, fifoRec{src: srcPath, dst: dstPath, modeBits: modeBits})
			} else {
				return fmt.Errorf("clonetree: unsupported special file %s (mode=%v)", srcPath, mode)
			}
		}
	}

	workers := runtime.GOMAXPROCS(0)
	if workers < 1 {
		workers = 1
	}
	ch := make(chan fileRec, len(files))
	for _, f := range files {
		ch <- f
	}
	close(ch)

	var wg sync.WaitGroup
	var firstErr error
	var errOnce sync.Once
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range ch {
				if err := cloneRegularFileCoW(f.src, f.dst, f.modeBits); err != nil {
					errOnce.Do(func() { firstErr = err })
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}

	for _, s := range syms {
		if err := os.Symlink(s.target, s.dst); err != nil {
			return fmt.Errorf("clonetree symlink %s: %w", s.dst, err)
		}
		if err := copyUserXattrsLinux(s.src, s.dst); err != nil {
			return err
		}
	}

	for _, p := range fifos {
		if err := unix.Mkfifo(p.dst, p.modeBits&0o777); err != nil {
			return fmt.Errorf("clonetree mkfifo %s: %w", p.dst, err)
		}
		if err := copyUserXattrsLinux(p.src, p.dst); err != nil {
			return err
		}
		if err := unix.Chmod(p.dst, p.modeBits); err != nil {
			return fmt.Errorf("clonetree chmod fifo %s: %w", p.dst, err)
		}
	}

	for _, hl := range hardlinks {
		if err := os.Link(hl[0], hl[1]); err != nil {
			return fmt.Errorf("clonetree hardlink %s -> %s: %w", hl[0], hl[1], err)
		}
	}

	// Finalize directory xattrs and permissions (including sticky/setgid/0555) deepest-first.
	sort.Slice(dirs, func(i, j int) bool {
		if dirs[i].rel == "" {
			return false
		}
		if dirs[j].rel == "" {
			return true
		}
		di := strings.Count(dirs[i].rel, "/")
		dj := strings.Count(dirs[j].rel, "/")
		if di != dj {
			return di > dj
		}
		return dirs[i].rel > dirs[j].rel
	})
	for _, d := range dirs {
		if err := copyUserXattrsLinux(d.src, d.dst); err != nil {
			return err
		}
		if err := unix.Chmod(d.dst, d.modeBits); err != nil {
			return fmt.Errorf("clonetree chmod %s: %w", d.dst, err)
		}
	}

	ok = true
	return nil
}

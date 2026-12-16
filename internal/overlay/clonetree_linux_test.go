//go:build linux

package overlay_test

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"mujo/internal/overlay"
)

func dirSupportsFICLONE(t *testing.T, dir string) bool {
	t.Helper()
	sf, err := os.CreateTemp(dir, "ficlone-src-*")
	if err != nil {
		t.Fatalf("create probe src: %v", err)
	}
	defer func() {
		_ = sf.Close()
		_ = os.Remove(sf.Name())
	}()
	var blk [4096]byte
	blk[0] = 1
	if _, err := sf.Write(blk[:]); err != nil {
		t.Fatalf("write probe src: %v", err)
	}
	df, err := os.CreateTemp(dir, "ficlone-dst-*")
	if err != nil {
		t.Fatalf("create probe dst: %v", err)
	}
	defer func() {
		_ = df.Close()
		_ = os.Remove(df.Name())
	}()
	err = unix.IoctlFileClone(int(df.Fd()), int(sf.Fd()))
	if err == nil {
		return true
	}
	if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) || errors.Is(err, unix.EINVAL) {
		return false
	}
	t.Fatalf("unexpected FICLONE probe error in %s: %v", dir, err)
	return false
}

func TestCloneTreeLinuxCoWOrExplicitError(t *testing.T) {
	td := t.TempDir()
	src := filepath.Join(td, "src")
	dst := filepath.Join(td, "dst")

	if err := os.MkdirAll(filepath.Join(src, "sub", "rodir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello linux cow\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(src, "a.txt"), filepath.Join(src, "a_hardlink.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.txt", filepath.Join(src, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "rodir", "locked.txt"), []byte("ro\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(src, "sub", "rodir"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = overlay.RemoveAllForce(src)
		_ = overlay.RemoveAllForce(dst)
	})

	cowSupported := dirSupportsFICLONE(t, td)
	err := overlay.CloneTree(src, dst+string(filepath.Separator))
	if !cowSupported {
		if !errors.Is(err, overlay.ErrCoWUnsupported) {
			t.Fatalf("expected ErrCoWUnsupported on non-CoW FS, got %v", err)
		}
		if _, lerr := os.Lstat(dst); !os.IsNotExist(lerr) {
			t.Fatalf("expected no partial dst left after ErrCoWUnsupported, lstat err=%v", lerr)
		}
	} else {
		if err != nil {
			t.Fatalf("expected CloneTree to succeed on FICLONE-capable FS, got %v", err)
		}
		if b, err := os.ReadFile(filepath.Join(dst, "a.txt")); err != nil || string(b) != "hello linux cow\n" {
			t.Fatalf("a.txt mismatch: %q %v", b, err)
		}
		if target, err := os.Readlink(filepath.Join(dst, "link.txt")); err != nil || target != "a.txt" {
			t.Fatalf("link.txt mismatch: %q %v", target, err)
		}
		ia, _ := os.Lstat(filepath.Join(dst, "a.txt"))
		ib, _ := os.Lstat(filepath.Join(dst, "a_hardlink.txt"))
		if ia.Sys().(*syscall.Stat_t).Ino != ib.Sys().(*syscall.Stat_t).Ino {
			t.Fatalf("internal hardlink lost in CloneTree")
		}
		if fi, err := os.Lstat(filepath.Join(dst, "sub", "rodir")); err != nil || fi.Mode().Perm() != 0o555 {
			t.Fatalf("rodir 0555 lost: %v %v", fi, err)
		}
		if err := os.WriteFile(filepath.Join(dst, "a.txt"), []byte("changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(filepath.Join(src, "a.txt")); string(b) != "hello linux cow\n" {
			t.Fatalf("src mutated by dst write: %q", b)
		}
		if err := overlay.CloneTree(src, dst); !errors.Is(err, os.ErrExist) {
			t.Fatalf("expected os.ErrExist for existing dst, got %v", err)
		}
	}

	// Self-clone check must reject without creating parent dirs inside src.
	if err := overlay.CloneTree(src, filepath.Join(src, "nested", "dst")); !errors.Is(err, unix.EINVAL) {
		t.Fatalf("expected EINVAL cloning src into itself, got %v", err)
	}
	if _, lerr := os.Lstat(filepath.Join(src, "nested")); !os.IsNotExist(lerr) {
		t.Fatalf("self-clone check must not create parent dir inside src")
	}

	// Always test tmpfs (/dev/shm) when writable to guarantee ErrCoWUnsupported is verified
	// even on Btrfs/XFS hosts.
	if shmTmp, err := os.MkdirTemp("/dev/shm", "mujo-clonetree-shm-*"); err == nil {
		t.Cleanup(func() { _ = os.RemoveAll(shmTmp) })
		shmSrc := filepath.Join(shmTmp, "src")
		shmDst := filepath.Join(shmTmp, "dst")
		_ = os.MkdirAll(shmSrc, 0o755)
		_ = os.WriteFile(filepath.Join(shmSrc, "f.txt"), []byte("tmpfs\n"), 0o644)
		err := overlay.CloneTree(shmSrc, shmDst)
		if !errors.Is(err, overlay.ErrCoWUnsupported) {
			t.Fatalf("expected ErrCoWUnsupported on tmpfs /dev/shm, got %v", err)
		}
		if _, lerr := os.Lstat(shmDst); !os.IsNotExist(lerr) {
			t.Fatalf("partial dst created on tmpfs failure")
		}
	}
}

func TestCloneTreeEmptyAcrossFilesystems(t *testing.T) {
	src := t.TempDir()
	parent, err := os.MkdirTemp("/dev/shm", "mujo-cross-*")
	if err != nil {
		t.Skip(err)
	}
	defer os.RemoveAll(parent)
	var a, b unix.Stat_t
	if unix.Stat(src, &a) != nil || unix.Stat(parent, &b) != nil || a.Dev == b.Dev {
		t.Skip("requires two filesystems")
	}
	dst := filepath.Join(parent, "nested", "dst")
	if err := overlay.CloneTree(src, dst); !errors.Is(err, overlay.ErrCoWUnsupported) || !errors.Is(err, unix.EXDEV) {
		t.Fatalf("cross-filesystem clone: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(dst)); !os.IsNotExist(err) {
		t.Fatalf("partial destination: %v", err)
	}
}

//go:build darwin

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

func TestCloneTreeDarwinAPFS(t *testing.T) {
	td := t.TempDir()
	src := filepath.Join(td, "src")
	dst := filepath.Join(td, "dst")

	if err := os.MkdirAll(filepath.Join(src, "nested", "rodir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello apfs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "run.sh"), []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.txt", filepath.Join(src, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "nested", "rodir", "locked.txt"), []byte("ro\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := unix.Lsetxattr(filepath.Join(src, "a.txt"), "user.clonetree", []byte("ok"), 0); err != nil {
		t.Fatalf("setxattr: %v", err)
	}
	if err := os.Link(filepath.Join(src, "a.txt"), filepath.Join(src, "nested", "rodir", "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(src, "nested", "rodir"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = overlay.RemoveAllForce(src)
		_ = overlay.RemoveAllForce(dst)
	})

	// Test with trailing slash on dst to verify path normalization.
	if err := overlay.CloneTree(src, dst+string(filepath.Separator)); err != nil {
		t.Fatalf("CloneTree APFS failed: %v", err)
	}

	// Verify file contents, modes, symlinks, xattrs, and separate inodes.
	if b, err := os.ReadFile(filepath.Join(dst, "a.txt")); err != nil || string(b) != "hello apfs\n" {
		t.Fatalf("a.txt mismatch: %q %v", b, err)
	}
	if fi, err := os.Lstat(filepath.Join(dst, "run.sh")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("run.sh mode mismatch: %v %v", fi, err)
	}
	if target, err := os.Readlink(filepath.Join(dst, "link.txt")); err != nil || target != "a.txt" {
		t.Fatalf("link.txt target mismatch: %q %v", target, err)
	}
	if fi, err := os.Lstat(filepath.Join(dst, "nested", "rodir")); err != nil || fi.Mode().Perm() != 0o555 {
		t.Fatalf("rodir mode mismatch: %v %v", fi, err)
	}
	var xbuf [16]byte
	n, err := unix.Lgetxattr(filepath.Join(dst, "a.txt"), "user.clonetree", xbuf[:])
	if err != nil || n < 0 || string(xbuf[:n]) != "ok" {
		t.Fatalf("xattr mismatch: n=%d err=%v", n, err)
	}

	srcInfo, _ := os.Lstat(filepath.Join(src, "a.txt"))
	dstInfo, _ := os.Lstat(filepath.Join(dst, "a.txt"))
	alias, err := os.Stat(filepath.Join(dst, "nested", "rodir", "alias"))
	if err != nil || !os.SameFile(dstInfo, alias) {
		t.Fatalf("hardlink lost: %v", err)
	}
	if srcInfo.Sys().(*syscall.Stat_t).Ino == dstInfo.Sys().(*syscall.Stat_t).Ino {
		t.Fatalf("expected distinct inodes for APFS CoW clone")
	}

	// Verify true CoW isolation: mutating dst leaves src untouched.
	if err := os.WriteFile(filepath.Join(dst, "a.txt"), []byte("mutated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(src, "a.txt")); err != nil || string(b) != "hello apfs\n" {
		t.Fatalf("src mutated by dst write: %q %v", b, err)
	}

	// Existing destination must fail with os.ErrExist.
	if err := overlay.CloneTree(src, dst); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected os.ErrExist for existing dst, got %v", err)
	}

	// Destination inside source must fail cleanly.
	if err := overlay.CloneTree(src, filepath.Join(src, "inside")); err == nil {
		t.Fatalf("expected error cloning src into itself")
	}

	// Non-directory source must fail.
	if err := overlay.CloneTree(filepath.Join(src, "a.txt"), filepath.Join(td, "dst_file")); err == nil {
		t.Fatalf("expected error for non-directory src")
	}
}

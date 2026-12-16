package overlay_test

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
	"mujo/internal/overlay"
)

func TestFreezeAPFSCloneAndAttributes(t *testing.T) {
	root := t.TempDir()
	src, dst := filepath.Join(root, "upper"), filepath.Join(root, "frozen")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(src, "dir"), 0755))
	f := filepath.Join(src, "dir/file")
	must(os.WriteFile(f, []byte("original"), 0644))
	must(os.Link(f, filepath.Join(src, "alias")))
	must(os.Symlink("dir/file", filepath.Join(src, "link")))
	for _, rel := range []string{"dir", "dir/file", "link"} {
		must(unix.Lsetxattr(filepath.Join(src, rel), "user.probe", []byte(rel), 0))
	}
	must(os.Chmod(f, 0444))
	rep, err := overlay.Freeze(src, dst)
	must(err)
	if rep.FilesReflinked != 1 || rep.FilesCopied != 0 || rep.BytesCopied != 0 || rep.Hardlinks != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	for _, rel := range []string{"dir", "dir/file", "link"} {
		b := make([]byte, 32)
		n, err := unix.Lgetxattr(filepath.Join(dst, rel), "user.probe", b)
		must(err)
		if string(b[:n]) != rel {
			t.Fatalf("xattr %s: %q", rel, b[:n])
		}
	}
	must(os.Chmod(f, 0644))
	must(os.WriteFile(f, []byte("later"), 0644))
	data, err := os.ReadFile(filepath.Join(dst, "alias"))
	must(err)
	info, err := os.Stat(filepath.Join(dst, "dir/file"))
	must(err)
	if string(data) != "original" || info.Mode().Perm() != 0444 {
		t.Fatalf("snapshot: %q %v", data, info.Mode())
	}
}

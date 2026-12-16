package cas

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAPFSCacheCloneIsDataOnly(t *testing.T) {
	root := t.TempDir()
	src, cached, dst := filepath.Join(root, "source"), filepath.Join(root, "entry"), filepath.Join(root, "restored")
	if err := os.WriteFile(src, []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Lsetxattr(src, "user.cache-test", []byte("private"), 0); err != nil {
		t.Fatal(err)
	}
	if !cloneCachePath(src, cached, 0444) || !cloneCachePath(cached, dst, 0755) {
		t.Fatal("expected APFS clones for both cache population and restore")
	}
	for path, mode := range map[string]os.FileMode{cached: 0444, dst: 0755} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s: %v %v", path, info, err)
		}
		if _, err := unix.Lgetxattr(path, "user.cache-test", nil); err != unix.ENOATTR {
			t.Fatalf("source metadata leaked to %s: %v", path, err)
		}
	}
	if err := os.WriteFile(dst, []byte("changed"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{src, cached} {
		if b, err := os.ReadFile(path); err != nil || string(b) != "original" {
			t.Fatalf("%s: %q %v", path, b, err)
		}
	}
}

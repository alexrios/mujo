package overlay_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"mujo/internal/overlay"
)

func TestCloneTreeRejectsNestedPathsBeforeMkdir(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	if err := os.MkdirAll(filepath.Join(src, "child"), 0755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(filepath.Join(src, "child"), alias); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{src, alias} {
		parent := filepath.Join(dir, "missing")
		if err := overlay.CloneTree(src, filepath.Join(parent, "dst")); !errors.Is(err, unix.EINVAL) {
			t.Fatalf("nested destination through %s: %v", dir, err)
		}
		if _, err := os.Lstat(parent); !os.IsNotExist(err) {
			t.Fatalf("unexpected parent %s: %v", parent, err)
		}
	}
}

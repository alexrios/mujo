package overlay

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// ErrCoWUnsupported means the filesystem pair cannot clone data without copying.
var ErrCoWUnsupported = errors.New("filesystem does not support copy-on-write cloning")

// CloneTree clones a directory at a new path. It never falls back to copying data.
func CloneTree(src, dst string) error {
	if src == "" || dst == "" {
		return errors.New("clonetree: src and dst are required")
	}
	src, err := filepath.Abs(src)
	if err != nil {
		return err
	}
	src, err = filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("clonetree: source %s is not a directory", src)
	}
	dst, err = filepath.Abs(dst)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("clonetree: destination %s: %w", dst, os.ErrExist)
	} else if !os.IsNotExist(err) {
		return err
	}

	parent, err := CheckDestination(info, dst)
	if err != nil {
		return fmt.Errorf("clonetree: %w", err)
	}
	if err := checkCloneFS(src, parent); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	return cloneTree(src, dst, info)
}

// RemoveAllForce retries removal of a tree with read-only directories.
func RemoveAllForce(path string) error {
	if err := os.RemoveAll(path); !errors.Is(err, os.ErrPermission) {
		return err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return root.Chmod(name, 0700)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return os.RemoveAll(path)
}

// CheckDestination returns the closest existing real parent of an absolute
// destination, rejecting recursive copies through symlinks and case aliases.
func CheckDestination(info os.FileInfo, dst string) (string, error) {
	var err error
	// Check the real ancestor chain before creating anything, including
	// through symlinks and case-insensitive aliases of the source.
	parent := filepath.Dir(dst)
	for {
		_, err = os.Lstat(parent)
		if !os.IsNotExist(err) || parent == filepath.Dir(parent) {
			break
		}
		parent = filepath.Dir(parent)
	}
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	for dir := parent; ; dir = filepath.Dir(dir) {
		ancestor, err := os.Stat(dir)
		if err != nil {
			return "", err
		}
		if os.SameFile(info, ancestor) {
			return "", fmt.Errorf("destination inside source: %w", unix.EINVAL)
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	return parent, nil
}

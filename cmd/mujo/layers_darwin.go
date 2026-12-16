package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	"mujo/internal/overlay"
)

func (m wsMeta) rollback() {
	_ = overlay.RemoveAllForce(m.MergedDir)
	_ = overlay.RemoveAllForce(m.WorkDir)
}

func (m *wsMeta) acquireLayers(result map[string]any, wake wakeFunc, layers []string) ([]string, error) {
	if err := m.acquire(result, wake); err != nil {
		return nil, err
	}
	// Apply layers after claiming a clean base so the pool never contains context.
	var paths []string
	for _, root := range layers {
		if err := mergeLayer(root, m.MergedDir, "", &paths); err != nil {
			m.rollback()
			return nil, err
		}
	}
	return paths, nil
}

// On case-insensitive APFS, a successful lookup may have a different spelling
// in the baseline. Preserve that spelling for both whiteouts and shared dirs.
func actualName(dir, name string, info os.FileInfo) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, de := range entries {
		if de.Name() == name {
			return name, nil
		}
	}
	for _, de := range entries {
		if strings.EqualFold(de.Name(), name) {
			return de.Name(), nil
		}
	}
	for _, de := range entries {
		if fi, err := de.Info(); err == nil && os.SameFile(fi, info) {
			return de.Name(), nil
		}
	}
	return "", fmt.Errorf("cannot resolve overlay destination %s", filepath.Join(dir, name))
}

func mergeLayer(src, dst, rel string, ignored *[]string) (err error) {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	dir, err := os.Stat(dst)
	if err != nil {
		return err
	}
	if mode := dir.Mode().Perm(); mode&0700 != 0700 {
		if err = os.Chmod(dst, mode|0700); err != nil {
			return err
		}
		defer func() {
			if e := os.Chmod(dst, mode); err == nil {
				err = e
			}
		}()
	}
	for _, de := range entries {
		name := de.Name()
		if strings.ContainsAny(name, "\r\n") {
			return fmt.Errorf("newline in overlay path %q", name)
		}
		from, to := filepath.Join(src, name), filepath.Join(dst, name)
		info, err := de.Info()
		if err != nil {
			return err
		}
		if old, e := os.Lstat(to); e == nil {
			actual, e := actualName(dst, name, old)
			if e != nil {
				return e
			}
			original := filepath.Join(rel, actual)
			if old.IsDir() && info.IsDir() {
				if err = mergeLayer(from, to, original, ignored); err != nil {
					return err
				}
				continue
			}
			// Unlink before cloning, even when the spelling matches. The old entry
			// may be a symlink or another name for a sibling's inode.
			*ignored = append(*ignored, original)
			if err = overlay.RemoveAllForce(to); err != nil {
				return err
			}
		} else if !os.IsNotExist(e) {
			return e
		}
		path := filepath.Join(rel, name)
		*ignored = append(*ignored, path)
		switch {
		case info.IsDir():
			if err = os.Mkdir(to, 0700); err != nil {
				return err
			}
			if err = mergeLayer(from, to, path, ignored); err != nil {
				return err
			}
			if err = os.Chmod(to, info.Mode().Perm()); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if err = unix.Clonefile(from, to, unix.CLONE_NOFOLLOW); err != nil {
				return err
			}
			if err = os.Chmod(to, 0444); err != nil {
				return err
			}
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(from)
			if err != nil {
				return err
			}
			if err = os.Symlink(target, to); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported overlay entry: %s", from)
		}
	}
	return nil
}

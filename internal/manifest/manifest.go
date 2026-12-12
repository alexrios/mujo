package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"syscall"
)

// HashTree computes a deterministic SHA-256 digest over a directory tree's
// relative paths, entry types, POSIX modes, symlink targets, hardlink groups,
// and file contents.
func HashTree(root string) (string, error) {
	var rels []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rels = append(rels, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(rels)

	h := sha256.New()
	seenInodes := make(map[[2]uint64]string)

	for _, rel := range rels {
		full := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Lstat(full)
		if err != nil {
			return "", err
		}
		mode := info.Mode()
		perm := uint32(mode.Perm())
		if mode&os.ModeSymlink != 0 {
			target, err := os.Readlink(full)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(h, "L\t%s\t%s\n", rel, target)
			continue
		}
		if info.IsDir() {
			fmt.Fprintf(h, "D\t%s\t%o\n", rel, perm)
			continue
		}
		if mode.IsRegular() {
			hl := ""
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
				key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
				if anchor, exists := seenInodes[key]; exists {
					hl = anchor
				} else {
					seenInodes[key] = rel
				}
			}
			fh := sha256.New()
			f, err := os.Open(full)
			if err != nil {
				return "", err
			}
			if _, err := io.Copy(fh, f); err != nil {
				f.Close()
				return "", err
			}
			f.Close()
			fmt.Fprintf(h, "F\t%s\t%o\t%d\t%s\t%s\n", rel, perm, info.Size(), hex.EncodeToString(fh.Sum(nil)), hl)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyTrees returns true if both directory trees produce identical manifests.
func VerifyTrees(a, b string) (bool, string, string, error) {
	ha, err := HashTree(a)
	if err != nil {
		return false, "", "", err
	}
	hb, err := HashTree(b)
	if err != nil {
		return false, ha, "", err
	}
	return ha == hb, ha, hb, nil
}

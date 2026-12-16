package overlay

import (
	"errors"
	"path/filepath"
)

// ErrCoWUnsupported is returned by CloneTree when the underlying filesystem
// (or cross-volume source/destination pair) does not support copy-on-write cloning.
var ErrCoWUnsupported = errors.New("filesystem does not support copy-on-write cloning")

func evalExistingPrefix(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	cur := abs
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

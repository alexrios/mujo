package reflink

import (
	"os"

	"golang.org/x/sys/unix"
)

// Darwin cannot clone into an already open destination. Cache and legacy
// overlay callers fall back to copying. Workspaces clone directly by path.
func Clone(src, dst *os.File) error { return unix.ENOTSUP }

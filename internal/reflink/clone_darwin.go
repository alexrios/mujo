package reflink

import (
	"os"

	"golang.org/x/sys/unix"
)

// Darwin cannot clone into an already open destination. The CAS and
// workspace backends use clonefile by path before opening the destination.
func Clone(src, dst *os.File) error { return unix.ENOTSUP }

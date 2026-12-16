package reflink

import (
	"os"

	"golang.org/x/sys/unix"
)

func Clone(src, dst *os.File) error {
	return unix.IoctlFileClone(int(dst.Fd()), int(src.Fd()))
}

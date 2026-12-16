//go:build darwin

package cas

import (
	"syscall"

	"golang.org/x/sys/unix"
)

var darwinProcessUmask uint32

func init() {
	u := syscall.Umask(0)
	syscall.Umask(u)
	darwinProcessUmask = uint32(u)
	processUmask = darwinProcessUmask
}

// readProcessUmask returns the process umask captured during single-threaded package init.
func readProcessUmask() uint32 {
	return darwinProcessUmask
}

// dirFDCap limits cached directory FDs on Darwin where default soft RLIMIT_NOFILE
// can be as low as 256.
func dirFDCap() int {
	const hardCap = 1024
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &lim); err != nil {
		return 128
	}
	if lim.Cur == unix.RLIM_INFINITY || lim.Cur/2 > hardCap {
		return hardCap
	}
	return int(lim.Cur / 2)
}

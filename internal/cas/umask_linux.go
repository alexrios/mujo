//go:build linux

package cas

import (
	"os"
	"strconv"
	"strings"
)

func init() {
	processUmask = readProcessUmask()
}

// readProcessUmask reads the process umask thread-safely from /proc/self/status.
func readProcessUmask() uint32 {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0o022
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "Umask:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if v, err := strconv.ParseUint(fields[1], 8, 32); err == nil {
					return uint32(v)
				}
			}
		}
	}
	return 0o022
}

// dirFDCap returns -1 (no artificial cap) on Linux to preserve upstream behavior.
func dirFDCap() int {
	return -1
}

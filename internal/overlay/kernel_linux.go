package overlay

import (
	"fmt"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// KernelOverlay manages an in-process kernel overlayfs mount using the
// caller's user and mount namespaces (with userxattr enabled so unprivileged
// namespaces work on Linux 5.11+ without root on the host).
type KernelOverlay struct {
	LowerDirs []string
	UpperDir  string
	WorkDir   string
	MergedDir string
	Volatile  bool
}

// Mount creates upper, work, and merged directories and mounts kernel overlayfs
// directly via the mount(2) syscall.
func (k *KernelOverlay) Mount() error {
	for _, d := range []string{k.UpperDir, k.WorkDir, k.MergedDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	lowers := make([]string, len(k.LowerDirs))
	for i, p := range k.LowerDirs {
		// Kernel overlayfs splits lowerdir on unescaped ':'.
		lowers[i] = strings.ReplaceAll(EscapeMountOpt(p), ":", `\:`)
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s,userxattr",
		strings.Join(lowers, ":"),
		EscapeMountOpt(k.UpperDir),
		EscapeMountOpt(k.WorkDir),
	)
	if k.Volatile {
		opts += ",volatile"
	}
	if len(opts) >= unix.Getpagesize() {
		return fmt.Errorf("kernel overlay mount options exceed page size (%d >= %d bytes)", len(opts), unix.Getpagesize())
	}
	if err := unix.Mount("overlay", k.MergedDir, "overlay", 0, opts); err != nil {
		return fmt.Errorf("kernel overlay mount failed: %w", err)
	}
	return nil
}

// Unmount detaches the kernel overlayfs mount.
func (k *KernelOverlay) Unmount() error {
	if err := unix.Unmount(k.MergedDir, 0); err != nil {
		return fmt.Errorf("kernel overlay unmount failed: %w", err)
	}
	return nil
}

// MakeMountsPrivate disables mount propagation inside a new mount namespace so
// workspace mounts never leak into the parent namespace.
func MakeMountsPrivate() error {
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make mounts private failed: %w", err)
	}
	return nil
}

// UserNSSysProcAttr returns SysProcAttr that enters a fresh unprivileged user
// and mount namespace mapping container root (0) to the current host UID/GID.
func UserNSSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWUSER | unix.CLONE_NEWNS,
		UidMappings: []syscall.SysProcIDMap{
			{ContainerID: 0, HostID: os.Getuid(), Size: 1},
		},
		GidMappings: []syscall.SysProcIDMap{
			{ContainerID: 0, HostID: os.Getgid(), Size: 1},
		},
		GidMappingsEnableSetgroups: false,
	}
}

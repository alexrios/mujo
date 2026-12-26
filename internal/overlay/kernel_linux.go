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
		lowers[i] = EscapeMountOpt(p)
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s,userxattr",
		strings.Join(lowers, ":"),
		EscapeMountOpt(k.UpperDir),
		EscapeMountOpt(k.WorkDir),
	)
	if k.Volatile {
		opts += ",volatile"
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

// ValidateTmpfsSize checks that size is a safe mount(2) tmpfs size literal
// (digits with an optional k/K/m/M/g/G/% suffix).
func ValidateTmpfsSize(size string) error {
	if size == "" {
		return fmt.Errorf("empty tmpfs size")
	}
	body := size
	last := size[len(size)-1]
	if last == 'k' || last == 'K' || last == 'm' || last == 'M' || last == 'g' || last == 'G' || last == '%' {
		body = size[:len(size)-1]
	}
	if body == "" {
		return fmt.Errorf("invalid tmpfs size %q", size)
	}
	for i := range len(body) {
		if body[i] < '0' || body[i] > '9' {
			return fmt.Errorf("invalid tmpfs size %q", size)
		}
	}
	return nil
}

// MountTmpfs mounts a size-bounded private tmpfs at dir inside the current
// mount namespace.
func MountTmpfs(dir, size string) error {
	if err := ValidateTmpfsSize(size); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	opts := fmt.Sprintf("size=%s,mode=0700", size)
	if err := unix.Mount("tmpfs", dir, "tmpfs", unix.MS_NOATIME, opts); err != nil {
		return fmt.Errorf("tmpfs mount failed at %s: %w", dir, err)
	}
	return nil
}

// UnmountTmpfs detaches a tmpfs mount.
func UnmountTmpfs(dir string) error {
	if err := unix.Unmount(dir, 0); err != nil {
		return fmt.Errorf("tmpfs unmount failed at %s: %w", dir, err)
	}
	return nil
}

// MakeMountsPrivate disables mount propagation inside a new mount namespace so
// workspace and tmpfs mounts never leak into the parent namespace.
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

# internal/overlay

## Overview
`internal/overlay` manages local copy-on-write workspaces (APFS `clonefile`, `fuse-overlayfs`, unprivileged in-process kernel `overlayfs` with `userxattr` + `volatile`, and Btrfs subvolume snapshots) and creates immutable frozen snapshots of OverlayFS `upperdir` trees for safe checkpoint export.

## Interface
- `CloneTree(src, dst)` requires a new destination outside the source tree. It uses APFS clonefile on macOS and FICLONE on Linux. Check `errors.Is(err, overlay.ErrCoWUnsupported)` for incompatible filesystems. Tree cloning never falls back to copying file data.
- Constants: `[overlay.go:WhiteoutsFile]` (`.mujo_whiteouts.json`), `[overlay.go:OpaqueDirsFile]` (`.mujo_opaque.json`).
- Frozen upperdir snapshots: `[overlay.go:Freeze]`, `[overlay.go:FreezeReport]`.
- Unprivileged FUSE overlay: `[overlay.go:FuseOverlay]` (`Mount`, `Unmount`).
- Unprivileged kernel overlay (Linux): `[kernel_linux.go:KernelOverlay]` (`Mount`, `Unmount`, `Volatile`), `[kernel_linux.go:MakeMountsPrivate]`, `[kernel_linux.go:UserNSSysProcAttr]`.
- Btrfs snapshots: `[overlay.go:IsBtrfsDir]`, `[overlay.go:BtrfsSubvol]` (`Snapshot`, `Delete`).

## Invariants
- `Freeze` removes any existing `out` directory before writing. macOS tries `clonefile` first and preserves portable `user.*` attributes even on the byte-copy path. Linux tries `unix.IoctlFileClone` (`FICLONE`) per regular file first, and falls back to parallel `io.Copy` across `runtime.GOMAXPROCS(0)` workers.
- `[overlay.go:Freeze]` preserves POSIX modes, symlinks, intra-upperdir hardlinks (keyed by `(dev, ino)`), `0/0` char-device and `.wh.<name>` whiteouts (recorded in `.mujo_whiteouts.json`), and opaque directories (`trusted.overlay.opaque`, `user.overlay.opaque`, or `.wh..wh..opq`, recorded in `.mujo_opaque.json`).
- `[kernel_linux.go:KernelOverlay]` mounts via `mount(2)` directly inside an unprivileged user+mount namespace (`userxattr`, optional `volatile` for ephemeral workspaces) with zero external helper processes.
- `[overlay.go:IsBtrfsDir]` checks `unix.Statfs` for `0x9123683e` (`BTRFS_SUPER_MAGIC`).

## Side Effects
- Creates, modifies, and removes local directories and files (`Freeze`, `Mount`, `RemoveAll`).
- Invokes external binaries: `fuse-overlayfs`, `fusermount3`, and `btrfs`.
- Issues Linux `mount(2)`, `umount(2)`, `ioctl(FICLONE)`, `lgetxattr`, `lstat`, and `statfs` syscalls.

## Verification
- Run: `CGO_ENABLED=0 go test -v -count=1 ./internal/cas ./cmd/mujo` (or `mise run test`)

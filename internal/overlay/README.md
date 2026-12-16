# internal/overlay

## Overview
`internal/overlay` manages local Linux copy-on-write workspaces (`fuse-overlayfs`, persistent `podman unshare` kernel `overlayfs`, and Btrfs subvolume snapshots) and creates immutable frozen snapshots of OverlayFS `upperdir` trees for safe checkpoint export.

## Interface
- `CloneTree(src, dst)` requires a new destination outside the source tree. It uses APFS clonefile on macOS and FICLONE on Linux. Check `errors.Is(err, overlay.ErrCoWUnsupported)` for incompatible filesystems. Tree cloning never falls back to copying file data.
- Constants: `[overlay.go:WhiteoutsFile]` (`.mujo_whiteouts.json`), `[overlay.go:OpaqueDirsFile]` (`.mujo_opaque.json`).
- Frozen upperdir snapshots: `[overlay.go:Freeze]`, `[overlay.go:FreezeReport]`.
- Unprivileged FUSE overlay: `[overlay.go:FuseOverlay]` (`Mount`, `Unmount`).
- Persistent rootless kernel overlay: `[overlay.go:StartPersistentKernelOverlay]`, `[overlay.go:PersistentKernelOverlay]` (`Mount`, `Unmount`, `RemoveAll`, `Close`).
- Btrfs snapshots: `[overlay.go:IsBtrfsDir]`, `[overlay.go:BtrfsSubvol]` (`Snapshot`, `Delete`).

## Invariants
- `Freeze` removes any existing `out` directory before writing. macOS tries `clonefile` first and preserves portable `user.*` attributes even on the byte-copy path. Linux tries `unix.IoctlFileClone` (`FICLONE`) per regular file first, and falls back to parallel `io.Copy` across `runtime.GOMAXPROCS(0)` workers.
- `[overlay.go:Freeze]` preserves POSIX modes, symlinks, intra-upperdir hardlinks (keyed by `(dev, ino)`), `0/0` char-device and `.wh.<name>` whiteouts (recorded in `.mujo_whiteouts.json`), and opaque directories (`trusted.overlay.opaque`, `user.overlay.opaque`, or `.wh..wh..opq`, recorded in `.mujo_opaque.json`).
- `[overlay.go:PersistentKernelOverlay]` serializes stdin/stdout line commands (`MOUNT`, `UMOUNT`, `RM`, `QUIT`) with an internal `sync.Mutex` so concurrent callers cannot interleave protocol frames.
- `[overlay.go:IsBtrfsDir]` checks `unix.Statfs` for `0x9123683e` (`BTRFS_SUPER_MAGIC`).

## Side Effects
- Creates, modifies, and removes local directories and files (`Freeze`, `Mount`, `RemoveAll`).
- Invokes external binaries: `fuse-overlayfs`, `fusermount3`, `podman` (`podman unshare sh -c ...`), and `btrfs`.
- Issues Linux `ioctl(FICLONE)`, `lgetxattr`, `lstat`, and `statfs` syscalls.

## Verification
- Run: `CGO_ENABLED=0 go test -v -count=1 ./internal/cas ./cmd/mujo` (or `mise run test`)

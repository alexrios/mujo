# internal/overlay

## Overview

`internal/overlay` manages local copy-on-write (CoW) workspaces (APFS `clonefile`, `fuse-overlayfs`, and unprivileged in-process Linux kernel `overlayfs` with `userxattr` + `volatile`), creates immutable frozen snapshots of OverlayFS `upperdir` trees for checkpoint export, performs strict CoW directory tree cloning (`CloneTree`), and handles external context layer (`--overlay`) and exclusion (`.mujo-ignore`, `--exclude-file`) path rules.

## Interface

- **Frozen upperdir snapshots (`overlay.go`, `freeze_*.go`)**: `[overlay.go:Freeze]`, `[overlay.go:FreezeWithExcludes]`, `[overlay.go:FreezeReport]`, `[freeze_linux.go:CloneOrCopyFile]` / `[freeze_darwin.go:CloneOrCopyFile]`.
- **Constants (`overlay.go`, `ignore.go`)**: `[overlay.go:WhiteoutsFile]` (`.mujo_whiteouts.json`), `[overlay.go:OpaqueDirsFile]` (`.mujo_opaque.json`), `[ignore.go:IgnoreFileName]` (`.mujo-ignore`).
- **Unprivileged FUSE overlay (`overlay.go`)**: `[overlay.go:FuseOverlay]` (`Mount`, `Unmount`).
- **Unprivileged kernel overlay (Linux, `kernel_linux.go`)**: `[kernel_linux.go:KernelOverlay]` (methods: `Mount`, `Unmount`; field: `Volatile bool`), `[kernel_linux.go:MakeMountsPrivate]`, `[kernel_linux.go:UserNSSysProcAttr]`.
- **CoW tree cloning & cleanup (`clonetree.go`, `clonetree_*.go`)**: `[clonetree.go:CloneTree]` (returns error wrapping `ErrCoWUnsupported` when filesystem lacks CoW cloning; never falls back to byte copy), `[clonetree.go:RemoveAllForce]`, `[clonetree.go:CheckDestination]`.
- **Layers & exclusions (`ignore.go`)**: `[ignore.go:NormalizeRelPath]`, `[ignore.go:NormalizeExcludePaths]`, `[ignore.go:IsExcludedPath]`, `[ignore.go:LoadIgnoreFile]`, `[ignore.go:WriteIgnoreFile]`, `[ignore.go:BuildLowerDirs]`, `[ignore.go:EscapeMountOpt]`, `[ignore.go:CollectOverlayIgnorePaths]`.

## Invariants

- **`Freeze` / `FreezeWithExcludes`**: removes any existing `out` directory before writing. On Linux, `CloneOrCopyFile` calls `reflink.Clone` (`FICLONE`) first with parallel `io.Copy` fallback across `runtime.GOMAXPROCS(0)` workers, opening `dst` writable so `user.*` xattrs are preserved on both paths before applying final `os.Chmod`. Directories copy `user.*` xattrs on both Linux and macOS; symlinks copy `user.*` xattrs on macOS only.
- **OverlayFS markers**: preserves POSIX modes, symlinks, intra-upperdir hardlinks keyed by `(dev, ino)`, `0/0` char-device and `.wh.<name>` whiteouts (recorded in `.mujo_whiteouts.json`), and opaque directories (`trusted.overlay.opaque`, `user.overlay.opaque`, or `.wh..wh..opq`, recorded in `.mujo_opaque.json`). `xattrs.go` copies only `user.*` attributes and skips `user.overlay.*`.
- **`KernelOverlay`**: mounts via `mount(2)` directly inside an unprivileged user+mount namespace (`userxattr`, optional `volatile` skipping `sync`/`fsync` for ephemeral workspaces). Escapes `\` `,` and `:` in `lowerdir`, and rejects option strings `>= unix.Getpagesize()`.
- **`FuseOverlay`**: passes lowerdir paths containing `:\,` as `/proc/self/fd/N` inherited descriptors to avoid libfuse splitting errors.
- **Path & layer rules**:
  - `NormalizeRelPath` rejects empty, leading `/` (absolute paths), `.`, `..`, and `../` escapes while preserving leading/trailing spaces in filenames.
  - `BuildLowerDirs` orders `<ovN>:...:<ov1>:<base>[:<deps>]` (last overlay wins).
  - `CollectOverlayIgnorePaths` omits directories that already exist as real directories in `base` or `deps` so shared directories (such as `.github/`) never exclude base siblings on commit.
  - `WriteIgnoreFile` rejects `\r`/`\n` and publishes exclusively via `os.Link`.

## Side Effects

- Creates, modifies, and removes local directories and files (`Freeze`, `CloneTree`, `RemoveAllForce`, `WriteIgnoreFile`).
- Invokes external binaries: `fuse-overlayfs` and `fusermount3`.
- Issues Linux `mount(2)`, `umount(2)`, `ioctl(FICLONE)` (via `internal/reflink`), `lgetxattr`, `lsetxattr`, `llistxattr`, `lstat`, and `statfs` syscalls.

## Verification

- Run: `CGO_ENABLED=0 go test -v -count=1 ./internal/overlay ./cmd/mujo` (or `mise run test`).

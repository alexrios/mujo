# cmd/mujo

## Overview

`cmd/mujo` is the canonical CLI and `serve --stdio` contract for `mujo`. It parses subcommand flags, dispatches operations to `internal/cas`, `internal/overlay`, and `internal/manifest`, and emits JSON responses to `stdout`.

## Stdio protocol

`mujo serve --stdio [--backend fuse|kernel|auto]` reads UTF-8 JSON Lines from stdin, handles requests in order, and writes one JSON object to stdout per input line. Logs go to stderr. Keep requests below 64 KiB (overlong lines are drained cleanly and return an error). The optional `id` is echoed when decoded. The client controls paths with the same filesystem privileges as the CLI; connect only a trusted local caller.

On Linux:

- **`--backend fuse`** (default): mounts `fuse-overlayfs` so host tools can browse `<ws>/merged`.
- **`--backend kernel`**: re-execs once into an unprivileged user+mount namespace (`CLONE_NEWUSER | CLONE_NEWNS`, mapping UID/GID `0` to the caller), sets `MS_REC|MS_PRIVATE`, clears `MUJO_IN_USERNS` so child commands never inherit it, pins the parent OS thread with `Pdeathsig: SIGKILL` (forwarding `SIGINT`/`SIGTERM`), and mounts kernel `overlayfs` directly via `mount(2)` with `userxattr,volatile`. No `sudo`, `podman`, or FUSE daemons are required; mounts tear down automatically when the session exits. `volatile` skips `sync`/`fsync` inside the ephemeral overlay (durable only once committed).
- **`--backend auto`**: runs hidden `_probe-userns` and chooses `kernel` if unprivileged userns kernel overlay succeeds, otherwise falls back to `fuse` with a warning on stderr.

| Operation | Required fields | Optional fields | Successful response |
|---|---|---|---|
| `fork` | `op`, `store`, `branch`, `ws` | `id`, `from` (default `main`), `deps`, `overlays` (array of directories, last wins) | `workspace`, `merged`, `branch`, `parent`, plus `backend: "kernel"` (Linux kernel backend) or `pool_hit` (macOS) |
| `exec` | `op`, `ws`, `cmd` (non-empty argv array) | `id` | `exit_code` (`128 + signal` on signal termination), `stdout`, `stderr` (buffered in memory; rejects `store`/`branch`/`from`/`deps`/`overlays`) |
| `discard` | `op`, `ws` | `id` | `discarded`, plus `cleanup_pending` (macOS) (rejects `store`/`branch`/`from`/`deps`/`overlays`/`cmd`) |

Notes:

- `fork` validates `cas.ValidateBranch(branch)`, rejects non-local refs/branches, and rejects recursive overlay projections via `overlay.CheckDestination`.
- `MUJO_IN_USERNS=1` is trusted only when `os.Geteuid() == 0` inside the mapped userns, then immediately unset.
- Standalone `mujo exec --ws <dir>` explicitly fails on `meta.Backend == "kernel"` (must run via `op: "exec"` inside the owning `serve --stdio` session).
- Standalone `mujo discard --ws <dir>` unmounts in the caller's namespace, so `kernel` workspaces should be discarded inside their owning `serve --stdio` session.
- `commit` reads `m.UpperDir` on the host filesystem; stop writers first.
- Use an initialized store, a new workspace directory, and matching paths for subsequent operations. IDs correlate replies and do not deduplicate retries.
- On macOS, `serve` starts two persistent goroutines consuming a bounded channel of 16 notifications drained against the disk-backed queue under the per-store lock (retirement queue capped at 4 trees before inline deletion). On Linux, `serve` keeps synchronous unmount/delete paths without APFS workers.
- Close stdin to finish the session cleanly.

## Interface

Public subcommands (16):

- `serve` (`--stdio`, `--backend fuse|kernel|auto`) -> `[serve.go:serveWithConfig]` via `[workspace_linux.go:runServe]` / `[workspace_darwin.go:runServe]`
- `freeze` (`--upper`, `--out`) -> `[internal/overlay:Freeze]`
- `export` (`--store`, `--branch`, `--base`, `--upper`, `--parent`, `--chunk-kb`, `--chunker`, `--compress`, `--deltas`, `--max-delta-chain` `0..16`, `--file-cache`, `--file-cache-keep-mode`, `--no-xattrs`, `--exclude-file`) -> `[internal/cas:LocalCAS.Export]`
- `restore` (`--store`, `--ref`, `--out`, `--file-cache`, `--file-cache-keep-mode`, `--readonly-base`, `--no-xattrs`) -> `[internal/cas:LocalCAS.RestoreWithOptions]`
- `merge` (`--store`, `--branch`, `--from`, `--policy fail|ours|theirs`) -> `[internal/cas:LocalCAS.Merge]`
- `compact` (`--store`, `--dead-threshold`) -> `[internal/cas:LocalCAS.Compact]`
- `pin` (`--store`, `--ref`, `--id`, `--ttl`) -> `[internal/cas:LocalCAS.PinWithTTL]`
- `renew-pin` (`--store`, `--id`, `--ttl`) -> `[internal/cas:LocalCAS.RenewPin]`
- `unpin` (`--store`, `--id`) -> `[internal/cas:LocalCAS.Unpin]`
- `init` (`--store`, `--src`, `--branch`, `--lazy`) -> `LocalCAS.Export` by default or `LocalCAS.InitLazy` for a local copy-on-write (CoW) snapshot
- `fork` (`--store`, `--branch`, `--ws`, `--from`, `--deps`, repeatable `--overlay`) -> uses a lazy snapshot directly or restores a packed base into `<store>/bases/<commit>`, mounts `FuseOverlay` on Linux or clones/claims a prepared tree on APFS, writes `<ws>/ws.json` (`[main.go:wsMeta]`)
- `exec` (`--ws`, `-- <cmd...>`) -> runs the command in `meta.MergedDir` with inherited stdin, stdout, and stderr; returns child exit code or `128 + signal`. Rejects `meta.Backend == "kernel"`.
- `commit` (`--store`, `--branch`, `--ws`, `--deltas`, `--exclude-file`) -> freezes Linux `upperdir` or changed macOS paths and exports via `LocalCAS.Export`
- `discard` (`--ws`) -> unmounts and force-removes the workspace on Linux (`overlay.RemoveAllForce`), or retires by rename + bounded async deletion on macOS
- `branches` (`--store`) -> `[internal/cas:LocalCAS.Branches]`
- `verify` (`--a`, `--b`) -> `[internal/manifest:VerifyTrees]`

Internal helper subcommands (not part of the public CLI): `_apfs-maintain <store>` (macOS background pool/retirement maintenance) and `_probe-userns` (Linux userns kernel overlay capability probe).

## Invariants

- Exit codes are fixed: `0` on success (including `-h`/`--help`), `1` on runtime error, unresolved merge conflict (`merge --policy fail`), or tree mismatch (`verify`), and `2` on invalid CLI arguments (`[main.go:usage]`).
- One-shot subcommands (except `exec`) print a single JSON object to `stdout` on success; `serve --stdio` emits JSON Lines (one JSON object per request). Errors go to `stderr` prefixed with `error: `.
- `fork` publishes restored bases by rename under `<store>/bases/<commit>` and persists absolute paths in `<ws>/ws.json`.

## Side Effects

- Spawns subprocesses (`fuse-overlayfs`, `fusermount3`, user commands in `exec`, and self re-exec for Linux userns `_probe-userns` / `serve --backend kernel` or macOS `_apfs-maintain`).
- Issues Linux `mount(2)`, `umount(2)`, and `CLONE_NEWUSER | CLONE_NEWNS` syscalls under `--backend kernel|auto`.
- Reads and writes local CAS stores, workspace directories, and `<ws>/ws.json`.

## Verification

- Run: `CGO_ENABLED=0 go test -v -count=1 ./cmd/mujo` (includes `TestServeKernelLifecycle/{kernel,auto,colon-in-deps-path,standalone-commit-and-restore}` and `TestExecPropagatesStdinAndExitCode`).

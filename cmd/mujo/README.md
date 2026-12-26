# cmd/mujo

## Overview
`cmd/mujo` is the CLI entrypoint for `mujo`. It parses subcommand flags, dispatches operations to `internal/cas`, `internal/overlay`, `internal/objectcas`, `internal/pgstore`, `internal/manifest`, and `internal/metrics`, and writes single-line JSON responses to `stdout`.

## Stdio protocol

`mujo serve --stdio [--backend fuse|kernel|auto]` reads UTF-8 JSON Lines from stdin. On Linux, `--backend fuse` (default) uses `fuse-overlayfs` so host tools can browse `merged`; `--backend kernel` re-execs once into an unprivileged user+mount namespace (`CLONE_NEWUSER | CLONE_NEWNS`) and mounts kernel `overlayfs` directly via `mount(2)` with `userxattr,volatile` (zero `sudo`, zero `podman`, zero FUSE daemons, automatic kernel teardown on exit); `--backend auto` probes userns kernel overlay and falls back to `fuse`. It handles requests in order and writes one JSON object to stdout per input line. Logs go to stderr. Keep requests below 64 KiB. The optional `id` is echoed when decoded. The client controls paths with the same filesystem privileges as the CLI. Connect only a trusted caller.

| Operation | Required fields | Optional fields | Successful response |
|---|---|---|---|
| `fork` | `op`, `store`, `branch`, `ws` | `id`, `from` (default `main`), `deps`, `overlays` (array of directories, last wins) | `workspace`, `merged`, `branch`, `parent`, plus `backend: "kernel"` on Linux kernel backend or `pool_hit` on macOS |
| `exec` | `op`, `ws`, `cmd` (array of argv strings) | `id` | `exit_code`, `stdout`, `stderr` (runs inside `merged`, so it works inside private `kernel` mount namespaces) |
| `discard` | `op`, `ws` | `id` | `discarded`, plus `cleanup_pending` on macOS |

The standalone CLI also accepts an empty directory for `fork --ws`. Use a dedicated directory. A successful `discard` removes the entire workspace. Keep `ws.json` and its workspace in place. New forks persist absolute paths, so subsequent commands can run from another working directory if `--ws` points to the original workspace. For older workspaces with relative metadata, finish from the original working directory.

Use an initialized store, a new workspace directory and the same paths for subsequent operations. Relative paths resolve against the service's working directory. Treat a response with `error` as a failed request. Unknown fields, malformed JSON, unsupported operations and ordinary filesystem errors leave the session open. Before retrying a request whose response was lost, inspect the workspace. IDs correlate replies and do not deduplicate operations.

Darwin starts two persistent goroutines per session. They consume a bounded channel of 16 notifications and drain the same disk-backed queue as standalone commands. The store lock serializes maintenance within a store, including across processes. Distinct stores can progress concurrently. Under pressure a full channel blocks the sender, a pool miss clones synchronously and a full four-tree retirement queue falls back to inline removal. A successful deferred discard releases the path immediately. Errors from later cleanup are reported on stderr and in the store's `.apfs/last-error`.

Close stdin to finish the session. EOF drains local worker notifications and waits for these goroutines before exit. A different process may still own the store lock. Active workspaces remain usable. A later request can resume interrupted disk maintenance. Linux keeps the existing FUSE mount and synchronous unmount paths without APFS workers.

## Interface
- Entrypoint `[main.go:main]` dispatches the following subcommands:
  - `freeze` (`--upper`, `--out`) -> `[internal/overlay:Freeze]`
  - `export` (`--store`, `--branch`, `--base`, `--upper`, `--parent`, `--chunk-kb`, `--chunker`, `--compress`, `--deltas`, `--max-delta-chain`, `--file-cache`, `--file-cache-keep-mode`, `--no-xattrs`, `--encrypt-key-hex`, `--exclude-file`) -> `[internal/cas:LocalCAS.Export]`
  - `restore` (`--store`, `--ref`, `--out`, `--prefetch-list`, `--file-cache`, `--file-cache-keep-mode`, `--readonly-base`, `--no-xattrs`, `--encrypt-key-hex`) -> `[internal/cas:LocalCAS.RestoreWithOptions]`
  - `merge` (`--store`, `--branch`, `--from`, `--policy`) -> `[internal/cas:LocalCAS.Merge]`
  - `compact` (`--store`, `--dead-threshold`, `--encrypt-key-hex`, `--pg-dsn`) -> `[internal/cas:LocalCAS.CompactWithOptions]` and optional `[internal/pgstore:PGMetaStore.PurgeExpiredPins]`
  - `pin` (`--store`, `--ref`, `--id`, `--ttl`, `--pg-dsn`) -> `[internal/cas:LocalCAS.PinWithTTL]` and optional `[internal/pgstore:PGMetaStore.Pin]`
  - `renew-pin` (`--store`, `--id`, `--ttl`, `--pg-dsn`) -> `[internal/cas:LocalCAS.RenewPin]` and optional `[internal/pgstore:PGMetaStore.RenewPin]`
  - `unpin` (`--store`, `--id`, `--pg-dsn`) -> `[internal/cas:LocalCAS.Unpin]` and optional `[internal/pgstore:PGMetaStore.Unpin]`
  - `s3-push` (`--store`, `--branch`, `--endpoint`, `--bucket`, `--access-key`, `--secret-key`, `--sigv4`, `--pack-cache`, `--upload-workers`, `--pg-dsn`, `--parent`, `--encrypt-key-hex`) -> `[internal/objectcas:ObjectCASStore.Push]` and optional `[internal/pgstore:PGMetaStore.UpdateBranchHeadCAS]`
  - `s3-pull` (`--store`, `--branch`, `--endpoint`, `--bucket`, `--out`, `--access-key`, `--secret-key`, `--sigv4`, `--pack-cache`, `--file-cache`, `--file-cache-keep-mode`, `--readonly-base`, `--no-xattrs`, `--pg-dsn`, `--encrypt-key-hex`) -> `[internal/objectcas:ObjectCASStore.PullAndRestoreWithOptions]`
  - `init` (`--store`, `--src`, `--branch`, `--lazy`) -> `LocalCAS.Export` by default or `LocalCAS.InitLazy` for a local CoW snapshot.
  - `fork` (`--store`, `--branch`, `--ws`, `--from`, `--deps`, repeatable `--overlay`) -> uses a lazy snapshot directly or restores a packed base into `<store>/bases/<commit>`, mounts `[internal/overlay:FuseOverlay]` on Linux or claims a single-use prepared tree on APFS with a synchronous clone on miss, writes `<ws>/ws.json` (`[main.go:wsMeta]`)
  - `exec` (`--ws`, `-- <cmd...>`) -> runs the command in `meta.MergedDir` with inherited stdin, stdout and stderr. Returns the child exit code or `128 + signal` for signal termination.
  - `commit` (`--store`, `--branch`, `--ws`, `--inline`, `--queued`, `--deltas`, `--exclude-file`) -> freezes the Linux upper layer or changed macOS paths and exports via `LocalCAS.Export` or `QueuedExporter`
  - `discard` (`--ws`) -> unmounts and removes the workspace on Linux. On Darwin, retires it by rename and queues deletion when capacity allows
  - `branches` (`--store`) -> `[internal/cas:LocalCAS.Branches]`
  - `verify` (`--a`, `--b`) -> `[internal/manifest:VerifyTrees]`
- Helper functions: `[main.go:usage]`, `[main.go:emitJSON]`, `[main.go:die]`.

## Invariants
- Exit codes are fixed: `0` on success, `1` on runtime error, unresolved merge conflict (`merge --policy fail`), or tree mismatch (`verify`), and `2` on invalid CLI arguments or `-h`/`--help` (`[main.go:usage]`).
- Every subcommand except `exec` prints a single JSON object to `stdout` on success; errors are written to `stderr` prefixed with `error: `.
- `--encrypt-key-hex` falls back to the `MUJO_ENCRYPT_KEY` environment variable via `[internal/cas:ParseEncryptKeyHex]`.
- `fork` publishes successfully restored bases by rename under `<store>/bases/<commit>` and records workspace mount paths in `<ws>/ws.json` (`[main.go:wsMeta]`).

## Side Effects
- Spawns subprocesses (`fuse-overlayfs`, `fusermount3`, and user commands in `exec`).
- Reads and writes local CAS stores, workspace directories, and `<ws>/ws.json`.
- Opens network connections to S3 HTTP endpoints (`s3-push`, `s3-pull`), PostgreSQL servers when `--pg-dsn` is supplied, and OTLP/HTTP endpoints when `OTEL_EXPORTER_OTLP_ENDPOINT` is set.
- Initializes and flushes OpenTelemetry metrics via `[internal/metrics:Init]` and records S3 counters via `[internal/metrics:RecordS3]`.

## Verification
- Run: `CGO_ENABLED=0 go test -v -count=1 ./cmd/mujo` (or `mise run test`)

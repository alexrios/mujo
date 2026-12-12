# cmd/mujo

## Overview
`cmd/mujo` is the CLI entrypoint for `mujo`. It parses subcommand flags, dispatches operations to `internal/cas`, `internal/overlay`, `internal/objectcas`, `internal/pgstore`, `internal/manifest`, and `internal/metrics`, and writes single-line JSON responses to `stdout`.

## Interface
- Entrypoint `[main.go:main]` dispatches the following subcommands:
  - `freeze` (`--upper`, `--out`) -> `[internal/overlay:Freeze]`
  - `export` (`--store`, `--branch`, `--base`, `--upper`, `--parent`, `--chunk-kb`, `--chunker`, `--compress`, `--deltas`, `--max-delta-chain`, `--file-cache`, `--file-cache-keep-mode`, `--no-xattrs`, `--encrypt-key-hex`, `--metrics-out`) -> `[internal/cas:LocalCAS.Export]`
  - `restore` (`--store`, `--ref`, `--out`, `--prefetch-list`, `--file-cache`, `--file-cache-keep-mode`, `--readonly-base`, `--no-xattrs`, `--encrypt-key-hex`, `--metrics-out`) -> `[internal/cas:LocalCAS.RestoreWithOptions]`
  - `merge` (`--store`, `--branch`, `--from`, `--policy`) -> `[internal/cas:LocalCAS.Merge]`
  - `compact` (`--store`, `--dead-threshold`, `--encrypt-key-hex`, `--pg-dsn`, `--metrics-out`) -> `[internal/cas:LocalCAS.CompactWithOptions]` and optional `[internal/pgstore:PGMetaStore.PurgeExpiredPins]`
  - `pin` (`--store`, `--ref`, `--id`, `--ttl`, `--pg-dsn`) -> `[internal/cas:LocalCAS.PinWithTTL]` and optional `[internal/pgstore:PGMetaStore.Pin]`
  - `renew-pin` (`--store`, `--id`, `--ttl`, `--pg-dsn`) -> `[internal/cas:LocalCAS.RenewPin]` and optional `[internal/pgstore:PGMetaStore.RenewPin]`
  - `unpin` (`--store`, `--id`, `--pg-dsn`) -> `[internal/cas:LocalCAS.Unpin]` and optional `[internal/pgstore:PGMetaStore.Unpin]`
  - `s3-push` (`--store`, `--branch`, `--endpoint`, `--bucket`, `--access-key`, `--secret-key`, `--sigv4`, `--pack-cache`, `--upload-workers`, `--pg-dsn`, `--parent`, `--encrypt-key-hex`, `--metrics-out`) -> `[internal/objectcas:ObjectCASStore.Push]` and optional `[internal/pgstore:PGMetaStore.UpdateBranchHeadCAS]`
  - `s3-pull` (`--store`, `--branch`, `--endpoint`, `--bucket`, `--out`, `--access-key`, `--secret-key`, `--sigv4`, `--pack-cache`, `--file-cache`, `--file-cache-keep-mode`, `--readonly-base`, `--no-xattrs`, `--pg-dsn`, `--encrypt-key-hex`, `--metrics-out`) -> `[internal/objectcas:ObjectCASStore.PullAndRestoreWithOptions]`
  - `init` (`--store`, `--src`, `--branch`) -> `[internal/cas:LocalCAS.Export]`
  - `fork` (`--store`, `--branch`, `--ws`, `--from`, `--deps`) -> restores base into `<store>/bases/<commit>`, mounts `[internal/overlay:FuseOverlay]`, writes `<ws>/ws.json` (`[main.go:wsMeta]`)
  - `exec` (`--ws`, `-- <cmd...>`) -> executes command in `meta.MergedDir`
  - `commit` (`--store`, `--branch`, `--ws`, `--inline`, `--queued`, `--deltas`) -> freezes `upperdir` via `[internal/overlay:Freeze]` and exports via `LocalCAS.Export` or `QueuedExporter`
  - `discard` (`--ws`) -> unmounts `meta.MergedDir` and removes `<ws>`
  - `branches` (`--store`) -> `[internal/cas:LocalCAS.Branches]`
  - `verify` (`--a`, `--b`) -> `[internal/manifest:VerifyTrees]`
- Helper functions: `[main.go:usage]`, `[main.go:emitJSON]`, `[main.go:die]`, `[main.go:maybeWriteMetrics]`.

## Invariants
- Exit codes are fixed: `0` on success, `1` on runtime error, unresolved merge conflict (`merge --policy fail`), or tree mismatch (`verify`), and `2` on invalid CLI arguments or `-h`/`--help` (`[main.go:usage]`).
- Every subcommand except `exec` prints a single JSON object to `stdout` on success; errors are written to `stderr` prefixed with `error: `.
- `--encrypt-key-hex` falls back to the `MUJO_ENCRYPT_KEY` environment variable via `[internal/cas:ParseEncryptKeyHex]`.
- `fork` caches restored base trees under `<store>/bases/<commit>` and records workspace mount paths in `<ws>/ws.json` (`[main.go:wsMeta]`).

## Side Effects
- Spawns subprocesses (`fuse-overlayfs`, `fusermount3`, and user commands in `exec`).
- Reads and writes local CAS stores, workspace directories, `<ws>/ws.json`, and optional Prometheus files (`--metrics-out`).
- Opens network connections to S3 HTTP endpoints (`s3-push`, `s3-pull`) and PostgreSQL servers when `--pg-dsn` is supplied.
- Updates process-global counters in `[internal/metrics:Default]`.

## Verification
- Run: `CGO_ENABLED=0 go test -v -count=1 ./cmd/mujo` (or `mise run test`)

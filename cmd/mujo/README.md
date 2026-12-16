# cmd/mujo

## Overview
`cmd/mujo` is the CLI entrypoint for `mujo`. It parses subcommand flags, dispatches operations to `internal/cas`, `internal/overlay`, `internal/objectcas`, `internal/pgstore`, `internal/manifest`, and `internal/metrics`, and writes single-line JSON responses to `stdout`.

## Interface
- Entrypoint `[main.go:main]` dispatches the following subcommands:
  - `freeze` (`--upper`, `--out`) -> `[internal/overlay:Freeze]`
  - `export` (`--store`, `--branch`, `--base`, `--upper`, `--parent`, `--chunk-kb`, `--chunker`, `--compress`, `--deltas`, `--max-delta-chain`, `--file-cache`, `--file-cache-keep-mode`, `--no-xattrs`, `--encrypt-key-hex`) -> `[internal/cas:LocalCAS.Export]`
  - `restore` (`--store`, `--ref`, `--out`, `--prefetch-list`, `--file-cache`, `--file-cache-keep-mode`, `--readonly-base`, `--no-xattrs`, `--encrypt-key-hex`) -> `[internal/cas:LocalCAS.RestoreWithOptions]`
  - `merge` (`--store`, `--branch`, `--from`, `--policy`) -> `[internal/cas:LocalCAS.Merge]`
  - `compact` (`--store`, `--dead-threshold`, `--encrypt-key-hex`, `--pg-dsn`) -> `[internal/cas:LocalCAS.CompactWithOptions]` and optional `[internal/pgstore:PGMetaStore.PurgeExpiredPins]`
  - `pin` (`--store`, `--ref`, `--id`, `--ttl`, `--pg-dsn`) -> `[internal/cas:LocalCAS.PinWithTTL]` and optional `[internal/pgstore:PGMetaStore.Pin]`
  - `renew-pin` (`--store`, `--id`, `--ttl`, `--pg-dsn`) -> `[internal/cas:LocalCAS.RenewPin]` and optional `[internal/pgstore:PGMetaStore.RenewPin]`
  - `unpin` (`--store`, `--id`, `--pg-dsn`) -> `[internal/cas:LocalCAS.Unpin]` and optional `[internal/pgstore:PGMetaStore.Unpin]`
  - `s3-push` (`--store`, `--branch`, `--endpoint`, `--bucket`, `--access-key`, `--secret-key`, `--sigv4`, `--pack-cache`, `--upload-workers`, `--pg-dsn`, `--parent`, `--encrypt-key-hex`) -> `[internal/objectcas:ObjectCASStore.Push]` and optional `[internal/pgstore:PGMetaStore.UpdateBranchHeadCAS]`
  - `s3-pull` (`--store`, `--branch`, `--endpoint`, `--bucket`, `--out`, `--access-key`, `--secret-key`, `--sigv4`, `--pack-cache`, `--file-cache`, `--file-cache-keep-mode`, `--readonly-base`, `--no-xattrs`, `--pg-dsn`, `--encrypt-key-hex`) -> `[internal/objectcas:ObjectCASStore.PullAndRestoreWithOptions]`
  - `init` (`--store`, `--src`, `--branch`) -> `[internal/cas:LocalCAS.Export]`
  - `fork` (`--store`, `--branch`, `--ws`, `--from`, `--deps`) -> restores base into `<store>/bases/<commit>`, mounts `[internal/overlay:FuseOverlay]` on Linux or claims a single-use prepared tree on APFS with a synchronous clone on miss, writes `<ws>/ws.json` (`[main.go:wsMeta]`)
  - `exec` (`--ws`, `-- <cmd...>`) -> executes command in `meta.MergedDir`
  - `commit` (`--store`, `--branch`, `--ws`, `--inline`, `--queued`, `--deltas`) -> freezes the Linux upper layer or changed macOS paths and exports via `LocalCAS.Export` or `QueuedExporter`
  - `discard` (`--ws`) -> unmounts and removes the workspace on Linux. On Darwin, retires it by rename and queues deletion when capacity allows
  - `branches` (`--store`) -> `[internal/cas:LocalCAS.Branches]`
  - `verify` (`--a`, `--b`) -> `[internal/manifest:VerifyTrees]`
- Helper functions: `[main.go:usage]`, `[main.go:emitJSON]`, `[main.go:die]`.

## Invariants
- Exit codes are fixed: `0` on success, `1` on runtime error, unresolved merge conflict (`merge --policy fail`), or tree mismatch (`verify`), and `2` on invalid CLI arguments or `-h`/`--help` (`[main.go:usage]`).
- Every subcommand except `exec` prints a single JSON object to `stdout` on success; errors are written to `stderr` prefixed with `error: `.
- `--encrypt-key-hex` falls back to the `MUJO_ENCRYPT_KEY` environment variable via `[internal/cas:ParseEncryptKeyHex]`.
- `fork` caches restored base trees under `<store>/bases/<commit>` and records workspace mount paths in `<ws>/ws.json` (`[main.go:wsMeta]`).

## Side Effects
- Spawns subprocesses (`fuse-overlayfs`, `fusermount3`, and user commands in `exec`).
- Reads and writes local CAS stores, workspace directories, and `<ws>/ws.json`.
- Opens network connections to S3 HTTP endpoints (`s3-push`, `s3-pull`), PostgreSQL servers when `--pg-dsn` is supplied, and OTLP/HTTP endpoints when `OTEL_EXPORTER_OTLP_ENDPOINT` is set.
- Initializes and flushes OpenTelemetry metrics via `[internal/metrics:Init]` and records S3 counters via `[internal/metrics:RecordS3]`.

## Verification
- Run: `CGO_ENABLED=0 go test -v -count=1 ./cmd/mujo` (or `mise run test`)

# mujo Architecture

*   **Author:** Ephemeral-AI-Lab / mujo engineering team
*   **Status:** Approved
*   **Date:** 2026-12-26

--------------------------------------------------------------------------------

## Overview

`mujo` is a pure-Go (`CGO_ENABLED=0`) static CLI and library for parallel coding-agent workspaces. It decouples ephemeral workspace execution (native copy-on-write filesystems: macOS APFS `clonefile(2)`, Linux `fuse-overlayfs`, unprivileged in-process kernel `overlayfs` with `userxattr` + `volatile`, or Btrfs subvolumes) from immutable portable checkpoint storage (content-addressed 4 MiB packfiles, compact binary manifests/indexes, optional AES-256-GCM encryption, and local or PostgreSQL + S3 metadata synchronization).

## The Problem

Parallel coding agents fork a prepared repository tree, run compilers and test suites, discard approximately 90% of attempts, and publish approximately 10% as portable checkpoints that another worker or host can restore.

Systems that place a FUSE daemon and database directly on the filesystem hot path (such as LayerFS 2.0.0) incur userspace syscall, single-threaded overlay-owner, and SQLite lookup overhead on every `stat`, `open`, `write`, and temporary build artifact—even for the ~90% of attempts that are immediately discarded. Furthermore, storing binary packs inside a monolithic SQLite file prevents incremental cross-host object sync.

`mujo` solves this by running execution directly on kernel-native copy-on-write filesystems (`fuse-overlayfs`, kernel `overlayfs`, or Btrfs snapshots) with zero CAS or database I/O during discarded runs, and invoking its content-addressed exporter only when an agent retains a generation.

## Goals

*   Deliver a single static binary (`CGO_ENABLED=0`, zero shared-library dependencies) for Linux and macOS covering local and distributed workspace lifecycles, plus a persistent `mujo serve --stdio` session server.
*   Bypass all CAS and database I/O for discarded attempts (`umount + rm -rf`).
*   Preserve strict POSIX semantics on export and restore: file bytes, directories, permissions, symlinks, hardlink groups, OverlayFS whiteouts and opaque directories, sparse files (`SEEK_DATA`/`SEEK_HOLE`), and `user.*` extended attributes (`--no-xattrs` opt-in).
*   Support crash-safe atomic branch-head updates (local `flock` + `fsync` + `rename`, or PostgreSQL compare-and-swap via `pgx/v5` + `sqlc`), bounded XOR delta chains (max depth 4), optional AES-256-GCM pack encryption (`MJCE\x01`), 3-way LCA branch merging, and TTL-based reader pins immune to online pack compaction.
*   Maintain a clean, race-free Go codebase (`mise run test` and `mise run test-race` pass with zero data races).

## Non-Goals

*   Replacing FUSE or Btrfs CoW for workloads dominated by frequent sparse 4 KiB in-place overwrites inside multi-100 MiB files on ext4 (where OverlayFS kernel copy-up copies the entire file).
*   Providing a live POSIX network filesystem (NFS/SMB) or byte-range FUSE mount over remote S3 objects.
*   Supporting native Windows execution (Linux and macOS only).

## Open Questions

*   **Live PostgreSQL + S3 multi-host WAN validation**: `internal/pgstore` unit tests validate schema/queries offline, and `internal/objectcas` validates against `LocalHTTPServer`. Automated CI against live PostgreSQL 16+ and MinIO/S3 over real WAN latency remains an operational follow-up.

## Critical User Journeys (CUJs)

### CUJ 1: Fork, Build, and Discard (~90% of Attempts)

*   **Given**: A base repository imported into `<store>` (`mujo init`) and an optional shared read-only dependency directory (`--deps`).
*   **When**: An agent runs `mujo fork --store <store> --branch agent1 --ws <ws> --from main --deps <deps>`, executes a failing build via `mujo exec`, and runs `mujo discard --ws <ws>`.
*   **Then**: The build runs natively on OverlayFS/Btrfs with zero CAS or database writes, the shared dependency layer remains untouched, and `discard` unmounts and deletes the private `upperdir` without modifying `<store>`.

### CUJ 2: Commit, 3-Way Merge, and Cross-Host Restore (~10% Retained)

*   **Given**: Two sibling workspaces forked from `main` that modify disjoint paths.
*   **When**: Both agents run `mujo commit --queued --deltas`, `mujo merge --branch main --from <branch> --policy fail`, `mujo s3-push --pg-dsn <dsn>`, and a fresh worker runs `mujo s3-pull --pg-dsn <dsn> --file-cache <fcache> --readonly-base`.
*   **Then**: `freeze` captures an immutable generation before background export, 3-way LCA merge produces a deterministic merged commit, `s3-push` uploads only new 4 MiB packs before advancing the remote ref, and `s3-pull` restores an identical tree verified by `mujo verify`.

## Technical Plan (Architecture)

![mujo Decoupled Execution and Persistence Architecture](../diagrams/mujo-architecture.png)

*Editable source: [mujo-architecture.excalidraw](../diagrams/mujo-architecture.excalidraw) ([SVG](../diagrams/mujo-architecture.svg)).*

`mujo` is structured into seven internal packages behind a single CLI entrypoint (`cmd/mujo`):

```mermaid
flowchart TD
    CLI["cmd/mujo (CLI, serve --stdio, Lifecycle)"]
    OV["internal/overlay (Freeze, FuseOverlay, KernelOverlay, BtrfsSubvol, APFS)"]
    REF["internal/reflink (APFS clonefile / Linux FICLONE)"]
    CAS["internal/cas (LocalCAS, FastCDC, MJCM/MJCI/MJCE, XOR Deltas, Merge, Compact, Lazy)"]
    OBJ["internal/objectcas (S3Client SigV4, PackCacheDir, ObjectCASStore)"]
    PG["internal/pgstore (pgx/v5 + sqlc: branches, commits, packs, reader_pins)"]
    MAN["internal/manifest (Deterministic SHA-256 Tree Verification)"]
    MET["internal/metrics (OpenTelemetry SDK & OTLP/HTTP -> otelcol)"]

    CLI --> OV
    CLI --> CAS
    CLI --> OBJ
    CLI --> PG
    CLI --> MAN
    CLI --> MET
    OV --> REF
    CAS --> OV
    CAS --> MET
    OBJ --> CAS
```

### Data Flow & Storage Formats
1. **Execution (`internal/overlay`, `internal/reflink`)**:
   - **Linux**: mounts an immutable lower tree (optionally stacked with `--deps` and non-committed `--overlay` context layers) under a private `upperdir` via `fuse-overlayfs` (default CLI) or unprivileged in-process `KernelOverlay` (`CLONE_NEWUSER | CLONE_NEWNS` + `mount(2)` with `userxattr,volatile` inside `mujo serve --stdio --backend kernel|auto`).
   - **macOS**: clones base files with APFS `clonefile(2)` backed by a 1-clone warm pool per store and an async 4-tree retirement queue (no FUSE or VM required).
   - **Deferred init (`--lazy`)**: keeps a local CoW snapshot until the first commit, merge, restore, pin, or S3 push packs it into `LocalCAS`.
   - `Freeze` snapshots Linux `upperdir` via `ioctl(FICLONE)` reflink (with parallel copy fallback) or diffs macOS workspace metadata against the local baseline, recording whiteouts (`0/0` char devs, `.wh.*`) and opaque directory xattrs.
2. **Local CAS (`internal/cas`)**:
   - Files `< 128 KiB` are chunked directly; files `>= 128 KiB` use Gear-hash FastCDC (`16 KiB` min / `64 KiB` target / `256 KiB` max) with 32-byte BLAKE3 digests (`[digest.go:Digest]`).
   - Optional XOR deltas (`[delta.go:EncodeXORDelta]`) are bounded to `MaxDeltaChain = 4` and accepted only when the encoded delta is `< 85%` of the standalone encoded chunk.
   - Chunks are packed into `4 MiB` packfiles (`packs/<id>.pack`), optionally encrypted with AES-256-GCM (`MJCE\x01` + 12-byte nonce + tag).
   - Manifests (`MJCM\x01` + Zstd) and chunk indexes (`MJCI\x01` + Zstd) use compact binary framing with transparent fallback to legacy JSON.
   - Restore shards regular files by parent directory across `GOMAXPROCS` workers using `unix.Openat`, skipping `fchmod` when `umask` matches, and linking immutable files from `--file-cache` when `--readonly-base` is set.
3. **Distributed Sync (`internal/objectcas`, `internal/pgstore`)**:
   - `ObjectCASStore.Push` checks `knownPacks` and `S3.Head` across concurrent workers, uploads only missing packs, then writes manifest, index, and branch ref.
   - `PGMetaStore` persists `branches` (with single-statement CAS `UpdateBranchHeadCAS`), `commits`, `packs`, and TTL-bounded `reader_pins` (`expires_at > NOW()`).

## Alternatives Considered

### Alternative A: Stock LayerFS 2.0.0 (FUSE + Embedded SQLite Packs)

*   **Pros**: Sub-millisecond sparse 4 KiB in-place overwrites inside 100 MiB files (no copy-up); single-file local store; built-in history and branch model.
*   **Cons**: Every cold `stat`, `open`, `write`, and temporary build artifact crosses FUSE and serializes through the workspace's single-threaded overlay owner and SQLite DB; rename-based editor saves bypass write recognition and pay double SQLite I/O + full rechunking; SQLite backups upload the entire store file rather than incremental packs; `project export` breaks hardlinks and densifies sparse files.
*   **Reason for Rejection**: Rejected by author for general coding-agent fleets because empirical 30-pair benchmarks showed native OverlayFS + decoupled CAS cuts 10k-file metadata discard time by 49.7% (`230.4 ms` vs `457.9 ms`), fork-and-discard time by 80.3%, and rename-based 100 MiB saves by 72.3%, with break-even retention `S/E = 2.21` (winning at 0%, 10%, and 100% retention).

### Alternative B: Python Prototype (`overlaycas-py`)

*   **Pros**: Fast to iterate during Round 1–3 exploration; zero third-party dependencies.
*   **Cons**: Single-threaded GIL bottleneck on hashing, chunking, and Zstd compression; high per-file syscall overhead during 10k-file restore and 100 MiB export (~900 ms).
*   **Reason for Rejection**: Rejected by author for production because compiled parallel workers with native BLAKE3, directory-sharded `openat` restores, and static deployment are required for low-latency local and shared checkpoints.

### Alternative C: Rust Core (`overlaycas-rs`)

*   **Pros**: Native speed with Rayon + BLAKE3 + Zstd; strong memory safety.
*   **Cons**: Requires C toolchain/sysroot workarounds (`zig cc`) on minimal hosts without `gcc`, longer incremental compile times, and heavier dependency management for S3 SigV4 + PostgreSQL client integration.
*   **Reason for Rejection**: Rejected by author in favor of pure Go (`CGO_ENABLED=0`), which achieves comparable throughput via `GOMAXPROCS` workers, directory-sharded `unix.Openat`, pooled Zstd encoders/decoders, and zero-CGO static builds while integrating `pgx/v5` + `sqlc` and pure-Go S3 SigV4 in one binary.

### Alternative D: Chunk-Granular WAN `Range GET` over Object Storage

*   **Pros**: Avoids downloading unused chunks from a 4 MiB packfile when only one small file is needed.
*   **Cons**: Amplifies HTTP request count and WAN RTT when restoring multi-file working sets, and interacts poorly with depth-4 delta chains whose base chunks reside in older packs (up to 5 dependent `Range GET`s per chunk).
*   **Reason for Rejection**: Rejected by author in favor of pack-granular `GET` backed by a local NVMe `PackCacheDir` (`0444` read-only cache) and `--file-cache` hardlinking, which amortizes WAN RTT across 4 MiB packs and eliminates repeat downloads across workers on the same host.

--------------------------------------------------------------------------------

## Non-Functional Requirements

### Key Invariants & Empirical Summary
- **Crash & concurrency safety**: All local metadata updates use `flock` + `fsync` + `rename` (`[cas.go:atomicWrite]`); PostgreSQL branch heads use conditional SQL CAS (`[store.go:PGMetaStore.UpdateBranchHeadCAS]`). Active TTL pins (`PinRecord.ExpiresAt` / `reader_pins.expires_at`) prevent `CompactWithOptions` from deleting live packs; expired pins are automatically purged during compaction.
- **Security**: Optional pack encryption uses AES-256-GCM (`MJCE\x01`) with a 12-byte random nonce per pack and `MJCE\x01` as AAD; key material is supplied via `--encrypt-key-hex` or `MUJO_ENCRYPT_KEY` (64 hex chars).
- **Performance (v1/v2 empirical baseline)**:
  - Native OverlayFS + tracked CAS beat stock LayerFS 2.0.0 SQLite by 49.7% on 30-pair 10k-file metadata discard (`S/E = 2.21`), 80.3% on 256 MiB fork-and-discard, and 72.3% on 100 MiB atomic-rename saves.
  - Binary `MJCM`/`MJCI` framing, directory-sharded `unix.Openat` restores, `--file-cache --readonly-base` hardlinking, and in-process unprivileged `KernelOverlay` (`userxattr,volatile`) eliminate both Python export overhead and per-workspace `fuse-overlayfs` / `podman unshare` daemon overhead.
  - Known boundary: sparse 4 KiB in-place overwrites on 100 MiB files on ext4 OverlayFS incur full-file copy-up (~117 ms vs `0.7 ms` in stock LayerFS); use Btrfs snapshots or LayerFS for that workload class.

### Additional Resources
*   [Repository README](../../README.md)
*   [internal/cas Contract](../../internal/cas/README.md)
*   [internal/objectcas Contract](../../internal/objectcas/README.md)
*   [internal/pgstore Contract](../../internal/pgstore/README.md)

--------------------------------------------------------------------------------

## Detailed Implementation Plan

All core packages are implemented and verified in the `mujo` repository:

1. `internal/cas/` — `LocalCAS`, FastCDC, `MJCM`/`MJCI`/`MJCE` codecs, XOR deltas, 3-way merge, TTL pins, compaction, queued exporter.
2. `internal/objectcas/` — `S3Client` (SigV4), `ObjectCASStore` with `PackCacheDir` and concurrent pack upload, `LocalHTTPServer`.
3. `internal/pgstore/` — `schema.sql`, `queries.sql`, `sqlc`-generated `pgx/v5` bindings, `PGMetaStore`.
4. `internal/overlay/`, `internal/reflink/`, `internal/manifest/`, `internal/metrics/`, `cmd/mujo/` — CoW workspace backends, single-file reflink helpers, deterministic SHA-256 tree verification, OpenTelemetry OTLP metrics, CLI, and `serve --stdio`.

### Verification Plan

*   **Compilation/Build**: `mise run build` (`CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/mujo ./cmd/mujo`)
*   **Static Analysis**: `mise run vet` (`go vet ./...`)
*   **Unit & Integration Tests**: `mise run test` (`CGO_ENABLED=0 go test -v -count=1 ./...`)
*   **Race Detection**: `mise run test-race` (`go test -race -count=1 ./...`)
*   **Microbenchmarks**: `mise run bench` (`CGO_ENABLED=0 go test -run=^$ -bench=. -benchmem -count=3 ./internal/cas`)

--------------------------------------------------------------------------------

*Drafted with EGM*

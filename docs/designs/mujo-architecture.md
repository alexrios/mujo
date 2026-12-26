# mujo Architecture

* **Author:** Ephemeral-AI-Lab / mujo engineering team
* **Status:** Approved
* **Date:** 2026-12-26

---

## Overview

`mujo` is a pure-Go (`CGO_ENABLED=0`) static CLI and library for parallel coding-agent workspaces. It decouples ephemeral workspace execution on native copy-on-write (CoW) filesystems (macOS APFS `clonefile(2)`, Linux `fuse-overlayfs`, or unprivileged in-process Linux kernel `overlayfs` with `userxattr,volatile`) from immutable local checkpoint storage (content-addressed 4 MiB packfiles, compact Zstd-compressed binary manifests and indexes, and atomic local branch-head updates).

## The Problem

Parallel coding agents fork a prepared repository tree, run compilers and test suites, discard approximately 90% of attempts, and retain approximately 10% as checkpoints.

Systems that place a FUSE daemon and database directly on the filesystem hot path (such as LayerFS 2.0.0) incur userspace syscall, single-threaded overlay-owner, and SQLite lookup overhead on every `stat`, `open`, `write`, and temporary build artifact—even for the ~90% of attempts that are immediately discarded.

`mujo` separates execution from persistence: runs execute directly on native CoW workspaces with zero Content-Addressed Store (CAS) I/O during discarded attempts, and invoke the exporter only when an agent retains a generation.

## Goals

* Deliver a single static binary (`CGO_ENABLED=0`, zero shared-library dependencies, 5 direct Go dependencies) for Linux and macOS, plus a persistent `mujo serve --stdio` session server.
* Bypass all CAS I/O for discarded attempts (`umount` + delete on Linux; rename + bounded async retirement on macOS APFS).
* Preserve strict POSIX fidelity on export and restore: file bytes, directories, permissions, symlinks, hardlink groups, OverlayFS whiteouts and opaque directories, sparse files (including all-hole files via `SEEK_DATA`/`SEEK_HOLE` and `Ftruncate`), and `user.*` extended attributes (`--no-xattrs` opt-in).
* Guarantee crash-safe atomic local branch-head updates (`flock` + `fsync` + `rename`), bounded XOR delta chains (default 4, hard cap `MaxAllowedDeltaChain = 16`), 3-way Lowest Common Ancestor (LCA) branch merging with `file/dir` conflict detection and hardlink re-anchoring, deferred initialization (`init --lazy`), non-committed context layers (`--overlay`), and Time-to-Live (TTL) reader pins immune to online pack compaction.
* Maintain a clean, race-free Go codebase (`mise run test` and `mise run test-race` pass with zero data races).

## Non-Goals

* Replacing FUSE or CoW filesystems for workloads dominated by frequent sparse 4 KiB in-place overwrites inside multi-100 MiB files on `ext4` (where kernel OverlayFS copy-up copies the entire file).
* Providing a live POSIX network filesystem (NFS/SMB) or built-in remote object-store / database synchronization (S3 and PostgreSQL layers were intentionally removed to keep the default binary small and local-first).
* Providing encryption at rest inside `mujo` packfiles (use filesystem/volume encryption such as FileVault or LUKS).
* Supporting native Windows execution (Linux and macOS only).

## Critical User Journeys (CUJs)

### CUJ 1: Fork, Build, and Discard (~90% of Attempts)

* **Given**: A base repository imported into `<store>` (`mujo init`) and an optional shared read-only dependency directory (`--deps`).
* **When**: An agent forks a workspace (`mujo fork` or `mujo serve --stdio --backend kernel`), executes a failing build (`mujo exec` or stdio `op: "exec"`), and runs `discard`.
* **Then**: The build runs natively on APFS/OverlayFS with zero CAS writes, the shared dependency layer remains untouched, and `discard` removes the private workspace without modifying `<store>`.

### CUJ 2: Commit, 3-Way Merge, and Restore (~10% Retained)

* **Given**: Two sibling workspaces forked from `main` that modify disjoint paths.
* **When**: Both agents run `mujo commit --deltas`, `mujo merge --branch main --from <branch> --policy fail`, and another worker restores via `mujo restore --ref main --out ./restored --file-cache ./fcache --readonly-base`.
* **Then**: `Freeze` captures an immutable generation before export, 3-way LCA merge produces a deterministic merged commit (rejecting `file/dir` collisions and re-anchoring surviving hardlinks), and `restore` materializes an identical tree verified by `mujo verify`.

## Technical Architecture

![mujo Decoupled Architecture](../diagrams/mujo-architecture.png)

*Editable source: [mujo-architecture.excalidraw](../diagrams/mujo-architecture.excalidraw) ([SVG](../diagrams/mujo-architecture.svg)).*

`mujo` is structured into four internal packages behind a single CLI entrypoint (`cmd/mujo`):

```mermaid
flowchart TD
    CLI["cmd/mujo (16 CLI Subcommands, serve --stdio)"]
    OV["internal/overlay (FuseOverlay, KernelOverlay, Freeze, CloneTree, Ignore)"]
    REF["internal/reflink (Open-fd Linux FICLONE / macOS ENOTSUP)"]
    CAS["internal/cas (LocalCAS, FastCDC, MJCM/MJCI, XOR Deltas, Merge, Lazy, Compact)"]
    MAN["internal/manifest (Deterministic SHA-256 Tree Verification)"]

    CLI --> OV
    CLI --> CAS
    CLI --> MAN
    OV --> REF
    CAS --> REF
    CAS --> OV
```

### Data Flow & Storage Formats

1. **Execution (`internal/overlay`, `internal/reflink`)**:
   * **Linux**: mounts an immutable lower tree (optionally stacked with `--deps` and non-committed `--overlay` context layers) under a private `upperdir` via `fuse-overlayfs` (default CLI) or unprivileged in-process `KernelOverlay` (`CLONE_NEWUSER | CLONE_NEWNS` + `mount(2)` with `userxattr,volatile` inside `mujo serve --stdio --backend kernel|auto`).
   * **macOS**: clones base files with APFS `clonefile(2)` backed by a 1-clone warm pool per store and an async 4-tree retirement queue (no FUSE or VM required).
   * **Deferred init (`--lazy`)**: keeps a local CoW snapshot until the first commit, merge, restore, or pin promotes it into `LocalCAS`.
   * **`Freeze`**: snapshots Linux `upperdir` via `ioctl(FICLONE)` reflink (with parallel copy fallback and `user.*` xattr preservation) or diffs macOS workspace metadata against the local baseline, recording whiteouts (`0/0` char devs, `.wh.*`) and opaque directory xattrs.
2. **Local CAS (`internal/cas`)**:
   * Files `< 128 KiB` are chunked directly; files `>= 128 KiB` use Gear-hash FastCDC (`16 KiB` min / `64 KiB` target / `256 KiB` max) with 32-byte BLAKE3 digests.
   * Optional XOR deltas (`EncodeXORDelta`) are bounded to default depth `4` (hard cap `MaxAllowedDeltaChain = 16`) and accepted only when the encoded delta is `< 85%` of the standalone encoded chunk.
   * Chunks are packed into `4 MiB` packfiles (`packs/<id>.pack`).
   * Manifests (`manifests/<commit>.json`) and chunk indexes (`index.json`) store **binary Zstd-compressed** `MJCM\x01` and `MJCI\x01` payloads despite their `.json` filenames.
   * Restore validates every entry/hardlink path and rejects non-directory ancestors before touching disk, shards regular files by parent directory across `GOMAXPROCS` workers using `unix.Openat`, writes `user.*` xattrs before applying final read-only modes, and hardlinks immutable files from `--file-cache` when `--readonly-base` is set.
   * See canonical package details in [internal/cas/README.md](../../internal/cas/README.md) and [internal/overlay/README.md](../../internal/overlay/README.md).

## Trust Boundaries & Honest Limitations

* **Private mount namespace (`--backend kernel`)**: `mujo serve --stdio --backend kernel` (and `auto` when `_probe-userns` succeeds) re-execs once into `CLONE_NEWUSER | CLONE_NEWNS` mapping container UID/GID `0` to the host caller, sets `MS_REC|MS_PRIVATE`, unsets `MUJO_IN_USERNS` so `exec` children never inherit it, and pins the parent OS thread with `Pdeathsig: SIGKILL` so the namespace child dies with the wrapper. Because mounts are private to that session, host tools cannot browse `<ws>/merged` and standalone `mujo exec` explicitly fails on `kernel` workspaces (use `op: "exec"` over stdio).
* **`volatile` durability trade-off**: Linux `KernelOverlay` mounts with `userxattr,volatile`, skipping `sync`/`fsync` on the ephemeral overlay. An unclean host crash can leave an uncommitted `upperdir`/`workdir` inconsistent; durability begins only after `mujo commit` exports into `LocalCAS`.
* **Mount-option size limit**: Linux `mount(2)` truncates option strings at `PAGE_SIZE - 1`; `KernelOverlay.Mount` rejects option strings `>= unix.Getpagesize()`.
* **`serve --stdio` trust model**: designed for a trusted local caller with the same filesystem privileges; requests are capped at `64 KiB`, and `id` correlates replies without deduplicating retries.
* **macOS `.apfs/` privacy**: `<store>/.apfs/` stores disposable clones, metadata, and possibly discarded workspace contents until async deletion completes. Keep it local and exclude it from backups and transfers.
* **Path-based overlay exclusions**: `--overlay` and `--exclude-file` are not a security sandbox. Copying excluded content under another filename still commits it.
* **Local-only / unencrypted stores**: `--lazy` snapshots, packs, manifests, and indexes are stored unencrypted on local disk.

## Alternatives Considered

### Alternative A: Stock LayerFS 2.0.0 (FUSE + Embedded SQLite Packs)

* **Pros**: Sub-millisecond sparse 4 KiB in-place overwrites inside 100 MiB files (no copy-up); single-file local store; built-in history and branch model.
* **Cons**: Every cold `stat`, `open`, `write`, and temporary build artifact crosses FUSE and serializes through the workspace's single-threaded overlay owner and SQLite DB; rename-based editor saves pay double SQLite I/O + full rechunking; `project export` breaks hardlinks and densifies sparse files.
* **Reason for Rejection**: Rejected for general coding-agent fleets because empirical 30-pair benchmarks showed native OverlayFS + decoupled CAS cut 10k-file metadata discard time by 49.7% (`230.4 ms` vs `457.9 ms`), fork-and-discard time by 80.3%, and rename-based 100 MiB saves by 72.3% (break-even retention ratio `S/E = 2.21` — store-overhead `S` divided by execution-overhead savings `E`).

### Alternative B: Python Prototype (`overlaycas-py`)

* **Pros**: Fast iteration during early exploration; zero third-party dependencies.
* **Cons**: Single-threaded GIL bottleneck on hashing, chunking, and Zstd compression; high per-file syscall overhead (~900 ms on 100 MiB export).
* **Reason for Rejection**: Rejected for production in favor of compiled parallel workers with native BLAKE3, directory-sharded `openat` restores, and static deployment.

### Alternative C: Rust Core (`overlaycas-rs`)

* **Pros**: Native speed with Rayon + BLAKE3 + Zstd; strong memory safety.
* **Cons**: Requires C toolchain/sysroot workarounds (`zig cc`) on minimal hosts without `gcc` and longer incremental compile times.
* **Reason for Rejection**: Rejected in favor of pure Go (`CGO_ENABLED=0`), achieving low latency via `GOMAXPROCS` workers, directory-sharded `unix.Openat`, and pooled Zstd encoders/decoders in one static binary.

### Alternative D: Distributed S3 + PostgreSQL + OpenTelemetry + Pack Encryption

* **Pros**: Built-in multi-host checkpoint sync, fleet branch-head compare-and-swap, OTLP metrics, and AES-256-GCM pack encryption.
* **Cons**: Added ~2,500 lines of code, 19 Go dependencies (`pgx/v5`, 5 OTel packages, protobuf), and bloated the CLI binary from `4.1 MiB` to `15 MiB` while most agent workloads ran on a single workstation or server.
* **Reason for Rejection**: Removed from `main` (recoverable from git history before commit `546de38`) so the default build stays lean, fast to compile, and local-first.

## Verification & Benchmarks

* **Build**: `mise run build` (`CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/mujo ./cmd/mujo`)
* **Static analysis**: `mise run vet` (`go vet ./...`)
* **Unit & integration tests**: `mise run test` (`CGO_ENABLED=0 go test -v -count=1 ./...`)
* **Race detection**: `mise run test-race` (`go test -race -count=1 ./...`)
* **Microbenchmarks**: `mise run bench` (`CGO_ENABLED=0 go test -run=^$ -bench=. -benchmem -count=3 ./internal/cas`). Note: `internal/cas/cas_bench_test.go` currently benchmarks synthetic 100-file (~4.8 KiB compressible Go source) `Export` and `Restore` below the 128 KiB FastCDC threshold — it is a `LocalCAS` regression baseline, not an end-to-end overlay, FastCDC, or delta benchmark.
* **Historical E2E benchmark snapshots**: see the `docs/` index in [README.md](../../README.md#documentation-index).

## Additional Resources

* [Repository README](../../README.md)
* [CLI & Stdio Protocol Contract](../../cmd/mujo/README.md)
* [internal/cas Contract](../../internal/cas/README.md)
* [internal/overlay Contract](../../internal/overlay/README.md)
* [internal/manifest Contract](../../internal/manifest/README.md)
* [Lifecycle Hooks](../../hooks/README.md)
* [Agent Skill](../../skills/mujo/SKILL.md)

---

*Historical note:* `internal/objectcas`, `internal/pgstore`, `internal/metrics`, AES-256-GCM pack encryption (`MJCE\x01`), legacy JSON manifest/index fallbacks, `QueuedExporter` (`--queued`), `PrefetchList` (`--prefetch-list`), `PersistentKernelOverlay` (`podman unshare`), and unused `BtrfsSubvol` helpers were removed to keep the local build lean (recoverable from git history if needed later).

# internal

## Overview
The `internal` directory contains the private Go packages implementing `mujo`'s local CAS storage, macOS/Linux copy-on-write workspace adapters, reflink helpers, and deterministic tree manifests.

## Subdirectories & Boundaries
- `cas`: [./cas/README.md](./cas/README.md) - Local content-addressed store (`LocalCAS`), FastCDC/fixed chunking, `MJCM`/`MJCI`/`MJCE` binary/encrypted formats, bounded XOR deltas, 3-way merge, TTL reader pins, online compaction, lazy snapshots, and Linux sparse/xattr handling.
- `overlay`: [./overlay/README.md](./overlay/README.md) - CoW workspace adapters (`FuseOverlay`, `KernelOverlay`, APFS clones) and immutable `upperdir` `Freeze` (`FICLONE`/`clonefile` with parallel copy fallback).
- `reflink`: Cross-platform single-file CoW clone helpers (`clone_darwin.go`, `clone_linux.go`).
- `manifest`: [./manifest/README.md](./manifest/README.md) - Deterministic SHA-256 directory tree hashing (`HashTree`) and parity verification (`VerifyTrees`).

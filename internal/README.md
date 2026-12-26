# internal

## Overview
The `internal` directory contains the private Go packages implementing `mujo`'s local CAS storage, S3 object sync, PostgreSQL metadata store, macOS/Linux copy-on-write workspace adapters, reflink helpers, deterministic tree manifests, and OpenTelemetry metrics.

## Subdirectories & Boundaries
- `cas`: [./cas/README.md](./cas/README.md) - Local content-addressed store (`LocalCAS`), FastCDC/fixed chunking, `MJCM`/`MJCI`/`MJCE` binary/encrypted formats, bounded XOR deltas, 3-way merge, TTL reader pins, online compaction, and Linux sparse/xattr handling.
- `objectcas`: [./objectcas/README.md](./objectcas/README.md) - Pure-Go S3 SigV4 HTTP client (`S3Client`), NVMe pack-cached `ObjectCASStore`, concurrent pack upload, and offline `LocalHTTPServer`.
- `pgstore`: [./pgstore/README.md](./pgstore/README.md) - PostgreSQL `pgx/v5` + `sqlc` metadata adapter (`PGMetaStore`) for `branches`, `commits`, `packs`, and `reader_pins` with atomic CAS head updates.
- `overlay`: [./overlay/README.md](./overlay/README.md) - CoW workspace adapters (`FuseOverlay`, `KernelOverlay`, `BtrfsSubvol`, APFS clones) and immutable `upperdir` `Freeze` (`FICLONE`/`clonefile` with parallel copy fallback).
- `reflink`: Cross-platform single-file CoW clone helpers (`clone_darwin.go`, `clone_linux.go`).
- `manifest`: [./manifest/README.md](./manifest/README.md) - Deterministic SHA-256 directory tree hashing (`HashTree`) and parity verification (`VerifyTrees`).
- `metrics`: [./metrics/README.md](./metrics/README.md) - OpenTelemetry SDK instruments (`mujo.*`) with OTLP/HTTP export to `otelcol` (no-op when `OTEL_EXPORTER_OTLP_ENDPOINT` is unset).

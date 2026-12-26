# internal

## Overview

The `internal` directory contains the private Go packages implementing `mujo`'s local Content-Addressed Store (CAS), macOS/Linux copy-on-write (CoW) workspace adapters, single-file reflink helpers, and deterministic tree manifests.

## Subdirectories & Boundaries

- `cas`: [./cas/README.md](./cas/README.md) - Local CAS (`LocalCAS`), FastCDC/fixed chunking, `MJCM`/`MJCI` binary codecs, bounded XOR deltas, 3-way merge, Time-to-Live (TTL) reader pins, online compaction, lazy snapshots, and Unix sparse/xattr handling (`posix_unix.go`).
- `overlay`: [./overlay/README.md](./overlay/README.md) - CoW workspace adapters (`FuseOverlay`, `KernelOverlay`, APFS clones), `Freeze`/`FreezeWithExcludes`, `CloneTree`, and ignore/exclude path rules.
- `reflink`: Open-fd single-file CoW clone helper (`clone_linux.go` `ioctl(FICLONE)`; `clone_darwin.go` `ENOTSUP` stub — macOS callers use path-based `clonefile(2)`).
- `manifest`: [./manifest/README.md](./manifest/README.md) - Deterministic SHA-256 directory tree hashing (`HashTree`) and parity verification (`VerifyTrees`).

# mujo

*無常 (impermanence) — ephemeral workspaces, immutable checkpoints.*

## 1. Overview

`mujo` is a pure-Go (`CGO_ENABLED=0`) static CLI and library that decouples **ephemeral workspace execution** from **immutable portable checkpoints**. It runs parallel coding agents on native Linux copy-on-write filesystems (OverlayFS or Btrfs) and exports only retained generations into a content-addressed, packed, deduplicated, optionally encrypted CAS backed by local disk or S3 + PostgreSQL.

## 2. Context

Parallel coding agents fork a prepared workspace, run compilers and test suites, discard ~90% of attempts, and publish ~10% as portable checkpoints for another worker or host.

Coupling a FUSE filesystem and database into the execution hot path taxes every `stat`, `open`, and build step—including the ~90% of runs that are immediately discarded. `mujo` separates the two concerns:

- **Execution**: runs directly on `fuse-overlayfs`, kernel `overlayfs`, or Btrfs snapshots with optional shared read-only dependency layers (`--deps`). Discarding a failed attempt is `umount + rm -rf` with zero CAS or database I/O.
- **Persistence**: freezes the private `upperdir` into an immutable generation (via `FICLONE` reflink or parallel copy), chunks changes with Gear-hash FastCDC + BLAKE3, applies bounded XOR deltas (max depth 4) + Zstd + optional AES-256-GCM, and writes 4 MiB packfiles with atomic branch-head CAS updates.

![mujo Decoupled Architecture](./docs/diagrams/mujo-architecture.png)

*Editable source: [mujo-architecture.excalidraw](./docs/diagrams/mujo-architecture.excalidraw) ([SVG](./docs/diagrams/mujo-architecture.svg)).*

## 3. Usage Guide

### Local Workspace Lifecycle

```bash
# Import a base tree and fork an isolated workspace (optional shared deps layer)
./bin/mujo init --store ./store --src ./repo --branch main
./bin/mujo fork --store ./store --branch agent1 --ws ./ws1 --from main --deps ./shared-deps

# Execute commands inside the isolated workspace
./bin/mujo exec --ws ./ws1 -- sh -c "go test ./..."

# Discard a failed attempt (zero CAS I/O) OR commit a winning generation
./bin/mujo discard --ws ./ws1
./bin/mujo commit  --store ./store --branch agent1 --ws ./ws1 --queued --deltas

# 3-way auto-merge disjoint branches (fail | ours | theirs) and restore
./bin/mujo merge   --store ./store --branch main --from agent1 --policy fail
./bin/mujo restore --store ./store --ref main --out ./restored --file-cache ./fcache --readonly-base
./bin/mujo verify  --a ./ws1/merged --b ./restored
```

### Shared Distributed Sync (S3 + PostgreSQL)

```bash
export PG_DSN="postgres://user:pass@127.0.0.1:5432/mujo"
export S3_URL="http://127.0.0.1:9000"

./bin/mujo s3-push --store ./store --branch main --endpoint "$S3_URL" \
  --bucket mujo-packs --pack-cache ./pcache --upload-workers 4 --pg-dsn "$PG_DSN"

./bin/mujo s3-pull --store ./store --branch main --endpoint "$S3_URL" \
  --bucket mujo-packs --pack-cache ./pcache --out ./restored \
  --file-cache ./fcache --readonly-base --pg-dsn "$PG_DSN"
```

### Operations: Pin Leases, Compaction, Encryption & Metrics

```bash
# Lease-based reader pins (expired leases are auto-purged by compact)
./bin/mujo pin       --store ./store --ref main --id reader1 --ttl 10m --pg-dsn "$PG_DSN"
./bin/mujo renew-pin --store ./store --id reader1 --ttl 10m --pg-dsn "$PG_DSN"
./bin/mujo compact   --store ./store --dead-threshold 0.5 --pg-dsn "$PG_DSN"
./bin/mujo unpin     --store ./store --id reader1 --pg-dsn "$PG_DSN"

# Optional AES-256-GCM pack encryption + Prometheus text metrics
export MUJO_ENCRYPT_KEY="<64-hex-chars>"
./bin/mujo export  --store ./store --branch main --base ./repo --metrics-out ./metrics.prom
./bin/mujo restore --store ./store --ref main --out ./restored --metrics-out ./metrics.prom
```

## 4. Dependencies

- **Runtime**:
  - Single static Linux binary (`bin/mujo`, `CGO_ENABLED=0`, zero shared-library dependencies).
  - Linux with `fuse-overlayfs` + `fusermount3` (unprivileged), kernel `overlayfs` (`podman unshare` or `CAP_SYS_ADMIN`), or a Btrfs mount (`btrfs-progs`).
  - Optional (shared mode): PostgreSQL 16+ and any S3-compatible object store (AWS S3, R2, MinIO).
- **Build & Development**:
  - Go 1.27+ and `mise`.
  - `sqlc` v1.31.1 (invoked automatically via `mise run sqlc` / `go run`).
  - `gcc` or `zig cc` (only needed for `go test -race`).

## 5. Developer & Maintainer Guide

### Package Layout

![mujo Package and Component Architecture](./docs/diagrams/mujo-components.png)

*Editable source: [mujo-components.excalidraw](./docs/diagrams/mujo-components.excalidraw) ([SVG](./docs/diagrams/mujo-components.svg)).*

```text
mujo/
├── cmd/mujo/            # CLI entrypoint & end-to-end lifecycle tests
├── internal/
│   ├── cas/             # LocalCAS, FastCDC, MJCM/MJCI binary codecs, XOR deltas, AES-256-GCM, 3-way merge
│   ├── objectcas/       # S3 SigV4 client, NVMe pack cache, concurrent push, LocalHTTPServer
│   ├── pgstore/         # PostgreSQL pgx/v5 + sqlc schema, queries, generated code, PGMetaStore
│   ├── overlay/         # Freeze (FICLONE + fallback), FuseOverlay, PersistentKernelOverlay, BtrfsSubvol
│   ├── manifest/        # Deterministic SHA-256 tree manifest hashing & verification
│   └── metrics/         # Lock-free atomic counters & Prometheus exposition (mujo_* prefix)
└── mise.toml            # Task runner (no Makefile, no CI lock-in)
```

### Tasks (`mise`)

```bash
mise trust
mise run build      # CGO_ENABLED=0 static binary -> bin/mujo
mise run vet        # go vet ./...
mise run test       # CGO_ENABLED=0 go test -v -count=1 ./...
mise run test-race  # go test -race -count=1 ./... (uses gcc or zig cc)
mise run bench      # CGO_ENABLED=0 go test -run=^$ -bench=. -benchmem ./internal/cas
mise run sqlc       # regenerate internal/pgstore/{db,models,queries.sql}.go
mise run clean      # rm -rf bin/
```

### Updating PostgreSQL Queries

Edit `internal/pgstore/schema.sql` or `internal/pgstore/queries.sql` and run `mise run sqlc`. Never hand-edit the generated `db.go`, `models.go`, or `queries.sql.go` files.

### Core Invariants

1. **Pure Go static builds**: keep `CGO_ENABLED=0` for `mise run build` and `mise run test`.
2. **Strict POSIX fidelity**: preserve bytes, modes, symlinks, hardlink groups, whiteouts, opaque dirs, sparse files (`SEEK_DATA`/`SEEK_HOLE`), and `user.*` xattrs by default (`--no-xattrs` is opt-in).
3. **Binary framing compatibility**: preserve `MJCM\x01` (manifests), `MJCI\x01` (indexes), and `MJCE\x01` (AES-256-GCM packs), plus transparent fallback for legacy JSON manifests.
4. **Concurrency & crash safety**: keep `mise run test-race` at zero data races, all head/index writes atomic (`fsync` + `rename` under `flock` or PG CAS), and active TTL pins immune to compaction.

### Documentation & EGM Blueprint Index

| Area | Contract / Document | Summary |
|---|---|---|
| CLI Entrypoints | [./cmd/README.md](./cmd/README.md) | Executable entrypoints (`cmd/mujo`) |
| Core Packages | [./internal/README.md](./internal/README.md) | Package contracts for `cas`, `objectcas`, `pgstore`, `overlay`, `manifest`, `metrics` |
| Design Index | [./docs/designs/SITEMAP.md](./docs/designs/SITEMAP.md) | Registry of architecture and design documents |
| Architecture | [./docs/designs/mujo-architecture.md](./docs/designs/mujo-architecture.md) | System design, Mermaid diagram, alternatives considered, and invariants |

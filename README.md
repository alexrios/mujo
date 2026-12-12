# `overlaycas-go`

A 100% pure-Go (`CGO_ENABLED=0`) static CLI and library for parallel coding-agent workspaces: **OverlayFS / Btrfs** local execution paired with a **content-addressed, packed, deduplicated, optionally encrypted CAS** and **S3 + PostgreSQL (`pgx/v5` + `sqlc`)** shared history.

## Highlights

- **Zero CGO static binary** (`CGO_ENABLED=0`, `not a dynamic executable`).
- **Strict POSIX Fidelity**: preserves bytes, directories, POSIX modes, symlinks, hardlink groups, whiteouts (`0/0` char devs & `.wh.*`), opaque directories, **sparse files** (`SEEK_DATA`/`SEEK_HOLE`), and **`user.*` extended attributes** (with opt-in `--no-xattrs` for pure source repos).
- **High-Throughput Storage Core**:
  - Pure-Go Gear-hash **FastCDC** (`--chunker fastcdc|fixed`, 16–256 KiB, 64 KiB target; >99% chunk reuse on front-insertions) + SIMD **BLAKE3**.
  - **Bounded XOR deltas** (max chain depth = 4) + pooled single-concurrency **Zstd** + **4 MiB packfiles**.
  - Compact binary manifests (`OVCM\x01` + Zstd) & indexes (`OVCI\x01` + Zstd) with transparent legacy JSON read support.
  - Directory-sharded parallel `Restore` (`unix.Openat`, `umask`-aware `Fchmod` skip) + optional O(1) local **`--file-cache` / `--readonly-base`** (`unix.Linkat` / `FICLONE`).
- **Production Hardening**:
  - **3-way deterministic tree auto-merge** (`overlaycas merge --policy fail|ours|theirs`) with multi-parent commit DAG & LCA discovery.
  - **Lease-based `reader_pins` with TTL** (`pin --ttl`, `renew-pin`) + online mark-and-sweep `compact` that auto-purges expired leases while protecting active readers.
  - **Hardware-accelerated `AES-256-GCM` pack encryption** (`OVCE\x01`, `--encrypt-key-hex` / `OVERLAYCAS_ENCRYPT_KEY`) at <=3.7% overhead.
  - **PostgreSQL `pgx/v5` + `sqlc`** metadata adapter (`internal/pgstore/`) with atomic CAS branch-head updates (`UpdateBranchHeadCAS`) + streaming multi-worker **S3 SigV4 `ObjectCAS`** (`--pack-cache`, `--upload-workers`).
  - **Lock-free Prometheus metrics** (`internal/metrics/`, `--metrics-out <file>`).

## Package Layout

```text
overlaycas-go/
├── cmd/overlaycas/      # Unified CLI entrypoint & integration tests
├── internal/
│   ├── cas/             # LocalCAS, FastCDC, OVCM/OVCI binary codecs, XOR deltas, AES-256-GCM, 3-way merge
│   ├── objectcas/       # Pure-Go S3 SigV4 client, NVMe pack cache, streaming push, LocalHTTPServer
│   ├── pgstore/         # PostgreSQL pgx/v5 + sqlc schema, queries, generated code, PGMetaStore
│   ├── overlay/         # Freeze (FICLONE + parallel fallback), FuseOverlay, PersistentKernelOverlay, BtrfsSubvol
│   ├── manifest/        # Deterministic SHA-256 tree manifest hashing & verification
│   └── metrics/         # Lock-free atomic counters & Prometheus text exposition
├── mise.toml            # Task runner (build, test, test-race, bench, vet, sqlc, clean)
└── .gitignore
```

## Quick Start (`mise`)

```bash
mise trust
mise run vet        # go vet ./...
mise run test       # CGO_ENABLED=0 go test -v -count=1 ./...
mise run test-race  # go test -race -count=1 ./...
mise run build      # builds static bin/overlaycas
mise run sqlc       # regenerates internal/pgstore/*.go via sqlc
mise run clean      # removes bin/
```

## CLI Reference

### Core CAS & Snapshots
```bash
# Immutable frozen generation snapshot of an OverlayFS upperdir (FICLONE -> parallel copy)
./bin/overlaycas freeze --upper ./ws/upper --out ./ws/frozen

# Export base or incremental frozen upperdir (FastCDC + Zstd + optional deltas/encryption/file-cache)
./bin/overlaycas export --store ./store --branch main --base ./src \
  [--upper ./ws/frozen] [--parent <commit>] [--chunker fastcdc|fixed] \
  [--deltas --max-delta-chain 4] [--file-cache ./fcache] [--file-cache-keep-mode] \
  [--no-xattrs] [--encrypt-key-hex <64-hex>] [--metrics-out ./metrics.prom]

# Restore commit or branch (directory-sharded parallel restore, optional O(1) --file-cache --readonly-base)
./bin/overlaycas restore --store ./store --ref main --out ./restored \
  [--file-cache ./fcache --readonly-base] [--no-xattrs] \
  [--encrypt-key-hex <64-hex>] [--metrics-out ./metrics.prom]

# 3-way deterministic tree auto-merge
./bin/overlaycas merge --store ./store --branch main --from agent1 --policy fail|ours|theirs

# Lease-based reader pins & online mark-and-sweep compaction
./bin/overlaycas pin       --store ./store --ref main --id reader1 --ttl 10m [--pg-dsn "$PG_DSN"]
./bin/overlaycas renew-pin --store ./store --id reader1 --ttl 10m [--pg-dsn "$PG_DSN"]
./bin/overlaycas unpin     --store ./store --id reader1 [--pg-dsn "$PG_DSN"]
./bin/overlaycas compact   --store ./store --dead-threshold 0.5 [--encrypt-key-hex <64-hex>] [--pg-dsn "$PG_DSN"]
```

### Shared Distributed `ObjectCAS` (S3 + NVMe Pack Cache + PostgreSQL)
```bash
./bin/overlaycas s3-push --store ./store --branch main --endpoint http://127.0.0.1:9000 \
  --bucket layerfs-packs --pack-cache ./pcache --upload-workers 4 [--pg-dsn "$PG_DSN"]

./bin/overlaycas s3-pull --store ./store --branch main --endpoint http://127.0.0.1:9000 \
  --bucket layerfs-packs --pack-cache ./pcache --out ./restored [--file-cache ./fcache --readonly-base]
```

### Workspace Lifecycle
```bash
./bin/overlaycas init     --store ./store --src ./src --branch main
./bin/overlaycas fork     --store ./store --branch agent1 --ws ./ws1 --from main [--deps ./shared-deps]
./bin/overlaycas exec     --ws ./ws1 -- sh -c "go test ./..."
./bin/overlaycas commit   --store ./store --branch agent1 --ws ./ws1 --queued [--deltas]
./bin/overlaycas branches --store ./store
./bin/overlaycas verify   --a ./ws1/merged --b ./restored
./bin/overlaycas discard  --ws ./ws1
```

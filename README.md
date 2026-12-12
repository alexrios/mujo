# mujo

*無常 (impermanence): ephemeral workspaces, immutable checkpoints.*

A 100% pure-Go (`CGO_ENABLED=0`) static CLI and library for parallel coding-agent workspaces: **OverlayFS / Btrfs** local execution paired with a **content-addressed, packed, deduplicated, optionally encrypted CAS** and **S3 + PostgreSQL (`pgx/v5` + `sqlc`)** shared history.

## Highlights

- **Zero CGO static binary** (`CGO_ENABLED=0`, `not a dynamic executable`).
- **Strict POSIX Fidelity**: preserves bytes, directories, POSIX modes, symlinks, hardlink groups, whiteouts (`0/0` char devs & `.wh.*`), opaque directories, **sparse files** (`SEEK_DATA`/`SEEK_HOLE`), and **`user.*` extended attributes** (with opt-in `--no-xattrs` for pure source repos).
- **High-Throughput Storage Core**:
  - Pure-Go Gear-hash **FastCDC** (`--chunker fastcdc|fixed`, 16–256 KiB, 64 KiB target; >99% chunk reuse on front-insertions) + SIMD **BLAKE3**.
  - **Bounded XOR deltas** (max chain depth = 4) + pooled single-concurrency **Zstd** + **4 MiB packfiles**.
  - Compact binary manifests (`MJCM\x01` + Zstd) & indexes (`MJCI\x01` + Zstd) with transparent legacy JSON read support.
  - Directory-sharded parallel `Restore` (`unix.Openat`, `umask`-aware `Fchmod` skip) + optional O(1) local **`--file-cache` / `--readonly-base`** (`unix.Linkat` / `FICLONE`).
- **Production Hardening**:
  - **3-way deterministic tree auto-merge** (`mujo merge --policy fail|ours|theirs`) with multi-parent commit DAG & LCA discovery.
  - **Lease-based `reader_pins` with TTL** (`pin --ttl`, `renew-pin`) + online mark-and-sweep `compact` that auto-purges expired leases while protecting active readers.
  - **Hardware-accelerated `AES-256-GCM` pack encryption** (`MJCE\x01`, `--encrypt-key-hex` / `MUJO_ENCRYPT_KEY`) at <=3.7% overhead.
  - **PostgreSQL `pgx/v5` + `sqlc`** metadata adapter (`internal/pgstore/`) with atomic CAS branch-head updates (`UpdateBranchHeadCAS`) + streaming multi-worker **S3 SigV4 `ObjectCAS`** (`--pack-cache`, `--upload-workers`).
  - **Lock-free Prometheus metrics** (`internal/metrics/`, `--metrics-out <file>`).

## Package Layout

```text
mujo/
├── cmd/mujo/      # Unified CLI entrypoint & integration tests
├── internal/
│   ├── cas/             # LocalCAS, FastCDC, MJCM/MJCI binary codecs, XOR deltas, AES-256-GCM, 3-way merge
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
mise run build      # builds static bin/mujo
mise run sqlc       # regenerates internal/pgstore/*.go via sqlc
mise run clean      # removes bin/
```

## CLI Reference

### Core CAS & Snapshots
```bash
# Immutable frozen generation snapshot of an OverlayFS upperdir (FICLONE -> parallel copy)
./bin/mujo freeze --upper ./ws/upper --out ./ws/frozen

# Export base or incremental frozen upperdir (FastCDC + Zstd + optional deltas/encryption/file-cache)
./bin/mujo export --store ./store --branch main --base ./src \
  [--upper ./ws/frozen] [--parent <commit>] [--chunker fastcdc|fixed] \
  [--deltas --max-delta-chain 4] [--file-cache ./fcache] [--file-cache-keep-mode] \
  [--no-xattrs] [--encrypt-key-hex <64-hex>] [--metrics-out ./metrics.prom]

# Restore commit or branch (directory-sharded parallel restore, optional O(1) --file-cache --readonly-base)
./bin/mujo restore --store ./store --ref main --out ./restored \
  [--file-cache ./fcache --readonly-base] [--no-xattrs] \
  [--encrypt-key-hex <64-hex>] [--metrics-out ./metrics.prom]

# 3-way deterministic tree auto-merge
./bin/mujo merge --store ./store --branch main --from agent1 --policy fail|ours|theirs

# Lease-based reader pins & online mark-and-sweep compaction
./bin/mujo pin       --store ./store --ref main --id reader1 --ttl 10m [--pg-dsn "$PG_DSN"]
./bin/mujo renew-pin --store ./store --id reader1 --ttl 10m [--pg-dsn "$PG_DSN"]
./bin/mujo unpin     --store ./store --id reader1 [--pg-dsn "$PG_DSN"]
./bin/mujo compact   --store ./store --dead-threshold 0.5 [--encrypt-key-hex <64-hex>] [--pg-dsn "$PG_DSN"]
```

### Shared Distributed `ObjectCAS` (S3 + NVMe Pack Cache + PostgreSQL)
```bash
./bin/mujo s3-push --store ./store --branch main --endpoint http://127.0.0.1:9000 \
  --bucket layerfs-packs --pack-cache ./pcache --upload-workers 4 [--pg-dsn "$PG_DSN"]

./bin/mujo s3-pull --store ./store --branch main --endpoint http://127.0.0.1:9000 \
  --bucket layerfs-packs --pack-cache ./pcache --out ./restored [--file-cache ./fcache --readonly-base]
```

### Workspace Lifecycle
```bash
./bin/mujo init     --store ./store --src ./src --branch main
./bin/mujo fork     --store ./store --branch agent1 --ws ./ws1 --from main [--deps ./shared-deps]
./bin/mujo exec     --ws ./ws1 -- sh -c "go test ./..."
./bin/mujo commit   --store ./store --branch agent1 --ws ./ws1 --queued [--deltas]
./bin/mujo branches --store ./store
./bin/mujo verify   --a ./ws1/merged --b ./restored
./bin/mujo discard  --ws ./ws1
```

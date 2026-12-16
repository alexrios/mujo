---
name: mujo
description: Run isolated, throwaway Linux or macOS APFS copy-on-write workspaces for parallel coding agents with instant rollback/discard, 3-way auto-merge, and portable deduplicated checkpoints via the mujo CLI. Activate when an agent or subagent needs to fork a repo safely, run speculative builds/tests, discard failed attempts cleanly, merge disjoint edits, or sync checkpoints to S3 and PostgreSQL.
---

# mujo

`mujo` decouples fast copy-on-write workspace execution (Linux `fuse-overlayfs` or macOS APFS clones) from immutable content-addressed checkpoints. Every subcommand except `exec` prints a single JSON object to `stdout` and errors to `stderr` (`error: ...`).

## 1. Locate or Build the Binary

Use `mujo` if on `PATH`, otherwise `./bin/mujo`. If missing, build the pure-Go static binary:

```bash
command -v mujo || test -x ./bin/mujo || mise run build
```

## 2. Standard 4-Step Workspace Workflow

```bash
# 1. Import base repository into a local CAS store (once per base)
mujo init --store ./store --src ./repo --branch main

# 2. Fork an isolated workspace (optional --deps for shared read-only deps dir)
mujo fork --store ./store --branch agent1 --ws ./ws1 --from main --deps ./shared-deps

# 3. Run builds, edits, or tests inside the mounted workspace (<ws>/merged)
mujo exec --ws ./ws1 -- sh -c "go test ./..."

# 4a. Failed attempt: unmount and delete workspace (zero CAS I/O)
mujo discard --ws ./ws1

# 4b. Winning attempt: freeze + export checkpoint, then discard mount when done
mujo commit --store ./store --branch agent1 --ws ./ws1 --queued --deltas
mujo discard --ws ./ws1

# 5. Merge winning branch back into main (fail on conflicts first)
mujo merge --store ./store --branch main --from agent1 --policy fail
```

## 3. Verified Subcommands, Flags, and JSON Outputs

| Command | Key Flags | Key JSON Fields (`stdout`) |
|---|---|---|
| `init` | `--store`, `--src`, `[--branch main]` | `commit`, `branch`, `bytes_read`, `bytes_written`, `packs_written` |
| `fork` | `--store`, `--branch`, `--ws`, `[--from main]`, `[--deps <dir>]` | `workspace`, `merged`, `branch`, `parent` |
| `exec` | `--ws <dir> -- <cmd...>` | Passthrough command `stdout`/`stderr` and exit code |
| `commit` | `--ws`, `[--store]`, `[--branch]`, `[--queued]`, `[--deltas]` | `mode`, `freeze_ms`, `enqueue_ms`, `export` (`commit`, `branch`, `chunks_new`, `delta_chunks`) |
| `discard` | `--ws <dir>` | `discarded` |
| `merge` | `--store`, `--branch <target>`, `--from <ref>`, `[--policy fail\|ours\|theirs]` | `merged`, `commit`, `branch`, `from`, `lca`, `policy`, `conflicts` (`[{path, reason}]`), optional `fast_forward` (present only when `true`) |
| `export` | `--store`, `--branch`, `[--base]`, `[--upper]`, `[--parent]`, `[--deltas]`, `[--encrypt-key-hex]` | `commit`, `branch`, `bytes_read`, `bytes_written`, `packs_written` |
| `restore` | `--store`, `--ref`, `--out`, `[--file-cache <dir>]`, `[--file-cache-keep-mode]`, `[--readonly-base]`, `[--no-xattrs]`, `[--encrypt-key-hex]` | `commit`, `files_restored`, `bytes_restored`, `file_cache_hits`, `file_cache_misses` |
| `verify` | `--a <dir>`, `--b <dir>` | `match`, `hash_a`, `hash_b` (exits `1` if `match` is `false`) |
| `branches` | `--store <dir>` | Map of `branch -> commit` |
| `pin` / `renew-pin` / `unpin` | `--store`, `--id`, `[--ref]` (`pin`), `[--ttl 10m]`, `[--pg-dsn]` | `id`, `commit`, `packs`, `expires_at` (`unpin`: `{"ok": true}`) |
| `compact` | `--store`, `[--dead-threshold 0.5]`, `[--encrypt-key-hex]`, `[--pg-dsn]` | `packs_before`, `packs_after`, `packs_deleted`, `packs_pinned_skipped`, `expired_pins_purged`, `bytes_reclaimed` |

## 4. Distributed Sync (S3 + PostgreSQL)

When the user asks to hand off a workspace, save a shareable checkpoint across machines or workers, or resume work on another host without WIP git commits, inspect the environment automatically for `S3_URL` (or `MUJO_S3_URL`), `S3_BUCKET` (default `mujo-packs`), and `PG_DSN` (or `MUJO_PG_DSN`). Handle `s3-push`, `s3-pull`, `--pack-cache`, and `--file-cache --readonly-base` behind the scenes without asking the user to supply CLI flags, and return the pushed branch/commit ref.

```bash
mujo s3-push --store ./store --branch main --endpoint "${S3_URL:-$MUJO_S3_URL}" \
  --bucket "${S3_BUCKET:-mujo-packs}" --pack-cache ./pcache --upload-workers 4 \
  --pg-dsn "${PG_DSN:-$MUJO_PG_DSN}"

mujo s3-pull --store ./store --branch main --endpoint "${S3_URL:-$MUJO_S3_URL}" \
  --bucket "${S3_BUCKET:-mujo-packs}" --pack-cache ./pcache --out ./restored \
  --file-cache ./fcache --readonly-base --pg-dsn "${PG_DSN:-$MUJO_PG_DSN}"
```

`s3-push` outputs `s3_heads`, `s3_gets`, `s3_puts`, `cache_hits`, `cache_misses`, `bytes_up`, `bytes_down`. `s3-pull` outputs `{"restore": ..., "objectcas": ...}`.

## 5. Critical Guardrails

- **Always `discard` workspaces**. The Agent runs `mujo discard --ws <dir>` after both failed and committed runs. On macOS, The Agent keeps store, workspace and dependencies on one APFS volume and stops writers before commit.
- **Fail-first merges**: Always run `mujo merge --policy fail` first. On overlapping edits, it exits `1` and prints structured JSON (`merged: false`, `conflicts: [{path, reason}]`) to `stdout`; only re-run with `--policy ours` or `--policy theirs` after inspecting conflicts.
- **Warm file cache**: Pass `--file-cache <dir> --readonly-base` to `restore` for O(1) hardlinked `0444` read-only lower trees. The first restore populates the cache (`file_cache_misses > 0`); subsequent restores hit it (`file_cache_hits > 0`). Add `--file-cache-keep-mode` when you need exact mode parity against a writable source tree with `verify`.
- **Protect long reads from compaction**: Run `mujo pin --store <dir> --ref <commit> --id <id> --ttl <dur>` before `compact`. Expired pins are purged automatically by `compact`, allowing unreferenced packs to be reclaimed.
- **Encryption and telemetry**: Set `MUJO_ENCRYPT_KEY` (64 hex chars, 32-byte AES-256-GCM key) for encrypted packs across `export`, `restore`, `compact`, `s3-push`, and `s3-pull`. Set `OTEL_EXPORTER_OTLP_ENDPOINT` to export OpenTelemetry metrics to `otelcol` (unset = zero-overhead no-op).
- **Exit codes**: `0` success, `1` runtime error / unresolved `merge --policy fail` conflict / `verify` mismatch, `2` invalid CLI flags.

---
name: mujo
description: Run isolated, throwaway Linux or macOS APFS copy-on-write workspaces for parallel coding agents with instant rollback/discard, 3-way auto-merge, and local deduplicated checkpoints via the mujo CLI. Activate when an agent or subagent needs to fork a repo safely, run speculative builds/tests, discard failed attempts cleanly, or merge disjoint edits.
---

# mujo

`mujo` decouples fast copy-on-write (CoW) workspace execution (Linux `fuse-overlayfs` / unprivileged kernel `overlayfs`, or macOS APFS clones) from immutable local Content-Addressed Store (CAS) checkpoints. One-shot subcommands (except `exec`) print a single JSON object to `stdout`; `serve --stdio` emits JSON Lines (one JSON object per request). Errors go to `stderr` (`error: ...`).

## 1. Locate or Build the Binary

Use `mujo` if on `PATH`, otherwise `./bin/mujo`. If missing, build the pure-Go static binary:

```bash
command -v mujo || test -x ./bin/mujo || mise run build
```

## 2. Standard 5-Step Workspace Workflow

```bash
# 1. Import base repository into a local CAS store (once per base)
mujo init --store ./store --src ./repo --branch main

# 2. Fork an isolated workspace (optional --deps / --overlay layers)
mujo fork --store ./store --branch agent1 --ws ./ws1 --from main --deps ./shared-deps

# 3. Run builds, edits, or tests inside the mounted workspace (<ws>/merged)
mujo exec --ws ./ws1 -- sh -c "go test ./..."

# 4a. Failed attempt: unmount and delete workspace (zero CAS I/O)
mujo discard --ws ./ws1

# 4b. Winning attempt: freeze + export checkpoint, then discard mount when done
mujo commit --store ./store --branch agent1 --ws ./ws1 --deltas
mujo discard --ws ./ws1

# 5. Merge winning branch back into main (fail on conflicts first)
mujo merge --store ./store --branch main --from agent1 --policy fail
```

## 3. Verified Subcommands, Key Flags, and JSON Outputs

Full flag contract lives in `cmd/mujo/README.md`.

| Command | Key Flags | Key JSON Fields (`stdout`) |
|---|---|---|
| `serve` | `--stdio`, `[--backend fuse\|kernel\|auto]` | JSON Lines (`fork`, `exec`, `discard`); `fork` adds `backend: "kernel"` on Linux kernel backend or `pool_hit` on macOS; `discard` adds `cleanup_pending` on macOS |
| `freeze` | `--upper`, `--out` | `files_copied`, `files_reflinked`, `symlinks`, `hardlinks`, `whiteouts`, `opaque_dirs`, `elapsed_ms` |
| `init` | `--store`, `--src`, `[--branch main]`, `[--lazy]` | `commit` (`lazy:<id>` when `--lazy`), `branch`, `bytes_read`, `bytes_written`, `packs_written` |
| `fork` | `--store`, `--branch`, `--ws`, `[--from main]`, `[--deps <dir>]`, `[--overlay <dir>...]` | `workspace`, `merged`, `branch`, `parent` (plus optional `pool_hit` / `backend`) |
| `exec` | `--ws <dir> -- <cmd...>` | Passthrough command `stdout`/`stderr` and exit code (**rejects `kernel` workspaces**; use stdio `op: "exec"`) |
| `commit` | `--ws`, `[--store]`, `[--branch]`, `[--deltas]`, `[--exclude-file]` | `freeze_ms`, `export` (`commit`, `branch`, `chunks_new`, `delta_chunks`) |
| `discard` | `--ws <dir>` | `discarded` (plus optional `cleanup_pending` on macOS) |
| `merge` | `--store`, `--branch <target>`, `--from <ref>`, `[--policy fail\|ours\|theirs]` | `merged`, `commit`, `branch`, `from`, `lca` (Lowest Common Ancestor), `policy`, `conflicts` (`[{path, reason}]`), optional `fast_forward` |
| `export` | `--store`, `--branch`, `[--base]`, `[--upper]`, `[--parent]`, `[--deltas]`, `[--max-delta-chain 0..16]`, `[--exclude-file]` | `commit`, `branch`, `bytes_read`, `bytes_written`, `packs_written` |
| `restore` | `--store`, `--ref`, `--out`, `[--file-cache <dir>]`, `[--file-cache-keep-mode]`, `[--readonly-base]`, `[--no-xattrs]` | `commit`, `files_restored`, `bytes_restored`, `file_cache_hits`, `file_cache_misses` |
| `verify` | `--a <dir>`, `--b <dir>` | `match`, `hash_a`, `hash_b` (exits `1` if `match` is `false`) |
| `branches` | `--store <dir>` | Map of `branch -> commit` |
| `pin` / `renew-pin` / `unpin` | `--store`, `--id`, `[--ref]` (`pin`), `[--ttl 10m]` | `id`, `commit`, `packs`, `expires_at` (`unpin`: `{"ok": true}`) |
| `compact` | `--store`, `[--dead-threshold 0.5]` | `packs_before`, `packs_after`, `packs_repacked`, `packs_deleted`, `packs_pinned_skipped`, `expired_pins_purged`, `lazy_snapshots_deleted`, `bytes_reclaimed` |

## 4. Critical Guardrails

- **Always `discard` workspaces**: run `mujo discard --ws <dir>` after both failed and committed runs. On macOS, keep store, workspace, and dependencies on one APFS volume and stop writers before commit.
- **`kernel` backend runs inside a private mount namespace**: use `op: "exec"` and `op: "discard"` inside the owning `mujo serve --stdio --backend kernel` session. Standalone `mujo exec` explicitly fails on `kernel` workspaces.
- **Fail-first merges**: always run `mujo merge --policy fail` first. On overlapping edits or `file/dir` collisions, it exits `1` and prints structured JSON (`merged: false`, `conflicts: [{path, reason}]`) to `stdout`; only re-run with `--policy ours` or `--policy theirs` after inspecting conflicts.
- **Warm file cache**: pass `--file-cache <dir> --readonly-base` to `restore` for O(1) hardlinked `0444` read-only lower trees. Add `--file-cache-keep-mode` when you need exact mode parity against a writable source tree with `verify`.
- **Protect long reads from compaction**: run `mujo pin --store <dir> --ref <commit> --id <id> --ttl <dur>` before `compact`. Expired pins are purged automatically.
- **Exit codes**: `0` success, `1` runtime error / unresolved `merge --policy fail` conflict / `verify` mismatch, `2` invalid CLI flags.

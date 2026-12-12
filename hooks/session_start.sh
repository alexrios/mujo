#!/usr/bin/env sh
set -eu

# Antigravity SessionStart / Claude Code SubagentStart hook.
# Reads camelCase JSON payload on stdin, forks a throwaway mujo workspace for
# the session/subagent, and emits valid protojson on stdout.

PAYLOAD="$(cat)"
MUJO_BIN="${MUJO_BIN:-$(command -v mujo || true)}"
if [ -z "$MUJO_BIN" ]; then
  printf '{}\n'
  exit 0
fi

CID="$(printf '%s' "$PAYLOAD" | sed -n 's/.*"conversationId"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
if [ -z "$CID" ]; then
  CID="$(printf '%s' "$PAYLOAD" | sed -n 's/.*"session_id"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
fi
CID="$(printf '%s' "${CID:-default}" | tr -cd 'a-zA-Z0-9_-')"

SRC="$(printf '%s' "$PAYLOAD" | sed -n 's/.*"workspacePaths"[[:space:]]*:[[:space:]]*\[[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
if [ -z "$SRC" ]; then
  SRC="$(printf '%s' "$PAYLOAD" | sed -n 's/.*"cwd"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
fi

if [ -z "$SRC" ] || [ ! -d "$SRC" ]; then
  printf '{}\n'
  exit 0
fi

ROOT="${MUJO_HOOK_ROOT:-$HOME/.cache/mujo-hooks}"
REPO_KEY="$(printf '%s' "$SRC" | sha256sum | cut -c1-12)"
STORE="$ROOT/stores/$REPO_KEY"
WS="$ROOT/ws/$CID"
BRANCH="session-$CID"

mkdir -p "$ROOT/stores" "$ROOT/ws"

# Initialize base store once per repository
if [ ! -f "$STORE/index.bin" ] && [ ! -f "$STORE/index.json" ]; then
  "$MUJO_BIN" init --store "$STORE" --src "$SRC" --branch main >/dev/null 2>&1 || {
    printf '{}\n'
    exit 0
  }
fi

# Fork isolated workspace if not already mounted
if [ ! -d "$WS/merged" ]; then
  if [ -n "${MUJO_DEPS_DIR:-}" ] && [ -d "$MUJO_DEPS_DIR" ]; then
    "$MUJO_BIN" fork --store "$STORE" --branch "$BRANCH" --ws "$WS" --from main --deps "$MUJO_DEPS_DIR" >/dev/null 2>&1 || {
      printf '{}\n'
      exit 0
    }
  else
    "$MUJO_BIN" fork --store "$STORE" --branch "$BRANCH" --ws "$WS" --from main >/dev/null 2>&1 || {
      printf '{}\n'
      exit 0
    }
  fi
fi

printf '{"injectSteps":[{"systemMessage":{"systemMessage":"Isolated mujo workspace active at %s/merged (branch %s, store %s). Run edits and builds inside %s/merged; it will be cleaned up automatically on stop."}}]}\n' "$WS" "$BRANCH" "$STORE" "$WS"

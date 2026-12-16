#!/usr/bin/env sh
set -eu

if [ "${MUJO_ACTIVE:-0}" = "1" ]; then
  printf '{}\n'
  exit 0
fi

# Antigravity Stop / Claude Code SubagentStop hook.
# Automatically discards the session's throwaway mujo workspace so no mounts
# leak. Set MUJO_AUTO_COMMIT=1 to freeze and commit before discarding.

PAYLOAD="$(cat)"
MUJO_BIN="${MUJO_BIN:-$(command -v mujo || true)}"
if [ -z "$MUJO_BIN" ] && [ -x "$HOME/.local/bin/mujo" ]; then
  MUJO_BIN="$HOME/.local/bin/mujo"
fi
if [ -z "$MUJO_BIN" ]; then
  printf '{}\n'
  exit 0
fi

CID="$(printf '%s' "$PAYLOAD" | sed -n 's/.*"conversationId"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
if [ -z "$CID" ]; then
  CID="$(printf '%s' "$PAYLOAD" | sed -n 's/.*"session_id"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
fi
CID="$(printf '%s' "${CID:-default}" | tr -cd 'a-zA-Z0-9_-')"

ROOT="${MUJO_HOOK_ROOT:-$HOME/.cache/mujo-hooks}"
WS="$ROOT/ws/$CID"

if [ -d "$WS" ]; then
  if [ "${MUJO_AUTO_COMMIT:-0}" = "1" ]; then
    "$MUJO_BIN" commit --ws "$WS" --queued --deltas >/dev/null 2>&1 || true
  fi
  "$MUJO_BIN" discard --ws "$WS" >/dev/null 2>&1 || true
fi

printf '{}\n'

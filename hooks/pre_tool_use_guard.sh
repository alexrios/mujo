#!/usr/bin/env sh
set -eu

if [ "${MUJO_ACTIVE:-0}" = "1" ]; then
  printf '{"decision":"allow"}\n'
  exit 0
fi

# Antigravity / Claude Code PreToolUse write-guard hook.
# While an isolated mujo workspace is mounted for the active session, denies
# direct write_file/edit_file calls targeting the base repository and points
# the agent to the equivalent path inside <ws>/merged.

PAYLOAD="$(cat)"

CID="$(printf '%s' "$PAYLOAD" | sed -n 's/.*"conversationId"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
if [ -z "$CID" ]; then
  CID="$(printf '%s' "$PAYLOAD" | sed -n 's/.*"session_id"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
fi
CID="$(printf '%s' "${CID:-default}" | tr -cd 'a-zA-Z0-9_-')"

ROOT="${MUJO_HOOK_ROOT:-$HOME/.cache/mujo-hooks}"
MERGED="$ROOT/ws/$CID/merged"

# No active mujo workspace for this session -> allow
if [ ! -d "$MERGED" ]; then
  printf '{"decision":"allow"}\n'
  exit 0
fi

BASE="$(printf '%s' "$PAYLOAD" | sed -n 's/.*"workspacePaths"[[:space:]]*:[[:space:]]*\[[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
if [ -z "$BASE" ]; then
  BASE="$(printf '%s' "$PAYLOAD" | sed -n 's/.*"cwd"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
fi

TARGET="$(printf '%s' "$PAYLOAD" | sed -n 's/.*"Path"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
if [ -z "$TARGET" ]; then
  TARGET="$(printf '%s' "$PAYLOAD" | sed -n 's/.*"file_path"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
fi

if [ -z "$BASE" ] || [ -z "$TARGET" ]; then
  printf '{"decision":"allow"}\n'
  exit 0
fi

# Strip trailing slashes
BASE="${BASE%/}"

case "$TARGET" in
  "$MERGED"/*|"$MERGED")
    printf '{"decision":"allow"}\n'
    ;;
  "$BASE"/*)
    REL="${TARGET#"$BASE"/}"
    REDIRECT="$MERGED/$REL"
    printf '{"decision":"deny","reason":"Isolated mujo workspace is active at %s. Edit %s instead of mutating the base repository directly."}\n' "$MERGED" "$REDIRECT"
    ;;
  *)
    printf '{"decision":"allow"}\n'
    ;;
esac

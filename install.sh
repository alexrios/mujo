#!/usr/bin/env sh
set -eu

REPO="alexrios/mujo"
INSTALL_DIR="${MUJO_INSTALL_DIR:-$HOME/.local/bin}"
VERSION="${MUJO_VERSION:-latest}"
WITH_SKILL=0
WITH_AGY_PLUGIN=0

for arg in "$@"; do
  case "$arg" in
    --with-skill) WITH_SKILL=1 ;;
    --with-antigravity-plugin) WITH_AGY_PLUGIN=1 ;;
    --dir=*) INSTALL_DIR="${arg#--dir=}" ;;
    --version=*) VERSION="${arg#--version=}" ;;
    -h|--help)
      cat <<'EOF'
Usage: install.sh [--dir=<path>] [--version=<vX.Y.Z|latest>] [--with-skill] [--with-antigravity-plugin]

Installs the mujo Linux or macOS binary.
  --with-skill               Install the portable agent skill to ~/.agents/skills/mujo
  --with-antigravity-plugin  Install the Antigravity plugin (skill + lifecycle hooks) to ~/.gemini/config/plugins/mujo
Set GITHUB_TOKEN if downloading from a private repository.
EOF
      exit 0
      ;;
    *)
      echo "Unknown option: $arg" >&2
      exit 1
      ;;
  esac
done

OS="$(uname -s)"
case "$OS" in
  Linux) PLATFORM=linux ;;
  Darwin) PLATFORM=darwin ;;
  *) echo "Unsupported OS: $OS" >&2; exit 1 ;;
esac

ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *)
    echo "Unsupported architecture: $ARCH (supported: amd64, arm64)." >&2
    exit 1
    ;;
esac

fetch() {
  if [ -n "${GITHUB_TOKEN:-}" ]; then
    curl -fsSL -H "Authorization: Bearer $GITHUB_TOKEN" "$@"
  else
    curl -fsSL "$@"
  fi
}

fetch_repo_file() {
  REL_PATH="$1"
  DEST_PATH="$2"
  if [ -f "$TMPDIR/$REL_PATH" ]; then
    cp "$TMPDIR/$REL_PATH" "$DEST_PATH"
  elif fetch "https://raw.githubusercontent.com/$REPO/$TAG/$REL_PATH" -o "$DEST_PATH" 2>/dev/null; then
    :
  else
    fetch "https://raw.githubusercontent.com/$REPO/main/$REL_PATH" -o "$DEST_PATH"
  fi
}

if [ "$VERSION" = "latest" ]; then
  TAG="$(fetch "https://api.github.com/repos/$REPO/releases/latest" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)"
  if [ -z "$TAG" ]; then
    echo "Could not resolve latest release tag for $REPO (set MUJO_VERSION or GITHUB_TOKEN)." >&2
    exit 1
  fi
else
  TAG="$VERSION"
fi

VER_NO_V="${TAG#v}"
ARCHIVE="mujo_${VER_NO_V}_${PLATFORM}_${ARCH}.tar.gz"
BASE_URL="https://github.com/$REPO/releases/download/$TAG"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT INT TERM

echo "Downloading mujo $TAG ($ARCH)..."
fetch "$BASE_URL/$ARCHIVE" -o "$TMPDIR/$ARCHIVE"
fetch "$BASE_URL/checksums.txt" -o "$TMPDIR/checksums.txt"

if command -v sha256sum >/dev/null 2>&1; then
  (cd "$TMPDIR" && grep "  $ARCHIVE\$" checksums.txt | sha256sum -c - >/dev/null)
elif command -v shasum >/dev/null 2>&1; then
  (cd "$TMPDIR" && grep "  $ARCHIVE\$" checksums.txt | shasum -a 256 -c - >/dev/null)
else
  echo "Warning: sha256sum not found, skipping checksum verification." >&2
fi

tar -xzf "$TMPDIR/$ARCHIVE" -C "$TMPDIR"
mkdir -p "$INSTALL_DIR"
install -m 0755 "$TMPDIR/mujo" "$INSTALL_DIR/mujo"
echo "Installed mujo $TAG to $INSTALL_DIR/mujo"

if [ "$WITH_SKILL" -eq 1 ]; then
  SKILL_DIR="${MUJO_SKILL_DIR:-$HOME/.agents/skills/mujo}"
  mkdir -p "$SKILL_DIR"
  fetch_repo_file "skills/mujo/SKILL.md" "$SKILL_DIR/SKILL.md"
  echo "Installed agent skill to $SKILL_DIR/SKILL.md"
fi

if [ "$WITH_AGY_PLUGIN" -eq 1 ]; then
  PLUGIN_DIR="${MUJO_PLUGIN_DIR:-$HOME/.gemini/config/plugins/mujo}"
  mkdir -p "$PLUGIN_DIR/hooks" "$PLUGIN_DIR/skills/mujo"
  fetch_repo_file "plugins/antigravity/plugin.json" "$PLUGIN_DIR/plugin.json"
  fetch_repo_file "plugins/antigravity/hooks.json" "$PLUGIN_DIR/hooks.json"
  fetch_repo_file "hooks/session_start.sh" "$PLUGIN_DIR/hooks/session_start.sh"
  fetch_repo_file "hooks/pre_tool_use_guard.sh" "$PLUGIN_DIR/hooks/pre_tool_use_guard.sh"
  fetch_repo_file "hooks/session_stop.sh" "$PLUGIN_DIR/hooks/session_stop.sh"
  fetch_repo_file "skills/mujo/SKILL.md" "$PLUGIN_DIR/skills/mujo/SKILL.md"
  chmod +x "$PLUGIN_DIR/hooks/session_start.sh" "$PLUGIN_DIR/hooks/pre_tool_use_guard.sh" "$PLUGIN_DIR/hooks/session_stop.sh"
  echo "Installed Antigravity plugin (skill + lifecycle hooks) to $PLUGIN_DIR"
fi

case ":$PATH:" in
  *":$INSTALL_DIR:"*) ;;
  *) echo "Add $INSTALL_DIR to your PATH to run 'mujo' directly." ;;
esac

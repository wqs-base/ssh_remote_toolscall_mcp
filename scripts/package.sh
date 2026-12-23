#!/usr/bin/env bash
# Build distribution folders and archives from dist/ artifacts.
#
# Creates one self-contained folder per platform under release/:
#   release/ssh-remote-mcp-<version>-<os>-<arch>/
#     ssh-remote-mcp(.exe)
#     dist/remote_tool-linux-amd64
#     dist/remote_tool-linux-arm64
#     configs/config.example.yaml
#     configs/agent.config.example.yaml
#     docs/agent-mcp-guide.md
#     README.md
#
# Also creates archives in dist/:
#   dist/ssh-remote-mcp-<version>-linux-<arch>.tar.gz
#   dist/ssh-remote-mcp-<version>-windows-<arch>.zip
#
# Run scripts/build.sh first.
set -euo pipefail

cd "$(dirname "$0")/.."

VERSION="${VERSION:-0.1.0}"
DIST="dist"
RELEASE_DIR="${RELEASE_DIR:-release}"

required=(
  "$DIST/remote_tool-linux-amd64"
  "$DIST/remote_tool-linux-arm64"
  "$DIST/ssh-remote-mcp-linux-amd64"
  "$DIST/ssh-remote-mcp-linux-arm64"
  "$DIST/ssh-remote-mcp-windows-amd64.exe"
  "$DIST/ssh-remote-mcp-windows-arm64.exe"
  "configs/config.example.yaml"
  "configs/agent.config.example.yaml"
  "docs/agent-mcp-guide.md"
  "README.md"
)
for f in "${required[@]}"; do
  if [[ ! -f "$f" ]]; then
    echo "$f not found; run scripts/build.sh first" >&2
    exit 1
  fi
done

if ! command -v zip >/dev/null 2>&1; then
  echo "zip command not found; cannot create Windows zip packages" >&2
  exit 1
fi

rm -rf "$RELEASE_DIR"
mkdir -p "$RELEASE_DIR" "$DIST"

stage_common() {
  local folder="$1"
  mkdir -p "$folder/dist" "$folder/configs" "$folder/docs"
  # The local server uploads the Linux agent binaries to remote Linux hosts,
  # so both agent architectures are included in every distribution folder.
  cp "$DIST/remote_tool-linux-amd64" "$DIST/remote_tool-linux-arm64" "$folder/dist/"
  chmod 755 "$folder/dist/remote_tool-linux-amd64" "$folder/dist/remote_tool-linux-arm64"
  cp configs/config.example.yaml configs/agent.config.example.yaml "$folder/configs/"
  cp docs/agent-mcp-guide.md "$folder/docs/"
  cp README.md "$folder/"
}

for arch in amd64 arm64; do
  folder="$RELEASE_DIR/ssh-remote-mcp-${VERSION}-linux-${arch}"
  stage_common "$folder"
  cp "$DIST/ssh-remote-mcp-linux-${arch}" "$folder/ssh-remote-mcp"
  chmod 755 "$folder/ssh-remote-mcp"

  out="$DIST/ssh-remote-mcp-${VERSION}-linux-${arch}.tar.gz"
  rm -f "$out"
  tar -C "$folder" -czf "$out" .
  echo "folder:  $folder"
  echo "archive: $out"
done

for arch in amd64 arm64; do
  folder="$RELEASE_DIR/ssh-remote-mcp-${VERSION}-windows-${arch}"
  stage_common "$folder"
  cp "$DIST/ssh-remote-mcp-windows-${arch}.exe" "$folder/ssh-remote-mcp.exe"

  out="$DIST/ssh-remote-mcp-${VERSION}-windows-${arch}.zip"
  rm -f "$out"
  out_abs="$(pwd)/$out"
  (cd "$folder" && zip -qr "$out_abs" .)
  echo "folder:  $folder"
  echo "archive: $out"
done

echo "done"

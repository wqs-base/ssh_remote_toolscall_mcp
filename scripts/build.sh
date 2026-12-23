#!/usr/bin/env bash
# Build the local MCP server (Linux and Windows) and the remote_tool agent
# binaries (Linux amd64/arm64). Output goes to dist/.
set -euo pipefail

cd "$(dirname "$0")/.."

mkdir -p dist

export CGO_ENABLED=0
LDFLAGS="-s -w"

build() {
  local goos="$1" goarch="$2" pkg="$3" out="$4"
  echo "building $out"
  GOOS="$goos" GOARCH="$goarch" go build -trimpath -ldflags "$LDFLAGS" -o "$out" "$pkg"
}

# Remote hosts are Linux only, so remote_tool is built for linux/amd64 and linux/arm64.
for arch in amd64 arm64; do
  build linux "$arch" ./cmd/remote_tool "dist/remote_tool-linux-${arch}"
done

# Local MCP server runs on the machine where the agent/client runs: Linux and Windows.
for arch in amd64 arm64; do
  build linux "$arch" ./cmd/ssh-remote-mcp "dist/ssh-remote-mcp-linux-${arch}"
done
for arch in amd64 arm64; do
  build windows "$arch" ./cmd/ssh-remote-mcp "dist/ssh-remote-mcp-windows-${arch}.exe"
done

host_os="$(go env GOOS)"
host_arch="$(go env GOARCH)"
if [[ "$host_os" == "linux" && -f "dist/ssh-remote-mcp-linux-${host_arch}" ]]; then
  cp "dist/ssh-remote-mcp-linux-${host_arch}" dist/ssh-remote-mcp
fi
if [[ -f "dist/remote_tool-linux-${host_arch}" ]]; then
  cp "dist/remote_tool-linux-${host_arch}" dist/remote_tool
fi

echo "done"
ls -lh dist

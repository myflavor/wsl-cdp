#!/bin/bash
# Install wsl-cdp from GitHub Releases
# Usage: curl -sSL https://raw.githubusercontent.com/myflavor/wsl-cdp/main/scripts/install.sh | bash
#
# Downloads wsl-cdp-linux-amd64 and wsl-cdp-windows-amd64.exe into ~/.local/bin
# as wsl-cdp-linux and wsl-cdp-win.exe. Only installs when ~/.local/bin exists.
set -e

REPO="myflavor/wsl-cdp"
BIN_DIR="${HOME:?HOME is not set}/.local/bin"

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)

if [ "$OS" != "linux" ]; then
    echo "Error: unsupported platform: $OS (only linux is supported)"
    exit 1
fi
case "$ARCH" in
    x86_64|amd64) ;;
    *) echo "Error: unsupported arch: $ARCH (only x86_64 is supported)"; exit 1 ;;
esac

if [ ! -d "$BIN_DIR" ]; then
    echo "Error: $BIN_DIR does not exist"
    echo "Create it first with: mkdir -p ~/.local/bin"
    exit 1
fi

LINUX_TARGET="$BIN_DIR/wsl-cdp-linux"
WIN_TARGET="$BIN_DIR/wsl-cdp-win.exe"

for target in "$LINUX_TARGET" "$WIN_TARGET"; do
    if [ -f "$target" ] && [ ! -w "$target" ]; then
        echo "Error: no write permission to $target"
        exit 1
    fi
done

STAGE_LINUX="$LINUX_TARGET.new.$$"
STAGE_WIN="$WIN_TARGET.new.$$"
trap 'rm -f "$STAGE_LINUX" "$STAGE_WIN"' EXIT

download() {
    local asset="$1"
    local dest="$2"
    echo "Downloading $asset from $REPO..."
    if ! curl -sSL -f -o "$dest" "https://github.com/$REPO/releases/latest/download/$asset"; then
        echo "Error: download failed for $asset"
        exit 1
    fi
    if [ ! -s "$dest" ]; then
        echo "Error: downloaded file is empty: $asset"
        exit 1
    fi
    chmod +x "$dest"
}

download "wsl-cdp-linux-amd64" "$STAGE_LINUX"
download "wsl-cdp-windows-amd64.exe" "$STAGE_WIN"

mv -f "$STAGE_LINUX" "$LINUX_TARGET"
mv -f "$STAGE_WIN" "$WIN_TARGET"

cat <<EOF

Installed:
  $LINUX_TARGET
  $WIN_TARGET

Example .mcp.json:
{
  "mcpServers": {
    "wsl-cdp": {
      "command": "wsl-cdp-linux"
    }
  }
}
EOF

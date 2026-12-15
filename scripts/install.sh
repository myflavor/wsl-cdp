#!/bin/bash
# Install wsl-cdp from GitHub Releases
# Usage: curl -sSL https://raw.githubusercontent.com/myflavor/wsl-cdp/main/scripts/install.sh | bash
#
# Downloads wsl-cdp-linux-amd64 and wsl-cdp-windows-amd64.exe into ~/.local/bin
# as wsl-cdp-linux and wsl-cdp-win.exe. Only installs when ~/.local/bin exists.
set -e

REPO="myflavor/wsl-cdp"
BIN_DIR="${HOME:-$(eval echo ~$(id -un))}/.local/bin"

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

TMP_DIR=$(mktemp -d)
trap 'rm -rf "$TMP_DIR"' EXIT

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
}

download "wsl-cdp-linux-amd64" "$TMP_DIR/wsl-cdp-linux"
download "wsl-cdp-windows-amd64.exe" "$TMP_DIR/wsl-cdp-win.exe"
chmod +x "$TMP_DIR/wsl-cdp-linux" "$TMP_DIR/wsl-cdp-win.exe"

install_bin() {
    local src="$1"
    local target="$2"
    local staged="$target.new.$$"
    cp -f "$src" "$staged" || { rm -f "$staged"; echo "Error: failed to stage $target"; exit 1; }
    chmod +x "$staged"
    mv -f "$staged" "$target" || { rm -f "$staged"; echo "Error: failed to install $target"; exit 1; }
}

install_bin "$TMP_DIR/wsl-cdp-linux" "$LINUX_TARGET"
install_bin "$TMP_DIR/wsl-cdp-win.exe" "$WIN_TARGET"

echo ""
echo "Installed:"
echo "  $LINUX_TARGET"
echo "  $WIN_TARGET"
echo ""
echo "Example .mcp.json:"
echo '  {'
echo '    "mcpServers": {'
echo '      "wsl-cdp": {'
echo "        \"command\": \"$LINUX_TARGET\""
echo '      }'
echo '    }'
echo '  }'

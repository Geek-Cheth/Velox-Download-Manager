#!/usr/bin/env bash
set -euo pipefail

export PATH="$HOME/.local/go/bin:$PATH"

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DAEMON_DIR="$ROOT_DIR/daemon"
EXT_DIR="$ROOT_DIR/extension"
DIST_DIR="$ROOT_DIR/dist"

mkdir -p "$DIST_DIR"

echo "Running extension and UI tests..."
node --test "$ROOT_DIR"/tests/*.test.cjs

echo "Running Go tests..."
(cd "$DAEMON_DIR" && go test -v -race ./...)

echo "Building Linux (amd64) binary..."
(cd "$DAEMON_DIR" && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags="-s -w" -o "$DIST_DIR/dlm-linux-amd64.tmp" ./cmd/dlm)
mv -f "$DIST_DIR/dlm-linux-amd64.tmp" "$DIST_DIR/dlm-linux-amd64"

echo "Building Windows (amd64) binary..."
(cd "$DAEMON_DIR" && GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags="-s -w" -o "$DIST_DIR/dlm-windows-amd64.exe.tmp" ./cmd/dlm)
mv -f "$DIST_DIR/dlm-windows-amd64.exe.tmp" "$DIST_DIR/dlm-windows-amd64.exe"

echo "Packaging Chrome/Brave extension..."
assets=(manifest.json background.js popup.html sidepanel.html popup.css popup.js icons/icon{16,48,128}.png)
archive="$DIST_DIR/velox-extension.zip.tmp"
rm -f "$archive"
if command -v zip >/dev/null 2>&1; then
  (cd "$EXT_DIR" && zip -X -q "$archive" "${assets[@]}")
else
  python3 - "$EXT_DIR" "$archive" "${assets[@]}" <<'PY'
import os, sys, zipfile
src, out, *assets = sys.argv[1:]
with zipfile.ZipFile(out, 'w', zipfile.ZIP_DEFLATED) as zf:
    for name in assets:
        zf.write(os.path.join(src, name), name)
PY
fi
mv -f "$archive" "$DIST_DIR/velox-extension.zip"

echo ""
echo "Build artifacts in $DIST_DIR:"
ls -lh "$DIST_DIR"

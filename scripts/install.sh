#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BINARY_DEFAULT="${ROOT_DIR}/dist/dlm-linux-amd64"
BINARY="$BINARY_DEFAULT"
BINARY_SET=0
EXTENSION_ID=""
DO_BUILD=0
MODE="install"

usage() {
  cat <<'EOF'
Usage: install.sh [options]

One-time Native Messaging registration for Velox Download Manager
(Chrome / Brave host: com.velox.dlm).

Options:
  --install              Register the native messaging host (default)
  --uninstall            Remove the native messaging host registration
  --status               Print current registration status
  --build                Force a rebuild via scripts/build.sh before install
  --extension-id <id>    Allow-list a custom extension ID (also --extension-id=<id>)
  --binary <path>        Path to dlm binary to register (also --binary=<path>)
  -h, --help             Show this help

Examples:
  ./scripts/install.sh
  ./scripts/install.sh --build
  ./scripts/install.sh --extension-id jjdlcohoegcambfgdihjfgjkhlfejokk
  ./scripts/install.sh --uninstall
  ./scripts/install.sh --status
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --install)
      MODE="install"
      shift
      ;;
    --uninstall)
      MODE="uninstall"
      shift
      ;;
    --status)
      MODE="status"
      shift
      ;;
    --build)
      DO_BUILD=1
      shift
      ;;
    --extension-id)
      [[ $# -ge 2 ]] || { echo "error: --extension-id requires a value" >&2; exit 1; }
      EXTENSION_ID="$2"
      shift 2
      ;;
    --extension-id=*)
      EXTENSION_ID="${1#*=}"
      shift
      ;;
    --binary)
      [[ $# -ge 2 ]] || { echo "error: --binary requires a value" >&2; exit 1; }
      BINARY="$2"
      BINARY_SET=1
      shift 2
      ;;
    --binary=*)
      BINARY="${1#*=}"
      BINARY_SET=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "error: unknown option: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

# Build when --build is passed, or when using the default dist binary and it is missing.
if [[ "$DO_BUILD" -eq 1 ]] || { [[ "$BINARY_SET" -eq 0 ]] && [[ ! -f "$BINARY_DEFAULT" ]]; }; then
  echo "Building Velox binaries via scripts/build.sh..."
  "${ROOT_DIR}/scripts/build.sh"
fi

if [[ ! -f "$BINARY" || ! -x "$BINARY" ]]; then
  echo "error: binary not found or not executable: $BINARY" >&2
  echo "hint: check the path and run chmod +x on the executable, or pass --build" >&2
  exit 1
fi

if [[ "$BINARY" != /* ]]; then
  BINARY="$PWD/$BINARY"
fi
cmd=("$BINARY" "--${MODE}")
if [[ -n "$EXTENSION_ID" ]]; then
  cmd+=(--extension-id "$EXTENSION_ID")
fi
if [[ "$BINARY_SET" -eq 1 ]]; then
  cmd+=(--binary "$BINARY")
fi

echo "Running: ${cmd[*]}"
"${cmd[@]}"

if [[ "$MODE" == "install" ]]; then
  cat <<'EOF'

Native Messaging host registered (com.velox.dlm).

Next steps:
  1. Open chrome://extensions (Chrome) or brave://extensions (Brave).
  2. Enable Developer mode, then Load unpacked → select the extension/ folder
     (or reload the already-loaded Velox extension).
  3. Pin Velox Download Manager to your toolbar.

The daemon now starts automatically when Chrome/Brave launches or when you
click the Velox extension icon / open the popup or sidepanel.
EOF
elif [[ "$MODE" == "uninstall" ]]; then
  echo ""
  echo "Native Messaging host unregistered. Reload or remove the extension if desired."
fi

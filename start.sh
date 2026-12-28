#!/usr/bin/env bash
# Start Kilo Router on Termux (Android) or any Linux.
# Uses the prebuilt binary in dist/ when it matches this CPU; builds it if needed.
set -euo pipefail
cd "$(dirname "$0")"

PORT="${PORT:-3002}"
DATA_DIR="${DATA_DIR:-$HOME/.kiloproxy}"
REBUILD="${REBUILD:-0}"

is_termux=0
if [ -n "${TERMUX_VERSION:-}" ] || [ "${PREFIX:-}" = "/data/data/com.termux/files/usr" ]; then
  is_termux=1
fi

# Pick the prebuilt binary that matches this machine.
case "$(uname -m)" in
  aarch64|arm64) prebuilt="dist/kiloproxy-termux-arm64" ;;
  armv7l|armv8l|arm) prebuilt="dist/kiloproxy-termux-armv7" ;;
  x86_64|amd64) prebuilt="dist/kiloproxy-linux-amd64" ;;
  *) prebuilt="" ;;
esac

if [ "$is_termux" = 1 ]; then
  if [ "$REBUILD" != 1 ] && [ -n "$prebuilt" ] && [ -f "$prebuilt" ]; then
    BIN="$prebuilt"
    echo "Using prebuilt binary: $BIN"
  else
    if ! command -v go >/dev/null 2>&1; then
      echo "Installing Go..."
      pkg update -y
      pkg install -y golang
    fi
    echo "Building with Go..."
    mkdir -p bin
    go build -trimpath -ldflags "-s -w" -o bin/kiloproxy .
    BIN="bin/kiloproxy"
  fi
  command -v termux-wake-lock >/dev/null 2>&1 && termux-wake-lock || true
else
  if [ -x bin/kiloproxy ] && [ "$REBUILD" != 1 ]; then
    BIN="bin/kiloproxy"
  elif [ "$REBUILD" != 1 ] && [ -n "$prebuilt" ] && [ -f "$prebuilt" ]; then
    BIN="$prebuilt"
  else
    if ! command -v go >/dev/null 2>&1; then
      echo "Go not found. Install Go 1.22+ first." >&2
      exit 1
    fi
    mkdir -p bin
    go build -trimpath -ldflags "-s -w" -o bin/kiloproxy .
    BIN="bin/kiloproxy"
  fi
fi

chmod +x "$BIN" 2>/dev/null || true
mkdir -p "$DATA_DIR"

echo "Kilo Router on http://localhost:$PORT (web UI: http://localhost:$PORT)"
echo "State: $DATA_DIR/state.json"
exec env DATA_DIR="$DATA_DIR" "$BIN" -port "$PORT"

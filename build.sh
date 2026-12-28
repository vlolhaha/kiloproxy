#!/usr/bin/env bash
# Build the Kilo Router binary (server + web UI + Go proxy filter tool).
set -euo pipefail
cd "$(dirname "$0")"
mkdir -p bin
export PATH="/tmp/gotool/go/bin:$PATH"
go build -trimpath -ldflags "-s -w" -o bin/kiloproxy .
echo "Built bin/kiloproxy"

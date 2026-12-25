#!/bin/bash
# usage: test/real-clis.sh <key-budgets block> [test name pattern]
# Drives the installed claude and codex through a gateway built from this tree, on every key of the block.
# The providers are fakes, and nothing leaves the machine: it all runs in a network of its own.
set -euo pipefail
block=$(realpath "$1"); pattern=${2:-TestReal}
cd "$(dirname "$0")/.."
out=$(mktemp -d); trap 'rm -rf "$out"' EXIT
command -v claude codex >/dev/null
go build -o "$out/gateway" ./cmd/server
go test -c -tags realclis -o "$out/clis.test" ./sdk/cliproxy
cd sdk/cliproxy
KEY_BUDGETS_BLOCK=$block GATEWAY_BINARY=$out/gateway unshare -rn bash -c 'ip link set lo up; exec "$@"' _ \
  "$out/clis.test" -test.v -test.parallel 5 -test.timeout 15m -test.run "$pattern"

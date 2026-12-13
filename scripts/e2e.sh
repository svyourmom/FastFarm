#!/bin/sh
# scripts/e2e.sh — FastFarm Wave 3B end-to-end test runner (Track 3B).
#
# Runs the integration E2E suite in test/e2e against host-built binaries and
# in-process wiring. Docker is deliberately NOT required: the suite wires the
# real adapters (SQLite store, event bus, builder, gitsync, TFTP server, API
# server) in-process over 127.0.0.1 loopback, and exercises the cmd/fastfarm
# binary as a real subprocess for the startup-banner contract.
#
# Usage: scripts/e2e.sh [-short]
#   -short  skip the subprocess banner test (faster; the banner text remains
#           covered by cmd/fastfarm unit tests)
#
# Exit status: 0 when every gate passes, non-zero on the first failure.

set -eu

# --- toolchain ----------------------------------------------------------------
# The sandbox ships Go under /usr/local/go; fall back to it when go is not
# already on PATH (equivalent of: export PATH=$PATH:/usr/local/go/bin).
if ! command -v go >/dev/null 2>&1; then
    PATH="$PATH:/usr/local/go/bin"
    export PATH
fi

# Unset CDPATH so the cd below is strictly relative-to-cwd (POSIX-safe root
# resolution without the CDPATH= prefix shellcheck flags as SC1007).
unset CDPATH
repo_root=$(cd -- "$(dirname -- "$0")/.." && pwd)
cd "$repo_root"

short_flag=""
case "${1:-}" in
    -short) short_flag="-short" ;;
    "") ;;
    *)
        echo "usage: $0 [-short]" >&2
        exit 2
        ;;
esac

work_dir=$(mktemp -d)
trap 'rm -rf "$work_dir"' EXIT INT TERM

echo "==> gofmt check (test/e2e)"
gofmt_out=$(gofmt -l test/e2e)
if [ -n "$gofmt_out" ]; then
    echo "gofmt needed on:" >&2
    echo "$gofmt_out" >&2
    exit 1
fi

echo "==> go vet ./..."
go vet ./...

echo "==> go build ./..."
go build ./...

echo "==> build cmd/fastfarm binary"
go build -o "$work_dir/fastfarm" ./cmd/fastfarm

echo "==> go test -race -count=1 ./test/e2e/..."
# -race is verified working on this toolchain (go1.27.x arm64). The suite is
# deterministic: no sleeps beyond short poll deadlines, whole package ~2s.
# shellcheck disable=SC2086 # short_flag is intentionally word-split when empty
go test -race -count=1 $short_flag ./test/e2e/...

echo
echo "E2E summary"
echo "  packages:  test/e2e (harness, 7-step lifecycle, banner subprocess, contract audit)"
echo "  toolchain: $(go version)"
echo "  result:    PASS"

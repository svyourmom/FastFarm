#!/usr/bin/env bash
# test/ui/run-ui-smoke.sh — Launches a compiled FastFarm binary against a fresh
# temp FF_DATA_DIR with tiny fixture bundles (so default-x86_64 is ready without
# buildah), runs the Playwright smoke suite, and tears down cleanly.
#
# Usage:
#   bash test/ui/run-ui-smoke.sh /path/to/fastfarm-binary

set -euo pipefail

BIN="${1:-}"
if [ -z "$BIN" ] || [ ! -x "$BIN" ]; then
    echo "usage: $0 <path-to-compiled-fastfarm-binary>" >&2
    exit 2
fi

PORT="${FASTFARM_PORT:-18080}"
TMPDIR_WORK="$(mktemp -d /tmp/fastfarm-ui-smoke.XXXXXX)"
SERVER_PID=""

cleanup() {
    local rc=$?
    set +e
    if [ -n "$SERVER_PID" ] && kill -0 "$SERVER_PID" 2>/dev/null; then
        kill "$SERVER_PID" 2>/dev/null || true
        wait "$SERVER_PID" 2>/dev/null || true
    fi
    if [ "$rc" -ne 0 ] && [ -f "$TMPDIR_WORK/server.log" ]; then
        echo "=== FastFarm server log ===" >&2
        cat "$TMPDIR_WORK/server.log" >&2 || true
    fi
    rm -rf "$TMPDIR_WORK"
    exit "$rc"
}
trap cleanup EXIT

DATA_DIR="$TMPDIR_WORK/data"
BUNDLES_DIR="$TMPDIR_WORK/bundles"

# Stage tiny placeholder bootloaders, discovery assets, and default-image
# bundles so the server starts with every asset healthy and default-x86_64 +
# default-arm64 immediately `ready` (no buildah required for UI tests).
mkdir -p \
    "$DATA_DIR/bootloaders" \
    "$DATA_DIR/discovery/x86_64" \
    "$DATA_DIR/discovery/arm64" \
    "$BUNDLES_DIR/discovery/x86_64" \
    "$BUNDLES_DIR/discovery/arm64" \
    "$BUNDLES_DIR/default/x86_64" \
    "$BUNDLES_DIR/default/arm64"

for f in undionly.kpxe ipxe.efi ipxe-x86_64.efi ipxe-arm64.efi; do
    printf 'fixture-%s\n' "$f" >"$DATA_DIR/bootloaders/$f"
done
for arch in x86_64 arm64; do
    printf 'fixture-vmlinuz-%s\n' "$arch" >"$DATA_DIR/discovery/$arch/vmlinuz"
    printf 'fixture-initrd-%s\n' "$arch" >"$DATA_DIR/discovery/$arch/initrd.img"
    printf 'fixture-vmlinuz-%s\n' "$arch" >"$BUNDLES_DIR/discovery/$arch/vmlinuz"
    printf 'fixture-initrd-%s\n' "$arch" >"$BUNDLES_DIR/discovery/$arch/initrd.img"
    printf 'fixture-vmlinuz-%s\n' "$arch" >"$BUNDLES_DIR/default/$arch/vmlinuz"
    printf 'fixture-initrd-%s\n' "$arch" >"$BUNDLES_DIR/default/$arch/initrd.img"
    printf 'fixture-squashfs-%s\n' "$arch" >"$BUNDLES_DIR/default/$arch/rootfs.squashfs"
done
cp "$DATA_DIR/discovery/x86_64/vmlinuz" "$DATA_DIR/discovery/vmlinuz"
cp "$DATA_DIR/discovery/x86_64/initrd.img" "$DATA_DIR/discovery/initrd.img"

FF_DATA_DIR="$DATA_DIR" \
FF_BUNDLES_DIR="$BUNDLES_DIR" \
FF_HTTP_PORT="$PORT" \
    "$BIN" >"$TMPDIR_WORK/server.log" 2>&1 &
SERVER_PID=$!

READY=0
for _ in $(seq 1 60); do
    if ! kill -0 "$SERVER_PID" 2>/dev/null; then
        echo "ERROR: FastFarm exited prematurely" >&2
        exit 1
    fi
    if curl -sf "http://127.0.0.1:${PORT}/api/v1/pxe/health" >/dev/null 2>&1; then
        READY=1
        break
    fi
    sleep 0.5
done

if [ "$READY" -ne 1 ]; then
    echo "ERROR: FastFarm HTTP server did not become ready on :${PORT}" >&2
    exit 1
fi

# Give EnsureDefaults a brief moment to register default-x86_64 from fixture bundles.
for _ in $(seq 1 30); do
    if curl -sf "http://127.0.0.1:${PORT}/api/v1/images" | grep -q '"default-x86_64"'; then
        break
    fi
    sleep 0.5
done

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
cd "$SCRIPT_DIR"
FASTFARM_URL="http://127.0.0.1:${PORT}" npx playwright test

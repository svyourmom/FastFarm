#!/bin/sh
# packaging/entrypoint.sh — FastFarm runtime entrypoint (Wave 3A).
#
# Stages the assets bundled into the runtime image (/opt/fastfarm) into the
# data directory ($FF_DATA_DIR, default /data) and then execs the FastFarm
# server. Staging is idempotent and self-healing: a file is (re)copied only
# when it is missing or its content differs from the bundled source, so
# restarts are cheap and a wiped/corrupted /data recovers on the next start.
#
# Layout staged (paths must match internal/pxe/health.go + cmd/fastfarm):
#   <data>/bootloaders/undionly.kpxe   BIOS PXE bootloader
#   <data>/bootloaders/ipxe.efi        UEFI bootloader (arch-selected below)
#   <data>/discovery/vmlinuz           Discovery OS kernel
#   <data>/discovery/initrd.img        Discovery OS initramfs
#
# The default starter image source (/opt/fastfarm/default-image/) is consumed
# directly by the image builder (builder.WithDefaultSource in
# cmd/fastfarm/main.go); it is intentionally NOT copied into /data.
#
# POSIX sh only (the runtime image is Alpine/busybox): no arrays, no [[ ]],
# no bashisms. Keep it shellcheck-clean.

set -eu

FF_DATA_DIR="${FF_DATA_DIR:-/data}"
FF_SRC_DIR="${FF_SRC_DIR:-/opt/fastfarm}"

log() {
    echo "fastfarm entrypoint: $*"
}

# stage_file <src> <dst>
# Copies src to dst when dst is missing or differs. Atomic-ish: writes to a
# temporary file first so a crash mid-copy never leaves a half-written asset
# that the health check would report as staged.
stage_file() {
    src=$1
    dst=$2
    if [ -f "$dst" ] && cmp -s "$src" "$dst"; then
        return 0
    fi
    tmp="$dst.tmp"
    cp -f "$src" "$tmp"
    mv -f "$tmp" "$dst"
    log "staged $dst"
}

# select_uefi_bootloader echoes the bundled UEFI iPXE binary matching the
# architecture FastFarm runs on. FastFarm serves one fixed bootloader name
# (ipxe.efi) to every UEFI client; MVP deployments are expected to be
# architecture-homogeneous, so the host architecture is the best available
# signal. Override with FF_IPXE_ARCH=x86_64|aarch64 when that is wrong
# (e.g. an arm64 FastFarm host booting only amd64 nodes).
select_uefi_bootloader() {
    arch="${FF_IPXE_ARCH:-$(uname -m)}"
    case "$arch" in
        aarch64 | arm64)
            echo "arm64-efi/ipxe.efi"
            ;;
        *)
            echo "x86_64-efi/ipxe.efi"
            ;;
    esac
}

# Fail fast on a missing bundle: without these assets FastFarm cannot boot
# anything, so a restart loop with a clear log beats a silently degraded
# appliance.
for f in \
    "$FF_SRC_DIR/bootloaders/undionly.kpxe" \
    "$FF_SRC_DIR/discovery/vmlinuz" \
    "$FF_SRC_DIR/discovery/initrd.img" \
    "$FF_SRC_DIR/default-image/Containerfile"; do
    if [ ! -f "$f" ]; then
        log "ERROR: bundled asset missing: $f"
        exit 1
    fi
done

mkdir -p "$FF_DATA_DIR/bootloaders" "$FF_DATA_DIR/discovery"

stage_file "$FF_SRC_DIR/bootloaders/undionly.kpxe" \
    "$FF_DATA_DIR/bootloaders/undionly.kpxe"
stage_file "$FF_SRC_DIR/bootloaders/$(select_uefi_bootloader)" \
    "$FF_DATA_DIR/bootloaders/ipxe.efi"
stage_file "$FF_SRC_DIR/discovery/vmlinuz" "$FF_DATA_DIR/discovery/vmlinuz"
stage_file "$FF_SRC_DIR/discovery/initrd.img" \
    "$FF_DATA_DIR/discovery/initrd.img"

log "data directory ready at $FF_DATA_DIR (bootloaders + Discovery OS staged)"

exec "$@"
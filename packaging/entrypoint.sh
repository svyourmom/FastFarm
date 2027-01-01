#!/bin/sh
# packaging/entrypoint.sh — FastFarm runtime entrypoint (Wave 3A, mixed-arch
# Track B).
#
# Stages the assets bundled into the runtime image (/opt/fastfarm) into the
# data directory ($FF_DATA_DIR, default /data) and then execs the FastFarm
# server. Staging is idempotent and self-healing: a file is (re)copied only
# when it is missing or its content differs from the bundled source, so
# restarts are cheap and a wiped/corrupted /data recovers on the next start.
#
# Layout staged (paths must match internal/pxe/health.go + cmd/fastfarm):
#   <data>/bootloaders/undionly.kpxe    BIOS PXE bootloader
#   <data>/bootloaders/ipxe-x86_64.efi  UEFI bootloader (x86_64 clients)
#   <data>/bootloaders/ipxe-arm64.efi   UEFI bootloader (arm64 clients)
#   <data>/bootloaders/ipxe.efi         legacy alias (host-arch selected)
#   <data>/discovery/<arch>/vmlinuz     per-arch Discovery OS kernel
#   <data>/discovery/<arch>/initrd.img  per-arch Discovery OS initramfs
#   <data>/discovery/vmlinuz            legacy flat alias (host arch)
#   <data>/discovery/initrd.img         legacy flat alias (host arch)
#
# This script is the SINGLE owner of <data>/bootloaders/ and
# <data>/discovery/. The per-arch default starter images
# (<data>/images/default-<arch>/) are owned by the Go builder
# (builder.EnsureDefaults) and are NEVER copied here; the default image
# source (/opt/fastfarm/default-image/) is consumed directly by the builder
# (builder.WithDefaultSource in cmd/fastfarm/main.go).
#
# POSIX sh only (the runtime image is Alpine/busybox): no arrays, no [[ ]],
# no bashisms. Keep it shellcheck-clean.

set -eu

FF_DATA_DIR="${FF_DATA_DIR:-/data}"
FF_SRC_DIR="${FF_SRC_DIR:-/opt/fastfarm}"
FF_BUNDLES_DIR="${FF_BUNDLES_DIR:-$FF_SRC_DIR/bundles}"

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

# host_arch echoes the FastFarm node architecture of this host ("x86_64" or
# "arm64"), matching builder.defaultHostArch / internal/pxe's hostArch.
host_arch() {
    case "$(uname -m)" in
        aarch64 | arm64) echo "arm64" ;;
        *) echo "x86_64" ;;
    esac
}

# select_uefi_bootloader echoes the bundled UEFI iPXE binary matching the
# architecture FastFarm runs on. It feeds the legacy ipxe.efi alias only;
# mixed-arch clients are pointed at the explicit ipxe-<arch>.efi names
# instead. Override with FF_IPXE_ARCH=x86_64|aarch64 when that is wrong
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
# appliance. Discovery OS availability is checked below (it may come from
# the dual-arch bundles instead of the Stage 3 flat build).
for f in \
    "$FF_SRC_DIR/bootloaders/undionly.kpxe" \
    "$FF_SRC_DIR/bootloaders/x86_64-efi/ipxe.efi" \
    "$FF_SRC_DIR/bootloaders/arm64-efi/ipxe.efi" \
    "$FF_SRC_DIR/default-image/Containerfile"; do
    if [ ! -f "$f" ]; then
        log "ERROR: bundled asset missing: $f"
        exit 1
    fi
done

mkdir -p "$FF_DATA_DIR/bootloaders" "$FF_DATA_DIR/discovery"

stage_file "$FF_SRC_DIR/bootloaders/undionly.kpxe" \
    "$FF_DATA_DIR/bootloaders/undionly.kpxe"
stage_file "$FF_SRC_DIR/bootloaders/x86_64-efi/ipxe.efi" \
    "$FF_DATA_DIR/bootloaders/ipxe-x86_64.efi"
stage_file "$FF_SRC_DIR/bootloaders/arm64-efi/ipxe.efi" \
    "$FF_DATA_DIR/bootloaders/ipxe-arm64.efi"
stage_file "$FF_SRC_DIR/bootloaders/$(select_uefi_bootloader)" \
    "$FF_DATA_DIR/bootloaders/ipxe.efi"

# Discovery OS per-arch directories from the dual-arch bundles
# ($FF_BUNDLES_DIR/discovery/<arch>/), then the legacy flat
# <data>/discovery/{vmlinuz,initrd.img} host-arch alias.
staged_arch=""
for arch in x86_64 arm64; do
    bdir="$FF_BUNDLES_DIR/discovery/$arch"
    if [ -f "$bdir/vmlinuz" ] && [ -f "$bdir/initrd.img" ]; then
        mkdir -p "$FF_DATA_DIR/discovery/$arch"
        stage_file "$bdir/vmlinuz" "$FF_DATA_DIR/discovery/$arch/vmlinuz"
        stage_file "$bdir/initrd.img" "$FF_DATA_DIR/discovery/$arch/initrd.img"
        staged_arch="$staged_arch $arch"
    fi
done

# Legacy flat alias source: the host-arch bundle when present, else the
# Stage 3 inline build at $FF_SRC_DIR/discovery/ (keeps local `docker
# build .` working cleanly on trees without populated bundles/).
harch="$(host_arch)"
if [ -f "$FF_BUNDLES_DIR/discovery/$harch/vmlinuz" ] &&
   [ -f "$FF_BUNDLES_DIR/discovery/$harch/initrd.img" ]; then
    flat_src="$FF_BUNDLES_DIR/discovery/$harch"
elif [ -f "$FF_SRC_DIR/discovery/vmlinuz" ] &&
     [ -f "$FF_SRC_DIR/discovery/initrd.img" ]; then
    flat_src="$FF_SRC_DIR/discovery"
else
    flat_src=""
fi

if [ -z "$flat_src" ] && [ -z "$staged_arch" ]; then
    log "ERROR: no Discovery OS found (looked in $FF_BUNDLES_DIR/discovery/<arch>/ and $FF_SRC_DIR/discovery/)"
    exit 1
fi

if [ -n "$flat_src" ]; then
    stage_file "$flat_src/vmlinuz" "$FF_DATA_DIR/discovery/vmlinuz"
    stage_file "$flat_src/initrd.img" "$FF_DATA_DIR/discovery/initrd.img"
fi

# NVIDIA UEFI Unlocker (docs/PLANS/nv-uefi-unlocker.md): stage BOOTX64.EFI and
# the 1-byte tx-no-early-reconnect.txt sentinel idempotently when the toolchain
# layer is present. Per-family NVIDIA firmware .bin files are staged on-demand
# at runtime into $FF_DATA_DIR/unlocker/assets/ and are never touched here.
if [ -f "$FF_SRC_DIR/unlocker/BOOTX64.EFI" ]; then
    mkdir -p "$FF_DATA_DIR/unlocker/assets"
    stage_file "$FF_SRC_DIR/unlocker/BOOTX64.EFI" \
        "$FF_DATA_DIR/unlocker/assets/BOOTX64.EFI"
    if [ ! -s "$FF_DATA_DIR/unlocker/assets/tx-no-early-reconnect.txt" ]; then
        printf '\n' > "$FF_DATA_DIR/unlocker/assets/tx-no-early-reconnect.txt"
    fi
fi

log "data directory ready at $FF_DATA_DIR (bootloaders + Discovery OS staged; per-arch:${staged_arch:- none})"

exec "$@"

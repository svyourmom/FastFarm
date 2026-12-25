#!/bin/sh
# packaging/build-default.sh — build one architecture's default starter image
# bundle (mixed-arch PXE Track C).
#
# Usage: packaging/build-default.sh <arch> <out-dir>
#   <arch>    x86_64 | arm64
#   <out-dir> bundle directory to fill, e.g. bundles/default/x86_64
#
# Produces (plus nothing else — no Git SHA, no timestamps, no build metadata
# inside <out-dir>, so the CI cache key fully describes the content):
#   <out-dir>/vmlinuz         /boot/vmlinuz* from the built image
#   <out-dir>/initrd.img      /boot/initramfs*|initrd* from the built image
#   <out-dir>/rootfs.squashfs mksquashfs (zstd) of the image rootfs
#   <out-dir>/.source-sha256  "file:<sha256(Containerfile)>" — the EXACT
#                             stamp format builder.defaultSourceStamp uses,
#                             so a bundle-seeded default-<arch> directory
#                             carries the same stamp an on-host build would
#
# The three artifact names and the mksquashfs flags/exclusions mirror
# internal/builder/pack.go verbatim (kernel glob /boot/vmlinuz*, initrd glob
# /boot/initrd.img*|initramfs*|initrd-*|initrd*, backup-suffix skip list, and
# -e boot/tmp/package-cache exclusions), so a bundle is byte-compatible with
# what the runtime builder would produce from the same Containerfile.
#
# Build strategy: plain `docker build --platform linux/<oci-arch>` on the
# runner — NO privileged nested buildah in CI. The image is frozen in with
# `docker create`, flattened via `docker export`, unpacked, and packed with
# mksquashfs. A native runner per architecture is assumed (the CI matrix
# builds x86_64 on ubuntu-24.04 and arm64 on ubuntu-24.04-arm), so no QEMU
# emulation is involved.
#
# Determinism note: docker export preserves the image's build-time mtimes,
# so two builds of an unchanged recipe can still differ in squashfs bytes.
# That is acceptable: the CI cache key is recipe-content based (a cache hit
# skips rebuilding entirely), and the Go side keys seeding on the shipped
# .source-sha256 stamp, not on artifact bytes.
#
# Requirements: docker, mksquashfs (squashfs-tools), tar, a POSIX shell.

set -eu

usage() {
    echo "usage: $0 <x86_64|arm64> <out-dir>" >&2
    exit 2
}

[ "$#" -eq 2 ] || usage
arch=$1
out=$2

case "$arch" in
    x86_64) oci=amd64 ;;
    arm64) oci=arm64 ;;
    *)
        echo "$0: unsupported arch '$arch' (want x86_64 or arm64)" >&2
        exit 2
        ;;
esac

# Resolve the repo root from the script location so the script works from any
# cwd.
script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
repo_root=$(CDPATH= cd -- "$script_dir/.." && pwd)
cd "$repo_root"

containerfile=packaging/default-image/Containerfile
[ -f "$containerfile" ] || {
    echo "$0: missing $containerfile" >&2
    exit 1
}

command -v docker >/dev/null 2>&1 || {
    echo "$0: docker not found on PATH" >&2
    exit 1
}
command -v mksquashfs >/dev/null 2>&1 || {
    echo "$0: mksquashfs not found on PATH (install squashfs-tools)" >&2
    exit 1
}

# sha256 of the Containerfile bytes — identical to what
# builder.defaultSourceStamp computes for a file source ("file:" + hex).
if command -v sha256sum >/dev/null 2>&1; then
    cf_sha=$(sha256sum "$containerfile" | cut -d' ' -f1)
else
    cf_sha=$(shasum -a 256 "$containerfile" | cut -d' ' -f1)
fi
stamp="file:$cf_sha"
tag="fastfarm-default-$arch:$cf_sha"

echo "build-default: arch=$arch platform=linux/$oci"
echo "build-default: Containerfile digest=$cf_sha"

mkdir -p "$out"

tmp=$(mktemp -d)
cleanup() {
    [ -n "${cid:-}" ] && docker rm -f "$cid" >/dev/null 2>&1 || true
    docker rmi -f "$tag" >/dev/null 2>&1 || true
    if [ -n "${tmp:-}" ]; then
        chmod -R u+w "$tmp/rootfs" >/dev/null 2>&1 || true
        rm -rf "$tmp" || true
    fi
}
trap cleanup EXIT

# Deterministic tag derived from the Containerfile digest: re-running with an
# unchanged recipe reuses Docker's build cache instead of re-packing.
docker build \
    --platform "linux/$oci" \
    -f "$containerfile" \
    -t "$tag" \
    packaging/default-image/

cid=$(docker create --platform "linux/$oci" "$tag")
docker export "$cid" -o "$tmp/rootfs.tar"
mkdir -p "$tmp/rootfs"
if [ "$(id -u)" -eq 0 ]; then
    # Root (CI runs under sudo): preserve exact numeric UIDs/GIDs from the
    # container image so /root, /etc/ssh/*, and daemon dirs keep their real
    # ownership instead of mapping against the build host's /etc/passwd.
    tar --numeric-owner -xf "$tmp/rootfs.tar" -C "$tmp/rootfs"
else
    tar -xf "$tmp/rootfs.tar" -C "$tmp/rootfs"
fi
rm -f "$tmp/rootfs.tar"

# find_boot_file <rootfs-dir> <pattern...>: first sorted glob match under
# <rootfs-dir>/boot, skipping directories and pack.go's backup suffixes
# (.old/.bak/.disabled/.save/.pcpwm/.sur) — same preference order as
# internal/builder/pack.go (kernelPatterns then initrdPatterns).
find_boot_file() {
    rootfs=$1
    shift
    for pat in "$@"; do
        for f in "$rootfs"/boot/$pat; do
            [ -f "$f" ] || continue
            base=${f##*/}
            case $base in
            *.old | *.bak | *.disabled | *.save | *.pcpwm | *.sur) continue ;;
            esac
            printf '%s\n' "$f"
            return 0
        done
    done
    return 1
}

kernel=$(find_boot_file "$tmp/rootfs" 'vmlinuz*') || {
    echo "$0: no /boot/vmlinuz* found in the built image" >&2
    exit 1
}
initrd=$(find_boot_file "$tmp/rootfs" 'initrd.img*' 'initramfs*' 'initrd-*' 'initrd*') || {
    echo "$0: no /boot/initrd*/initramfs* found in the built image" >&2
    exit 1
}
cp "$kernel" "$tmp/vmlinuz"
cp "$initrd" "$tmp/initrd.img"
echo "build-default: extracted $kernel → vmlinuz, $initrd → initrd.img"

# Pack with the exact flags and exclusions of internal/builder/pack.go
# (mksquashfs -comp zstd -noappend; exclusions relative to the source dir).
# When invoked as non-root (local dev runs), pass -all-root so files inside
# rootfs.squashfs are owned by 0:0 rather than the developer's UID (which
# would cause OpenSSH StrictModes to reject root login on booted nodes).
squash_extra=""
if [ "$(id -u)" -ne 0 ]; then
    echo "build-default: non-root invocation; packing squashfs with -all-root" >&2
    squash_extra="-all-root"
fi
# shellcheck disable=SC2086
mksquashfs "$tmp/rootfs" "$tmp/rootfs.squashfs" \
    -comp zstd \
    -noappend \
    -no-progress \
    $squash_extra \
    -e boot \
    -e tmp \
    -e var/cache/apt \
    -e var/cache/dnf \
    -e var/cache/yum \
    -e var/cache/pacman/pkg \
    -e var/cache/apk \
    -p "tmp d 1777 0 0"

# Verify all three artifacts before publishing anything into <out-dir>: the
# builder's validateArtifacts gate must never see a partial bundle.
for f in "$tmp/vmlinuz" "$tmp/initrd.img" "$tmp/rootfs.squashfs"; do
    [ -s "$f" ] || {
        echo "$0: artifact missing or empty: $f" >&2
        exit 1
    }
done

# Publish: artifacts first, stamp LAST. A crash between the copies leaves the
# previous stamp (if any) in place, which only ever forces a redundant
# re-seed — never a silent acceptance of mixed content.
cp "$tmp/vmlinuz" "$out/vmlinuz"
cp "$tmp/initrd.img" "$out/initrd.img"
cp "$tmp/rootfs.squashfs" "$out/rootfs.squashfs"
printf '%s\n' "$stamp" >"$out/.source-sha256"

echo "build-default: wrote $out/{vmlinuz,initrd.img,rootfs.squashfs,.source-sha256}"
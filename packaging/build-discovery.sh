#!/bin/sh
# packaging/build-discovery.sh — build one architecture's Discovery OS bundle
# (mixed-arch PXE Track C).
#
# Usage: packaging/build-discovery.sh <arch> <out-dir>
#   <arch>    x86_64 | arm64
#   <out-dir> bundle directory to fill, e.g. bundles/discovery/x86_64
#
# Produces (plus nothing else — no Git SHA, no timestamps, no build metadata
# inside <out-dir>, so Docker layer caching stays warm and the CI cache key
# fully describes the content):
#   <out-dir>/vmlinuz         netboot kernel (linux-lts, same build as the
#                             initramfs — kernel and staged module closure
#                             always match exactly)
#   <out-dir>/initrd.img      Discovery OS initramfs (< 40 MB, enforced twice:
#                             inside the frozen recipe and again here)
#   <out-dir>/.source-sha256  "discovery:<sha256>" digest computed purely from
#                             the recipe inputs (frozen Dockerfile + the four
#                             staged scripts), never from Git state
#
# The build runs the FROZEN discovery/Dockerfile.discovery recipe verbatim
# (single source of truth — this script never edits it, and
# packaging/check-discovery-drift.sh enforces the root Dockerfile's inlined
# copy against it). Only the `builder` stage is targeted: the final `scratch`
# stage carries just /initrd.img, while the builder stage also holds the
# linux-lts kernel (/boot/vmlinuz-lts) that pairs with the staged module
# closure. Kernel and initrd are extracted from the same image, so they can
# never drift apart.
#
# Requirements: docker (a native runner per architecture is assumed — the CI
# matrix builds x86_64 on ubuntu-24.04 and arm64 on ubuntu-24.04-arm, so no
# QEMU emulation is involved) and a POSIX shell.
#
# The .source-sha256 stamp is informational for this bundle (the runtime
# entrypoint copies files, the health check probes them); it exists so a
# human (or a future tool) can tell at a glance which recipe produced the
# bundle.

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

# hash_files prints "<sha256>  <path>" lines for each file, preferring
# coreutils sha256sum and falling back to perl's shasum (macOS dev boxes).
hash_files() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$@"
    else
        shasum -a 256 "$@"
    fi
}

recipe_files="
discovery/Dockerfile.discovery
discovery/init
discovery/scan.sh
discovery/fastfarm-ready.sh
discovery/default.script
"

# Recipe digest: sha256 over the per-file sha256sum output (which includes
# the file names, so content AND layout are covered), hashed once more.
# Deterministic: same recipe bytes → same stamp, independent of Git state,
# clock, or runner.
recipe_digest=$(
    # shellcheck disable=SC2086  # word splitting is intended here
    hash_files $recipe_files | hash_files | cut -d' ' -f1
)
stamp="discovery:$recipe_digest"
tag="fastfarm-discovery-$arch:$recipe_digest"

echo "build-discovery: arch=$arch platform=linux/$oci"
echo "build-discovery: recipe digest=$recipe_digest"

command -v docker >/dev/null 2>&1 || {
    echo "$0: docker not found on PATH" >&2
    exit 1
}

mkdir -p "$out"

# Deterministic tag derived from the recipe digest: re-running with an
# unchanged recipe reuses Docker's build cache instead of re-packing.
docker build \
    --platform "linux/$oci" \
    --target builder \
    -f discovery/Dockerfile.discovery \
    -t "$tag" \
    discovery/

cid=$(docker create --platform "linux/$oci" "$tag")
cleanup() {
    docker rm -f "$cid" >/dev/null 2>&1 || true
    docker rmi -f "$tag" >/dev/null 2>&1 || true
}
trap cleanup EXIT

# Extract both artifacts from the SAME builder image so kernel and initramfs
# always come from one consistent linux-lts install.
docker cp "$cid:/initrd.img" "$out/initrd.img"
docker cp "$cid:/boot/vmlinuz-lts" "$out/vmlinuz"

# Verify: both artifacts present and non-empty, initramfs under the 40 MB
# gate (the frozen recipe enforces this too during the build; re-checking
# here keeps the guarantee even if the gate is ever relaxed upstream).
for f in "$out/vmlinuz" "$out/initrd.img"; do
    [ -s "$f" ] || {
        echo "$0: artifact missing or empty: $f" >&2
        exit 1
    }
done
size=$(wc -c <"$out/initrd.img")
if [ "$size" -ge $((40 * 1024 * 1024)) ]; then
    echo "$0: initrd.img is $size bytes (>= 40 MB gate)" >&2
    exit 1
fi

printf '%s\n' "$stamp" >"$out/.source-sha256"

echo "build-discovery: wrote $out/{vmlinuz,initrd.img,.source-sha256} (initrd $size bytes)"
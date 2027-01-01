# FastFarm runtime image (WORK_PLAN §4, Wave 3 Track 3A).
#
# Stages:
#   1. web     — Vite build of the Web UI (web/dist)
#   2. server  — static Go binary (CGO disabled) with web/dist embedded
#   3. discovery — Discovery OS initramfs, inlining the FROZEN recipe from
#                  discovery/Dockerfile.discovery verbatim (packaging/
#                  check-discovery-drift.sh enforces the match in CI), plus
#                  the netboot kernel from linux-lts
#   4. runtime — alpine + skopeo/buildah/squashfs-tools (image builder),
#                git (gitsync shells out), staged assets, prebuilt dual-arch
#                bundles (bundles/, filled by packaging/build-{discovery,
#                default}.sh in CI), entrypoint
#
# Built multi-arch (linux/amd64, linux/arm64) in CI. Everything that is
# architecture-specific in the base layers (the Go binary's deps are pure
# Go, the Discovery kernel/initramfs from the alpine repos, and the runtime
# tooling) resolves per target platform automatically; the vendored iPXE
# bootloaders cover both architectures. On top of that, the CI `bundles` job
# prebuilds the per-arch Discovery OS and default starter image bundles and
# the COPY bundles/ layer ships BOTH architectures inside every runtime
# image, so any FastFarm host can serve x86_64 and arm64 nodes: the
# entrypoint stages the per-arch Discovery pairs and the Go builder seeds
# default-x86_64 / default-arm64 from the bundles with zero buildah work.
# Trees without populated bundles/ (plain local `docker build .`) keep
# working: Stage 3's inline Discovery build and the builder's
# Containerfile-source fallback cover the single-arch case.
#
# The default starter image source (packaging/default-image/) ships in the
# runtime image and is consumed by the builder at first launch via
# builder.WithDefaultSource (cmd/fastfarm/main.go) — see that Containerfile
# for its runtime contract.

# ---------------------------------------------------------------------------
# Stage 1: Web UI
# ---------------------------------------------------------------------------
FROM mirror.gcr.io/library/node:22-alpine AS web
# Node 22 matches .nvmrc and satisfies vite's engines (>=22.12).
WORKDIR /app/web

# Install dependencies from the lockfile first for layer caching.
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund

COPY web/ ./
# Mock fixture mode is opt-in (web/src/api/client.ts); pin it off so the
# shipped bundle can never default to fake data (.env.production already
# does this for `vite build` — belt and suspenders).
ENV VITE_USE_MOCKS=false
RUN npm run build

# ---------------------------------------------------------------------------
# Stage 2: FastFarm server (static binary, embeds web/dist)
# ---------------------------------------------------------------------------
FROM mirror.gcr.io/library/golang:1.23-alpine AS server
# go.mod declares go 1.23.0 — do not bump without a repo-wide decision.
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ cmd/
COPY internal/ internal/
COPY web/embed.go web/embed.go
# The real UI build replaces the committed web/dist/index.html placeholder;
# web/embed.go's `//go:embed all:dist` picks up everything from here.
COPY --from=web /app/web/dist web/dist

ENV CGO_ENABLED=0
RUN go build -trimpath -o /fastfarm ./cmd/fastfarm

# ---------------------------------------------------------------------------
# Stage 3: Discovery OS (initramfs + kernel)
# ---------------------------------------------------------------------------
# The recipe below is INLINED VERBATIM from discovery/Dockerfile.discovery,
# which is frozen (docs/WORK_PLAN.md §4 Track 1E). The only allowed
# difference is the COPY source prefix (this build's context is the repo
# root, not discovery/). packaging/check-discovery-drift.sh diffs the region
# between the markers against the frozen file on every CI run; if the frozen
# recipe changes, reconcile this stage — never edit the frozen file.
FROM mirror.gcr.io/library/alpine:3.23 AS discovery

# BEGIN frozen discovery recipe
RUN apk add --no-cache cpio gzip linux-lts linux-firmware-none linux-firmware-rtl_nic linux-firmware-tigon

COPY discovery/init discovery/scan.sh discovery/fastfarm-ready.sh discovery/default.script /discovery/

# Scripts live at the initramfs root so init's $(dirname $0) resolves.
# Alpine's busybox is dynamically linked (PT_INTERP
# /lib/ld-musl-<arch>.so.1), so the musl loader must be staged next to it or
# no applet can exec; udhcpc's event script needs the route applet, and the
# ready agent needs mkdir/chmod/touch. The §9.8 time-management code needs
# date (clock telemetry), ntpd (the one-shot upstream NTP step), hwclock
# (the opt-in RTC sync) and timeout (bounding that step). init's best-effort
# driver-loading loop needs modprobe/insmod. The applet list must cover every
# external command used by init, scan.sh, fastfarm-ready.sh and
# default.script.
RUN set -eux; \
    mkdir -p /initramfs/bin /initramfs/lib /initramfs/etc /initramfs/proc \
        /initramfs/sys /initramfs/dev /initramfs/tmp \
        /initramfs/usr/share/udhcpc; \
    cp /bin/busybox /initramfs/bin/busybox; \
    cd /initramfs/bin; \
    for applet in sh mount umount hostname ifconfig ip udhcpc wget sleep sync \
        reboot dirname basename readlink cat grep sed tr awk cut head tail \
        uname mknod modprobe insmod poweroff route mkdir chmod touch rm \
        date hwclock ntpd timeout; do \
        ln -s busybox "$applet"; \
    done; \
    n=0; \
    for loader in /lib/ld-musl-*.so.1; do \
        [ -f "$loader" ] || continue; \
        n=$((n + 1)); \
        cp "$loader" /initramfs/lib/; \
    done; \
    [ "$n" -eq 1 ] || { \
        echo "expected exactly one /lib/ld-musl-*.so.1, found $n" >&2; \
        exit 1; \
    }; \
    : > /initramfs/etc/resolv.conf; \
    cp /discovery/default.script /initramfs/usr/share/udhcpc/default.script; \
    cp /discovery/init /discovery/scan.sh /discovery/fastfarm-ready.sh \
        /initramfs/; \
    chmod +x /initramfs/init /initramfs/scan.sh /initramfs/fastfarm-ready.sh \
        /initramfs/usr/share/udhcpc/default.script; \
    if [ -d /lib/firmware ]; then \
        mkdir -p /initramfs/lib/firmware; \
        cp -R /lib/firmware/. /initramfs/lib/firmware/; \
    fi

# Stage the NIC + NVMe kernel-module closure so the Discovery OS can bring up
# DHCP on hardware whose driver is a module. Required seeds fail the build if
# they are absent from both modules.dep and modules.builtin; extended NIC seeds
# are best effort because igc and atlantic are x86_64-only in Alpine 3.23.
# Alpine 3.23 compresses modules (.ko.gz); decompress staged .ko.gz modules to
# plain .ko and rewrite modules.dep at build time so busybox modprobe loads
# them directly via finit_module without kernel "Invalid ELF header magic"
# fallback spam (the final cpio|gzip -9 initramfs still compresses them).
RUN set -e; \
    kv=""; \
    for d in /lib/modules/*; do \
        [ -d "$d" ] || continue; \
        kv="$(basename "$d")"; \
    done; \
    test -n "$kv"; \
    moddir="/lib/modules/$kv"; \
    test -f "$moddir/modules.dep"; \
    mkdir -p "/initramfs/lib/modules/$kv"; \
    cp "$moddir/modules.builtin" "/initramfs/lib/modules/$kv/modules.builtin" \
        2>/dev/null || true; \
    : > /tmp/ff-mods.lines; \
    for m in af_packet virtio virtio_ring virtio_pci virtio_net virtio_blk e1000e igb \
        r8169 ixgbe mlx5_core nvme; do \
        line="$(grep -E "/$m\.ko(\.(gz|xz|zst))?:" "$moddir/modules.dep" || true)"; \
        if [ -z "$line" ]; then \
            if grep -Eq "/$m\.ko" "$moddir/modules.builtin"; then \
                echo "required module $m is built into the kernel"; \
            else \
                echo "required module $m not in modules.dep or modules.builtin" >&2; \
                exit 1; \
            fi; \
        else \
            printf '%s\n' "$line" >> /tmp/ff-mods.lines; \
        fi; \
    done; \
    for m in igc i40e ice tg3 bnxt_en bnx2x atlantic; do \
        line="$(grep -E "/$m\.ko(\.(gz|xz|zst))?:" "$moddir/modules.dep" || true)"; \
        if [ -n "$line" ]; then \
            printf '%s\n' "$line" >> /tmp/ff-mods.lines; \
        fi; \
    done; \
    while read -r line; do \
        for f in $line; do \
            f="${f%:}"; \
            case "$f" in \
            */*.ko.gz) \
                d="${f%/*}"; \
                out="/initramfs/lib/modules/$kv/${f%.gz}"; \
                mkdir -p "/initramfs/lib/modules/$kv/$d"; \
                [ -f "$out" ] || gzip -dc "$moddir/$f" > "$out"; \
                ;; \
            */*.ko | */*.ko.xz | */*.ko.zst) \
                d="${f%/*}"; \
                mkdir -p "/initramfs/lib/modules/$kv/$d"; \
                cp "$moddir/$f" "/initramfs/lib/modules/$kv/$f"; \
                ;; \
            esac; \
        done; \
    done < /tmp/ff-mods.lines; \
    sed 's/\.ko\.gz/.ko/g' "$moddir/modules.dep" > "/initramfs/lib/modules/$kv/modules.dep"; \
    echo "staged $(find /initramfs/lib/modules -name "*.ko*" | wc -l) module files"

# Sanity: chroot resolves busybox's PT_INTERP (/lib/ld-musl-<arch>.so.1)
# inside the initramfs exactly like the kernel does at boot — if the staged
# loader does not satisfy it, this fails the build instead of shipping a node
# that cannot exec a single applet.
RUN chroot /initramfs /bin/busybox echo INITRAMFS_SANITY_OK

RUN cd /initramfs && find . | cpio -o -H newc 2>/dev/null | gzip -9 > /initrd.img

# Sanity: refuse to ship an oversized initramfs (gate: < 40 MB).
RUN size=$(stat -c %s /initrd.img); \
    echo "initrd.img: $size bytes"; \
    test "$size" -lt $((40 * 1024 * 1024))
# END frozen discovery recipe

# The frozen recipe installs linux-lts (it stages the NIC/NVMe module
# closure into the initramfs from it); this step only extracts the netboot
# kernel that pairs with the staged modules. linux-lts is arch-resolved per
# target platform.
RUN cp /boot/vmlinuz-lts /vmlinuz

# ---------------------------------------------------------------------------
# Stage 3.5: NVIDIA UEFI Unlocker toolchain (assets CLI + BOOTX64.EFI)
# ---------------------------------------------------------------------------
# Compiles physicsdolphin/nv-uefi-unlocker's host-side `assets` extractor for
# the container's native target arch (linux/amd64 or linux/arm64, musl) and
# cross-compiles BOOTX64.EFI (x86_64-unknown-uefi --features tx).
# Constitution §6: ZERO proprietary NVIDIA firmware blobs are downloaded or
# baked into the image — operators trigger on-demand SHA-256-verified staging
# into /data/unlocker/ at runtime (docs/PLANS/nv-uefi-unlocker.md).
FROM mirror.gcr.io/library/rust:1-alpine AS unlocker-builder

ARG FF_NVUU_REPO=https://github.com/physicsdolphin/nv-uefi-unlocker.git
ARG FF_NVUU_REF=v2.3.0-rc7

RUN apk add --no-cache git musl-dev gcc && \
    rustup target add x86_64-unknown-uefi

WORKDIR /src/nvuu
RUN set -eux; \
    git init .; \
    git remote add origin "${FF_NVUU_REPO}"; \
    git fetch --depth 1 origin "${FF_NVUU_REF}"; \
    git checkout --detach FETCH_HEAD; \
    cargo build --release -p assets; \
    cargo build --release -p loader --target x86_64-unknown-uefi --features tx; \
    mkdir -p /out; \
    cp target/release/assets /out/nvuu-assets; \
    cp target/x86_64-unknown-uefi/release/loader.efi /out/BOOTX64.EFI; \
    chmod 755 /out/nvuu-assets; \
    chmod 644 /out/BOOTX64.EFI; \
    printf '%s (%s)\n' "${FF_NVUU_REF}" "$(git rev-parse --short=12 HEAD)" > /out/VERSION

# ---------------------------------------------------------------------------
# Stage 4: runtime
# ---------------------------------------------------------------------------
FROM mirror.gcr.io/library/alpine:3.20

# Runtime tools:
#   skopeo          — OCI registry pulls for the image builder
#   buildah         — Containerfile builds for the image builder (pulls
#                     oci-runtime/slirp4netns/shadow-subids as dependencies)
#   netavark        — buildah's rootful network backend; the buildah apk
#                     does not pull it in, so without it `buildah bud` fails
#                     at the first STEP with `could not find "netavark"`
#   squashfs-tools  — mksquashfs -comp zstd (zstd support is built in)
#   git             — internal/gitsync shells out to the git binary
#   ca-certificates — TLS for registry/API calls
#   tzdata          — IANA zone database; alpine:3.20 ships without it, and
#                     the Time page validates configured timezones with
#                     time.LoadLocation (docs/DESIGN_SPEC.md §9.8), which
#                     reads /usr/share/zoneinfo
#   dnsmasq         — the managed DHCP/DNS engine of the built-in gateway
#                     (Head-Node Mode, docs/DHCP_GATEWAY.md; only spawned
#                     when FF_DHCP_ENABLED=true, which defaults to false)
#   iptables        — FASTFARM_* NAT chains (masquerade + forwarding)
#   iproute2        — `ip addr replace` / `ip link set` for FF_DHCP_CIDR
#                     cluster-NIC assignment
RUN apk add --no-cache \
        ca-certificates \
        buildah \
        dnsmasq \
        git \
        iptables \
        iproute2 \
        netavark \
        skopeo \
        squashfs-tools \
        tzdata

# buildah storage: the FastFarm container's own rootfs is typically
# overlayfs, and nested overlayfs mounts are not permitted, so pin the
# storage driver to vfs (reliable everywhere; slower but correct for the
# MVP). See https://github.com/containers/container-storage (storage.conf).
RUN mkdir -p /etc/containers && \
    printf '%s\n' \
        '[storage]' \
        'driver = "vfs"' \
        'runroot = "/run/containers/storage"' \
        'graphroot = "/var/lib/containers/storage"' \
        > /etc/containers/storage.conf

# buildah networking: FastFarm runs buildah as root, so buildah resolves the
# rootful netavark backend when creating build containers — the lookup fails
# at the first STEP with `could not find "netavark"` if the binary is absent
# (hence the netavark package above; --network=host does NOT suppress the
# lookup, it only means netavark is never used to set up a bridge). Pin
# containers to the host network namespace here;
# internal/builder/buildah.go passes --isolation=chroot --network=host
# explicitly as well (defense in depth), and BUILDAH_ISOLATION below covers
# any other buildah invocation.
RUN printf '%s\n' \
        '[containers]' \
        'netns = "host"' \
        > /etc/containers/containers.conf

# Same rationale: never attempt OCI runtime isolation inside this container.
ENV BUILDAH_ISOLATION=chroot

# Stage 4 COPY order (mixed-arch Track C): most-stable layers first, so
# Docker layer caching stays warm across the commits that change most:
#   bootloaders (vendored, rarely change)
#   → Discovery kernel/initramfs (Stage 3, recipe-driven)
#   → prebuilt dual-arch bundles (change only when discovery/ or
#     packaging/default-image/ change — NOT on Go/UI commits)
#   → default-image Containerfile
#   → server binary + entrypoint (change on every Go/UI commit, so LAST).

# Bootloaders: undionly.kpxe (Legacy BIOS), x86_64-efi/ipxe.efi and
# arm64-efi/ipxe.efi (UEFI per arch). packaging/entrypoint.sh stages them
# into $FF_DATA_DIR/bootloaders/ and selects the legacy ipxe.efi alias by
# host arch (FF_IPXE_ARCH overrides).
COPY packaging/bootloaders/ /opt/fastfarm/bootloaders/

# Supply-chain hygiene: verify the vendored iPXE binaries against the
# checksums recorded in packaging/bootloaders/PROVENANCE.md.
RUN cd /opt/fastfarm/bootloaders && sha256sum -c SHA256SUMS

# Discovery OS kernel + initramfs from the Stage 3 inline frozen-recipe
# build (host arch — the plain `docker build .` fallback for trees without
# populated bundles/). With CI-built bundles present, entrypoint.sh prefers
# the per-arch pairs from the bundles layer below.
COPY --from=discovery /vmlinuz /opt/fastfarm/discovery/vmlinuz
COPY --from=discovery /initrd.img /opt/fastfarm/discovery/initrd.img

# Prebuilt dual-arch bundles (CI: packaging/build-{discovery,default}.sh):
#   bundles/discovery/<arch>/{vmlinuz,initrd.img,.source-sha256}
#   bundles/default/<arch>/{vmlinuz,initrd.img,rootfs.squashfs,.source-sha256}
# entrypoint.sh stages the per-arch Discovery dirs; the Go builder seeds
# default-<arch> from bundles/default/<arch> with zero buildah work. On
# trees where the bundle scripts have not been run, bundles/ holds only
# .keep: the entrypoint falls back to the Stage 3 flat build above and the
# builder falls back to building the default starter image on first launch.
COPY bundles/ /opt/fastfarm/bundles/

# Default starter image source: consumed in place by the image builder
# (builder.WithDefaultSource); the build context for `buildah bud` is this
# directory, so it must stay self-contained (Containerfile + ready agent
# embedded in it).
COPY packaging/default-image/Containerfile /opt/fastfarm/default-image/Containerfile

# NVIDIA UEFI Unlocker toolchain (nvuu-assets CLI + BOOTX64.EFI + VERSION);
# placed before server binary so Go/UI commits reuse this cached layer.
COPY --from=unlocker-builder /out/ /opt/fastfarm/unlocker/

# Server binary + entrypoint LAST: they change on every Go/UI commit, so
# every layer above stays cache-warm for code-only changes.
COPY --from=server /fastfarm /opt/fastfarm/fastfarm
COPY packaging/entrypoint.sh /opt/fastfarm/entrypoint.sh
RUN chmod +x /opt/fastfarm/fastfarm /opt/fastfarm/entrypoint.sh

# TFTP (PXE) and the HTTP API/UI.
EXPOSE 69/udp
EXPOSE 8080/tcp

ENTRYPOINT ["/opt/fastfarm/entrypoint.sh"]
CMD ["/opt/fastfarm/fastfarm"]
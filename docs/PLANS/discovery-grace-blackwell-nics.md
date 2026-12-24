# Plan: Discovery OS & Default Image NIC Expansion (Alpine 3.23 / Linux 6.18 LTS + Grace Blackwell & Datacenter NICs)

> **Status**: ✅ **Merged on `main`** (`2bd3e72`) — Alpine 3.23 (`linux-lts` `6.18.71`), Grace Blackwell & datacenter NIC modules (`mlx5_core`, `r8169`, `i40e`, `ice`, `bnxt_en`, `bnx2x`, `tg3`, plus `x86_64` `igc`/`atlantic`), early-boot `/lib/firmware` staging, and boot-MAC / carrier-first multi-NIC DHCP prioritization complete. Verified across all 7 Heavy E2E CI jobs (`bundles` × 2, `qemu-pxe` × 3, `dhcp-netns`, `ui-playwright`). Live physical DGX Spark / Grace Blackwell hardware smoke gate (§5.3) remains open.
> **Scope**: `discovery/Dockerfile.discovery`, `discovery/init`, `Dockerfile` (Stage 3 only), `packaging/check-discovery-drift.sh`, `packaging/default-image/Containerfile`, `docs/CUSTOM_IMAGES.md`, `docs/website/custom-images.html`, `docs/MIXED_ARCH_PXE.md`.

---

## 1. Goal

Bring FastFarm's Discovery OS and built-in `default-x86_64` / `default-arm64` starter images up to **Alpine 3.23 (Linux 6.18 LTS)** with broad modern bare-metal and HPC NIC coverage—specifically enabling **NVIDIA DGX Spark (GB10)** and the **Grace Blackwell (`arm64`)** product line alongside modern `x86_64` datacenter and workstation NICs:

| Hardware Target | NIC Controller | Driver | Alpine 3.23 `linux-lts` (6.18.71) |
| :--- | :--- | :--- | :--- |
| **DGX Spark (GB10)** management | Realtek **RTL8127** 10GbE RJ45 | `r8169` (mainline ≥ 6.16) + `rtl_nic` fw | `=m` on `arm64` & `x86_64` |
| **DGX Spark / GB200** fabric | NVIDIA **ConnectX-7** (200G / 400G) | `mlx5_core` (`CONFIG_MLX5_CORE_EN=y`) | `=m` on `arm64` & `x86_64` |
| **DGX Station / GB300** fabric | NVIDIA **ConnectX-8 SuperNIC** (400G / 800G) | `mlx5_core` (full enablement ≥ 6.14) | `=m` on `arm64` & `x86_64` |
| **GB200 / GB300 Bianca trays** mgmt/PXE | NVIDIA **BlueField-3 DPU** (200G / 400G) | `mlx5_core` | `=m` on `arm64` & `x86_64` |
| **Datacenter Intel 25/40/100GbE** | Intel 700 / E810 series | `i40e`, `ice` (Safe Mode L2/L3) | `=m` on `arm64` & `x86_64` |
| **Datacenter Broadcom 10/25/100/200GbE** | Broadcom NetXtreme-E / II | `bnxt_en`, `bnx2x`, `tg3` | `=m` on `arm64` & `x86_64` |
| **Workstation / Mini-PC (`x86_64` only)** | Intel I225/I226 2.5GbE, Marvell/Aquantia 10GbE | `igc`, `atlantic` | `=m` on `x86_64` only (best-effort) |

### Explicit Non-Goals & Verified Caveats
- **Do NOT bump `Dockerfile` Stage 4 (FastFarm runtime container)** from `alpine:3.20` in this slice. Keeping Stage 4 untouched isolates this change strictly to node boot artifacts (`vmlinuz`, `initrd.img`, `rootfs.squashfs`) with zero risk to `buildah`, `skopeo`, `netavark`, `dnsmasq`, or `iptables`.
- **Do NOT install `linux-firmware-mellanox` (91.6 MB) or `linux-firmware-intel` (104.2 MB)**:
  - `linux-firmware-mellanox` is Spectrum switch ASIC firmware; ConnectX-4/5/6/7/8 and BlueField-2/3 load firmware from onboard NIC flash and need **0 KB** from `/lib/firmware/mellanox/`.
  - `linux-firmware-intel` bundles Intel Wi-Fi/GPU/audio firmware; `e1000e`/`igb`/`igc`/`ixgbe`/`i40e` require no external firmware, and `ice` operates in Safe Mode for standard Ethernet DHCP/HTTP netboot without `ice.pkg`.
- **DGX Station GB300 Marvell 10GbE RJ45 (`atlantic`) on `arm64`**: Stock Alpine 3.23 `lts.aarch64.config` does **not** enable `CONFIG_AQTION` (it is enabled on `x86_64` only). DGX Station GB300 discovers and netboots over its **ConnectX-8 (`mlx5_core`)** ports on Alpine 3.23; enabling `atlantic` on `arm64` would require a custom kernel or Ubuntu/Debian-based Discovery kernel and is out of scope here.
- **Do NOT alter `discoveryKernelArgs` in `internal/api/boot_handlers.go`**: Existing E2E tests pin the exact kernel-args strings. Multi-NIC prioritization happens cleanly inside the initramfs scripts (`discovery/init` and `default-image` `/init`) using carrier state + `BOOTIF`/`FF_MAC` when present.

---

## 2. Ground-Truth Feasibility Summary (Verified)

All assumptions were verified directly against `alpinelinux/aports` branch `3.23-stable` and `dl-cdn.alpinelinux.org/alpine/v3.23/main/aarch64/APKINDEX.tar.gz`:

| Check | Result | Impact on Design |
| :--- | :--- | :--- |
| ECR base tag | `public.ecr.aws/docker/library/alpine:3.23` published | No Docker Hub rate-limit regressions |
| Kernel version | `linux-lts` **`6.18.71-r0`** | Past Linux 6.16 (RTL8127 in `r8169`) and Linux 6.14 (ConnectX-8 in `mlx5_core`) |
| Module compression | `CONFIG_MODULE_COMPRESS=y` (default `.ko.gz`), BusyBox `CONFIG_MODPROBE=y` + `CONFIG_FEATURE_SEAMLESS_GZ=y` | Existing `.ko.gz` staging + BusyBox `modprobe` work unchanged |
| Firmware compression | Alpine 3.23 `linux-firmware-*` ships `.zst` blobs; kernel has `CONFIG_FW_LOADER_COMPRESS_ZSTD=y` | Kernel natively decompresses staged `/lib/firmware/*.zst` blobs with zero userspace helper |
| Firmware package sizes | `linux-firmware-rtl_nic` (**67.3 KB**), `linux-firmware-tigon` (**6.6 KB**), `linux-firmware-bnx2` (**99.3 KB**), `linux-firmware-bnx2x` (**2.3 MB**) | Tiny; safe to stage directly into initramfs |
| Initramfs size headroom | Current Discovery `initrd.img`: **~1.9 MB** (gate `< 40 MB`); `default` `initrd.img`: **~1.7 MB** (gate `< 20 MB`) | Estimated +4–8 MB compressed → ~6–10 MB total, well inside both gates |
| `arm64` vs `x86_64` config skew | `atlantic` (`CONFIG_AQTION`) and `igc` (`CONFIG_IGC`) exist on `x86_64` only | `default-image/Containerfile` must separate required vs best-effort NIC module seeds so `arm64` builds never fail |
| Drift tripwire | `packaging/check-discovery-drift.sh` L55 hardcodes `alpine:3\.20` | Must update to `alpine:3\.23` and also assert the `FROM` line matches between `Dockerfile` Stage 3 and `Dockerfile.discovery` |
| CI cache invalidation | `.github/workflows/ci.yml` hashes `discovery/Dockerfile.discovery`, `discovery/init`, and `packaging/default-image/**` | Cache automatically invalidates and rebuilds both `x86_64` and `arm64` bundles on native runners |

---

## 3. Key Design Decisions

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| D1 | Base image for Discovery OS & `default-image` | `public.ecr.aws/docker/library/alpine:3.23` (`linux-lts` 6.18.x). Keep `Dockerfile` Stage 4 on `alpine:3.20`. | Gets mainline RTL8127 + ConnectX-7/8 + BlueField-3 on `arm64` and `x86_64` without risking regressions in the server container (`buildah`/`dnsmasq`/`iptables`). |
| D2 | Staged NIC module sets | **Required (both arches)**: `af_packet`, `virtio_ring`, `virtio`, `virtio_pci`, `virtio_net`, `e1000e`, `igb`, `r8169`, `ixgbe`, `mlx5_core` *(plus `loop`, `squashfs`, `overlay` in `default-image`, and `virtio_blk`, `nvme` in Discovery)*. **Best-effort (arch-dependent / extended)**: `igc`, `i40e`, `ice`, `tg3`, `bnxt_en`, `bnx2x`, `atlantic`. | Required core/Grace-Blackwell drivers fail the build loudly if ever dropped by Alpine; `x86_64`-only drivers (`igc`, `atlantic`) stage automatically on `x86_64` without breaking `arm64`. |
| D3 | Initramfs firmware staging | Install `linux-firmware-none linux-firmware-rtl_nic linux-firmware-tigon` in Discovery OS (and keep `bnx2`/`bnx2x` in `default-image`), and copy `/lib/firmware/*` into `/initramfs/lib/firmware/` and `/stage/lib/firmware/`. | Fixes a pre-existing bug where `default-image` installed `rtl_nic`/`tigon`/`bnx2`/`bnx2x` into rootfs but never staged them into the netboot initramfs, and ensures RTL8127/RTL8125 firmware loads during Discovery OS DHCP. |
| D4 | Multi-NIC DHCP ordering (Grace Blackwell 5–9 NICs) | In both `discovery/init` and `default-image` `/init`: bring all non-loopback NICs `up`, wait up to `2s` for link carrier, then try DHCP in priority order: (1) NIC matching `FF_MAC` or `BOOTIF=` if present on `/proc/cmdline`, (2) NICs with `carrier == 1`, (3) remaining NICs as fallback. | Prevents a 90+ second timeout across 6–8 unplugged QSFP/OSFP ports on DGX GB200/GB300 trays or DGX Spark while keeping single-NIC QEMU/virtio boot fast (~1–2s). |
| D5 | Drift script base-image check | Update `packaging/check-discovery-drift.sh` to extract the `FROM ... AS builder` line from `discovery/Dockerfile.discovery` and verify it matches `Dockerfile` Stage 3's `FROM ... AS discovery` image ref, in addition to diffing the `BEGIN`/`END` recipe body. | Eliminates hardcoded `3.20` regex fragility and ensures `Dockerfile` Stage 3 and `discovery/Dockerfile.discovery` can never silently run different Alpine/kernel versions. |

---

## 4. Implementation Plan (Single Focused Branch: `e2e/alpine323-blackwell-nics`)

Pushing an `e2e/*` branch triggers `.github/workflows/e2e-heavy.yml`, which natively builds both `x86_64` and `arm64` Discovery + `default` bundles on native GitHub runners and boots them end-to-end in QEMU (`x86_64-uefi`, `x86_64-bios`, `arm64-uefi`).

### Track A — Discovery OS (`discovery/` + `Dockerfile` Stage 3 + Drift Guard)
- **Owned files**:
  - `discovery/Dockerfile.discovery`
  - `discovery/init`
  - `discovery/agents_test.go` (add unit test for multi-NIC carrier/MAC priority ordering)
  - `Dockerfile` (Stage 3 `FROM` + `BEGIN`/`END` frozen discovery recipe block ONLY — leave Stages 1, 2, and 4 untouched)
  - `packaging/check-discovery-drift.sh`
- **Deliverables**:
  1. Bump `FROM public.ecr.aws/docker/library/alpine:3.23 AS builder` in `discovery/Dockerfile.discovery` (and `AS discovery` in `Dockerfile` Stage 3).
  2. Update `apk add` to `cpio gzip linux-lts linux-firmware-none linux-firmware-rtl_nic linux-firmware-tigon`.
  3. Expand the staged module list in `Dockerfile.discovery` (and Stage 3):
     - Required check (fail build if missing from both `modules.dep` and `modules.builtin`): `af_packet virtio virtio_ring virtio_pci virtio_net virtio_blk e1000e igb r8169 ixgbe mlx5_core nvme`
     - Best-effort extra NICs: `igc i40e ice tg3 bnxt_en bnx2x atlantic`
  4. Copy `/lib/firmware` (if non-empty) into `/initramfs/lib/firmware` so `rtl_nic` (`.fw.zst`) and `tigon` blobs are available to the kernel in Discovery OS.
  5. Update `discovery/init`:
     - Expand the `modprobe` loop to match the staged NIC list (`mlx5_core`, `igc`, `i40e`, `ice`, `bnxt_en`, `bnx2x`, `atlantic`, etc.).
     - Bring all non-loopback NICs `up` first, allow brief carrier settle (e.g. poll up to 2 s until any NIC reports `carrier == 1`), then order DHCP attempts: `FF_MAC`/`BOOTIF` match → `carrier == 1` NICs → remaining NICs. Keep `FF_SKIP_NET=1` fast path untouched.
     - Keep strict POSIX sh (`shellcheck -s sh` clean).
  6. Update `packaging/check-discovery-drift.sh` to match `alpine:3.23` (or generic `^FROM .* AS builder$`) AND compare the builder `FROM` image reference against `Dockerfile` Stage 3's `FROM ... AS discovery`.

### Track B — Default Starter Image (`packaging/default-image/Containerfile`)
- **Owned files**:
  - `packaging/default-image/Containerfile`
- **Deliverables**:
  1. Bump `FROM public.ecr.aws/docker/library/alpine:3.23`.
  2. Keep `linux-firmware-none linux-firmware-rtl_nic linux-firmware-tigon linux-firmware-bnx2 linux-firmware-bnx2x` (already installed for rootfs), and **stage `/lib/firmware` into `/stage/lib/firmware`** before packing `/boot/initramfs-$kv` so early-boot `r8169`/`tg3`/`bnx2x` have firmware during DHCP + squashfs download.
  3. Split module staging loop into:
     - **Required seeds** (fatal if absent from `modules.dep` and `modules.builtin`): `af_packet loop squashfs overlay virtio_ring virtio virtio_pci virtio_net e1000e igb r8169 ixgbe mlx5_core`
     - **Best-effort seeds** (skip if absent on arch): `igc i40e ice tg3 bnxt_en bnx2x atlantic`
  4. Update embedded `/stage/init`:
     - Expand `modprobe` loop to load the new NIC drivers (`igb`, `mlx5_core`, `igc`, `i40e`, `ice`, `tg3`, `bnxt_en`, `bnx2x`, `atlantic`).
     - Apply the same carrier-first / `FF_MAC`-first ordering (bring all NICs up, settle up to 2 s, try `FF_MAC`/`BOOTIF` match → `carrier == 1` → remaining NICs) so `default-arm64` doesn't waste 90 s timing out on unplugged QSFP ports before fetching `rootfs.squashfs`.
     - Preserve the single-quote-free `printf` embedding rule!
  5. Keep `/boot/initramfs-$kv` size check (`< 20 MB`) and confirm actual built size in CI logs for both `x86_64` and `arm64`.

### Track C — Docs Sync
- **Owned files**:
  - `docs/CUSTOM_IMAGES.md` (L63 Alpine 3.20 → 3.23; L72 mention `mlx5_core`, `i40e`, `ice`, `bnxt_en`, `atlantic`, `igc` + `/lib/firmware` staging)
  - `docs/website/custom-images.html` (L191 Alpine 3.20 → 3.23)
  - `docs/MIXED_ARCH_PXE.md` (note Grace Blackwell / DGX Spark `arm64` NIC support: `r8169` RTL8127 + `mlx5_core` ConnectX-7/8/BlueField-3, and note `atlantic` is `x86_64`-only in Alpine `linux-lts`)

---

## 5. Verification Gates

1. **Fast local / `ci.yml` checks**:
   - `sh packaging/check-discovery-drift.sh` — **PASS**
   - `shellcheck -s sh discovery/init discovery/scan.sh discovery/fastfarm-ready.sh` — **PASS**
   - `go test -race -count=1 ./discovery/... ./internal/builder/... ./internal/pxe/... ./cmd/... ./test/e2e/...` — **PASS**
2. **Heavy CI (`e2e-heavy.yml` on branch `e2e/alpine323-blackwell-nics`)**:
   - `bundles` (`x86_64` on `ubuntu-24.04` AND `arm64` on `ubuntu-24.04-arm`):
     - Confirm both Discovery `initrd.img` (< 40 MB) and `default` `initrd.img` (< 20 MB) build cleanly and log staged module counts & final sizes.
     - Confirm `mlx5_core.ko.gz` and `r8169.ko.gz` and `/lib/firmware/rtl_nic/` are present in both arch initramfses.
   - `qemu-pxe` (`x86_64-uefi`, `x86_64-bios`, `arm64-uefi`): all 3 real-VM PXE → Discovery → `default-<arch>` → SSH boots **PASS** on Linux 6.18.
   - `dhcp-netns` and `ui-playwright`: **PASS**.
3. **Post-merge real-hardware smoke gate (DGX Spark / Grace Blackwell)**:
   - PXE-boot a DGX Spark (over 10GbE RTL8127 RJ45 or ConnectX-7 QSFP) or GB200/GB300 node → verify `ipxe-arm64.efi` → Discovery OS acquires DHCP without timing out on unplugged ports → checks in with `#arm64`, `#nvidia`, `#infiniband` (when ConnectX/BlueField present) → boots `default-arm64` → turns **Online** with working `ssh root@<ip>`.

---

## 6. Risks & Mitigations

| Risk | Mitigation |
| :--- | :--- |
| `default-image` `initrd.img` exceeds 20 MB gate after adding `mlx5_core` + `bnx2x` firmware | Measure exact size in `bundles` CI job; `bnx2x` firmware (2.3 MB) is the largest piece and can be kept rootfs-only if needed, though expected total is ~6–10 MB (well below 20 MB). |
| `mlx5_core` / `ice` / `bnxt_en` kernel module dependencies missed in initramfs | `modules.dep` lines carry full transitive closures; verify `modprobe` succeeds cleanly inside CI build/test and confirm zero missing symbols in QEMU `serial.log` `dmesg`. |
| Alpine 3.23 `openssh-server` 10.2 config difference in `default-image/Containerfile` | `qemu-pxe` in `e2e-heavy.yml` verifies real `ssh root@<ip>` login on both `x86_64` and `arm64` VMs before merge! |
| Multi-NIC carrier settle slows down single-NIC VMs or breaks `discovery/agents_test.go` | Poll carrier in short steps (e.g. up to 2 s, exiting immediately once any NIC has `carrier == 1`), and guard with `FF_SKIP_NET=1` in tests. |
| DGX Spark warm-reboot RTL8127 quirk | Document in troubleshooting if observed on real hardware; Linux 6.18 includes upstream post-6.16 `r8169` RTL8127 stability fixes. |

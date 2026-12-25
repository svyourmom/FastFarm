# FastFarm

[![CI](https://github.com/svyourmom/FastFarm/actions/workflows/ci.yml/badge.svg)](https://github.com/svyourmom/FastFarm/actions/workflows/ci.yml)
[![Container Image](https://img.shields.io/badge/ghcr.io-svyourmom%2Ffastfarm-blue?logo=docker)](https://github.com/svyourmom/FastFarm/pkgs/container/fastfarm)
[![Example Images](https://img.shields.io/badge/images-svyourmom%2Ffastfarm--images-brightgreen?logo=github)](https://github.com/svyourmom/fastfarm-images)

**FastFarm** is a standalone, single-container bare-metal cluster manager and PXE boot server built for homelabs, small offices, and compact research environments (from 1 node to a few racks).

Deploy one container via Docker Compose (`network_mode: host`), PXE-boot your machines, and go from bare metal to SSH-ready compute or a GPU-accelerated Kubernetes cluster in minutes—with zero-friction defaults and no login required.

> **🚀 Status — Alpha / Active Hardware Testing (`x86_64` + `arm64`)**
> Multi-arch container images publish to `ghcr.io/svyourmom/fastfarm:latest`. Verified live on `x86_64` UEFI hardware: PXE → Discovery OS → built-in `default-x86_64` image → SSH key injection (`Online` + `ssh root@<ip>`), inline Web UI `Containerfile` builds, and Git-synced custom images (`alpine-compute`, **Ubuntu 24.04 LTS + `systemd`**, and framebuffer `doom` from [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images)).
>
> Mixed-arch PXE (`x86_64` UEFI, `x86_64` Legacy BIOS, and `arm64` UEFI), opt-in 2-NIC Head-Node DHCP/NAT Mode, one-shot in-band OS reboot, and Web UI flows are verified end-to-end in automated QEMU / Linux-`netns` / Playwright CI ([e2e-heavy.yml](.github/workflows/e2e-heavy.yml)). Time Management (`/time`), Kubernetes clustering with NVIDIA CUDA & AMD ROCm GPU operators, the Companion Plugin System, on-demand serialized image builds, portable Inventory YAML export/import, and Alpine 3.23 Discovery/Default NIC support (ConnectX-7/8, BlueField-3, Realtek RTL8127, Intel/Broadcom) are merged on `main`; remaining physical-hardware smoke gates are tracked in [docs/WORK_PLAN.md](docs/WORK_PLAN.md).

---

## Key Capabilities

- **Zero-Friction PXE & Hardware Discovery** — Embedded TFTP (`UDP/69`, RFC 2347 OACK) + dynamic HTTP iPXE server boots unknown machines into a lightweight in-RAM Discovery OS that scans CPU, RAM, GPUs, NICs, and disks, then auto-tags nodes (`#nvidia`, `#amd`, `#infiniband`, `#nvme`, `#x86_64`, `#arm64`, `#mem-64g+`).
- **Mixed-Arch PXE (`x86_64` + `arm64`)** — Serve both architectures from a single FastFarm host via CI-prebuilt dual-arch Discovery & `default` bundles and arch-aware iPXE chainloading.
- **Custom OCI & Git-Synced OS Images (On-Demand Builds)** — Build bootable SquashFS netboot images from OCI references, inline Web UI `Containerfile`s, or declarative Git repositories (`image.yaml` + `Containerfile`). Git sync registers recipes lazily as `pending` without building everything up front; pinning, selecting, or assigning an image queues its build one at a time through a serialized FIFO queue while PXE clients wait and retry every 30 s. Existing `ready` images never auto-rebuild until you click **Rebuild**. Ready-to-sync examples live in [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images).
- **Portable Inventory YAML Export / Import (`/inventory`)** — Back up and restore hostnames, manual tags, image-name pins, disabled state, and BMC configuration as deterministic, MAC-sorted YAML (passwords omitted by default). Pre-seed an entire rack before first PXE boot; unknown image names stay as `pending:` pins until the image is created or Git-synced.
- **Turnkey Kubernetes + GPU Operators (`/clustering`)** — Bootstrap single-node or multi-node k3s clusters with automatic join tokens, kubeconfig download, per-node image overrides, and one-click **NVIDIA CUDA** & **AMD ROCm** GPU Operator add-ons.
- **Opt-In 2-NIC Head-Node Mode (`FF_DHCP_ENABLED=true`)** — Keep your existing router DHCP by default, or attach a dedicated isolated cluster switch and let FastFarm run managed `dnsmasq` DHCPv4/Option-93/DNS + scoped IPv4 NAT with five fail-closed rogue-DHCP guardrails.
- **In-Band OS Reboot (Zero SSH / No BMC Required)** — Re-image or restart any **Online** node directly from **Node Inventory** via **Reboot OS** (with **Cancel** before delivery). FastFarm delivers a one-shot `reboot_requested: true` flag on the node's next 30 s `fastfarm-ready` heartbeat (`systemctl reboot` on systemd images, `reboot -f` on Alpine images) and consumes it atomically to prevent reboot loops—kept visually separate from out-of-band BMC/IPMI plugin actions.
- **Companion Plugin System** — Extend FastFarm with decoupled, stateless companion containers (such as [svyourmom/farmhand](https://github.com/svyourmom/farmhand) for Redfish/IPMI power & virtual-media control) via push registration, action proxying, lifecycle hooks, and authoritative node BMC fields — with zero UI footprint when no plugins are running.
- **Time Management & Live Logs (`/time`, `/logs`)** — Monitor per-node clock skew with non-destructive stateless NTP (plus opt-in BIOS/UEFI RTC sync) and tail live TFTP, HTTP, and `buildah` logs directly in the Web UI.

---

## How It Works

1. Point your router's DHCP PXE options (`66` / `67` / `93`) at your FastFarm host IP — or enable opt-in **Head-Node Mode** on a dedicated second NIC.
2. Boot any unknown bare-metal node over PXE (or pre-seed your rack ahead of time via **Import YAML**) — FastFarm serves **Discovery OS** in RAM to scan its hardware.
3. FastFarm registers the node, derives hardware `#tags`, and scores eligible images (or honors a manual node pin, queueing an on-demand build if the target image is still `pending`).
4. The node reboots into its assigned image (starting with the built-in `default-x86_64` / `default-arm64` image) and reports back **Online** with its live IP and copyable `ssh root@<ip>` command. When you pin or assign a new image later, click **Reboot OS** in **Node Inventory** to soft-reboot any **Online** node straight into it within ≤30 s—no SSH or BMC required.

---

## Quickstart

```bash
docker compose up -d
docker compose logs -f fastfarm
```

1. Open `http://<host-ip>:8080` in your browser.
2. Check the **PXE** page for health and your copy-ready router Option `66`/`67`/`93` settings (or `dnsmasq` / ISC DHCP snippets).
3. Paste an SSH public key in the top bar (or set `FF_SSH_PUBKEY` in `docker-compose.yml`).
4. PXE-boot your first node and watch it come online on the **Nodes** dashboard and **Logs** page.

*(Note: `docker-compose.yml` sets `privileged: true` so the bundled `buildah` image builder can assemble rootfs images inside the container.)*

---

## Documentation

| Guide | What It Covers |
| :--- | :--- |
| [docs/GETTING_STARTED.md](docs/GETTING_STARTED.md) | Step-by-step first-boot workflow & full Docker Compose `FF_*` config table |
| [docs/CUSTOM_IMAGES.md](docs/CUSTOM_IMAGES.md) | Authoring, building, and Git-syncing custom OCI/`Containerfile` netboot images |
| [docs/MIXED_ARCH_PXE.md](docs/MIXED_ARCH_PXE.md) | Serving `x86_64` and `arm64` nodes from a single host + Option 93 DHCP snippets |
| [docs/DHCP_GATEWAY.md](docs/DHCP_GATEWAY.md) | Opt-in 2-NIC Head-Node Mode (built-in DHCP, DNS, NAT & safety guardrails) |
| [docs/KUBERNETES.md](docs/KUBERNETES.md) | Bootstrapping k3s clusters with NVIDIA CUDA & AMD ROCm GPU Operators |
| [docs/PLUGINS.md](docs/PLUGINS.md) | Companion plugin architecture, wire contract, lifecycle hooks & authoritative BMC fields |
| [docs/UI_LAYOUT.md](docs/UI_LAYOUT.md) | Embedded Web UI views, status tokens, and API/SSE bindings |
| [docs/DESIGN_SPEC.md](docs/DESIGN_SPEC.md) | System architecture, API, SQLite schema, and roadmap |
| [docs/WORK_PLAN.md](docs/WORK_PLAN.md) | Milestone status, live-hardware smoke gates, and execution queue |

A plain-language static companion website lives in [docs/website/](docs/website/index.html). Ready-to-sync example images (`alpine-compute`, `ubuntu-24.04` LTS + `systemd`, `doom`, `k8s-x86_64`, `k8s-nvidia-x86_64`, `k8s-rocm-x86_64`) are published in [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images).

---

## Architecture

FastFarm is a **Modular Monolith (Ports & Adapters)** in Go with an in-process event bus and an embedded React/TypeScript Web UI:

- `cmd/fastfarm/` — Entrypoint, configuration, startup seeding/migrations, and dependency wiring
- `internal/core/` — Node lifecycle state machine, hardware tagger, deterministic tag-scoring engine
- `internal/pxe/` — Embedded TFTP (`UDP/69`, RFC 2347 OACK), arch-aware `autoexec.ipxe` + iPXE renderer, PXE health diagnostics
- `internal/dhcp/` — Opt-in Head-Node Mode: rogue-DHCP probe, fail-closed guardrails, managed `dnsmasq`, and scoped IPv4 NAT
- `internal/builder/` — `ImageBuilder` interface, serialized FIFO on-demand build queue, OCI/`Containerfile`-to-SquashFS pipeline, and prebuilt bundle seeding
- `internal/gitsync/` — Lazy Git repository sync for declarative `image.yaml` + `Containerfile` definitions
- `internal/k8saddons/` — Kubernetes GPU operator catalog and k3s `HelmChart` CRD rendering
- `internal/ntp/` — Cluster time source of truth, clock skew tracking, and RTC sync settings
- `internal/plugins/` — Companion plugin registry, capability action proxy, and async lifecycle hook dispatcher
- `internal/events/` — In-process pub/sub bus feeding the Live PXE Activity Feed (SSE)
- `internal/logring/` — Bounded in-memory server log ring backing `GET /api/v1/logs` and the Logs view
- `internal/store/` — SQLite (WAL) persistence and migrations
- `internal/api/` — Management REST API, Inventory YAML export/import, plugin proxy, node boot/checkin/ready/cluster endpoints, and embedded Web UI server
- `discovery/` — Reproducible Discovery OS `initramfs` and k3s join/reconcile agent
- `packaging/` — Container entrypoint, built-in `default` starter image `Containerfile`, and CI bundle scripts
- `web/` — Embedded single-page Web UI (Nodes, Images, Inventory, PXE, Clustering, Logs, Time)

---

## Roadmap (Next Up & v2+)

- **Live Hardware Verification Gates**: Close out remaining physical-hardware checks for Legacy BIOS (`undionly.kpxe`) and `arm64` UEFI (already verified in QEMU CI), Time Management, K8s GPU operators, 2-NIC Head-Node Mode, and the [svyourmom/farmhand](https://github.com/svyourmom/farmhand) companion plugin.
- **Kubernetes Lifecycle & Scale (Slices C & D)**: Cordon/drain, cluster upgrades via re-provision, HA multi-control-plane, `arm64` k3s image, InfiniBand/RDMA network operator, and a generic Helm add-on catalog.
- **Image Import/Export & Auto-Netboot Injection**: QCOW2/raw disk ingest, portable `.tar.zst` bundles, automatic initramfs/agent injection for standard distro `Containerfile`s, and filtered log export/shipping.
- **Custom Discovery Probes**: Drop-in `/data/probes/` scripts executed during Discovery OS boot for custom hardware/environment tags.
- **Router Setup Helpers**: Interactive vendor setup guides and optional API integrations (UniFi, pfSense/OPNsense, MikroTik) for DHCP Options `66`/`67`/`93`.

---

## Contributing

Contributions are welcome—both Go/Web UI code and community image recipes. See [CONTRIBUTING.md](CONTRIBUTING.md).

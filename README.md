<div align="center">

# FastFarm

**Bare-metal to SSH-ready compute or GPU Kubernetes in minutes — from a single container.**

[![CI](https://github.com/svyourmom/FastFarm/actions/workflows/ci.yml/badge.svg)](https://github.com/svyourmom/FastFarm/actions/workflows/ci.yml)
[![Heavy E2E](https://github.com/svyourmom/FastFarm/actions/workflows/e2e-heavy.yml/badge.svg)](https://github.com/svyourmom/FastFarm/actions/workflows/e2e-heavy.yml)
[![Container Image](https://img.shields.io/badge/ghcr.io-svyourmom%2Ffastfarm-0284c7?logo=docker&logoColor=white)](https://github.com/svyourmom/FastFarm/pkgs/container/fastfarm)
[![Architectures](https://img.shields.io/badge/arch-x86__64%20%7C%20arm64-334155)](#)
[![Example Images](https://img.shields.io/badge/images-svyourmom%2Ffastfarm--images-16a34a?logo=github&logoColor=white)](https://github.com/svyourmom/fastfarm-images)

[Quickstart](#quickstart) · [How It Works](#how-it-works) · [Capabilities](#capabilities) · [Image Catalog](#ready-to-sync-images) · [Docs](#documentation) · [Status](#project-status)

</div>

---

**FastFarm** is a standalone, single-container bare-metal cluster manager and diskless PXE boot server designed for homelabs, testbeds, and compact research environments (from a single machine to a few racks).

Drop one container onto your network via Docker Compose (`network_mode: host`), PXE-boot your machines, and watch FastFarm discover hardware, auto-tag GPUs and NICs, build SquashFS OS images on demand, and bootstrap multi-node k3s clusters — with zero-friction defaults and no login required.

---

## Quickstart

```bash
git clone https://github.com/svyourmom/FastFarm.git
cd FastFarm
docker compose up -d
docker compose logs -f fastfarm
```

1. **Open the Web UI** at `http://<host-ip>:8080`.
2. **Configure PXE** using the **PXE Boot** page — copy your router's DHCP Options `66` / `67` / `93` (or turn on opt-in **2-NIC Head-Node Mode** for built-in DHCP/DNS/NAT).
3. **Add your SSH public key** in the top bar (or set `FF_SSH_PUBKEY` in `docker-compose.yml`).
4. **PXE-boot a node** — it discovers hardware, boots into the built-in `default` OS, and appears **Online** with a copyable `ssh root@<ip>` command.

<details>
<summary><strong>Minimal <code>docker-compose.yml</code> (standalone vs. 2-NIC Head-Node Mode)</strong></summary>

```yaml
services:
  fastfarm:
    image: ghcr.io/svyourmom/fastfarm:latest
    container_name: fastfarm
    network_mode: host
    restart: unless-stopped
    privileged: true          # Required for bundled buildah image builds
    environment:
      FF_HTTP_PORT: 8080
      FF_SSH_PUBKEY: "ssh-ed25519 AAAA... you@host"
      # Optional: turn on managed DHCP + DNS + NAT on a dedicated 2nd NIC
      # FF_DHCP_ENABLED: "true"
      # FF_DHCP_INTERFACE: "enp2s0"
      # FF_DHCP_CIDR: "10.77.0.1/24"
    volumes:
      - ./data:/data
```

See [docs/GETTING_STARTED.md](docs/GETTING_STARTED.md) for the full `FF_*` environment reference and [docs/DHCP_GATEWAY.md](docs/DHCP_GATEWAY.md) for Head-Node Mode safety guardrails.

</details>

---

## How It Works

```mermaid
flowchart LR
    A["Bare-Metal / VM PXE Boot"] --> B["Discovery OS (RAM)"]
    B --> C["Hardware Scan & Auto-Tags"]
    C --> D{"Pin or Tag Match"}
    D -->|"Builds on demand"| E["SquashFS Netboot OS"]
    E --> F["Online Node (SSH · Time · k3s)"]
    F -->|"1-click Reboot OS"| A
```

1. **Boot & Discover** — Unknown machines boot into an in-RAM Alpine 3.23 **Discovery OS** that scans CPU, RAM, GPUs, NICs, and disks, then assigns hardware tags (`#nvidia`, `#amd`, `#infiniband`, `#nvme`, `#x86_64`, `#arm64`, `#mem-64g+`).
2. **Match & Build on Demand** — FastFarm selects the best matching OS image (or honors a manual node pin or pre-seeded YAML import). If a Git-synced recipe is still `pending`, FastFarm queues its build automatically while the PXE client waits and retries cleanly.
3. **Boot, Manage & Re-Image** — Nodes boot into RAM over HTTP, pull your SSH key, sync their clock, and flip **Online**. Re-assigning an image or creating a k3s cluster takes a single click — use **Reboot OS** to soft-reboot any online node straight into its new image within ≤30 s.

---

## Capabilities

| Area | What You Get |
| :--- | :--- |
| **Mixed-Arch PXE (`x86_64` + `arm64`)** | Embedded TFTP (`UDP/69`, RFC 2347 OACK) + dynamic HTTP iPXE server with arch-aware chainloading, CI-prebuilt dual-arch Discovery & `default` bundles, and modern NIC drivers (ConnectX-7/8, BlueField-3, Realtek RTL8127, Intel/Broadcom). |
| **Declarative Images & On-Demand Builds** | Build diskless SquashFS images from OCI references, inline Web UI `Containerfile`s, or Git repositories (`image.yaml` + `Containerfile`). Git sync registers recipes lazily; builds run one at a time in a FIFO queue and ready images never auto-rebuild unexpectedly. |
| **Turnkey Kubernetes + GPU Operators** | Bootstrap single-node or multi-node k3s clusters on `/clustering` with server-generated join tokens, live `k8s_node`/`k8s_ready` heartbeats, automatic kubeconfig download, per-node image overrides, and one-click **NVIDIA CUDA** & **AMD ROCm** GPU Operator add-ons. |
| **Zero-SSH Fleet Operations** | Soft-reboot any **Online** node via **Reboot OS** (one-shot heartbeat flag, cancellable before delivery, visually distinct from BMC/IPMI). Back up or pre-seed entire racks with deterministic **Inventory YAML** export/import. |
| **Time Sync & Live Diagnostics** | Monitor per-node clock skew on `/time` with automatic HTTP relay sync (`server_time_ms`), BusyBox/NTP fallback, opt-in hardware RTC persistence (`#rtc-sync`), inline skew remediation, and live TFTP / HTTP / `buildah` log streaming on `/logs`. |
| **Opt-In 2-NIC Head-Node Mode** | Keep your existing router DHCP by default, or attach a dedicated cluster switch with `FF_DHCP_ENABLED=true` for managed `dnsmasq` DHCPv4 / Option 93 / DNS + scoped IPv4 NAT protected by five fail-closed rogue-DHCP guardrails. |
| **Companion Plugin System** | Pair decoupled, stateless companion containers (such as [svyourmom/farmhand](https://github.com/svyourmom/farmhand) for Redfish/IPMI out-of-band power & virtual media) via push registration, action proxying, lifecycle hooks, and authoritative node BMC fields — with zero UI clutter when unused. |

---

## Ready-to-Sync Images

Connect [`https://github.com/svyourmom/fastfarm-images`](https://github.com/svyourmom/fastfarm-images) on the **Images** page to register ready-to-build netboot recipes alongside the built-in `default-x86_64` / `default-arm64` starter images:

| Recipe | Arch | Tag | Highlights |
| :--- | :--- | :--- | :--- |
| `default` *(built-in)* | `x86_64`, `arm64` | *(fallback)* | Alpine 3.23 starter image with SSH key injection, clock sync, and `fastfarm-ready` |
| `alpine-compute` | `x86_64`, `arm64` | `#compute` | Lightweight compute image with `python3`, `htop`, `iperf3`, and SSH |
| `ubuntu-24.04` | `x86_64`, `arm64` | `#ubuntu` | Full Ubuntu 24.04 LTS with real `systemd` PID 1 and `systemd-networkd` |
| `k8s` | `x86_64` | `#k8s` | Pinned k3s + `k8s-agent` + GPU add-on reconciler (control plane or CPU workers) |
| `k8s-nvidia` | `x86_64` | `#k8s`, `#nvidia` | Ubuntu 24.04 + k3s + prebuilt NVIDIA 580 open drivers & container toolkit (zero runtime DKMS) |
| `k8s-rocm` | `x86_64` | `#k8s`, `#amd` | Ubuntu 24.04 + k3s + in-kernel `amdgpu`/KFD + trimmed AMD firmware |
| `doom` | `x86_64` | `#doom` | Framebuffer `fbDOOM` + Freedoom Phase 1 directly on `/dev/fb0` |

---

## Documentation

| Guide | Covers |
| :--- | :--- |
| [docs/GETTING_STARTED.md](docs/GETTING_STARTED.md) | First-boot walkthrough, clock-skew troubleshooting & full `FF_*` config table |
| [docs/CUSTOM_IMAGES.md](docs/CUSTOM_IMAGES.md) | Authoring, building, and Git-syncing custom OCI/`Containerfile` netboot images |
| [docs/KUBERNETES.md](docs/KUBERNETES.md) | Bootstrapping k3s clusters with NVIDIA CUDA & AMD ROCm GPU Operators |
| [docs/MIXED_ARCH_PXE.md](docs/MIXED_ARCH_PXE.md) | Serving `x86_64` and `arm64` from one host + Option 93 DHCP snippets |
| [docs/DHCP_GATEWAY.md](docs/DHCP_GATEWAY.md) | Opt-in 2-NIC Head-Node Mode (DHCP, DNS, NAT & rogue-server guardrails) |
| [docs/PLUGINS.md](docs/PLUGINS.md) | Companion plugin contract, lifecycle hooks & authoritative BMC fields |
| [docs/UI_LAYOUT.md](docs/UI_LAYOUT.md) | Web UI views, status tokens, and API/SSE bindings |
| [docs/DESIGN_SPEC.md](docs/DESIGN_SPEC.md) | Architecture, REST API, SQLite schema, and roadmap |
| [docs/WORK_PLAN.md](docs/WORK_PLAN.md) | Milestone history, live-hardware smoke gates, and active queue |

A plain-language static companion website is also included under [docs/website/](docs/website/index.html).

---

## Architecture

FastFarm is a **Modular Monolith (Ports & Adapters)** written in Go with SQLite (WAL), an in-process SSE event bus, and an embedded React + TypeScript + Tailwind Web UI — compiled into a single binary and packaged with `buildah`, `skopeo`, `mksquashfs`, `dnsmasq`, and dual-arch iPXE/Discovery artifacts.

<details>
<summary><strong>Repository layout</strong></summary>

- `cmd/fastfarm/` — Entrypoint, configuration, startup seeding/migrations, and dependency wiring
- `internal/core/` — Node lifecycle state machine, hardware tagger, deterministic tag-scoring engine
- `internal/pxe/` — Embedded TFTP (`UDP/69`), arch-aware `autoexec.ipxe` + iPXE renderer, PXE health diagnostics
- `internal/dhcp/` — Opt-in Head-Node Mode: rogue-DHCP probe, guardrails, managed `dnsmasq`, scoped IPv4 NAT
- `internal/builder/` — `ImageBuilder` port, serialized FIFO on-demand build queue, OCI/`Containerfile`-to-SquashFS packer
- `internal/gitsync/` — Lazy Git repository sync for declarative `image.yaml` + `Containerfile` recipes
- `internal/k8saddons/` — Kubernetes GPU operator catalog and k3s `HelmChart` CRD renderer
- `internal/ntp/` — Cluster time source of truth, clock skew tracking, and boot-time time config
- `internal/plugins/` — Companion plugin registry, capability action proxy, and async lifecycle hook dispatcher
- `internal/events/` — In-process pub/sub bus feeding the Live PXE Activity Feed (SSE)
- `internal/logring/` — Bounded in-memory server log ring backing `/logs`
- `internal/store/` — SQLite (WAL) persistence and migrations
- `internal/api/` — Management REST API, Inventory YAML export/import, boot/checkin/ready/cluster endpoints, embedded SPA
- `discovery/` — Reproducible Discovery OS `initramfs`, `fastfarm-ready`, and `k8s-agent` scripts
- `packaging/` — Container entrypoint, built-in `default` starter image, and CI bundle scripts
- `web/` — Embedded React/TypeScript Web UI (Dashboard, Images, Inventory, PXE Boot, Clustering, Logs, Time)

</details>

---

## Project Status

FastFarm is in **active alpha** with multi-arch container images (`x86_64` + `arm64`) published to `ghcr.io/svyourmom/fastfarm:latest`.

- **Verified live (`x86_64` UEFI hardware & VMs):** End-to-end PXE → Discovery OS → `default-x86_64` → SSH key injection, inline & Git-synced custom images (`alpine-compute`, Ubuntu 24.04 LTS + `systemd`, `doom`), one-shot in-band **Reboot OS**, **Time Management** (HTTP relay + NTP), and a **4-node k3s cluster** (`k8s-x86_64`) with live `k8s_node`/`k8s_ready` telemetry and off-node `kubectl` via downloaded kubeconfig.
- **Verified in automated Heavy E2E CI ([`e2e-heavy.yml`](.github/workflows/e2e-heavy.yml)):** `x86_64` UEFI, `x86_64` Legacy BIOS, and `arm64` UEFI QEMU PXE boots (including sticky `/tmp` & SSH checks), Linux `netns` Head-Node DHCP/NAT/rogue-DHCP guardrails, and the Playwright Web UI smoke suite.
- **Remaining physical-hardware smoke gates:** Legacy BIOS (`undionly.kpxe`), physical `arm64` UEFI, 2-NIC Head-Node Mode on bare metal, NVIDIA/AMD GPU Operator add-on installs on PCIe GPU nodes, and the [svyourmom/farmhand](https://github.com/svyourmom/farmhand) plugin — tracked in [docs/WORK_PLAN.md](docs/WORK_PLAN.md).

---

## Roadmap

- **Physical Hardware Smoke Gates** — Close out remaining bare-metal checks for GPU Operators (`k8s-nvidia`, `k8s-rocm`), `arm64` UEFI, Legacy BIOS, 2-NIC Head-Node Mode, and `farmhand`.
- **Kubernetes Lifecycle & Scale** — Cordon/drain, cluster upgrades via re-provision, HA multi-control-plane, `arm64` k3s image, InfiniBand/RDMA network operator, and a generic Helm add-on catalog.
- **Image Portability & Auto-Netboot** — QCOW2/raw disk ingest, portable `.tar.zst` bundles, automatic initramfs/agent injection for standard distro `Containerfile`s, and filtered log export/shipping.
- **Custom Discovery Probes & Router Helpers** — Drop-in `/data/probes/` scripts for custom hardware tags and interactive vendor router guides/integrations (UniFi, pfSense/OPNsense, MikroTik).

---

## Contributing

Contributions are welcome — both Go/Web UI improvements and community image recipes. See [CONTRIBUTING.md](CONTRIBUTING.md).

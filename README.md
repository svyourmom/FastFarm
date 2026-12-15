# FastFarm

[![CI](https://github.com/svyourmom/FastFarm/actions/workflows/ci.yml/badge.svg)](https://github.com/svyourmom/FastFarm/actions/workflows/ci.yml)

> **🚀 Alpha / Early Testing — End-to-End Netboot & Custom Git Images Verified (`x86_64` UEFI)**
> All MVP waves (0–3 + real-boot hardening, live Logs page, and end-to-end custom images) are merged on `main`, and CI publishes multi-arch container images to `ghcr.io/svyourmom/fastfarm:latest`. Verified live on `x86_64` UEFI infrastructure: PXE → Discovery OS → built-in `default` image → SSH key injection (`Online` + `ssh root@<ip>`), inline Web UI `Containerfile` builds, and declarative Git-synced custom images (`alpine-compute`, full **Ubuntu 24.04 LTS + `systemd`**, and direct-framebuffer `doom` from [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images)).
>
> **Current scope & caveats**: PXE booting is currently **same-architecture only** (`x86_64` host boots `x86_64` nodes; `arm64` host boots `arm64` nodes — mixed-arch PXE is the next priority). Legacy BIOS (`undionly.kpxe`) and `arm64` bare-metal netboot are implemented and unit/E2E-tested, pending live-hardware verification. Follow [docs/WORK_PLAN.md](docs/WORK_PLAN.md) for current milestone status and the post-MVP queue.

**FastFarm** is a standalone, containerized HPC cluster manager and PXE boot server distributed as a single container image via Docker Compose (`network_mode: host`).

Built for homelabs, small offices, and compact research environments (from 1 node to a few racks), FastFarm turns bare-metal hardware into a functional compute cluster as rapidly and effortlessly as possible—with zero-friction defaults and no login required out of the box.

## How It Works

1. Point your router's DHCP PXE options (`66` / `67`) at your FastFarm host IP.
2. Boot any unknown bare-metal node over PXE—FastFarm serves a lightweight **Discovery OS** that scans CPU, RAM, PCI/GPUs, NICs, and disks.
3. FastFarm registers the node, derives hardware `#tags` (e.g., `#nvidia`, `#amd`, `#infiniband`, `#nvme`), and selects the best matching boot image.
4. The node reboots into the **default starter image** (or a matching custom `#tag` OCI image) and reports back as **Online** with its live IP and SSH access in the Web UI.

## Quickstart

```bash
docker compose up -d
docker compose logs -f fastfarm
```

Open `http://<host-ip>:8080` in your browser, check the **PXE** page for health and your router's Option `66`/`67` values, watch the **Logs** page on first launch while the built-in `default` image builds (~1–2 min), and PXE-boot your first node.

*(Note: `docker-compose.yml` sets `privileged: true` so the bundled `buildah` image builder can assemble rootfs images inside the container.)*

See [docs/GETTING_STARTED.md](docs/GETTING_STARTED.md) for the step-by-step first-boot workflow, [docs/CUSTOM_IMAGES.md](docs/CUSTOM_IMAGES.md) for authoring and booting custom images, and [docs/DESIGN_SPEC.md](docs/DESIGN_SPEC.md) for the architecture, API, data model, and roadmap. Ready-to-sync example images (`alpine-compute`, `ubuntu-24.04` LTS + `systemd`, and `doom`) are available in [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images).

## Documentation-Driven Development

`docs/GETTING_STARTED.md` (first-boot workflow) and `docs/CUSTOM_IMAGES.md` (custom image rules) are the normative contracts for FastFarm. Code, defaults, API responses, Web UI states, and community image recipes are built to conform to them.

## Architecture

FastFarm follows a **Modular Monolith (Ports & Adapters)** architecture with an internal event bus:

- `cmd/fastfarm/` — Entrypoint, configuration, and dependency wiring
- `internal/core/` — Node lifecycle state machine, hardware tagger, deterministic tag-scoring engine
- `internal/events/` — In-process pub/sub bus feeding the Live PXE Activity Feed (SSE)
- `internal/logring/` — Bounded in-memory server log ring backing `GET /api/v1/logs` and the Logs view
- `internal/pxe/` — Embedded TFTP (`UDP/69`, RFC 2347 OACK), `autoexec.ipxe` + dynamic iPXE renderer, PXE health diagnostics
- `internal/builder/` — `ImageBuilder` interface + OCI/Containerfile-to-SquashFS pipeline + built-in `default` starter image prep
- `internal/gitsync/` — Git repository sync for declarative `image.yaml` + `Containerfile` definitions
- `internal/store/` — SQLite (WAL) persistence and migrations
- `internal/api/` — Management REST API, node boot/checkin/ready endpoints, and embedded Web UI server
- `discovery/` — Reproducible Discovery OS `initramfs` build
- `packaging/` — Container entrypoint, built-in `default` starter image `Containerfile`, and Discovery recipe drift check
- `web/` — Embedded single-page Web UI (Node Status, Image Management, Node Inventory, PXE Management, Clustering WIP, Logs)
- `examples/images/` — Community OCI image recipes (`image.yaml` + `Containerfile`)

## Roadmap Highlights (Next Up & v2+)

- **Mixed-Arch PXE (Priority 1 — Next Up)**: Boot both `x86_64` and `arm64` target nodes from either an `amd64` or `arm64` FastFarm host using multi-arch prebuilt Discovery/default bundles and architecture-aware iPXE chainloading.
- **Kubernetes (K8s) Clustering**: Boot bare-metal nodes directly into a Day-1 ready K8s cluster for benchmarking and Helm installs, with turnkey **NVIDIA GPU Operator** and **AMD ROCm GPU Operator** options.
- **Dual-Network & Router Helpers**: Separate management and provisioning networks, optional built-in DHCP/ProxyDHCP, and guided/automated router DHCP Option `66`/`67` setup.
- **Image Import & Export**: QCOW2/raw disk image ingest and portable `.tar.zst` bundles.
- **Node `warning` Diagnostics Mode**: Flag any node in Node Inventory to force a dedicated diagnostics OS on next boot.
- **Cross-Image Key Broker & Multi-User Auth**: Stateless secret/key delivery across images and optional RBAC/OIDC.
- **Time Management & Clock Sync**: Dedicated **Time** page surfacing the cluster's time source of truth and per-node clock skew, leaving node clocks/configs untouched by default with an opt-in menu control to sync BIOS/UEFI RTCs ahead of Kubernetes clustering.

## Contributing

Contributions are welcome—both Go/Web UI code and community image recipes in `examples/images/`. See [CONTRIBUTING.md](CONTRIBUTING.md).

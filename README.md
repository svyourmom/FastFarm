# FastFarm

[![CI](https://github.com/svyourmom/FastFarm/actions/workflows/ci.yml/badge.svg)](https://github.com/svyourmom/FastFarm/actions/workflows/ci.yml)

> **🚧 Work in Progress — Not Ready for Testing**
> FastFarm is under active implementation: the Wave 1 foundation is merged (domain engine, SQLite store, event bus, PXE/TFTP services, Discovery OS scripts, embedded Web UI) and CI is green — but the API wiring and container packaging (Wave 2C / Wave 3) are still in progress, so there is no runnable server yet and the published container image referenced below has not been built. Do not attempt to test or deploy it. Follow [docs/WORK_PLAN.md](docs/WORK_PLAN.md) for the execution plan and current status.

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

Open `http://<host-ip>:8080` in your browser, check the **PXE** page for health and your router's Option `66`/`67` values, and PXE-boot your first node.

See [docs/GETTING_STARTED.md](docs/GETTING_STARTED.md) for the full step-by-step workflow and [docs/DESIGN_SPEC.md](docs/DESIGN_SPEC.md) for the architecture, API, data model, and roadmap.

## Documentation-Driven Development

`docs/GETTING_STARTED.md` is the normative user-workflow contract for FastFarm. Code, defaults, API responses, and Web UI states are built to conform to it.

## Architecture

FastFarm follows a **Modular Monolith (Ports & Adapters)** architecture with an internal event bus:

- `cmd/fastfarm/` — Entrypoint, configuration, and dependency wiring
- `internal/core/` — Node lifecycle state machine, hardware tagger, deterministic tag-scoring engine
- `internal/events/` — In-process pub/sub bus feeding the Live PXE Activity Feed (SSE)
- `internal/pxe/` — Embedded TFTP (`UDP/69`), iPXE script renderer, PXE health diagnostics
- `internal/builder/` — `ImageBuilder` interface + MVP OCI-to-SquashFS pipeline
- `internal/gitsync/` — Git repository sync for declarative `image.yaml` + `Containerfile` definitions
- `internal/store/` — SQLite (WAL) persistence and migrations
- `internal/api/` — Management REST API and embedded Web UI server
- `discovery/` — Reproducible Discovery OS `initramfs` build
- `web/` — Embedded single-page Web UI (Node Status, Image Management, Node Inventory, PXE Management, Clustering)
- `examples/images/` — Community OCI image recipes (`image.yaml` + `Containerfile`)

## Roadmap Highlights (v2+)

- **Kubernetes (K8s) Clustering**: Boot bare-metal nodes directly into a Day-1 ready K8s cluster for benchmarking and Helm installs, with turnkey **NVIDIA GPU Operator** and **AMD ROCm GPU Operator** options.
- **Dual-Network & Router Helpers**: Separate management and provisioning networks, optional built-in DHCP/ProxyDHCP, and guided/automated router DHCP Option `66`/`67` setup.
- **Image Import & Export**: QCOW2/raw disk image ingest and portable `.tar.zst` bundles.
- **Node `warning` Diagnostics Mode**: Flag any node in Node Inventory to force a dedicated diagnostics OS on next boot.
- **Cross-Image Key Broker & Multi-User Auth**: Stateless secret/key delivery across images and optional RBAC/OIDC.
- **Time Management & Clock Sync**: Dedicated **Time** page surfacing the cluster's time source of truth and per-node clock skew, leaving node clocks/configs untouched by default with an opt-in menu control to sync BIOS/UEFI RTCs ahead of Kubernetes clustering.

## Contributing

Contributions are welcome—both Go/Web UI code and community image recipes in `examples/images/`. See [CONTRIBUTING.md](CONTRIBUTING.md).

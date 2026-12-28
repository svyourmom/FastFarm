# FastFarm — Design Specification

## 0. Mission

FastFarm exists to turn bare-metal hardware into a functional compute cluster as rapidly and effortlessly as possible. Designed for homelabs, small offices, and compact research environments, it scales pragmatically from a single node to a few racks without the operational overhead of enterprise provisioning suites.

### Guiding Principles
- **Speed to First Compute**: Prioritize zero-friction defaults so operators can bring up a working environment in minutes rather than days.
- **Iterate from Real Results**: Deliver solid baseline compute performance immediately, enabling operators to run workloads, identify bottlenecks, and refine images and tuning on subsequent iterations.
- **Day-1 Workload & Accelerator Readiness**: Native Kubernetes clustering has landed (Slice A) with turnkey **NVIDIA GPU Operator** / **AMD ROCm GPU Operator** day-1 add-ons matched to discovered `#nvidia` / `#amd` hardware (Slice B); remaining roadmap work is a generic Helm marketplace and the InfiniBand/RDMA network operator.

> **Documentation-Driven Development**: [GETTING_STARTED.md](./GETTING_STARTED.md) is the normative user-workflow contract for first-boot MVP bring-up, and [CUSTOM_IMAGES.md](./CUSTOM_IMAGES.md) is the normative contract for authoring, building, and booting custom OS images. All code, defaults, API responses, Web UI states, and community image recipes must conform to both contracts.

---

## 1. Overview

**FastFarm** is a standalone, containerized HPC cluster manager and PXE boot server distributed as a single standard container image deployed via Docker Compose (`network_mode: host`).

It automates bare-metal node onboarding and stateless OS provisioning with a **zero-friction, works-out-of-the-box** default setup:
1. The user's existing router/DHCP server points PXE clients (Options `66`/`67`) at the FastFarm container.
2. An unknown node PXE-boots into a lightweight **Discovery OS** served by FastFarm.
3. The Discovery OS collects basic hardware inventory and posts it to FastFarm.
4. FastFarm registers the node, derives hardware tags (e.g., `#nvidia`), selects the best matching boot image, and transitions the node into that image.
5. Once booted, the target OS calls back with its live IP and active image so the operator immediately sees the node turn **Green (`Online`)** in the Web UI.

### Scope

| Area | MVP (v1) | Future (v2+) |
| :--- | :--- | :--- |
| **Deployment & Networking** | Single container via `docker compose` (`network_mode: host`); works on an existing LAN with router DHCP or in opt-in 2-NIC **Head-Node Mode** (`FF_DHCP_ENABLED=true`: managed `dnsmasq` DHCPv4/Option-93/DNS + scoped IPv4 NAT, [DHCP_GATEWAY.md](./DHCP_GATEWAY.md)) | Interactive router DHCP/PXE setup helpers & vendor API integrations |
| **PXE / Boot** | Embedded TFTP (`UDP/69`, RFC 2347 OACK) + `autoexec.ipxe` chainload + HTTP iPXE server (`TCP/8080`) + live PXE activity feed; **mixed-arch PXE (`x86_64` + `arm64` from any host)** | Router auto-config integrations, Secure Boot / HTTPS boot |
| **Discovery** | Bundled minimal Linux initramfs gathering core hardware basics | Pluggable custom metric probes & benchmarks |
| **Images** | Auto-prepared default image + Web UI & Git-defined OCI (`Containerfile` / registry) → `squashfs` pipeline | Automatic netboot initramfs/agent injection, image import/export (QCOW2, offline `.tar.zst` bundles) & registry caching |
| **Scheduling** | Web UI-managed tag-weighted image selection + manual node pinning | Policy rules, cluster pools, quota limits |
| **Web UI** | Embedded Web UI (Node Status, Image Management, Node Inventory, PXE Management, Clustering, Logs, Time) with **no login/auth** (intentional for homelab/isolated LANs) | Log Export / external log shipping (NDJSON/CSV, syslog/webhook) |
| **Clustering** | Working **Clustering** page (Slice A + B): k3s clusters — control-plane/worker roles, server-computed status, join tokens with rotation, kubeconfig upload/download, plus **NVIDIA CUDA & AMD ROCm GPU operator** add-ons with per-node image overrides ([KUBERNETES.md](./KUBERNETES.md)) | High-availability multi-CP clusters, `arm64` k3s, Talos/kubeadm images, InfiniBand/RDMA operator, generic Helm catalog |
| **Node Health** | `discovering` / `booting` / `online` / `offline` / `disabled` states; delete node to force re-discovery | Hardware health probes via custom discovery metrics (§9.4) |
| **Secrets** | Optional default SSH public key injected via Web UI or `FF_SSH_PUBKEY`; per-cluster `K3S_TOKEN` with rotation | *(Out of scope for homelab/fast-boot design)* |
| **Time & Clocks** | Dedicated **Time** page (`/time`): cluster time source of truth, per-node clock skew, stateless NTP config, opt-in (off by default) hardware RTC sync, and clock-skew warnings during cluster assignment | Automated NTP daemon relay |
| **Plugins** | Stateless companion plugin registry, action proxy, async lifecycle hooks, and authoritative node BMC fields ([PLUGINS.md](./PLUGINS.md)); zero UI footprint when unregistered | Optional BMC password encryption at rest (`FF_SECRET_KEY`), optional plugin bearer auth, and Discovery OS IPMI/SMBIOS BMC auto-probing |

---

## 2. System Architecture

FastFarm runs as a single container bundling the control plane, TFTP + HTTP iPXE boot services, OCI-to-netboot builder, image store, embedded Web UI, and embedded database. By default FastFarm assumes the user's existing LAN router/DHCP server points PXE clients (`next-server` / Option 66 and `bootfile` / Option 67) at the FastFarm host IP; for an isolated 2-NIC cluster switch, opt-in **Head-Node Mode** (`FF_DHCP_ENABLED=true`, [DHCP_GATEWAY.md](./DHCP_GATEWAY.md)) runs a managed `dnsmasq` DHCPv4/Option-93/DNS + scoped IPv4 NAT gateway inside the container.

```mermaid
flowchart LR
    Router["Existing LAN Router (DHCP Opt 66/67)"]
    Node["Bare-Metal Node (PXE / iPXE)"]
    Git["Git Repo (image.yaml + Containerfile)"]
    Reg["OCI Registry (Optional)"]
    subgraph Container["FastFarm Container (network_mode: host)"]
        TFTP["Embedded TFTP (UDP 69)"]
        HTTP["HTTP Server (iPXE, Images, API, Web UI)"]
        Engine["Selection Engine (Tag Matcher)"]
        Builder["Git Sync & OCI-to-SquashFS Builder"]
        DB["SQLite (WAL)"]
        Store["Image & Asset Volume (/data/images)"]
    end

    Node <-->|"1. DHCP Lease + Next-Server"| Router
    Node <-->|"2. Fetch iPXE (TFTP)"| TFTP
    Node <-->|"3. Fetch Boot Script & OS (HTTP)"| HTTP
    Node -->|"4. POST checkin & ready"| HTTP
    Git -->|"Poll / Webhook"| Builder
    Reg -->|"Pull OCI Image"| Builder
    Builder --> DB
    Builder --> Store
    HTTP <--> Engine
    Engine <--> DB
    HTTP <--> Store
```

### Internal Components
- **Embedded TFTP Server (`UDP/69`)**: Auto-detects the host's primary LAN interface/IP (unless overridden via `FF_BIND_INTERFACE`) and serves `undionly.kpxe` (BIOS), `ipxe-x86_64.efi` / `ipxe-arm64.efi` (per-arch UEFI), `ipxe.efi` (host-arch UEFI alias), and the generated arch-aware `autoexec.ipxe` chainload script (which breaks the DHCP Option 67 boot loop and chains immediately to HTTP `/boot/${net0/mac:hexraw}.ipxe?arch=${arch}`). Supports RFC 2347/2348/2349 `OACK` (`blksize`, `tsize`, `timeout`) for UEFI PXE clients.
- **HTTP Boot, API & Web UI Server (`TCP/8080`)**: Serves dynamic `/boot/{mac}.ipxe` scripts, per-arch Discovery OS bundles (`vmlinuz` + `initrd`), boot images, the management REST API, a live PXE/boot activity stream, companion plugin registry/proxy routes, and an embedded Web UI (no auth required out of the box).
- **Git Sync & Serialized OCI-to-SquashFS Builder**: Lazily syncs declarative image definitions (`image.yaml` + `Containerfile`) from Git as `pending` or pulls OCI images from registries, builds queued images one at a time in FIFO order, extracts `/boot/vmlinuz` and `initrd`, and packs the rootfs into a read-only `squashfs` image under `/data/images`.
- **Selection Engine**: Evaluates node state, manual pins, and derived hardware tags against image tag definitions to choose the boot target.
- **Embedded State Store**: SQLite (WAL mode) mounted on a persistent host volume (`/data/db/fastfarm.db`).

---

## 3. Node Boot & Discovery Lifecycle

```mermaid
sequenceDiagram
    participant N as Bare-Metal Node
    participant R as LAN Router (DHCP)
    participant FF as FastFarm

    N->>R: DHCP Request (PXE)
    R-->>N: IP + Option 66 (FastFarm IP) + Option 67 (ipxe.efi / undionly.kpxe)
    N->>FF: TFTP Fetch iPXE -> HTTP GET /boot/{mac}.ipxe
    alt Node is Unknown
        FF-->>N: Boot Discovery OS (state -> discovering)
        N->>N: Collect hardware basics (CPU, RAM, PCI/GPU, NICs, Disks)
        N->>FF: POST /api/v1/checkin (JSON hardware report)
        FF->>FF: Register node, extract #tags, select image
        FF-->>N: 200 OK (assigned image metadata)
        N->>N: Reboot (or kexec) into assigned image
    else Node is Known
        FF-->>N: iPXE script for assigned/selected image (state -> booting)
        N->>FF: Fetch kernel + initrd + squashfs rootfs over HTTP
        N->>N: Boot workload OS in RAM
        N->>FF: POST /api/v1/nodes/{mac}/ready (IP + booted image -> state: online)
    end
```

### Discovery OS (MVP)
- Bundled directly inside the FastFarm container and staged to `/data/discovery/` on startup.
- Minimal RAM-resident Linux (`vmlinuz` + BusyBox/Alpine `initramfs`, target < 40 MB).
- Runs a single idempotent inventory script at boot using standard Linux interfaces (`/proc/cpuinfo`, `/proc/meminfo`, `/sys/class/net`, `/sys/bus/pci/devices`, `/sys/block`, DMI/SMBIOS).
- **MVP Metrics Collected**:
  - `mac_addresses` (primary boot MAC + all NICs with link speeds)
  - `system_uuid`, `manufacturer`, `product_name`
  - `arch` (`x86_64`, `arm64`)
  - `cpu_model`, `cpu_cores`, `cpu_threads`
  - `memory_mib`
  - `pci_devices` (vendor ID, device ID, class, human-readable summary — e.g., NVIDIA/AMD GPUs, Mellanox/InfiniBand NICs)
  - `block_devices` (name, size, transport: NVMe/SATA/SAS)
- Posts JSON to `http://<fastfarm-host>:<port>/api/v1/checkin`, waits for `200 OK`, and reboots (with exponential backoff retry if unreachable). If the `200 OK` reply carries no image assignment (e.g. the built-in `default` image is still building on first launch), it polls checkin with a capped backoff (`FF_NO_IMAGE_WAIT`, default 300 s) instead of reboot-looping, then drops to a debug shell if still unassigned.

### Boot Confirmation & Heartbeat (MVP)
- The default starter image (and FastFarm's standard initramfs/boot hook for custom images) runs a lightweight `fastfarm-ready` agent after networking comes up.
- It calls `POST /api/v1/nodes/{mac}/ready` with its live IPv4 address and booted image name, then sends a lightweight heartbeat every 30 seconds.
- FastFarm marks the node **Green (`online`)** upon receipt and transitions it to **Gray (`offline`)** if heartbeats are missed for > 90 seconds.

---

## 4. Image Management & Tag-Based Selection

> **Normative Contract**: All rules for custom image boot artifacts, netboot initramfs behavior (`rootfs=<url>`), `fastfarm-ready` callbacks, `image.yaml` schema, and Git/UI authoring are defined authoritatively in [CUSTOM_IMAGES.md](./CUSTOM_IMAGES.md).

### Default Starter Image
FastFarm automatically prepares a lightweight default Linux netboot image — **one per supported architecture** (`default-x86_64` and `default-arm64`; minimal Alpine live rootfs with custom netboot initramfs, SSH enabled, and `fastfarm-ready` callback baked in) — on first launch and registers each in SQLite (`source = 'builtin'`, `is_default = 1`, `arch` per row) so it participates cleanly in deterministic selection for that architecture's nodes, `/api/v1/images`, and `/api/v1/selection/preview` while remaining protected from deletion. Each row is seeded from the prebuilt per-arch bundle (`FF_BUNDLES_DIR`, default `/opt/fastfarm/bundles`) when a complete one exists; otherwise the host-arch default is built natively (buildah) from the bundled `Containerfile`. A `.source-sha256` stamp (`file:<sha256(Containerfile)>`) ensures container upgrades that change the bundled `Containerfile` automatically rebuild `/data/images/default-<arch>/`. On upgrade from a pre-mixed-arch release the legacy `default` row is migrated onto `default-<legacy.Arch>`: operator-editable settings are copied only when the successor is newly created, nodes pinned to or last booted from the legacy row are re-pointed, the legacy row is deleted, and `/data/images/default/` is left on disk for instant rollback. If an SSH public key is configured (via Web UI or `FF_SSH_PUBKEY`), `fastfarm-ready` fetches `/boot/ssh_pubkey` at boot so operators can SSH in immediately.

### Web UI & Git-Backed Management
Image management and tag-based selection are user-managed from the **Web UI**, with **Git repository sync** so custom image definitions and tags can live as version-controlled code:
- **Web UI**: Create/edit/delete images, paste or point to OCI references / `Containerfile`s, manage `#tags` and `required_tags`, adjust `priority` weights, toggle `enabled`/`is_default`, pin specific nodes, monitor build logs, trigger Git syncs, and preview live tag-match scoring against all discovered nodes before rebooting anything.
- **Git-Backed Definitions**: Users connect one or more Git repositories (polling or webhook sync). Each image lives in a directory containing a declarative `image.yaml` alongside an optional `Containerfile` (or an external `oci_ref` in `image.yaml`). Sync clones/fetches and registers recipes as `pending` without eagerly building every example. Git-synced images appear in the Web UI with their commit SHA and build status, while still allowing UI-managed local images and node pins. A newer commit does not rebuild an already-ready image; the operator explicitly clicks **Build / Rebuild**.

Example Git repository layout:
```text
fastfarm-images/
├── gpu-cuda/
│   ├── image.yaml        # name, #nvidia tag, priority, kernel_args
│   └── Containerfile     # installs kernel, initramfs tools, NVIDIA drivers, workload stack
└── cpu-compute/
    ├── image.yaml        # can reference a pre-built oci_ref instead of a local Containerfile
    └── Containerfile
```

Example `image.yaml`:
```yaml
name: gpu-cuda-ubuntu24
arch: x86_64
priority: 20
source:
  containerfile: ./Containerfile # or oci_ref: ghcr.io/svyourmom/hpc-cuda:24.04
tags:
  - "#nvidia"
  - "#cuda"
required_tags:
  - "#nvidia"
kernel_args: "console=ttyS0 quiet"
```

### OCI-to-SquashFS Build Pipeline (MVP)
Manual builds and demand-driven builds for pinned nodes, clusters, check-ins, and PXE requests share one strictly single-worker FIFO queue (`concurrency = 1`). Git sync only registers recipes lazily; it never eagerly builds them or rebuilds an existing ready image. A busy request is marked `build_queued` while waiting, and an idle manual request is claimed synchronously. For every custom image (defined via Web UI or Git, conforming to [CUSTOM_IMAGES.md](./CUSTOM_IMAGES.md)):
1. **Acquire Rootfs**:
   - If `oci_ref` is specified → pull the OCI image layers for the target `arch` via `skopeo` (with `--dest-decompress` so gzip and zstd layers both unpack cleanly).
   - If `Containerfile` is specified → build locally via `buildah` (`--isolation=chroot --network=host --platform linux/<arch>`). Inline UI Containerfiles are staged outside `/data/images/<id>/` (under `/data/sources/<id>/Containerfile`) so atomic artifact swaps never overwrite them.
2. **Extract Boot Artifacts**:
   - Locate `/boot/vmlinuz*` and `/boot/initrd*` (or `initramfs*`) inside the exported rootfs and copy them verbatim to `/data/images/<id>/vmlinuz` and `/data/images/<id>/initrd.img`.
   - In v1, custom images are responsible for shipping a netboot-capable initramfs and `fastfarm-ready` callback conforming to [CUSTOM_IMAGES.md §3](./CUSTOM_IMAGES.md#3-image-runtime-contracts-required-for-every-custom-image). *(Automatic FastFarm initramfs/agent injection for stock distro Containerfiles is deferred to v2+.)*
3. **Pack Rootfs**:
   - Generate `/data/images/<id>/rootfs.squashfs` using `mksquashfs` (zstd compression), excluding `/boot`, `/tmp`, and package caches.
4. **Atomic Swap**:
   - Write to a staging directory and atomically swap into place so booting nodes never see partial builds; record build status, digest, and logs in SQLite.

### Custom Image Properties
- `name`, `version`, and `source` (`ui` | `git` | `builtin`, plus `git_repo_url` / `git_path` / `git_commit`)
- `oci_ref` or `containerfile_path`, plus `build_status` (`pending` | `building` | `ready` | `failed`) and `oci_digest`
- `kernel_path`, `initrd_path`, `rootfs_path` (under `/data/images/<id>/`), and optional `kernel_args`
- `tags`: List of tags such as `#nvidia`, `#amd`, `#infiniband`, `#arm64`, `#highmem`
- `required_tags` (optional): Tags a node **must** have to be eligible (prevents booting a GPU-specific image on a CPU-only node)
- `priority` (integer, default `0`): Tie-breaker weight
- `enabled` (boolean)

### Auto-Tag Extraction (from First-Boot Report)
FastFarm maps raw hardware attributes into normalized lowercase `#tags` stored on the node (users can also add/remove manual node tags in the Web UI):
- PCI vendor `0x10de` → `#nvidia` (plus optional model family tags like `#nvidia-h100`, `#nvidia-v100`)
- PCI vendor `0x1002` (display/accel class) → `#amd`
- PCI class `0x0207` or Mellanox/ConnectX HCA → `#infiniband`
- Architecture → `#x86_64` or `#arm64`
- Memory thresholds → e.g., `#mem-64g+`, `#mem-256g+`
- NVMe presence → `#nvme`

### Selection Algorithm (Deterministic)
When `/boot/{mac}.ipxe` is requested for a registered node:
1. **State Override**:
   - If `status == disabled` → exit iPXE (`#!ipxe\nexit`) to fall through to local disk.
2. **Desired Image & Manual Pin**:
   - Select the desired enabled image by architecture, required tags, manual pin, and scoring across `pending`, `building`, and `ready` states. An enabled pending pin is selectable and triggers an on-demand build; a building pin is awaited.
   - A ready desired image serves its existing artifacts directly. A pending desired image is queued and a building desired image is awaited; iPXE serves a build-wait script that retries the same boot URL every **30 seconds**.
   - Failed or foreign-architecture-unbuildable desired images fall back to ready images rather than retrying forever. Ready Git images with upstream changes continue serving their current artifacts until an explicit rebuild.
3. **Tag Scoring**:
   - For the ready fallback, filter images where `enabled == 1`, `build_status == ready`, `arch` matches, and all `required_tags` are present on the node. Desired pending/building images are handled by the demand/wait rules above.
   - Compute score for each candidate image:
     $$\text{score} = (\text{matched\_tags} \times 10) + \text{priority}$$
   - Exclude images with `matched_tags == 0` unless the image is marked `is_default`.
4. **Tie-Breaking**:
   - Highest `score` → highest `matched_tags` → highest `priority` → most recently updated → fallback to `is_default` image.

---

## 5. Web Interface (MVP)

FastFarm ships an embedded, single-page Web UI served directly on `FF_HTTP_PORT`. See [UI_LAYOUT.md](./UI_LAYOUT.md) for detailed page wireframes, status tokens, component hierarchy, API/SSE bindings, and the `web/` file layout.

- **Zero-Friction Default**: **No login or authentication**—`docker compose up` auto-detects the LAN interface/IP, prepares the default image, and immediately exposes a working UI on the LAN (intentional for homelab and isolated cluster networks).
- **System Health & Preflight Bar**: Always-visible top strip summarizing TFTP/HTTP readiness, detected interface/IP, Discovery OS & Default Image status, and optional one-paste default SSH public key (linking into the **PXE Management** page for full details).
- **Core Views**:
  1. **Node Status Dashboard**: Live overview of all cluster nodes showing hostname/MAC, explicit lifecycle badge (`Discovering` / `Booting` / `Online` / `Offline` / `Disabled`), live IP address with copyable `ssh root@<ip>` command, derived `#tags`, active image, and a **Live PXE Activity Feed** streaming boot transitions in real time.
  2. **Image Management**: Create, edit, enable/disable, and delete custom images; configure OCI refs or lazily synced Git repositories (`image.yaml` + `Containerfile`); edit `#tags`, `required_tags`, priority, and default image; trigger queued builds and view build logs; see `queued` and `update available` states; run the live tag-selection preview against discovered nodes.
  3. **Node Inventory**: Inspect full hardware reports per node (CPU, RAM, PCI/GPU devices, NICs, block devices), edit manual tags or pin an image, export/import portable YAML configuration, and **Delete Node** to clear its record and force a fresh Discovery OS auto-re-explore on next boot.
  4. **PXE Management**: Detailed PXE service health panel showing TFTP (`UDP/69`) and HTTP (`TCP/8080`) listener status, detected interface/IP, staged bootloaders (`undionly.kpxe`, `ipxe-x86_64.efi`, `ipxe-arm64.efi`), Discovery OS & Default Image readiness, live TFTP/iPXE request counters & recent errors, a copy-ready **Router DHCP Settings** card (Options `66`, `67`, `93`), and the optional **Head-Node Mode** gateway panel when `FF_DHCP_ENABLED=true`. *(v2 Roadmap: interactive router DHCP/PXE setup guides and vendor API integrations.)*
  5. **Clustering**: Dedicated top-level page for **Kubernetes (k3s) cluster bootstrapping** (Slices A + B): create clusters, assign nodes to `control-plane`/`worker` roles (bulk `#k8s` add), enable NVIDIA CUDA / AMD ROCm GPU Operator add-ons, watch server-computed formation status, download the CP-uploaded kubeconfig, and rotate join tokens. Live `k8s_node`/`k8s_ready` heartbeats distinguish Kubernetes readiness from OS-online status: the control plane must be OS-online, Kubernetes-ready, and have a non-empty kubeconfig, while workers count only when OS-online and Kubernetes-ready — see [KUBERNETES.md](./KUBERNETES.md) and [UI_LAYOUT.md §4.5](./UI_LAYOUT.md).
  6. **Logs (`/logs`)**: Live server-log tail backed by a bounded in-memory log ring (`GET /api/v1/logs`), surfacing TFTP `RRQ`/`OACK`, HTTP boot/checkin/ready events, image-build lifecycle and optional live `buildah`/`skopeo`/`mksquashfs` output, cluster/node agent logs, Git sync, DHCP, plugins, and API errors, with pause/resume, source chips, substring filter, and copy/download controls.
  7. **Time (`/time`)**: Cluster time source of truth, per-node clock skew telemetry, stateless NTP config, and opt-in (off by default) hardware RTC sync.

### Portable node inventory YAML

The Inventory page can download and restore a nodes-only `version: 1` YAML document. Export is deterministic and MAC-sorted; image pins use image **names**, never internal SQLite IDs:

```yaml
# FastFarm Node Inventory Export
version: 1
nodes:
  - mac: "aa:bb:cc:dd:ee:ff"
    hostname: "gpu-01"
    manual_tags: ["#k8s", "#rack-a"]
    pinned_image: "k8s-nvidia-x86_64"
    disabled: false
    bmc:
      ip: "192.168.10.150"
      user: "root"
```

`GET /api/v1/inventory/export` downloads `fastfarm-nodes.yaml`. BMC passwords are omitted unless the explicit `?include_bmc_passwords=true` opt-in is used; the UI checkbox is unchecked by default and warns that the resulting file contains plaintext secrets. `POST /api/v1/inventory/import?dry_run=true|false` strictly validates the same schema (including unknown fields, MACs, duplicates, and BMC IPs), previews creates/updates/unchanged rows and warnings, and applies valid changes in one SQLite transaction. Imports upsert by MAC and never delete omitted nodes. Blank or omitted `bmc.password` preserves an existing password; a non-empty value replaces it.

An unknown `pinned_image` is saved as an amber `pending: <name>` pin. Creating, renaming, or Git-syncing that image binds the pin and queues its on-demand build when needed. A newly imported, never-seen MAC has `arch = ""`, no `last_seen_at`, and no hardware reports; its first PXE boot enters Discovery OS using the requested architecture, then fills hardware fields without overwriting imported hostname, tags, pins, disabled state, or BMC configuration.

---

## 6. Data Model (SQLite)

```sql
CREATE TABLE nodes (
    id TEXT PRIMARY KEY,
    mac TEXT UNIQUE NOT NULL,
    system_uuid TEXT,
    hostname TEXT,
    arch TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'discovering', -- discovering | booting | online | offline | disabled
    ip_address TEXT,
    pinned_image_id TEXT REFERENCES images(id) ON DELETE SET NULL,
    last_booted_image_id TEXT REFERENCES images(id) ON DELETE SET NULL,
    last_seen_at DATETIME,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE node_reports (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    hardware_json TEXT NOT NULL,
    custom_metrics_json TEXT, -- Reserved for v2 custom metrics
    reported_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE node_tags (
    node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    tag TEXT NOT NULL,
    source TEXT NOT NULL DEFAULT 'auto', -- auto | manual
    PRIMARY KEY (node_id, tag)
);

CREATE TABLE images (
    id TEXT PRIMARY KEY,
    name TEXT UNIQUE NOT NULL,
    arch TEXT NOT NULL DEFAULT 'x86_64',
    oci_ref TEXT,
    containerfile_path TEXT,
    oci_digest TEXT,
    build_status TEXT NOT NULL DEFAULT 'pending', -- pending | building | ready | failed
    build_log TEXT,
    kernel_path TEXT,
    initrd_path TEXT,
    rootfs_path TEXT,
    kernel_args TEXT,
    priority INTEGER NOT NULL DEFAULT 0,
    is_default BOOLEAN NOT NULL DEFAULT 0,
    is_diagnostics BOOLEAN NOT NULL DEFAULT 0, -- Legacy schema column (unused)
    enabled BOOLEAN NOT NULL DEFAULT 1,
    source TEXT NOT NULL DEFAULT 'ui', -- ui | git | builtin
    git_repo_url TEXT,
    git_path TEXT,
    git_commit TEXT,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE image_tags (
    image_id TEXT NOT NULL REFERENCES images(id) ON DELETE CASCADE,
    tag TEXT NOT NULL,
    required BOOLEAN NOT NULL DEFAULT 0,
    PRIMARY KEY (image_id, tag)
);

-- Runtime key/value settings (WORK_PLAN §3 item 1): e.g. ssh_pubkey pasted
-- in the Web UI quick-setup banner, falling back to FF_SSH_PUBKEY.
CREATE TABLE settings (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- Connected Git image-definition repositories (WORK_PLAN §3 item 2),
-- backing GET/POST /api/v1/git/repos, DELETE /api/v1/git/repos/{id},
-- and POST /api/v1/git/sync.
CREATE TABLE git_repos (
    id TEXT PRIMARY KEY,
    url TEXT UNIQUE NOT NULL,
    branch TEXT NOT NULL DEFAULT 'main',
    poll_interval_sec INTEGER NOT NULL DEFAULT 300,
    last_commit TEXT,
    last_synced_at DATETIME,
    last_error TEXT,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
```

The authoritative, runnable DDL (with indexes and `IF NOT EXISTS`) lives in
[`internal/store/migrations/001_init.sql`](../internal/store/migrations/001_init.sql).

---

## 7. API Surface (MVP)

### Boot & Discovery Endpoints (Node-Facing)
- `GET /boot/{mac}.ipxe` — Returns dynamic iPXE boot script based on node state and image selection (transitions unknown node to `discovering`, known node to `booting`). A disabled node exits to local disk; a pre-seeded non-disabled node (`arch = ""`) enters Discovery OS before image selection. The optional `?arch=<arch>` query (sent by `autoexec.ipxe`) selects the Discovery bundle for the client's architecture; an unsupported or unstaged arch receives the `arch_missing` diagnostic script and publishes `EventError`.
- `GET /boot/ssh_pubkey` — Returns the operator SSH public key as plain text for boot-time injection (`fastfarm-ready.sh`); 404 when no key is configured.
- `POST /api/v1/checkin` — Accepts hardware JSON from Discovery OS, updates node/tags, returns selected image info.
- `POST /api/v1/nodes/{mac}/ready` — Called on boot completion and as a 30s heartbeat by the booted OS with its live IP and booted image name; transitions node to `online`. When a Kubernetes state handoff exists, the boot agent also sends additive `k8s_node` and live `k8s_ready` fields; legacy or non-Kubernetes heartbeats omit both and preserve existing state. When it consumes a queued in-band reboot, the raw node response contains `reboot_requested: true`; the flag is atomically cleared and omitted on subsequent heartbeats (`omitempty`).
- `POST /api/v1/nodes/{mac}/logs?source=<source>` — *Node-facing* plain-text log ingest for registered nodes. `source` defaults to `agent` and accepts `agent`, `k8s-agent`, `k3s-server`, `k3s-agent`, `k8s-addon`, or `ready`. Bodies are limited to 16 KiB; lines are control-character sanitized, capped at 512 bytes and 200 lines per request, and emitted as `node[<mac>] <source>: ...`. Unknown MACs return 404 before rate-limit state is allocated; per-MAC burst/refill limiting returns 429.
- `GET /assets/{image_id}/{file}` — Streams kernel, initrd, and `rootfs.squashfs` over HTTP. Built-in Discovery OS artifacts are served per architecture: `/assets/discovery-x86_64/*` and `/assets/discovery-arm64/*` (`/assets/discovery/*` remains as the host-arch alias).

### Management API (Web UI / CLI-Facing)
- `GET /api/v1/pxe/health` — Returns detailed PXE health (detected interface/IP, TFTP/HTTP listener status, staged bootloaders incl. per-arch UEFI bootfiles, per-arch Discovery OS & Default Image readiness, request counters, and router Option 66/67 values). Mixed-arch additions (additive, `omitempty`): `option_67_uefi_x86_64`, `option_67_uefi_arm64`, `bootloaders_uefi_x86_64`, `bootloaders_uefi_arm64`, `discovery_os_by_arch`, `default_image_by_arch`.
- `GET /api/v1/events` — Server-Sent Events (SSE) stream for the Live PXE Activity Feed and real-time node state updates.
- `GET /api/v1/logs` — Returns recent server log lines from the bounded in-memory log ring (backing the **Logs** view).
- `GET /api/v1/nodes` / `GET /api/v1/nodes/{id}` — List nodes, status, live IP, derived tags, latest hardware report, selected image, and any `pending_pinned_image` name.
- `PATCH /api/v1/nodes/{id}` — Update `hostname`, `status`, `pinned_image_id`, `pending_pinned_image`, BMC fields, or manual `tags`. Setting a concrete pin also clears a stale pending pin unless explicitly supplied otherwise.
- `POST /api/v1/nodes/{id}/reboot` — Queue a one-shot soft in-band OS reboot for an `online` node; other statuses return `409 Conflict`. The next `/ready` heartbeat atomically consumes and returns the request. This is separate from BMC/IPMI plugin power actions.
- `DELETE /api/v1/nodes/{id}/reboot` — Idempotently cancel a queued in-band reboot before the next heartbeat and return the updated `NodeDTO`.
- `GET /api/v1/inventory/export` — Download deterministic, MAC-sorted nodes-only YAML; `?include_bmc_passwords=true` is the sole password opt-in.
- `POST /api/v1/inventory/import?dry_run=true|false` — Strict YAML preview/atomic upsert-by-MAC with validation issues, warnings, per-node actions, and pending-build preview. Request bodies are capped at 4 MiB.
- `DELETE /api/v1/nodes/{id}` — Delete node record to force Discovery OS auto-re-explore on next boot.
- `GET /api/v1/images` / `POST /api/v1/images` — List or create custom OCI images with tags and priority.
- `PATCH /api/v1/images/{id}` / `DELETE /api/v1/images/{id}` — Update tags/priority/default flag or remove image.
- `POST /api/v1/images/{id}/build` — Enqueue an OCI pull/build and `squashfs` repack through the single-worker FIFO queue; stream/fetch build logs. Duplicate active/queued and built-in manual builds return `409`.
- `GET /api/v1/images/{id}/logs` — Returns build status + log output (live lines also arrive as `build` events on the SSE stream).
- `GET /api/v1/git/repos` / `POST /api/v1/git/repos` / `DELETE /api/v1/git/repos/{id}` / `POST /api/v1/git/sync` — Configure Git repositories (list, connect, disconnect) and trigger sync of `image.yaml` + `Containerfile` definitions.
- `GET /api/v1/selection/preview` — Simulate tag-based image selection across all discovered nodes for the Web UI.
- `GET /api/v1/settings` / `PATCH /api/v1/settings` — Runtime key/value settings (currently `ssh_pubkey`), persisted in the `settings` table.

### Time Management Endpoints (§9.5)
- `GET /api/v1/time` / `PATCH /api/v1/time` — Cluster UTC reference clock, upstream NTP probe results, per-node clock skew/RTC status, and stateless NTP/timezone/opt-in RTC sync settings.
- `GET /api/v1/nodes/{mac}/time-config` — *Node-facing* boot-time fetch returning active NTP sources, default timezone, and effective `rtc_sync` flag.

### Companion Plugin Endpoints ([PLUGINS.md §4](./PLUGINS.md#4-fastfarm-registry--proxy-endpoints))
- `POST /api/v1/plugins/register` — *Plugin-facing* manifest registration and 30 s heartbeat refresh.
- `GET /api/v1/plugins` / `DELETE /api/v1/plugins/{name}` — List registered plugins with computed `online`/`offline` status (90 s TTL) or permanently remove a manifest.
- `POST /api/v1/plugins/{name}/actions/{capability}` — Proxy a node-scoped or global action to an online plugin (validating declared `params` and attaching authoritative `bmc` credentials only when `needs_bmc_creds: true`).

### Kubernetes Clustering & GPU Add-on Endpoints ([KUBERNETES.md §5](./KUBERNETES.md#api-reference-management--node-facing))
- `GET/POST /api/v1/clusters`, `GET/PATCH/DELETE /api/v1/clusters/{id}` — Cluster CRUD, join-token rotation, and server-computed status (`provisioning` / `forming` / `ready`). `provisioning` requires either no members or a control plane that is not OS-online + `k8s_ready` + has a non-empty kubeconfig; `ready` additionally requires every worker to be OS-online + `k8s_ready`, otherwise the cluster is `forming`.
- `GET/POST /api/v1/clusters/{id}/nodes`, `DELETE /api/v1/clusters/{id}/nodes/{mac}` — Member listing, assignment (single-CP rule, arch check, clock-skew check, optional per-node image override), and unassignment.
- `GET /api/v1/clusters/{id}/kubeconfig` / `POST /api/v1/clusters/{id}/kubeconfig?mac=` / `GET /api/v1/nodes/{mac}/cluster-config` — Kubeconfig download + *node-facing* CP upload and post-boot config fetch.
- `GET /api/v1/clusters/{id}/addons`, `PUT /api/v1/clusters/{id}/addons/{addon_id}`, `GET .../addons/manifests?mac=`, `POST .../addons/status?mac=` — Curated NVIDIA CUDA & AMD ROCm GPU operator add-on config + *node-facing* CP reconciler endpoints.

---

## 8. Deployment (Docker Compose)

By default, FastFarm runs on a single LAN with `network_mode: host` and assumes the user's existing router/DHCP server points PXE clients at the FastFarm host IP. Optional env vars beyond the snippet below: `FF_BUNDLES_DIR` (prebuilt dual-arch bundle tree, default `/opt/fastfarm/bundles` when present), `FF_IPXE_ARCH` (override `ipxe.efi` alias), `FF_DHCP_*` (Head-Node Mode), `FF_HELM_*_REPO` (airgapped GPU Operator Helm mirrors, [KUBERNETES.md §6](./KUBERNETES.md#airgap-helm-mirroring)), `FF_LOG_RING_LINES` (server ring capacity, default `2000`, clamped to `500..5000`), and `FF_LOG_BUILD_OUTPUT` (`failure` default for output replay on failed builds, or `always` for live output).

```yaml
services:
  fastfarm:
    image: ghcr.io/svyourmom/fastfarm:latest
    container_name: fastfarm
    network_mode: host
    restart: unless-stopped
    privileged: true # Required for the bundled buildah OCI-to-SquashFS builder
    cap_add:
      - NET_BIND_SERVICE
    environment:
      FF_BIND_INTERFACE: "" # Optional: auto-detects primary LAN interface if omitted
      FF_HTTP_PORT: 8080
      FF_SSH_PUBKEY: "" # Optional: injected into default starter image
      FF_DATA_DIR: /data
    volumes:
      - ./data:/data
```

> **2-NIC Head-Node Mode (opt-in)**: On a host with a second NIC plugged into an isolated cluster switch, FastFarm can replace router DHCP configuration with a built-in `dnsmasq` DHCPv4 + DNS forwarding + scoped NAT gateway (`FF_DHCP_ENABLED=true`, off by default). The full `FF_DHCP_*` environment reference, compose snippet, and five fail-closed safety guardrails: [DHCP_GATEWAY.md §4](./DHCP_GATEWAY.md#4-docker-compose-configuration).

### Host Directory Layout (`/data`)
- `/data/db/fastfarm.db` — SQLite database (WAL mode)
- `/data/bootloaders/` — Staged `undionly.kpxe`, `ipxe-x86_64.efi`, `ipxe-arm64.efi`, `ipxe.efi`, and generated `autoexec.ipxe`
- `/data/discovery/` — Per-arch Discovery OS `x86_64/` and `arm64/` bundles (plus host-arch flat alias)
- `/data/images/<image_id>/` — Built `vmlinuz`, `initrd.img`, and `rootfs.squashfs` (plus `.source-sha256` on `default-*`)
- `/data/sources/<image_id>/` — Staged inline Web UI `Containerfile`s (persisted outside `/data/images/<id>/` so rebuilds survive atomic swaps)
- `/data/gitsync/` — Cloned Git image-definition repositories
- `/data/dhcp/` — Managed `dnsmasq.conf` and `dnsmasq.leases` (created only when `FF_DHCP_ENABLED=true`)

---

## 9. Future Roadmap (v2+)

### 9.1 Dual-Network Support, Built-In DHCP/NAT Gateway & Router Helpers
- **Head-Node Mode (Opt-In Built-In DHCP + DNS + NAT)**: ✅ **Merged on `main`**. Separates a management/upstream LAN interface (Web UI, Git/OCI pulls, outbound NAT) from an isolated cluster/provisioning interface (`FF_DHCP_INTERFACE`, never auto-detected) running a managed `dnsmasq` DHCPv4/Option-93/DNS server plus scoped IPv4 NAT masquerade — strictly off by default with five fail-closed safety guardrails. Design contract: [DHCP_GATEWAY.md](./DHCP_GATEWAY.md); execution plan: [PLANS/builtin-dhcp-gateway.md](./PLANS/builtin-dhcp-gateway.md) (live 2-NIC hardware verification gates open).
- **Router Setup Assistance (PXE Page)**: Interactive vendor-specific setup guides (UniFi, pfSense/OPNsense, MikroTik, dnsmasq) and optional router API integrations to configure DHCP Options `66`/`67`/`93` directly from the **PXE Management** page.

### 9.2 Kubernetes (K8s) Cluster Bootstrapping

> **Status (Slice A + B)**: ✅ **Merged on `main`** (live-hardware verification gates open). The k3s MVP ([PLANS/kubernetes-clustering.md](./PLANS/kubernetes-clustering.md)) delivers cluster persistence, the cluster API + node-facing `cluster-config`/kubeconfig endpoints, the pinned-k3s `k8s` image recipe with its join agent, and the working Clustering page (single control-plane + N workers, `x86_64`, join token with rotation). **Slice B** ([PLANS/kubernetes-gpu-operators.md](./PLANS/kubernetes-gpu-operators.md)) adds **NVIDIA CUDA & AMD ROCm GPU Operators**: a typed two-operator add-on catalog rendered into native k3s `HelmChart` CRDs, a CP-side manifest reconciler in `k8s-agent.sh`, per-node image overrides (heterogeneous Alpine-CP + Ubuntu-GPU-worker clusters), and the GPU Operators UI. Operator guide: [KUBERNETES.md](./KUBERNETES.md). The bullets below describe the remaining v2 work beyond Slices A/B.

- **Slice C (Lifecycle & Scale)**: Cordon/drain, cluster teardown and upgrades via re-provision, HA multi-control-plane, and `arm64` k3s image support.
- **Slice D (Additional Flavors & Operators)**: Alternative `#k8s` netboot recipes (Talos-style immutable, kubeadm), InfiniBand/RDMA network operator, and a generic Helm add-on catalog.
- *(Shipped in Slice A + Time Management §9.5: clock-skew preflight warnings during cluster assignment.)*

### 9.3 Image Import, Export & Automatic Netboot Injection
- **Automatic Netboot Initramfs & Agent Injection**: Automatically assemble a FastFarm netboot initramfs from an arbitrary distro image's `/lib/modules/<kver>` and inject `fastfarm-ready` so standard distro Containerfiles (without custom initramfs steps) netboot out of the box.
- **Import**: Upload or point to external **QCOW2 / raw disk images** (e.g., upstream cloud images or Packer outputs) or pre-built FastFarm `.tar.zst` bundles; run an ingest pipeline to extract kernel/initrd and convert the root partition into `rootfs.squashfs`.
- **Export**: Export any built FastFarm image (including `image.yaml` metadata, `vmlinuz`, `initrd`, and `rootfs.squashfs`) as a portable `.tar.zst` archive for air-gapped clusters, backups, or migration between FastFarm instances.

### 9.4 Custom Discovery Metrics
- Allow users to drop executable probe scripts into `/data/probes/` (e.g., `10-gpu-health.sh`, `20-ib-link.sh`).
- Discovery OS fetches `/api/v1/probes` at boot, executes them with timeouts, and attaches their JSON output to `custom_metrics_json`.
- Tag extraction rules can match on custom metrics (e.g., `#gpu-healthy`, `#ib-100g`).

### 9.5 Time Management & Cluster Clock Sync

> **Status**: ✅ **Merged on `main` (PR #23)** — dedicated `/time` page, cluster time source of truth, per-node clock skew telemetry, stateless NTP config, and opt-in hardware RTC sync. Live-hardware verification gate open.

- **Non-Destructive by Default**: FastFarm does not modify node BIOS/UEFI hardware clocks or timezone settings unless explicitly opted in on the **Time** page.
- **Stateless OS Time Sync & Opt-In Hardware RTC Sync**: Operators can configure an upstream NTP source (or local relay) applied ephemerally in RAM, or explicitly opt in to syncing UTC time back to node BIOS/UEFI RTCs ahead of Kubernetes clustering.
- **Relay and fallback contract**: `GET /api/v1/nodes/{mac}/time-config` includes `server_time_ms` from the FastFarm host clock. With an empty NTP list (relay mode), or when every configured NTP peer fails, the boot agent rounds that timestamp to the nearest second and steps the in-RAM clock with `date -u -s`; configured peers use `ntpd -n -q -p` (with BusyBox fallback). BusyBox whole-second telemetry is reported at the bucket midpoint, and the skew threshold is **±2000 ms**.
- **Remediation UX**: `/time` renders a dynamic amber **How to resolve clock skew** card when any reported node is skewed or has clock issues. Online nodes have inline **Reboot OS** / **Queued (≤30s)** + **Cancel** actions using the existing node reboot endpoints and **Reboot OS (in-band)?** confirmation; no new HTTP routes are introduced. Hardware RTC sync only persists an already-synced OS clock and is optional via the global setting or `#rtc-sync`.

### 9.6 Companion Plugin System (Stateless External Executors)

> **Status**: ✅ **Merged on `main`** — normative architecture & wire contract at [PLUGINS.md](./PLUGINS.md). Verified in heavy CI (run `50726487191`); live `svyourmom/farmhand` companion verification remains open.

- Decoupled companion containers (e.g., Redfish/IPMI power control, switch automation, BlueField DPU configuration) register via push-based heartbeats (`POST /api/v1/plugins/register`, `30s` heartbeat / `90s` TTL) with **zero standalone impact** when no plugins are running.
- FastFarm stays authoritative (optional `bmc_ip`, `bmc_user`, and write-only `bmc_password` live on `nodes`), so plugins run completely statelessly anywhere they can reach the target OOB/IPMI network without holding secret files.
- Structured capability descriptors (`id`, `label`, `scope`, `confirm`, `danger`, `requires_tags`) let the Web UI render actions and offline states dynamically with zero plugin-specific code in FastFarm.

---

## 10. Suggested Tech Stack & MVP Milestones

- **Backend**: Go (single static binary, strong libraries for TFTP, HTTP, and SQLite; embeds the Web UI via `embed.FS`).
- **OCI Builder**: `skopeo` / `buildah` (or Go OCI image libraries) + `squashfs-tools` (`mksquashfs`) bundled in the FastFarm container.
- **Discovery OS**: Alpine Linux or Buildroot minimal `initramfs` built via a reproducible Dockerfile stage.

### Milestones
See [WORK_PLAN.md](./WORK_PLAN.md) for the Contract-First Wave work-splitting plan, target repository/package layout, parallel track ownership boundaries, and verification gates mapping to these milestones.

1. **M1 — Boot Skeleton & PXE Health**: Docker Compose container with auto-detected LAN interface, embedded TFTP (`UDP/69`) + HTTP iPXE (`TCP/8080`), `/api/v1/pxe/health`, and SSE activity feed.
2. **M2 — Discovery Loop**: Bundled Discovery OS boots, collects hardware basics, posts to `/api/v1/checkin`, registers node and `#tags` in SQLite.
3. **M3 — Default Image, Boot-Ready Callback & OCI Pipeline**: Auto-prepared default image boots and calls `/api/v1/nodes/{mac}/ready` (turning nodes **Green/Online** with live IP + SSH); OCI images (`oci_ref` or Git `Containerfile` + `image.yaml`) build into netboot `squashfs` and win selection via tag scoring.
4. **M4 — Web UI (No-Auth Default)**: Embedded Web UI conforming to [GETTING_STARTED.md](./GETTING_STARTED.md): Node Status Dashboard + Live PXE Feed, Image Management, Node Inventory, PXE Management, and Clustering (k3s Slice A).

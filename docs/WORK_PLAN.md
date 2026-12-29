# FastFarm — Work-Splitting Method, Repository Layout & Execution Plan

> **Purpose**: Defines *how* FastFarm is decomposed into conflict-free workstreams, documents the repository and package layout, tracks milestone/wave status, and specifies the verification gates required before merging each slice.
>
> **Current Status**: ✅ **MVP Waves 0–3, Real-Boot Hardening (3.5–3.7), Logs Page, End-to-End Custom Images (`aff7977`), Mixed-Arch PXE, Kubernetes Clustering (Slices A & B — k3s + NVIDIA CUDA / AMD ROCm GPU Operators), Clustering Multi-Select Picker & Inventory Bulk Actions (`cb27223`), Unified Container & Node Logging (`29cee38`/`47a13bf`), Time Management (`/time`), Opt-In 2-NIC Head-Node Mode (`FF_DHCP_ENABLED`), Heavy CI E2E Suite (QEMU `x86_64` UEFI/BIOS + `arm64` UEFI + `netns` DHCP/NAT + Playwright), Companion Plugin System, On-Demand Serialized Image Builds, Inventory YAML Export/Import, Alpine 3.23 Grace Blackwell / Datacenter NIC Support, and One-Shot In-Band OS Reboot are all merged on `main`.** Verified live on `x86_64` UEFI hardware (Discovery OS, built-in `default-x86_64`, SSH key injection, inline & Git-synced custom images from [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images), 5-node k3s cluster + NVIDIA GPU Operator + CUDA pod on RTX 3070 passthrough, and unified container/node logging) and across all 7 heavy CI jobs. Remaining physical-hardware smoke gates and v2 backlog items are tracked in Section 6.

---

## 1. Work-Splitting Method: Contract-First Wave Execution

FastFarm's **Modular Monolith (Ports & Adapters)** architecture maps cleanly onto a **Contract-First Wave** method designed for parallel human or AI-agent execution:

1. **Freeze Shared Contracts First (Wave 0 — Serial)**:
   - Before any parallel work begins, land a single small PR establishing `go.mod`, domain types (`internal/core/types.go`), port interfaces (`internal/core/ports.go`), the complete SQLite migration DDL, and shared HTTP/SSE JSON DTOs.
   - Because every adapter talks only through `internal/core` interfaces and the API DTO contract, downstream packages can be built and unit-tested completely in isolation using lightweight fakes/mocks.
2. **Strict File-Ownership Boundaries**:
   - Every parallel track owns a **disjoint set of directories/files**. No two active tracks edit the same file during a wave, eliminating merge conflicts when workers run in separate git branches/worktrees.
3. **Bounded Work Packets + Deterministic Verification Gates**:
   - Each work packet corresponds to one focused PR with a fresh context, explicit acceptance criteria, and automated exit gates (`go vet ./...`, `go test -race ./...`, `npm run build`, or integration tests).
   - A separate **Verifier** step (or CI + reviewer agent) checks conformance against [GETTING_STARTED.md](./GETTING_STARTED.md), [DESIGN_SPEC.md](./DESIGN_SPEC.md), and [UI_LAYOUT.md](./UI_LAYOUT.md) before merging into `main`.

```mermaid
flowchart TD
    W0["Wave 0: Contract Freeze & Scaffold<br/>(go.mod, core types/ports, DDL, API DTOs)"]

    subgraph W1["Wave 1: Parallel Foundation Tracks (Disjoint Dirs)"]
        T1A["1A: internal/core<br/>State machine, tagger, scorer"]
        T1B["1B: internal/store<br/>SQLite WAL + repos"]
        T1C["1C: internal/events<br/>In-process pub/sub + ring buffer"]
        T1D["1D: internal/pxe<br/>NIC detect, TFTP, iPXE, health"]
        T1E["1E: discovery/<br/>Discovery OS + fastfarm-ready"]
        T1F["1F: web/<br/>Embedded SPA per UI_LAYOUT.md"]
    end

    subgraph W2["Wave 2: Parallel Integration & Pipeline Tracks"]
        T2A["2A: internal/builder<br/>Default OS + OCI-to-SquashFS"]
        T2B["2B: internal/gitsync<br/>Git sync + image.yaml parser"]
        T2C["2C: internal/api + cmd/fastfarm<br/>REST/Boot/SSE wiring + sweeper"]
    end

    subgraph W3["Wave 3: Container Packaging & E2E Verification"]
        T3A["3A: Multi-stage Dockerfile + Bootloaders"]
        T3B["3B: Full Lifecycle E2E & Contract Audit"]
    end

    W0 --> T1A & T1B & T1C & T1D & T1E & T1F
    T1A & T1B & T1C --> T2A & T2B
    T1A & T1B & T1C & T1D & T1F --> T2C
    T1E & T2A & T2B & T2C --> T3A --> T3B
```

---

## 2. Target Repository & Package Layout

Every directory maps 1-to-1 to a track so ownership is unambiguous:

```text
FastFarm/
├── go.mod / go.sum                      # [W0] Go 1.23+ module definition
├── Makefile                             # [W0] dev, test, lint, ui-build, docker targets
├── Dockerfile                           # [W3] Multi-stage image (Go + Web + Discovery + iPXE + Builder tools)
├── docker-compose.yml                   # Existing zero-config Compose file
├── cmd/fastfarm/                        # [W2C] Entrypoint & dependency wiring
│   ├── main.go                          # Config loading (FF_*), startup banner, graceful shutdown
│   └── config.go                        # Env parsing & defaults
├── internal/
│   ├── core/                            # [W0 types/ports/dto] [W1A pure domain logic]
│   │   ├── types.go                     # Node, HardwareReport, Image, GitRepo, Settings, Event
│   │   ├── ports.go                     # Store, EventBus, ImageBuilder, PXEHealthProvider interfaces
│   │   ├── dto.go                       # HTTP/SSE wire DTOs (CheckinRequest, NodeDTO, ClusterDTO, ImageDTO, ...)
│   │   ├── lifecycle.go                 # State transitions (discovering/booting/online/offline/disabled)
│   │   ├── tagger.go                    # HardwareReport -> normalized lowercase #tags
│   │   ├── selector.go                  # Deterministic scoring: (matched_tags * 10) + priority + tie-breakers
│   │   └── *_test.go                    # Table-driven unit tests
│   ├── store/                           # [W1B] SQLite (WAL) persistence
│   │   ├── db.go                        # Open WAL, pragmas, embedded SQL migrations
│   │   ├── migrations/001_init.sql      # nodes, node_reports, node_tags, images, image_tags, git_repos, settings
│   │   ├── migrations/002_clusters.sql  # clusters table + node cluster_id/cluster_role/k8s columns
│   │   ├── migrations/003_time.sql      # node clock skew, timezone, and RTC columns
│   │   ├── migrations/004_cluster_addons.sql # cluster GPU operator add-ons table
│   │   ├── migrations/005_plugins.sql   # plugins registry + node BMC columns
│   │   ├── migrations/006_on_demand_builds.sql # images.built_commit column
│   │   ├── migrations/007_inventory_yaml.sql # nodes.pending_pinned_image column
│   │   ├── nodes.go / images.go / git_repos.go / clusters.go / cluster_addons.go
│   │   ├── time.go / plugins.go / settings.go / inventory.go
│   │   └── *_test.go                    # Temp-dir SQLite tests
│   ├── events/                          # [W1C] In-process pub/sub bus
│   │   ├── bus.go                       # Thread-safe Subscribe/Publish + bounded ring buffer (last 200)
│   │   └── bus_test.go
│   ├── logring/                         # [Post-W3] Bounded in-memory server log ring
│   │   ├── logring.go                   # io.Writer tee backing GET /api/v1/logs & /logs page
│   │   └── logring_test.go
│   ├── pxe/                             # [W1D] Network detect, TFTP, iPXE, health
│   │   ├── netdetect.go                 # Auto-detect primary LAN NIC/IPv4 (skip lo/docker/tailscale)
│   │   ├── tftp.go                      # Embedded UDP/69 TFTP server + port conflict reporting + counters
│   │   ├── ipxe.go                      # Dynamic /boot/{mac}.ipxe script renderer (Discovery/Image/BuildWait/Exit)
│   │   ├── autoexec.go                  # Arch-aware autoexec.ipxe renderer (mixed-arch chainload)
│   │   ├── health.go                    # Aggregates TFTP/HTTP/NIC/DHCP/asset readiness + Option 66/67 info
│   │   └── *_test.go
│   ├── dhcp/                            # [Post-W3] Opt-in Head-Node Mode (DHCPv4/Option-93/DNS + NAT)
│   │   ├── config.go / probe.go / dnsmasq.go / nat.go / service.go
│   │   └── *_test.go                    # Unit + real Linux netns integration tests
│   ├── ntp/                             # [Post-W3] Upstream SNTP probe + clock skew helpers
│   ├── k8saddons/                       # [Post-W3] Curated NVIDIA/AMD GPU operator HelmChart renderer
│   ├── plugins/                         # [Post-W3] Companion plugin registry, action proxy & hook dispatcher
│   ├── builder/                         # [W2A] Image build & serialized FIFO on-demand queue
│   │   ├── pipeline.go                  # OCI pull (skopeo) / build (buildah) -> kernel/initrd -> mksquashfs
│   │   ├── queue.go                     # Single-worker FIFO queue for manual + on-demand builds
│   │   ├── default_image.go             # Seeds per-arch default-<arch> from bundles or local build
│   │   ├── atomic.go                    # Staging dir + atomic directory swap
│   │   └── *_test.go                    # Unit tests with mock command runner
│   ├── gitsync/                         # [W2B] Lazy declarative Git image repo sync
│   │   ├── manifest.go                  # Parses + validates image.yaml (Containerfile / oci_ref)
│   │   ├── discover.go                  # Finds image.yaml definition dirs in a synced repo
│   │   ├── git.go                       # Shallow clone/pull plumbing
│   │   ├── service.go                   # Clone/pull polling loop + manual sync trigger (registers pending)
│   │   └── *_test.go
│   └── api/                             # [W2C] HTTP router, handlers, SSE, static SPA
│       ├── server.go                    # Route registration, middleware, health/settings/SSE handlers, embed.FS SPA fallback
│       ├── boot_handlers.go             # GET /boot/{mac}.ipxe, POST /api/v1/checkin, POST /nodes/{mac}/ready, GET /assets/*
│       ├── node_handlers.go             # GET/PATCH/DELETE /api/v1/nodes/*
│       ├── inventory_handlers.go        # GET /api/v1/inventory/export, POST /api/v1/inventory/import
│       ├── image_handlers.go            # CRUD /api/v1/images, POST build, GET logs, GET /selection/preview
│       ├── git_handlers.go              # GET/POST/DELETE /api/v1/git/repos, POST /api/v1/git/sync
│       ├── cluster_handlers.go          # CRUD /api/v1/clusters, members, kubeconfig, node cluster-config
│       ├── cluster_addon_handlers.go    # GPU operator add-on config, manifests & status
│       ├── time_handlers.go             # GET/PATCH /api/v1/time, GET /api/v1/nodes/{mac}/time-config
│       ├── plugin_handlers.go           # Register/list/delete plugins + action proxy
│       ├── sweeper.go                   # Background 15s ticker marking nodes offline if heartbeat > 90s
│       └── *_test.go                    # httptest API contract tests
├── discovery/                           # [W1E] Bundled Discovery OS & node ready agent
│   ├── Dockerfile.discovery             # Builds minimal Alpine/BusyBox initramfs (< 40 MB)
│   ├── init                             # PID 1 boot script (bring up DHCP, run scanner, POST checkin, reboot)
│   ├── default.script                   # BusyBox udhcpc event script
│   ├── scan.sh                          # Collects CPU, RAM, PCI/GPU, NICs, block devices, DMI -> JSON
│   ├── k8s-agent.sh                     # k3s join agent baked into #k8s images (K8s Slice A)
│   └── fastfarm-ready.sh                # Contract reference for boot-ready callback + heartbeat
├── packaging/                           # [W3A] Runtime container entrypoint & built-in default image
│   ├── entrypoint.sh                    # Stages bootloaders + Discovery OS into /data on startup
│   ├── build-discovery.sh               # Builds one arch's Discovery OS bundle (mixed-arch Track C)
│   ├── build-default.sh                 # Builds one arch's default starter image bundle
│   ├── check-discovery-drift.sh         # CI guard keeping Dockerfile Stage 3 & Dockerfile.discovery in sync
│   ├── bootloaders/                     # undionly.kpxe + per-arch ipxe.efi (+ SHA256SUMS provenance)
│   └── default-image/                   # Built-in default starter image (Containerfile + fastfarm-ready.sh)
├── scripts/e2e.sh                       # E2E gate runner (vet, build, race tests, banner contract)
├── test/
│   ├── e2e/                             # [W3B] End-to-end lifecycle & contract verification suite
│   ├── qemu/                            # Heavy CI QEMU PXE harness (x86_64 UEFI/BIOS + arm64 UEFI)
│   └── ui/                              # Playwright Web UI smoke suite
├── docs/PLANS/                          # Plan-first feature slice specs (10 completed feature plans)
└── web/                                 # [W1F] Embedded Web UI (detailed in docs/UI_LAYOUT.md)
    ├── embed.go
    └── src/ ...
```

---

## 3. Contract Additions Spotted for Wave 0 Freeze

> **Status**: ✅ Landed in Wave 0 — `settings` + `git_repos` tables are in `internal/store/migrations/001_init.sql`; the logs endpoint is defined by `ImageLogsDTO` in `internal/core/dto.go` and listed in DESIGN_SPEC §7.

To keep frontend and backend tracks aligned with both [DESIGN_SPEC.md](./DESIGN_SPEC.md) and [GETTING_STARTED.md](./GETTING_STARTED.md), Wave 0 must include these three small additions in the initial schema and API contract:

1. **`settings` table + `/api/v1/settings` (`GET` / `PATCH`)**: Stores runtime settings such as `ssh_pubkey` pasted in the Web UI quick-setup banner (falling back to `FF_SSH_PUBKEY`).
2. **`git_repos` table**: Persists configured Git repositories (`id`, `url`, `branch`, `poll_interval_sec`, `last_commit`, `last_synced_at`, `last_error`) backing `GET/POST /api/v1/git/repos` and `POST /api/v1/git/sync`.
3. **`GET /api/v1/images/{id}/logs`**: Returns build status + log output (or streams live build lines via SSE `build_log` events) to power the inline build log viewer in Image Management.

---

## 4. MVP Wave & Track Ledger *(Completed)*

All MVP waves (`M1`–`M4`) plus real-hardware boot hardening (`Waves 3.5–3.7`) and the `/logs` troubleshooting view are merged on `main`:

| Wave | Scope | Status |
| :--- | :--- | :--- |
| **Wave 0** | Contract freeze (`go.mod`, `internal/core/{types,ports,dto}.go`, `001_init.sql`) | ✅ Merged |
| **Wave 1 (1A–1F)** | Core engine, SQLite WAL store, event bus, PXE/TFTP, Discovery OS, embedded Web UI | ✅ Merged |
| **Wave 2 (2A–2C)** | Image builder (`buildah`/`skopeo`/`mksquashfs`), Git sync, API + `cmd/fastfarm` wiring | ✅ Merged |
| **Wave 3 (3A–3B)** | Multi-stage `Dockerfile`, iPXE bootloaders, default starter image, E2E suite (`test/e2e/`) | ✅ Merged |
| **Waves 3.5–3.7** | Production wiring, `autoexec.ipxe`, `/boot/ssh_pubkey`, Logs page (`/logs`), RFC 2347 TFTP `OACK`, real-hardware initramfs (`ld-musl`, NIC/NVMe/`af_packet` module closure, `ttyS0` console, `deconfig` link-up), SQLite `default` image registration | ✅ Merged & `x86_64` UEFI Netboot Verified |
| **Custom Images E2E** | [docs/PLANS/custom-images-e2e.md](./PLANS/custom-images-e2e.md): `/data/sources` inline Containerfile staging, `SourceBuiltin` + `.source-sha256` stamp, `skopeo --dest-decompress`, `DELETE /api/v1/git/repos/{id}`, image form polish | ✅ Merged (`aff7977`) & Live-Verified (`alpine-compute`, `ubuntu-24.04`, `doom`) |

### Wave 0 — Contract Freeze & Repo Scaffold *(Serial, 1 PR — ✅ Done)*
- **Owns**: `go.mod`, `Makefile`, `internal/core/types.go`, `internal/core/ports.go`, `internal/store/migrations/001_init.sql`
- **Deliverables**:
  - Go module initialized (`go 1.23`), SQLite driver selected (recommend pure-Go `modernc.org/sqlite` so cross-arch `linux/amd64` + `linux/arm64` static builds need no CGO).
  - Exact JSON struct tags for every request/response DTO (`CheckinRequest`, `ReadyRequest`, `NodeDTO`, `ImageDTO`, `PXEHealthDTO`, `SelectionPreviewDTO`, `EventDTO`, `SettingsDTO`).
  - Core port interfaces frozen so Wave 1 tracks compile independently.
- **Exit Gate**: `go vet ./...` and `go build ./...` pass on `main`.

---

### Wave 1 — Parallel Foundation Tracks *(Up to 6 Parallel Workers)*

| Track | Milestone | Owned Paths | Key Deliverables | Exit Verification Gate |
| :--- | :--- | :--- | :--- | :--- |
| **1A: Core Engine** | M2 / M3 | `internal/core/` (except `types.go`, `ports.go`, `dto.go`) | State transition rules, auto-tagger (`0x10de`→`#nvidia`, `0x1002`→`#amd`, `0x0207`/Mellanox→`#infiniband`, arch, `#mem-64g+`, `#mem-256g+`, `#nvme`), deterministic scorer `(matched*10)+priority` + tie-breakers + `PreviewSelection`. | `go test -race -v ./internal/core/...` with >= 90% coverage across scoring tie-breaks and edge cases. |
| **1B: SQLite Store** | M1 / M2 | `internal/store/` | WAL setup, automatic migration runner, CRUD for nodes/reports/tags/images/git_repos/settings, cascading delete for re-discovery. | `go test -race -v ./internal/store/...` verifying foreign keys, WAL mode, delete-and-rediscover flow. |
| **1C: Event Bus** | M1 | `internal/events/` | Non-blocking fan-out pub/sub + ring buffer for initial SSE replay, clean channel teardown on client disconnect. | `go test -race -v ./internal/events/...` including concurrent publish/subscribe stress test. |
| **1D: PXE & Net** | M1 | `internal/pxe/` | Smart LAN interface detector (respects `FF_BIND_INTERFACE`, skips loopback/docker/tailscale), embedded TFTP (`UDP/69`) with conflict diagnostics & request counters, iPXE script renderer (`Discovery`, `Image`, `Disabled`→`exit`). | `go test -race -v ./internal/pxe/...` testing iPXE script output for every state + TFTP read round-trip on ephemeral port. |
| **1E: Discovery OS** | M2 / M3 | `discovery/` | Minimal Alpine/BusyBox `initramfs` build (`< 40 MB`), `scan.sh` producing valid `CheckinRequest` JSON with retry backoff, `fastfarm-ready.sh` ready callback + 30s heartbeat + SSH pubkey injection hook. | Script unit tests against mock `/proc` & `/sys` fixtures + container build producing `vmlinuz` & `initrd.img`. |
| **1F: Embedded Web UI** | M4 | `web/` | Full SPA matching [UI_LAYOUT.md](./UI_LAYOUT.md): Health bar + SSH key popover, Node Status Dashboard + Live PXE Feed, Image Management + Tag Preview + Logs, Node Inventory + Inspector Drawer, PXE Management + Option 66/67 card, Clustering WIP. Uses mock fixture mode during Wave 1. | `npm run typecheck && npm run build` produces `web/dist/` cleanly; `web/embed.go` compiles with Go. |

---

### Wave 2 — Integration & Build Pipelines *(Up to 3 Parallel Workers)*

| Track | Milestone | Owned Paths | Key Deliverables | Exit Verification Gate |
| :--- | :--- | :--- | :--- | :--- |
| **2A: Image Builder** | M3 | `internal/builder/` | Default starter image preparation into `/data/images/default/` on first boot, OCI pull (`skopeo`) & `Containerfile` build (`buildah`), `/boot/vmlinuz*` + `initrd*` extraction, `mksquashfs` (zstd), atomic swap, live build log capture + SSE event publishing. | `go test -race -v ./internal/builder/...` with fake command executor verifying atomic swap & failure rollback. |
| **2B: Git Sync** | M3 | `internal/gitsync/` | `image.yaml` parser (validated against an example recipe manifest), shallow git clone/pull poller, manual/webhook sync trigger updating `images` + `image_tags` and queueing builds on commit change. | `go test -race -v ./internal/gitsync/...` against local temp bare git repo with commit updates. |
| **2C: API & Main Wiring** | M1–M4 | `internal/api/`, `cmd/fastfarm/` | All node-facing & management HTTP routes, SSE `/api/v1/events`, asset streaming with Range support, 90s offline heartbeat sweeper, startup banner matching `GETTING_STARTED.md` verbatim, embedded `web/dist/` serving. | `go test -race -v ./internal/api/... ./cmd/...` exercising full HTTP lifecycle via `httptest`. |

---

### Wave 3 — Packaging & End-to-End Verification *(Serial Integration)*

1. **Track 3A — Multi-Stage `Dockerfile` & Asset Bundling**:
   - Stage 1: Build `web/dist/` (Node)
   - Stage 2: Build static `fastfarm` Go binary (embedding `web/dist/`)
   - Stage 3: Build Discovery OS (`vmlinuz` + `initrd.img`) and bundle `undionly.kpxe` + `ipxe.efi`
   - Stage 4: Final runtime image containing `fastfarm`, `skopeo`, `buildah`, `squashfs-tools`, Discovery OS, and iPXE bootloaders for `linux/amd64` and `linux/arm64`.
2. **Track 3B — End-to-End Contract Verification**:
   - Boot container via `docker compose up -d` and assert startup log banner matches `GETTING_STARTED.md`.
   - Automated E2E simulation script verifying:
     1. `GET /api/v1/pxe/health` returns all green + Option `66`/`67`.
     2. Unknown MAC `GET /boot/{mac}.ipxe` → Discovery script (`discovering`) + SSE event.
     3. `POST /api/v1/checkin` with NVIDIA GPU JSON → node registered, `#nvidia` extracted, image assigned.
     4. Known MAC `GET /boot/{mac}.ipxe` → assigned image script (`booting`).
     5. `POST /api/v1/nodes/{mac}/ready` → node `online` with live IP.
     6. Heartbeat silence (>90s, shortened in test config) → transitions to `offline`.
     7. `DELETE /api/v1/nodes/{id}` → subsequent `/boot/{mac}.ipxe` serves Discovery OS again.
   - Optional manual/QEMU PXE smoke test on a Linux VM network.

---

## 5. How to Execute Changes (Modern Agent Workflow)

With the greenfield MVP waves complete, ongoing work transitions from monolithic wave buildout to **Plan-First Feature Slices** (matching the pattern established in [docs/PLANS/logs-page.md](./PLANS/logs-page.md)):

1. **Plan First (`docs/PLANS/<feature>.md`)**:
   - Write a short, concrete design/execution plan before coding non-trivial features: scope, contract changes (`internal/core` / schema / API DTOs), disjoint file ownership per parallel track (if any), and explicit exit verification gates.
   - Review the plan against [GETTING_STARTED.md](./GETTING_STARTED.md), [CUSTOM_IMAGES.md](./CUSTOM_IMAGES.md), [DESIGN_SPEC.md](./DESIGN_SPEC.md), and [UI_LAYOUT.md](./UI_LAYOUT.md).
2. **Execute in Isolated Branches/Worktrees**:
   - Run single-track fixes directly, or fan out multi-track features across disjoint paths in separate worktrees using the **Coordinator + Specialized Workers + Verifier** model.
   - Update normative docs in the same PR/slice whenever user-facing behavior or contracts change (`CONTRIBUTING.md` Rule 1).
3. **Deterministic Verification Gates**:
   - Automated (fast CI — [.github/workflows/ci.yml](../.github/workflows/ci.yml)): `gofmt`, `go vet ./...`, `go test -race ./...`, `./packaging/check-discovery-drift.sh`, and `npm run typecheck && npm run build` (when `web/` changes).
   - Heavy E2E CI ([.github/workflows/e2e-heavy.yml](../.github/workflows/e2e-heavy.yml), triggered on `staging` / `e2e/**` pushes and `workflow_dispatch`; [docs/PLANS/ci-heavy-e2e.md](./PLANS/ci-heavy-e2e.md)): real Linux `netns` DHCP/NAT/rogue-DHCP tests (`internal/dhcp`), Playwright headless browser smoke suite (`test/ui`), and real QEMU PXE boots across `x86_64-uefi`, `x86_64-bios`, and `arm64-uefi` (`test/qemu`).
   - **Live Hardware / VM Smoke Gate** *(required for any TFTP, iPXE, Discovery OS, initramfs, or default-image change)*:
     - [x] `x86_64` UEFI: TFTP `OACK` → `ipxe-x86_64.efi` → `autoexec.ipxe` → Discovery OS → `checkin` → `default-x86_64` → `switch_root` → `sshd` reachable (verified on live hardware + QEMU/KVM CI)
     - [x] `x86_64` UEFI: SSH public key injection (`HealthBar` → `/boot/ssh_pubkey` → `ssh root@<ip>`) + green **Online** status verified (live hardware + QEMU/KVM CI)
     - [x] `x86_64` Legacy BIOS (`undionly.kpxe` + Option 175 `autoexec.ipxe`): full Discovery → `default-x86_64` → **Online** + SSH verified via automated QEMU/KVM CI (run `50574937195`)
     - [x] `arm64` UEFI (`ipxe-arm64.efi`): full Discovery → `default-arm64` → **Online** + SSH verified via automated QEMU CI on `ubuntu-24.04-arm` (run `50574937195`)
     - [x] Custom Containerfile / Git-synced image build → tag match → boot → **Online** (verified with `alpine-compute`, `ubuntu-24.04` LTS + `systemd`, and framebuffer `doom` via [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images))
     - [x] One-shot in-band **Reboot OS**: Alpine 3.23 `default-x86_64` boot → **Online** → pin new image → **Reboot OS** → PXE-boot into pinned image without SSH or BMC (verified on live `x86_64` hardware + Playwright/QEMU CI)
     - [x] Kubernetes Slice A + NVIDIA GPU Operator (Slice B): 5-node Proxmox `x86_64` cluster (`k8s-nvidia-x86_64` with RTX 3070 VFIO passthrough, `cpu: host`) → `ready` (`gpu_capacity=1`) → downloaded kubeconfig → `nvidia-cuda-validator` & `pod/nvidia-smi` passed, with full `cluster:` and `node[<mac>] k8s-agent:` visibility in container logs and `/logs`

---

## 6. Post-MVP Execution Queue

### Priority 1 — Mixed-Arch PXE (`x86_64` + `arm64` from Any Host) *(Merged — QEMU CI Verified)*
- Execution plan: [docs/PLANS/mixed-arch-pxe.md](./PLANS/mixed-arch-pxe.md) — ✅ **implemented & merged to `main`** (Tracks 0–D + review fixes `e16afdc`/`3fb2688` + Option 175 BIOS loop-breaker, CI + heavy QEMU CI green); user guide: [docs/MIXED_ARCH_PXE.md](./MIXED_ARCH_PXE.md).
- Decouples target node architecture from the FastFarm host architecture via CI-prebuilt dual-arch Discovery OS & `default` bundles (hash-cached layers), arch-aware `autoexec.ipxe` (`?arch=${arch}` with 64-bit Legacy BIOS `cpuid` detection), two standard per-arch built-in rows (`default-x86_64` + `default-arm64`), and Option 66/67/93/175 per-arch DHCP guidance.
- **Verified in Heavy CI**: `x86_64-uefi`, `x86_64-bios`, and `arm64-uefi` all boot end-to-end through Discovery → `default-<arch>` → **Online** → `ssh uname -m` in [e2e-heavy.yml](../.github/workflows/e2e-heavy.yml). Physical bare-metal `arm64` & Legacy BIOS checks remain optional hardware confirmation.

### On-Demand Image Builds & Serialized Build Queue (PR 1 of 2) *(Merged on `main`)*
- Execution plan: [docs/PLANS/on-demand-builds.md](./PLANS/on-demand-builds.md) — ✅ **merged on `main`**: lazy Git recipe registration, a strictly single-worker FIFO build queue (`concurrency = 1`), demand-driven first builds for pins/clusters/check-ins/PXE boots, manual-only rebuilds for upstream commits (`built_commit` / `Update available`), and 30-second iPXE wait/retry behavior.

### Inventory YAML Export / Import, Pending Pins & Pre-Seeded Nodes (PR 2 of 2) *(Merged on `main`)*
- Execution plan: [docs/PLANS/inventory-yaml.md](./PLANS/inventory-yaml.md) — ✅ **merged on `main`**: deterministic nodes-only YAML export, strict bounded dry-run/atomic import, password-safe BMC backups (IP/hostname), pending image-name pins resolved by image create/rename/Git sync, and pre-seeded Discovery that preserves operator configuration. The Inventory UI includes YAML dialogs, pending badges/clearing, and pre-seeded hardware placeholders.

### Alpine 3.23 + Grace Blackwell / Datacenter NIC Drivers *(Merged on `main`)*
- Execution plan: [docs/PLANS/alpine323-blackwell-nics.md](./PLANS/alpine323-blackwell-nics.md) — ✅ **merged on `main`**: upgraded Discovery OS and built-in `default` images to Alpine 3.23 (Linux 6.18.71) with `mlx5_core` (ConnectX-7/8, BlueField-3), `r8169` + `linux-firmware-rtl_nic` (DGX Spark RTL8127), `i40e`, `ice`, `bnxt_en`, `bnx2x`, `tg3`, and multi-NIC `FF_MAC`/`BOOTIF` + `carrier == 1` DHCP prioritization (verified in 7/7 Heavy CI jobs; physical Blackwell/ConnectX hardware check optional).

### One-Shot In-Band OS Reboot & `fastfarm-ready` Sync *(Merged & Live-Verified)*
- Execution plan: [docs/PLANS/in-band-reboot-and-ready-sync.md](./PLANS/in-band-reboot-and-ready-sync.md) — ✅ **merged on `main` & live-verified**: zero-SSH / no-BMC **Reboot OS** control in Node Inventory (`POST`/`DELETE /api/v1/nodes/{id}/reboot`), atomic one-shot `reboot_requested: true` delivery on `/ready`, unified `fastfarm-ready.sh` with Time Management + systemd/non-systemd reboot parity across `FastFarm` and all 8 `svyourmom/fastfarm-images` recipes (verified in 7/7 Heavy CI jobs and on live `x86_64` hardware: boot → **Online** → pin → **Reboot OS** → re-image).

### Clustering Multi-Select Picker & Inventory Bulk Operations *(Merged & Live-Verified)*
- Execution plan: [docs/PLANS/cluster-picker-and-inventory-bulk-actions.md](./PLANS/cluster-picker-and-inventory-bulk-actions.md) — ✅ **merged on `main`** (`cb27223`, Heavy CI + Playwright green): replaces raw MAC assignment on `/clustering` with a polling-safe multi-select unassigned node picker (auto CP + GPU image override defaults, inline/bulk **Reboot pending**), adds multi-select bulk actions on `/inventory` (tags, pin image, in-band reboot, disable/enable), and fixes `disabled → discovering` re-enable.

### Unified Container & Node Agent Logging *(Merged & Live-Verified)*
- Execution plan: [docs/PLANS/unified-container-logging.md](./PLANS/unified-container-logging.md) — ✅ **merged on `main` & live-verified** (`29cee38` + `47a13bf`; `fastfarm-images` `6916bbe`): streams build subprocess output, logs structured `cluster:`, `gitsync:`, `plugin:`, `build:`, and `node[<mac>]` lifecycle events into container stderr + `/logs` (with prefix filter chips and `POST /api/v1/nodes/{mac}/logs` rate-limited node log ingest from `k8s-agent`).

### Small v1.0 Remaining Checks & QoL
- ✅ Done: **Legacy BIOS (`undionly.kpxe`)** and **`arm64` UEFI** automated QEMU boot gates verified green in [e2e-heavy.yml](../.github/workflows/e2e-heavy.yml).
- ✅ Done: `discovery/init` now polls `POST /api/v1/checkin` with a capped backoff (`FF_NO_IMAGE_WAIT`, default 300 s) when the checkin succeeds but no image is assigned yet, avoiding tight bootloops while `default` builds on first launch.

### v2+ Roadmap Slices (from [DESIGN_SPEC.md §9](./DESIGN_SPEC.md#9-future-roadmap-v2))
1. **Time Management (`/time`)** — ✅ merged on `main` (PR #23): cluster time source of truth, per-node skew telemetry, stateless NTP config, opt-in hardware RTC sync (live-hardware verification gate open).
2. **Built-In DHCP, DNS & NAT Gateway (2-NIC Head-Node Mode)** — ✅ merged on `main` (`919dd83` + `AF_PACKET`/5s rogue-DHCP & Option 175 fixes): opt-in (`FF_DHCP_ENABLED=true`, off by default) managed `dnsmasq` DHCPv4 + Option 93/175 mixed-arch PXE + DNS forwarding + scoped IPv4 NAT masquerade on an explicit isolated cluster NIC (`FF_DHCP_INTERFACE`), guarded by five fail-closed rogue-DHCP protections. Design contract: [docs/DHCP_GATEWAY.md](./DHCP_GATEWAY.md); execution plan: [docs/PLANS/builtin-dhcp-gateway.md](./PLANS/builtin-dhcp-gateway.md) (verified in Linux `netns` + QEMU heavy CI; physical 2-NIC hardware smoke gate open).
3. **Kubernetes (K8s) Clustering (`/clustering`)** — Day-1 cluster bootstrapping with NVIDIA/AMD GPU Operator add-ons.
   - **Slice A (k3s MVP)**: [docs/PLANS/kubernetes-clustering.md](./PLANS/kubernetes-clustering.md) — ✅ merged on `main` & **live-verified** (5-node Proxmox cluster + downloaded kubeconfig + `kubectl` workload); operator guide: [docs/KUBERNETES.md](./KUBERNETES.md).
   - **Slice B (NVIDIA CUDA & AMD ROCm GPU Operators + Demo GPU Images + Website Sync)**: [docs/PLANS/kubernetes-gpu-operators.md](./PLANS/kubernetes-gpu-operators.md) — ✅ merged on `main`; **NVIDIA CUDA path live-verified** (RTX 3070 VFIO passthrough, `gpu_capacity=1`, `nvidia-cuda-validator`, `pod/nvidia-smi`); heterogeneous Alpine CP + Ubuntu GPU worker, add-on toggle/`values_yaml`, and AMD ROCm live-hardware gates remain open; operator guide: [docs/KUBERNETES.md §6](./KUBERNETES.md).
   - **Slice C (Lifecycle & Scale)** *(planned)*: cordon/drain, cluster teardown & upgrades via re-provision, HA multi-control-plane, `arm64` k3s image.
   - **Slice D (Additional Flavors & Operators)** *(planned)*: Talos/kubeadm `#k8s` recipes, InfiniBand/RDMA network operator, generic Helm catalog.
4. **Image Import/Export, Auto-Netboot Injection & Log Export** — QCOW2/raw ingest, `.tar.zst` bundles, automatic initramfs/agent injection into standard distro Containerfiles, filtered log export/shipping.
5. **Custom Discovery Probes** — Drop-in `/data/probes/` scripts executed during Discovery OS boot for custom hardware/environment tags.
6. **Router Setup Helpers / Vendor API Integrations** — Interactive UniFi/pfSense/MikroTik guides or API integrations for Option 66/67/93 configuration.
7. **Companion Plugin System (Stateless External Executors)** — ✅ merged on `main`: push-registered companion containers (Redfish/IPMI power control, switch networking, BlueField DPU) with authoritative node BMC fields (`bmc_ip`/`bmc_user`/`bmc_password`) stored in FastFarm so plugins stay stateless. Normative contract: [docs/PLUGINS.md](./PLUGINS.md); execution plan: [docs/PLANS/plugins.md](./PLANS/plugins.md) (verified in heavy CI run `50726487191`; live `svyourmom/farmhand` companion smoke gate open).

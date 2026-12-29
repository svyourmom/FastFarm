# Plan: Kubernetes Clustering — Slice B (NVIDIA CUDA & AMD ROCm GPU Operators, Demo GPU Images, and Website Sync)

> **Status**: ✅ **Merged & NVIDIA Live-Verified (Slice B)** — Tracks 0, A–E merged on `main`; Track F demo GPU images live in [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images) (`x86_64/k8s-nvidia/`, `x86_64/k8s-rocm/` — NVIDIA 580 / ROCm, prebuilt kernel modules, zero runtime DKMS; the recipe's 580 pin supersedes this plan's original 550 pin, which noble marks transitional). **Live verification**: NVIDIA CUDA gate (§4 #3) passed on a 5-VM Proxmox cluster with VFIO RTX 3070 passthrough (`nvidia-smi` Driver 580.196.11 / CUDA 13.0, `gpu_capacity=1`, `nvidia-cuda-validator` green, and `pod/nvidia-smi` via downloaded kubeconfig). Remaining open §4 gates: heterogeneous Alpine CP + Ubuntu GPU worker (#2), add-on toggle + `values_yaml` checks (#1, #5), and AMD ROCm hardware (#4).
> **Scope**: [docs/PLANS/kubernetes-clustering.md §6](./kubernetes-clustering.md#6-follow-on-slices-out-of-scope-for-rev-1) (Slice B) · [docs/DESIGN_SPEC.md §9.2](../DESIGN_SPEC.md#92-kubernetes-k8s-cluster-bootstrapping) · [docs/UI_LAYOUT.md §4.5](../UI_LAYOUT.md#45-clustering-clustering--wip-in-mvp) · [docs/KUBERNETES.md](../KUBERNETES.md) · `docs/website/` · [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images).

---

## 1. Goal

Turn a Slice A k3s cluster into a **GPU-ready CUDA and/or ROCm Kubernetes cluster** out of the box:

1. Operators enable **NVIDIA GPU Operator (CUDA)** and/or **AMD GPU Operator (ROCm)** directly on a cluster in the **Clustering** page (`/clustering`), with hardware auto-detection from FastFarm's existing `#nvidia` / `#amd` Discovery tags.
2. FastFarm renders pinned k3s `HelmChart` manifests (with the mandatory k3s containerd paths for NVIDIA and `cert-manager` prerequisite for AMD) and serves them to the control-plane `k8s-agent`, which reconciles `/var/lib/rancher/k3s/server/manifests/fastfarm-addons.yaml` and reports live add-on health + allocatable GPU counts back to FastFarm.
3. Operators get **ready-to-sync demo GPU k3s images** (`k8s-nvidia-x86_64` and `k8s-rocm-x86_64`, Ubuntu 24.04 LTS based) in `svyourmom/fastfarm-images`, plus optional per-node image overrides so a lightweight CPU control plane can manage NVIDIA and/or AMD GPU workers in the same cluster.
4. Both the normative docs (`docs/KUBERNETES.md`, `docs/DESIGN_SPEC.md`, `docs/UI_LAYOUT.md`) and the static companion website (`docs/website/`) are updated end to end with GPU setup steps and copy-pasteable CUDA/ROCm verification pods.

**Why demo Ubuntu GPU images are required (not optional):**
Slice A's `k8s-x86_64` image is Alpine 3.20 (musl libc, `linux-firmware-none`). NVIDIA's Linux driver and `nvidia-container-toolkit` require glibc and fail on Alpine/musl, and `linux-firmware-none` strips AMD `amdgpu` firmware blobs. Moreover, compiling kernel drivers via DKMS/KMM in ephemeral RAM on every stateless PXE reboot takes 3–8 minutes per boot and consumes gigabytes of tmpfs. Building pre-baked Ubuntu 24.04 LTS netboot recipes (extending our already live-verified `x86_64/ubuntu-24.04/` image) lets GPU nodes PXE-boot straight into `nvidia.com/gpu` and `amd.com/gpu` scheduling in seconds.

**Explicit non-goals for Slice B:**

- **HA / multi-control-plane** and cluster upgrade orchestration (Slice C).
- **Generic Helm marketplace / arbitrary third-party chart catalog** — Slice B ships a typed, curated two-operator catalog (`nvidia-gpu-operator`, `amd-gpu-operator`, plus auto-rendered `cert-manager` when AMD is enabled) with optional Helm `values.yaml` passthrough.
- **InfiniBand / RDMA network operator (`nvidia/network-operator`)** — natural Slice B.5 / Slice C add-on once GPU operators are live-verified.
- **`arm64` GPU k3s images** — Slice B targets `x86_64` first (matching the demo recipes); the Go/manifest layer is arch-agnostic so `arm64` GPU images drop in later with zero backend changes.
- **Bundling `kubectl`, `helm`, or `client-go` into the FastFarm server** — rejected in favor of k3s's built-in `helm-controller` (see D1).

### Key Design Decisions (Resolved)

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| **D1** | Operator delivery & reconciliation | **Control-plane pull into k3s native `HelmChart` CRDs** (`/var/lib/rancher/k3s/server/manifests/fastfarm-addons.yaml`). FastFarm renders the multi-document YAML at `GET /api/v1/clusters/{id}/addons/manifests?mac={mac}` (with SHA-256 `ETag`); the CP `k8s-agent` polls every 30 s, writes/removes the file atomically when the hash changes, and reports observed status + GPU capacity back via `POST /api/v1/clusters/{id}/addons/status?mac={mac}` using `k3s kubectl`. | Zero new binaries in the FastFarm container (saves ~100 MB of `kubectl`+`helm`), zero `client-go` dependency, preserves FastFarm's "no outbound connections into nodes" trust model (Slice A D7), supports live post-boot enable/disable without rebooting the CP, and leverages k3s's native `helm-controller` retry/reconcile loop. |
| **D2** | Curated add-on catalog & k3s defaults | Two typed add-ons (`nvidia-gpu-operator`, `amd-gpu-operator`) with pinned default chart versions and k3s-safe default values baked in:<br>• **NVIDIA** (`https://helm.ngc.nvidia.com/nvidia`, `gpu-operator`): operator-managed mode sets `toolkit.env` for k3s's `CONTAINERD_CONFIG=/var/lib/rancher/k3s/agent/etc/containerd/config.toml` & `CONTAINERD_SOCKET=/run/k3s/containerd/containerd.sock`, `CONTAINERD_RUNTIME_CLASS=nvidia`, `CONTAINERD_SET_AS_DEFAULT="true"`; preinstalled mode disables the toolkit daemonset because the image bakes the toolkit and uses k3s native runtime detection.<br>• **AMD** (`https://rocm.github.io/gpu-operator`, `gpu-operator-charts`): auto-renders pinned `cert-manager` (`https://charts.jetstack.io`, `crds.enabled=true`) as a prerequisite `HelmChart` in the same manifest bundle. | Prevents the #1 real-world k3s GPU pitfall (NVIDIA toolkit patching `/etc/containerd/config.toml` which k3s ignores) and the #1 AMD Operator pitfall (webhook crashloops when `cert-manager` is missing). |
| **D3** | Driver modes (stateless PXE-first) | Both operators default to **host-provided drivers** (`driver_mode`):<br>• NVIDIA: `preinstalled` (default → `driver.enabled: false`, `toolkit.enabled: false`, with the image-provided toolkit and `FF_K3S_DEFAULT_RUNTIME=nvidia`) or `operator` (`driver.enabled: true`, `toolkit.enabled: true` for vanilla Ubuntu nodes with kernel headers).<br>• AMD: `in-tree` (default → `deviceConfig.spec.driver.enable: false`, `blacklist: false`, uses Ubuntu's in-tree `amdgpu` + firmware) or `kmm` (`driver.enable: true` for Instinct GPUs needing out-of-tree ROCm DKMS builds). | Stateless RAM-booted nodes should not compile kernel modules in tmpfs on every reboot. Host-driver mode boots in seconds while still giving full operator value (device plugin, GFD/NFD labels, DCGM/ROCm metrics exporter, MIG/time-slicing via values override). |
| **D4** | Explicit opt-in + hardware-aware UI recommendation | Add-ons are **disabled by default** on new clusters. FastFarm aggregates member tags (`#nvidia`, `#amd`) in `ClusterDTO` so the UI surfaces a one-click recommendation banner (e.g., *"2 `#nvidia` nodes detected — Enable NVIDIA GPU Operator"*). | Matches FastFarm's non-destructive, explicit opt-in principle (same as Time RTC sync): never silently pulls gigabytes of operator containers onto an airgapped or CPU-only cluster. |
| **D5** | Heterogeneous clusters (optional per-node image override) | Extend `ClusterNodeRequest` with additive `image_id?: string` (defaulting to `cluster.image_id` when omitted). Assigning a node still enforces `node.Arch == image.Arch` and pins `nodes.pinned_image_id` to the chosen image; unassigning clears the pin when it matches either the member's assigned cluster image or `cluster.image_id`. | Real GPU clusters rarely put GPUs on the control plane and often mix NVIDIA and AMD workers. Optional per-node `image_id` lets a tiny Alpine CPU CP (`k8s-x86_64`) manage Ubuntu GPU workers (`k8s-nvidia-x86_64`, `k8s-rocm-x86_64`) without forcing GPU driver images onto the CP, while keeping single-image clusters 100% unchanged. |
| **D6** | Persistence & status telemetry | Migration `004_cluster_addons.sql` adds `cluster_addons` table (`cluster_id`, `addon_id`, `enabled`, `driver_mode`, `chart_version`, `values_yaml`, `status`, `status_message`, `gpu_capacity`, `updated_at`) plus optional `nodes.cluster_image_id` (so unassign knows which pin belongs to the cluster under D5). `values_yaml` is bounded ≤ 32 KB and validated as valid YAML before saving. | Keeps Slice A's `clusters` table untouched and additive; status is persisted from CP telemetry (unlike node heartbeat liveness) because Helm chart reconciliation state lives inside Kubernetes, not in SQLite. |
| **D7** | Demo GPU recipes location | Add `x86_64/k8s-nvidia/` (`k8s-nvidia-x86_64`) and `x86_64/k8s-rocm/` (`k8s-rocm-x86_64`) to **`svyourmom/fastfarm-images`** (and refresh `x86_64/k8s/` with the updated `k8s-agent.sh`), keeping `FastFarm` free of in-repo `examples/images/` (per `95ee1ab`). | Preserves the clean repo boundary: `FastFarm` owns `discovery/k8s-agent.sh` and the contract; `svyourmom/fastfarm-images` owns ready-to-sync OS image recipes. |

---

## 2. Concrete Gaps Addressed

| Priority | Area | Gap | Fix |
| :--- | :--- | :--- | :--- |
| **P0** | Core / Store / API | No way to configure, render, deliver, or track Day-1 GPU operators on a cluster. | Migration `004_cluster_addons.sql`, `internal/k8saddons` manifest renderer, `/api/v1/clusters/{id}/addons*` management + CP-facing endpoints. |
| **P0** | Agent (`discovery/k8s-agent.sh`) | CP exits after uploading kubeconfig; nothing syncs Day-1 manifests or reports operator/GPU readiness back to FastFarm. | Background CP add-on sync + status reporter loop in `k8s-agent.sh` (with dry-run tests in `discovery/agents_test.go`). |
| **P0** | Demo Images (`fastfarm-images`) | Only an Alpine CPU `k8s-x86_64` recipe exists; it cannot load NVIDIA glibc drivers/toolkit and strips AMD firmware. | Add Ubuntu 24.04 LTS `x86_64/k8s-nvidia/` and `x86_64/k8s-rocm/` recipes (building on proven `ubuntu-24.04` initramfs + `systemd`) and update `x86_64/k8s/` with the new `k8s-agent.sh`. |
| **P1** | Heterogeneous clusters | Single `cluster.image_id` forces CPU control planes and NVIDIA/AMD workers onto the exact same OS image. | Optional `image_id` override on `POST /api/v1/clusters/{id}/nodes` (D5) + UI auto-suggest by node `#nvidia`/`#amd` tags. |
| **P1** | Web UI (`ClusteringPage.tsx`) | No GPU operator controls, no visibility into detected `#nvidia`/`#amd` cluster members, no allocatable GPU counts or operator status. | **GPU Operators** card inside `ClusterDetail` (toggles, driver mode, custom `values.yaml`, live status + GPU counts, non-GPU-image warning) + per-node image selector. |
| **P2** | Docs & Static Website | `docs/KUBERNETES.md`, `docs/website/kubernetes.html`, `docs/website/custom-images.html`, and `docs/website/index.html` list GPU operators as unimplemented and have no CUDA/ROCm setup or verification guide. | Full GPU operator workflow, airgap Helm chart mirroring, CUDA & ROCm verification pod manifests, and status sync across `docs/` and `docs/website/`. |

---

## 3. Parallel Track Breakdown & File Ownership

**Track 0** lands first (serial contract freeze). **Tracks A–F** then have strictly disjoint per-file ownership and can execute in parallel worktrees (Track F runs in the companion `svyourmom/fastfarm-images` repo once `discovery/k8s-agent.sh` from Track C is finalized).

### Track 0 — Contract Freeze *(Serial; merges before Tracks A–E fan out)*

Freezes every shared Go type, DTO, migration, and TypeScript interface.

- **Owned paths**:
  - `internal/core/types.go`
  - `internal/core/dto.go`
  - `internal/core/ports.go`
  - `internal/store/migrations/004_cluster_addons.sql` *(new)*
  - `web/src/api/types.ts`
- **Deliverables**:
  1. `internal/core/types.go`:
     - `ClusterAddonID` (`AddonNvidiaGPU = "nvidia-gpu-operator"`, `AddonAMDGPU = "amd-gpu-operator"`) + `Valid()`.
     - `AddonDriverMode` (`DriverModePreinstalled = "preinstalled"`, `DriverModeOperator = "operator"`, `DriverModeInTree = "in-tree"`, `DriverModeKMM = "kmm"`) + `ValidFor(addon ClusterAddonID) bool` + `DefaultDriverMode(addon ClusterAddonID)`.
     - `AddonStatus` (`AddonDisabled = "disabled"`, `AddonPending = "pending"`, `AddonInstalling = "installing"`, `AddonReady = "ready"`, `AddonDegraded = "degraded"`).
     - `ClusterAddon` entity struct + `ClusterAddonPatch` + `ClusterAddonStatusReport`.
  2. `internal/core/dto.go` (all additive, `omitempty` where needed):
     - `ClusterAddonDTO`: `{addon_id, enabled, driver_mode, chart_version, values_yaml, status, status_message, gpu_capacity, updated_at}`.
     - `UpdateClusterAddonRequest`: `{enabled?, driver_mode?, chart_version?, values_yaml?}` (validates YAML & ≤ 32 KB).
     - `AddonStatusUpdateRequest`: `{addons: []AddonStatusReportDTO}` (posted by CP `k8s-agent`).
     - Extend `ClusterDTO` additively with `NvidiaNodes int`, `AMDNodes int`, `Addons []ClusterAddonDTO` (omitempty).
     - Extend `ClusterNodeRequest` additively with `ImageID string` (`json:"image_id,omitempty"`).
     - Extend `ClusterNodeDTO` additively with `ImageID string`, `ImageName string` (omitempty).
  3. `internal/core/ports.go`: add `ClusterAddonStore` methods (`ListClusterAddons`, `UpsertClusterAddon`, `UpdateClusterAddonStatus`) to `Store` (or `ClusterStore`).
  4. `internal/store/migrations/004_cluster_addons.sql`: `cluster_addons` table + additive `ALTER TABLE nodes ADD COLUMN cluster_image_id TEXT REFERENCES images(id) ON DELETE SET NULL;`.
  5. `web/src/api/types.ts`: mirror all new DTO types 1:1.
- **Exit Gate**: `gofmt -l .`, `go vet ./...`, `go test -race ./internal/core/...`, `cd web && npm run typecheck`.

### Track A — Store & Manifest Renderer

- **Owned paths**:
  - `internal/k8saddons/render.go` *(new)*, `internal/k8saddons/render_test.go` *(new)*
  - `internal/store/clusters.go`, `internal/store/clusters_test.go`, `internal/store/db.go` (migration `004` registration only)
- **Deliverables**:
  1. `internal/k8saddons/render.go`: pure, deterministic renderer turning enabled `[]core.ClusterAddon` into a multi-document Kubernetes YAML bundle of `Namespace` + `helm.cattle.io/v1` `HelmChart` resources plus its SHA-256 digest:
     - Pinned default chart versions + repo URLs (`https://helm.ngc.nvidia.com/nvidia`, `https://rocm.github.io/gpu-operator`, `https://charts.jetstack.io`) with optional airgap mirror overrides (`FF_HELM_NVIDIA_REPO`, `FF_HELM_AMD_REPO`, `FF_HELM_CERTMANAGER_REPO`).
     - NVIDIA operator-managed k3s `toolkit.env` (`CONTAINERD_CONFIG`, `CONTAINERD_SOCKET`, `CONTAINERD_RUNTIME_CLASS`, `CONTAINERD_SET_AS_DEFAULT`) + `driver.enabled`/`toolkit.enabled` per `driver_mode`; preinstalled mode omits the toolkit daemonset.
     - AMD automatic `cert-manager` prerequisite `HelmChart` (`crds.enabled: true`) + `deviceConfig.spec.driver.enable` / `blacklist` per `driver_mode`.
     - Clean YAML merge of optional `values_yaml` user overrides on top of defaults (using existing `gopkg.in/yaml.v3` — zero new Go dependencies!), rejecting malformed YAML or unknown/disallowed top-level injection.
     - Empty slice (all add-ons disabled) renders empty string + empty digest (signals CP agent to remove `/var/lib/rancher/k3s/server/manifests/fastfarm-addons.yaml`).
  2. `internal/store/clusters.go`:
     - Implement `ListClusterAddons`, `UpsertClusterAddon`, `UpdateClusterAddonStatus` (cascade-deleted on cluster delete).
     - Populate `NvidiaNodes` and `AMDNodes` counts per cluster (batched SQL query alongside `AllClusterLiveness`, preserving `f4a4cfa`'s batched list-view pattern).
     - Support per-node `image_id` override on `AssignClusterNode` (persisting `nodes.cluster_image_id` + pinning `nodes.pinned_image_id`), and clean pin rollback on unassign/cluster-delete.
  3. Unit tests: YAML parseability of every rendered manifest combination (NVIDIA preinstalled/operator, AMD in-tree/kmm, both enabled together, custom `values_yaml` merge, airgap mirror override, all disabled), plus store CRUD & heterogeneous pin rollback tests.
- **Exit Gate**: `go test -race ./internal/k8saddons/... ./internal/store/...`, `gofmt`, `go vet`.

### Track B — API Handlers & Route Audit

- **Owned paths**:
  - `internal/api/cluster_handlers.go`, `internal/api/cluster_test.go`, `internal/api/server.go`, `test/e2e/audit_routes_test.go`
- **Routes**:
  - Management (UI):
    - `GET /api/v1/clusters/{id}/addons` — list add-on configs + live statuses (returns both catalog entries with defaults even before first edit).
    - `PUT /api/v1/clusters/{id}/addons/{addon_id}` — enable/disable, set `driver_mode`, `chart_version`, or `values_yaml` (validates addon ID, driver mode compatibility, YAML syntax, ≤ 32 KB; resets status to `pending` when enabled or `disabled` when disabled).
    - Extend `POST /api/v1/clusters/{id}/nodes` to honor optional `image_id` (checking existence + `node.Arch == image.Arch` just like `cluster.ImageID`).
  - Node-facing (CP MAC-verified, same trust model as kubeconfig upload):
    - `GET /api/v1/clusters/{id}/addons/manifests?mac={mac}` — returns rendered YAML (`text/yaml`) + `ETag: "<sha256>"` (`204 No Content` when no add-ons are enabled; `403` if caller MAC is not the cluster's CP; `304 Not Modified` on `If-None-Match` hit).
    - `POST /api/v1/clusters/{id}/addons/status?mac={mac}` — CP agent posts observed HelmChart status + allocatable GPU counts (`403` if caller MAC is not the cluster's CP).
- **Exit Gate**: `go test -race ./internal/api/... ./test/e2e/...`, `gofmt`, `go vet`.

### Track C — Control-Plane Agent Add-On Reconciler (`discovery/k8s-agent.sh`)

- **Owned paths**:
  - `discovery/k8s-agent.sh`, `discovery/agents_test.go`
- **Deliverables**:
  1. Keep `k8s-agent.sh` 100% POSIX sh / BusyBox ash and **zero single-quote characters** (preserving the Containerfile `printf` embedding contract).
  2. After `upload_kubeconfig` succeeds on the `control-plane` role, instead of exiting immediately, run a lightweight background reconciler loop (interval `FF_K8S_ADDON_SYNC_SEC`, default `30`, `FF_K8S_ADDON_RUNS` test hook):
     - Fetch `GET $base/api/v1/clusters/$cluster_id/addons/manifests?mac=$mac` (sending `If-None-Match` with last applied SHA-256).
     - On `200`: write atomically (`tmp` + `mv`) to `${FF_K3S_MANIFEST_DIR:-/var/lib/rancher/k3s/server/manifests}/fastfarm-addons.yaml`.
     - On `204`: remove `fastfarm-addons.yaml` if present (k3s `helm-controller` cleanly uninstalls the HelmChart releases).
     - On `304` or transient network error: leave current file untouched and retry next tick.
     - Probe cluster state via `$k3s_bin kubectl`:
       - Inspect `HelmChart` / Helm install job status in `kube-system` for `fastfarm-nvidia-gpu-operator` and `fastfarm-amd-gpu-operator` (`installing` / `ready` / `degraded` + message).
       - Sum `.status.allocatable["nvidia.com/gpu"]` and `.status.allocatable["amd.com/gpu"]` across `Ready` nodes.
       - POST JSON to `POST $base/api/v1/clusters/$cluster_id/addons/status?mac=$mac`.
  3. New dry-run knobs: `FF_K3S_MANIFEST_DIR` (temp dir in tests), `FF_K8S_ADDON_SYNC_SEC`, `FF_K8S_ADDON_RUNS` (stop after N ticks in tests), fake `k3s` stub in `agents_test.go` verifying 200 write → 304 no-op → 204 delete → status POST payload.
- **Exit Gate**: `sh -n discovery/k8s-agent.sh`, zero single-quote check (`! grep -q "'" discovery/k8s-agent.sh`), `go test -race ./discovery/...`.

### Track D — Web UI (`ClusteringPage.tsx`)

- **Owned paths**:
  - `web/src/pages/ClusteringPage.tsx`, `web/src/api/client.ts`, `web/src/api/mocks.ts`, `web/src/api/mocks.stub.ts`
- **Deliverables**:
  1. `web/src/api/client.ts`: add `listClusterAddons(clusterId)` and `updateClusterAddon(clusterId, addonId, body)`; update `assignClusterNode` to accept optional `image_id`.
  2. `ClusteringPage.tsx`:
     - **Hardware detection banner** inside `ClusterDetail`: when `cluster.nvidia_nodes > 0` or `cluster.amd_nodes > 0` and the matching operator is disabled, show a non-intrusive cyan banner with a one-click **Enable** button.
     - **GPU Operators section** inside `ClusterDetail`: two clean cards (**NVIDIA GPU Operator (CUDA)** and **AMD GPU Operator (ROCm)**), each showing:
       - Enable / Disable toggle
       - Status pill (`disabled` / `pending` / `installing` / `ready` / `degraded`) + live GPU capacity badge (e.g. `4 × nvidia.com/gpu`) + status message tooltip/subtext
       - Driver mode selector (`Pre-installed host driver (Recommended)` vs `Operator-managed` / `In-tree amdgpu (Recommended)` vs `KMM out-of-tree`)
       - Collapsible **Advanced Helm values (`values.yaml`)** editor + Save button
       - Inline warning if enabled while GPU-tagged members are pinned to an image lacking `#nvidia` / `#amd` (e.g., plain Alpine `k8s-x86_64`).
     - **Per-node image override** in the Assign Node form: optional image dropdown defaulting to *"Cluster default (`<name>`)"*, auto-highlighting matching `#k8s` + `#nvidia` / `#amd` images when a discovered GPU node's MAC is entered, and showing each member's pinned image in the Members table.
     - Cluster list cards show compact GPU badges when `gpu_capacity > 0` or an operator is enabled.
  3. Update mock fixtures in `mocks.ts` / `mocks.stub.ts` (keeping production bundle stripped via `mocks.stub.ts`).
- **Exit Gate**: `cd web && npm run typecheck && npm run build`.

### Track E — Documentation & Static Website (`docs/` + `docs/website/`)

- **Owned paths**:
  - `docs/KUBERNETES.md`, `docs/DESIGN_SPEC.md` (§9.2), `docs/UI_LAYOUT.md` (§4.5), `docs/WORK_PLAN.md` (§6)
  - `docs/website/kubernetes.html`, `docs/website/custom-images.html`, `docs/website/index.html`
- **Deliverables**:
  1. **`docs/KUBERNETES.md`**:
     - New **GPU Operators (NVIDIA CUDA & AMD ROCm)** section explaining:
       - Why GPU workers use Ubuntu 24.04 LTS recipes (`k8s-nvidia-x86_64`, `k8s-rocm-x86_64`) while a lightweight Alpine `k8s-x86_64` control plane can manage them via per-node image override.
       - Enabling NVIDIA/AMD operators on the Clustering page, choosing driver mode (`preinstalled`/`in-tree` vs `operator`/`kmm`), and optional Helm `values.yaml` overrides (e.g. time-slicing / MIG).
       - Copy-pasteable **CUDA smoke test** (`nvidia-smi` / `vectoradd` pod requesting `nvidia.com/gpu: 1`) and **ROCm smoke test** (`rocminfo` / `rocm-smi` pod requesting `amd.com/gpu: 1`).
       - Airgap Helm repository mirroring (`FF_HELM_*_REPO` env vars) and GPU troubleshooting table (missing `/dev/nvidia*`, `/dev/kfd` permissions, `cert-manager` wait on AMD, k3s containerd socket mismatch).
     - Update API reference table with the 4 new `/addons*` endpoints and `k8s-agent.sh` knobs table.
  2. **`docs/website/kubernetes.html`**:
     - Remove *"NVIDIA/AMD GPU operator day-1 add-ons"* from the "Not included yet" callout.
     - Add a plain-language **GPU Clusters (NVIDIA CUDA & AMD ROCm)** walkthrough covering syncing `k8s-nvidia-x86_64` / `k8s-rocm-x86_64`, heterogeneous CP + GPU worker assignment, toggling the operators in the UI, and running the CUDA / ROCm verification pods.
     - Sync the API reference, agent knobs, and troubleshooting table to match `docs/KUBERNETES.md`.
  3. **`docs/website/custom-images.html` & `docs/website/index.html`**:
     - List `k8s-x86_64`, `k8s-nvidia-x86_64`, and `k8s-rocm-x86_64` under ready-to-sync recipes in `svyourmom/fastfarm-images`.
     - Update the **Project status** note on `index.html` to reflect GPU operator support.
  4. **`docs/DESIGN_SPEC.md` §9.2, `docs/UI_LAYOUT.md` §4.5, `docs/WORK_PLAN.md` §6**: sync implemented Slice B status (CONTRIBUTING Rule 1).
- **Exit Gate**: link check across `docs/` and `docs/website/`, HTML validity check, `git diff` review.

### Track F — Demo GPU Images (`svyourmom/fastfarm-images` repo; runs after Track C freezes `k8s-agent.sh`)

- **Owned paths** *(in `https://github.com/svyourmom/fastfarm-images`)*:
  - `x86_64/k8s/Containerfile` *(refresh embedded `k8s-agent.sh` with Track C's CP addon reconciler)*
  - `x86_64/k8s-nvidia/image.yaml` + `x86_64/k8s-nvidia/Containerfile` *(new)*
  - `x86_64/k8s-rocm/image.yaml` + `x86_64/k8s-rocm/Containerfile` *(new)*
  - `README.md` *(document both GPU k3s recipes and prerequisites)*
- **Recipe specifications**:
  1. **`x86_64/k8s-nvidia/` (`k8s-nvidia-x86_64`)**:
     - Base: `ubuntu:24.04` (reusing the proven `x86_64/ubuntu-24.04/` netboot `busybox-static` initramfs + `systemd` PID 1 + `systemd-networkd` + `openssh-server` + `fastfarm-ready.service` pattern).
     - Packages: `linux-image-generic`, `nvidia-headless-550-open` (or `nvidia-headless-550-server-open`) + `nvidia-utils-550` (pre-compiled kernel modules matching Ubuntu's `linux-image-generic` — zero runtime DKMS compilation!), `curl`, `iptables`, `socat`, `conntrack`.
     - Kernel/init setup: `systemd` loads `overlay`, `br_netfilter`, `nvidia`, `nvidia_uvm`, `nvidia_modeset`, enables `net.ipv4.ip_forward=1` & `net.bridge.bridge-nf-call-iptables=1`, mounts dedicated tmpfs for `/var/lib/rancher` and `/var/lib/kubelet`, and runs `k8s-agent.service` (embedding Track C's `discovery/k8s-agent.sh` reading `FF_*` from `/proc/cmdline`).
     - Pinned `k3s` binary (`FF_K3S_VERSION` + `FF_K3S_SHA256`, matching `x86_64/k8s/`).
     - `image.yaml`: `name: k8s-nvidia-x86_64`, `arch: x86_64`, `priority: 10`, `tags: ["#k8s", "#nvidia"]`, `required_tags: ["#k8s", "#nvidia"]`, `kernel_args: "console=tty0 console=ttyS0,115200"`.
     - Note in README: `nvidia-*-open` supports Turing (RTX 20xx / T4) and newer (Ampere, Ada, Hopper, Blackwell); provide a build-arg `FF_NVIDIA_FLAVOR` (default `550-open`, overridable to `550` for Pascal/Volta) so older GPUs work too.
  2. **`x86_64/k8s-rocm/` (`k8s-rocm-x86_64`)**:
     - Base: `ubuntu:24.04` (same netboot initramfs + `systemd` base).
     - Packages: `linux-image-generic`, `linux-firmware` (or `firmware-amd-graphics` / AMD-only firmware copy so the squashfs stays lean instead of shipping Wi-Fi/Intel/Nvidia blobs — copy `/lib/firmware/amdgpu` cleanly!), `curl`, `iptables`, `socat`, `conntrack`, `libnuma1`.
     - Kernel/init setup: loads `overlay`, `br_netfilter`, `amdgpu`, ensures `/dev/kfd` and `/dev/dri/renderD*` exist, mounts dedicated tmpfs for `/var/lib/rancher` and `/var/lib/kubelet`, runs `k8s-agent.service`.
     - Pinned `k3s` binary (`FF_K3S_VERSION` + `FF_K3S_SHA256`).
     - `image.yaml`: `name: k8s-rocm-x86_64`, `arch: x86_64`, `priority: 10`, `tags: ["#k8s", "#amd"]`, `required_tags: ["#k8s", "#amd"]`, `kernel_args: "console=tty0 console=ttyS0,115200"`.
  3. **`x86_64/k8s/` (`k8s-x86_64`)**:
     - Re-embed updated `discovery/k8s-agent.sh` so an Alpine CPU control-plane node runs the add-on manifest reconciler and status reporter loop for GPU workers.
- **Exit Gate**: build all three `Containerfile`s via FastFarm's `buildah` builder (or `docker build`) and verify `/boot/vmlinuz*`, `/boot/initrd*`, `/usr/local/bin/k3s`, `/usr/local/bin/k8s-agent`, and driver modules (`modinfo nvidia` / `modinfo amdgpu`) exist in the built rootfs; validate every `image.yaml` against `gitsync.ParseManifest`.

---

## 4. End-to-End Live Verification Gate (Post-Merge)

Required before marking Slice B complete on real hardware/VMs:

1. **Manifest sync without GPU hardware (VM smoke gate)**:
   - Boot a 1-CP (`k8s-x86_64`) cluster in a VM, enable `nvidia-gpu-operator` in the UI, confirm `/var/lib/rancher/k3s/server/manifests/fastfarm-addons.yaml` appears on the CP within 30 s, `k3s kubectl get helmchart -n kube-system` shows `fastfarm-nvidia-gpu-operator`, and disabling the toggle removes the file and cleans up the release.
   - Repeat with `amd-gpu-operator` and verify `cert-manager` installs first and AMD GPU Operator reconciles cleanly.
2. **Heterogeneous CP + GPU worker assignment**:
   - Assign a CPU node as `control-plane` (`k8s-x86_64`) and a `#nvidia` (or `#amd`) node as `worker` with per-node image override (`k8s-nvidia-x86_64` or `k8s-rocm-x86_64`); confirm each boots its assigned image and joins the same cluster.
3. **NVIDIA CUDA live gate (bare-metal or VFIO GPU passthrough)**:
   - Boot `k8s-nvidia-x86_64` worker; confirm `nvidia-smi` works over SSH, `ClusteringPage` reports `ready` + `N × nvidia.com/gpu`, and the CUDA `vectoradd` / `nvidia-smi` verification pod succeeds (`Completed`, exit 0).
4. **AMD ROCm live gate (bare-metal or VFIO GPU passthrough)**:
   - Boot `k8s-rocm-x86_64` worker; confirm `/dev/kfd` + `/dev/dri/renderD*` exist, `ClusteringPage` reports `ready` + `N × amd.com/gpu`, and the ROCm `rocminfo` verification pod succeeds (`Completed`, exit 0).
5. **Custom `values.yaml` & error visibility**:
   - Save a malformed YAML override → rejected with HTTP 400 before persistence.
   - Save a valid override (e.g. NVIDIA time-slicing config or custom tag) → `ETag` changes, CP updates `fastfarm-addons.yaml`, HelmChart reconciles.

---

## 5. Risks & Mitigations

| Risk | Impact | Mitigation |
| :--- | :--- | :--- |
| NVIDIA GPU Operator patches `/etc/containerd/config.toml` instead of k3s's path | GPU pods fail with `unknown runtime nvidia` or no GPU visible | Hardcode k3s `CONTAINERD_CONFIG` and `CONTAINERD_SOCKET` in `internal/k8saddons/render.go` defaults and unit-test them explicitly. |
| AMD GPU Operator webhooks fail without `cert-manager` | `kube-amd-gpu` pods crashloop forever | Automatically include a pinned `cert-manager` `HelmChart` whenever `amd-gpu-operator` is enabled (D2). |
| Pre-baked Ubuntu GPU images grow large (NVIDIA driver + `linux-firmware` can add 400–800 MB) | Longer HTTP squashfs download & higher RAM usage on boot | Use `nvidia-headless-*` (no X11/desktop libs) for NVIDIA, strip non-`amdgpu` firmware blobs for ROCm, compress with `mksquashfs -comp zstd`, and note minimum recommended node RAM (≥ 4 GB for GPU k3s nodes; ≥ 8 GB recommended) in docs and `README.md`. |
| `nvidia-*-open` kernel module does not support pre-Turing GPUs (GTX 10xx / Pascal / P100 / V100) | Driver fails to bind on older homelab GPUs | Expose `ARG FF_NVIDIA_FLAVOR=550-open` in `x86_64/k8s-nvidia/Containerfile` so operators with Pascal/Volta cards can flip to proprietary `550` with a one-line edit; document clearly in `docs/KUBERNETES.md` and `docs/website/kubernetes.html`. |
| Older `k8s-x86_64` images (built before Track C) lack the CP add-on sync loop | Enabling an add-on stays `pending` forever with no error | UI displays a subtle hint when an add-on stays `pending` for > 2 min ("Rebuild your k8s image with the latest `k8s-agent` if the control plane never reports add-on status"), and Track F updates `x86_64/k8s/Containerfile`. |
| `values_yaml` user override accidentally clobbers operator-managed k3s `toolkit.env` | Breaks NVIDIA runtime on k3s | Deep-merge user `values_yaml` onto defaults so unrelated keys don't wipe `toolkit.env`, and show the rendered preview or document the required k3s keys if overriding `toolkit.env`. Preinstalled mode instead relies on the image's baked toolkit and `FF_K3S_DEFAULT_RUNTIME=nvidia`. |
| Airgapped LAN cannot reach `helm.ngc.nvidia.com` / `rocm.github.io` / `charts.jetstack.io` | `helm-controller` jobs fail with DNS/pull errors | Support `FF_HELM_NVIDIA_REPO`, `FF_HELM_AMD_REPO`, and `FF_HELM_CERTMANAGER_REPO` server env vars plus custom `values_yaml` image registry overrides; document airgap mirroring in `docs/KUBERNETES.md`. |

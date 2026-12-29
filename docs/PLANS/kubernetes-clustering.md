# Plan: Kubernetes Clustering — Slice A MVP (k3s Day-1 Cluster Bootstrapping)

> **Status**: ✅ **Implemented & Live-Verified (Slice A)** — merged to `main` (Tracks A–E + review fixes in `ce03bee`; `examples/images/` removed in `95ee1ab`, join agent retained at `discovery/k8s-agent.sh`); CI green and verified live on a 5-node Proxmox cluster (1 CP + 4 workers, downloaded kubeconfig, live `kubectl` workload execution).
> **Scope**: [docs/DESIGN_SPEC.md §9.2](../DESIGN_SPEC.md#92-kubernetes-k8s-cluster-bootstrapping) · [docs/UI_LAYOUT.md §4.5](../UI_LAYOUT.md#45-clustering-clustering--wip-in-mvp) · [docs/WORK_PLAN.md §6](../WORK_PLAN.md#6-post-mvp-execution-queue) · house plan pattern per [docs/PLANS/mixed-arch-pxe.md](mixed-arch-pxe.md).

---

## 1. Goal

Boot bare-metal nodes straight into a working **Kubernetes cluster**: the operator defines a cluster in the new **Clustering** page (`/clustering`, currently a WIP placeholder), assigns nodes with `control-plane` / `worker` roles (individually or by `#tag`), and every assigned node PXE-boots into a FastFarm-built **k3s image** that self-forms the cluster on first boot. FastFarm then serves the **kubeconfig** for download and shows cluster health next to node status.

**Strategy — FastFarm provisions, k3s clusters**:

- FastFarm's job ends at "node boots into the right image with the right Day-1 config". Cluster formation, joins, retries, and kubelet lifecycle are **k3s's** job — FastFarm adds no cluster-formation logic of its own.
- The k3s image is a normal **Containerfile recipe** built by the existing builder (same pipeline as `alpine-compute`), embedding a new `discovery/k8s-agent.sh` alongside the existing `fastfarm-ready.sh` heartbeat agent.
- Cluster config reaches the node **after boot** through a new MAC-keyed endpoint (`GET /api/v1/nodes/{mac}/cluster-config`), mirroring the existing `/boot/ssh_pubkey` fetch pattern — the checkin reply cannot carry it because checkin happens in the Discovery OS, before the target image boots.
- Cluster membership, roles, and a shared join token live in SQLite (migration `002`); node→image binding reuses the existing **pin** mechanism, so `internal/core/selector.go` stays untouched.
- **No boot ordering needed**: workers run `k3s agent`, which retries natively until the control plane is up; the agent additionally re-polls `cluster-config` until the CP endpoint IP is known (CP heartbeats give FastFarm its LAN IP).

**Explicit non-goals for this slice (Slice A)**:

- **HA control plane** (multi-CP, external etcd/database): MVP forms a single-CP cluster with k3s embedded etcd. HA is Slice C+ territory.
- **Talos / kubeadm image flavors**: k3s is the MVP base because it is a single pinned binary that fits FastFarm's kernel/initrd/rootfs image model and joins with a pre-shared token (no CA-hash ceremony). Alternative flavors are later image recipes, not blockers.
- **CNI selection & network customization**: k3s default (flannel) ships as-is.
- **Helm / GitOps / GPU operators**: Slice B (see §6).
- **Cluster upgrades & teardown orchestration**: Slice C (see §6). FastFarm re-provisioning is the natural upgrade path later.
- **`arm64` k3s image**: Slice A ships `x86_64` only (matching `alpine-compute`); the mixed-arch pipeline already supports adding an `arm64` row as a follow-up.

### Key Design Decisions (Resolved)

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| **D1** | Cluster base | **k3s**, pinned version, installed in the image `Containerfile` (release tarball with SHA-256 pin, not a live `get.k3s.io` pipe). | Single ~100 MB binary, embedded etcd, pre-shared-token joins, native agent retry; fits the existing builder/recipe pipeline with zero new build machinery. Version+hash pinning keeps builds reproducible and offline-mirrorable. |
| **D2** | Config delivery channel | New node-facing **`GET /api/v1/nodes/{mac}/cluster-config`** returning `{id, name, role, token, cp_endpoint}`; agents poll it with capped backoff after boot. | Checkin happens pre-boot (Discovery OS) and its reply is not persisted into the target image; `/boot/ssh_pubkey` already establishes the MAC-keyed post-boot fetch pattern and its trust model. Polling covers both races: cluster assigned after first boot, and CP IP unknown until the CP heartbeats. |
| **D3** | Join token & secret handling | Server generates a shared **`K3S_TOKEN`** (32 random bytes, hex) per cluster; stored in SQLite **plaintext for MVP** (same trust model as the `ssh_pubkey` setting), delivered only via `cluster-config` to assigned nodes; `PATCH`/rotate endpoint regenerates it. | Pre-shared tokens let any node join without a CA-hash exchange; k3s validates the server certificate independently. The v2 **Key Broker** slice (DESIGN_SPEC §9) is the designated home for vaulted secrets — noted, not built here. |
| **D4** | Role & membership model | New `clusters` table + `cluster_id`/`cluster_role` columns on nodes (migration `002`). Assignment is explicit (`POST /api/v1/clusters/{id}/nodes {mac, role}`) with an optional tag-bulk-add (`#k8s-worker` etc.) as UI convenience. Roles: `control-plane` (exactly one enforced) or `worker`. | Reuses the nodes/tags machinery instead of inventing a scheduling layer; the single-CP constraint matches D1's MVP scope and is enforceable server-side in one place. |
| **D5** | Node→image binding | The cluster references a **k3s image** (operator picks an enabled image tagged `#k8s`); assigning a node sets its existing `pinned_image_id` to that image; removing from the cluster clears the pin. | Zero selector changes — the pin mechanism already outranks tag scoring, and `SelectionPreview` already explains "Pinned" rows. Rollback is trivial (clear pin → tag scoring resumes). |
| **D6** | Cluster status | **Computed on read**, never stored: `provisioning` (no CP heartbeat yet) → `forming` (CP online) → `ready` (every assigned node online). Derived from existing `last_seen_at`/status heartbeats; the 90 s sweeper already flips nodes offline. | No new state machine to reconcile with the sweeper; status is always consistent with node liveness. |
| **D7** | Kubeconfig flow | CP agent runs `k3s server --write-kubeconfig-mode 644`, waits for `/etc/rancher/k3s/k3s.yaml`, then `POST /api/v1/clusters/{id}/kubeconfig` (server verifies the caller's MAC is the cluster's CP). UI downloads via `GET /api/v1/clusters/{id}/kubeconfig` (409 until uploaded). | FastFarm becomes the kubeconfig distribution point with no outbound connection into the cluster; MAC verification reuses the existing node identity model. |

---

## 2. Concrete Defects & Gaps Addressed

| Priority | Area | Defect / Gap | Fix |
| :--- | :--- | :--- | :--- |
| **P0** | Web UI (`ClusteringPage.tsx`) | `/clustering` is a non-interactive WIP placeholder (UI_LAYOUT §4.5): nav slot exists, nothing works. | Functional page: cluster list/create, node assignment table (MAC + role, tag bulk-add), status cards (CP/workers online counts), kubeconfig download. |
| **P0** | Core/store/API | No cluster concept anywhere: no membership, roles, join secret, or kubeconfig storage. | Migration `002_clusters.sql`, `internal/store/clusters.go`, `Cluster*` DTOs in `internal/core/dto.go`, `/api/v1/clusters*` CRUD + assignment routes. |
| **P0** | Node-facing contract | Target images have no way to learn cluster role/token/CP endpoint post-boot (checkin reply is pre-boot only). | `GET /api/v1/nodes/{mac}/cluster-config` (D2) + `k8s-agent.sh` poll loop. |
| **P1** | Images | No Kubernetes-capable recipe exists; the example recipes are CPU/GPU compute only. | A `k8s` recipe (`image.yaml` + `Containerfile`, `#k8s` tag, pinned k3s) built through the standard builder. |
| **P1** | Heartbeat contract | `ReadyRequest` cannot report k8s state, so the UI can't distinguish "OS up" from "joined cluster". | Additive optional `k8s_node`/`k8s_ready` fields on `ReadyRequest` (omitempty; old agents unaffected); surfaced on `NodeDTO`. |
| **P2** | Docs | DESIGN_SPEC §9.2 / UI_LAYOUT §4.5 describe clustering as future; no user guide. | `docs/KUBERNETES.md` user guide; sync §9.2, §4.5, WORK_PLAN §6 in the same slice (CONTRIBUTING Rule 1). |

---

## 3. Parallel Track Breakdown & File Ownership

**Track 0** lands first (serial contract freeze). **Tracks A–E** then have strictly disjoint file ownership and can run in parallel branches/worktrees.

### Track 0 — Contract Freeze *(Serial; merges before Tracks A–E fan out)*

Freezes every shared wire/storage contract so the parallel tracks compile without touching shared files.

- **Owned paths**:
  - `internal/core/dto.go`
  - `internal/core/types.go`
  - `internal/store/migrations/002_clusters.sql` *(new)*
  - `web/src/api/types.ts`
- **Deliverables**:
  1. `internal/core/types.go`: `ClusterRole` (`"control-plane"` / `"worker"`) and computed `ClusterStatus` (`provisioning` / `forming` / `ready`) constants + validators.
  2. `internal/core/dto.go` (all additive, `omitempty` where noted so existing clients ignore them):
     ```go
     type ClusterDTO struct {
         ID          string         `json:"id"`
         Name        string         `json:"name"`
         Status      ClusterStatus  `json:"status"` // computed (D6)
         ImageID     string         `json:"image_id,omitempty"`
         ImageName   string         `json:"image_name,omitempty"`
         TokenPrefix string         `json:"token_prefix,omitempty"` // last 4 chars, for UI identification
         NodeCount   int            `json:"node_count"`
         CPOnline    bool           `json:"cp_online"`
         WorkerReady int            `json:"worker_ready"` // online workers
         HasKubeconfig bool         `json:"has_kubeconfig"`
         CreatedAt   time.Time      `json:"created_at"`
     }
     type ClusterNodeDTO struct {
         MAC   string      `json:"mac"`
         Role  ClusterRole `json:"role"`
         Node  *NodeDTO    `json:"node,omitempty"` // liveness/hardware summary
     }
     type CreateClusterRequest struct {
         Name    string `json:"name"`
         ImageID string `json:"image_id"`
     }
     type UpdateClusterRequest struct {
         Name     *string `json:"name,omitempty"`
         ImageID  *string `json:"image_id,omitempty"`
         RotateToken *bool `json:"rotate_token,omitempty"`
     }
     type ClusterNodeRequest struct {
         MAC  string      `json:"mac"`
         Role ClusterRole `json:"role"`
     }
     // Node-facing cluster config (D2), served at GET /api/v1/nodes/{mac}/cluster-config:
     type ClusterAssignmentDTO struct {
         ID         string      `json:"id"`
         Name       string      `json:"name"`
         Role       ClusterRole `json:"role"`
         Token      string      `json:"token"`
         CPEndpoint string      `json:"cp_endpoint,omitempty"` // https://<cp-ip>:6443, once the CP has heartbeated
     }
     ```
     `CheckinResponse`, `ImageAssignmentDTO`, and existing routes stay **unchanged**. `NodeDTO` gains `ClusterID string` + `ClusterRole ClusterRole` (omitempty); `ReadyRequest` gains optional `K8sNode`/`K8sReady` fields.
  3. `internal/store/migrations/002_clusters.sql`: `clusters` table (`id`, `name` UNIQUE, `image_id`, `token_hash` … see Track A for the exact columns — the migration file itself is Track 0-owned, Track A extends only Go code) and additive nullable `cluster_id`, `cluster_role` columns on `nodes`.
  4. `web/src/api/types.ts`: mirror the exact DTO shapes above.
- **Exit Gate**: `gofmt -l .`, `go vet ./...`, `go test -race ./internal/core/...`, `cd web && npm run typecheck`.

### Track A — Store & Clustering Logic

- **Owned paths**: `internal/store/clusters.go` *(new)*, `internal/store/clusters_test.go` *(new)*, `internal/store/nodes.go`, `internal/store/nodes_test.go`, `internal/store/db.go` (migration registration only).
- **Deliverables**:
  1. `clusters` CRUD + membership: assign/unassign node (sets `cluster_id`, `cluster_role`, and the pin per D5), enforce single-`control-plane` per cluster, token generation (32 random bytes hex) + rotation, kubeconfig blob storage (bounded, e.g. ≤ 256 KB) + fetch.
  2. Computed cluster status (D6) from node liveness; `NodeDTO` cluster fields populated on list/get.
  3. Unassign/cluster-delete clears pins and cluster columns; node delete unassigns.
- **Exit Gate**: `go test -race ./internal/store/...`, `gofmt`, `go vet`.

### Track B — API Handlers

- **Owned paths**: `internal/api/cluster_handlers.go` *(new)*, `internal/api/cluster_test.go` *(new)*, `internal/api/server.go` (route registration), `internal/api/boot_handlers.go` (only the `cluster-config` + kubeconfig-upload node-facing handlers if placed there; default: keep them in `cluster_handlers.go` and leave `boot_handlers.go` untouched).
- **Routes** (registered in `server.go` alongside the existing block; `test/e2e/audit_routes_test.go` stays green):
  - UI: `GET/POST /api/v1/clusters`, `GET/PATCH/DELETE /api/v1/clusters/{id}`, `GET /api/v1/clusters/{id}/nodes`, `POST /api/v1/clusters/{id}/nodes`, `DELETE /api/v1/clusters/{id}/nodes/{mac}`, `GET /api/v1/clusters/{id}/kubeconfig` (409 until uploaded).
  - Node-facing (MAC-keyed, same trust model as `/boot/ssh_pubkey` + `/ready`): `GET /api/v1/nodes/{mac}/cluster-config` (404 when unassigned; includes `cp_endpoint` only once the CP node has a live IP), `POST /api/v1/clusters/{id}/kubeconfig` (caller MAC must be the cluster's CP).
  - Standard `ErrorResponse` envelope; cluster events (`core.Event`-based) on state transitions for the Live Feed.
- **Exit Gate**: `go test -race ./internal/api/... ./test/e2e/...`, `gofmt`, `go vet`.

### Track C — k3s Image Recipe & Node Agent

- **Owned paths**: `discovery/k8s-agent.sh` *(new)*, `discovery/agents_test.go` (new tests only), `docs/CUSTOM_IMAGES.md` (example list only).
- **Deliverables**:
  1. `image.yaml`: name `k8s`, `arch: x86_64`, tag `#k8s` (required), priority below compute defaults, kernel args matching the default image.
  2. `Containerfile` (mirrors `alpine-compute` structure: embedded helper scripts, netboot initramfs with the same storage seeds): installs the **pinned** k3s release (tarball + SHA-256), bakes `k8s-agent.sh` + `fastfarm-ready.sh`, and the init hook runs the k8s agent instead of the plain ready agent.
  3. `discovery/k8s-agent.sh` (POSIX sh / BusyBox ash, same env-knob conventions as `fastfarm-ready.sh`): wait for IPv4 → poll `cluster-config` with capped backoff → `control-plane`: launch `k3s server`, wait for kubeconfig, POST it to FastFarm; `worker`: launch `k3s agent --server $cp_endpoint --token $token` (re-poll config while `cp_endpoint` empty; k3s retries natively) → run the standard `fastfarm-ready.sh` heartbeat loop underneath so the node still flips **Online**. Test knobs: `FF_CLUSTER_CONFIG_URL`, `FF_K8S_DRY_RUN=1` (skip launching k3s binaries in tests).
  4. `agents_test.go`: mock-server tests for the poll-then-launch sequence (config 404 → 200, CP endpoint appears late, worker retry), `FF_K8S_DRY_RUN=1` so no k3s binary is needed in CI.
- **Exit Gate**: `sh -n discovery/k8s-agent.sh`, `busybox sh -n` clean, `go test -race ./discovery/...`, `gofmt`, `go vet`.

### Track D — Web UI

- **Owned paths**: `web/src/pages/ClusteringPage.tsx`, `web/src/api/client.ts` (cluster endpoints only), `web/src/components/Sidebar.tsx` (drop any WIP badge), `web/src/api/mocks.ts` (cluster mocks).
- **Deliverables**: implement the UI_LAYOUT §4.5 three-step flow for real — ① create cluster (name + `#k8s` image picker), ② assign nodes (MAC entry + role select + bulk "add all `#tag` nodes"), ③ status cards (CP online, workers joined) + **Download kubeconfig** button + token rotation. Node Status page gains a cluster badge per D2/`NodeDTO.ClusterID`.
- **Exit Gate**: `cd web && npm run typecheck && npm run build`.

### Track E — Normative Documentation

- **Owned paths**: `docs/KUBERNETES.md` *(new)*, `docs/UI_LAYOUT.md` (§4.5), `docs/DESIGN_SPEC.md` (§9.2 status note), `docs/WORK_PLAN.md` (§6 item 6 link).
- **Deliverables**: user guide (create cluster → tag/pin flow → boot → `kubectl get nodes` → kubeconfig download; troubleshooting: worker retry, token rotation, CP single-role constraint); §4.5 rewritten from placeholder to functional spec; §9.2 and §6 updated in the same slice (CONTRIBUTING Rule 1).
- **Exit Gate**: link check + `git diff` review; no code gates.

---

## 4. End-to-End Live Verification Gate (Post-Merge)

Required before marking Slice A complete (mirrors the WORK_PLAN §5 smoke-gate convention; needs VMs/bare metal):

1. **3-node formation** (1 control-plane + 2 workers, mixed or same arch): PXE → Discovery → checkin → `k8s` image → `kubectl get nodes` shows all three **Ready**; FastFarm `/clustering` page shows `ready` status and green CP/worker counts.
2. **kubeconfig download**: UI button downloads a working kubeconfig; `kubectl --kubeconfig … get ns` succeeds.
3. **CP-late race**: boot workers **first** — they must retry (console shows config re-polling), then join once the CP is up; no bootloop, no manual intervention.
4. **Late assignment**: boot a node with no cluster, then assign it in the UI and reboot — it pins to the `k8s` image and joins.
5. **Online heartbeat**: every cluster node shows **Online** in Node Status with its cluster badge; killing the CP makes it `offline` after the 90 s sweeper window and the cluster status degrades accordingly.
6. **Rotation**: rotate the join token, re-provision a worker, confirm it joins with the new token and the old one is rejected.

---

## 5. Risks & Mitigations

| Risk | Impact | Mitigation |
| :--- | :--- | :--- |
| k3s release download breaks reproducibility / offline builds | Image build fails or silently drifts | Pin exact version + SHA-256 in the `Containerfile`; support an `FF_K3S_MIRROR` override; document airgap mirroring in `docs/KUBERNETES.md`. |
| Token plaintext in SQLite | Secret exposure on DB file theft | Accepted for MVP (same trust model as `ssh_pubkey`); token only ever served to assigned-node MACs; rotation endpoint; v2 Key Broker slice is the designated vault (DESIGN_SPEC §9). |
| CP endpoint never published (CP node never heartbeats) | Workers poll forever | Bounded re-poll with loud console diagnostics (same pattern as `FF_NO_IMAGE_WAIT` give-up → debug shell); UI surfaces "CP not online". |
| k3s + kernel inflate the rootfs image | Slower boots, bigger assets | squashfs compression via the existing builder; measured in the live gate; k3s binary is the dominant cost (~100 MB) — acceptable for a dedicated cluster image. |
| Single-CP constraint surprises operators wanting HA | Confusion | Enforced server-side with a clear error; HA documented as Slice C+ non-goal. |
| Pin interaction: operator manually re-pins a cluster node elsewhere | Node leaves the cluster image silently | Selection Preview already shows "Pinned" rows; assignment re-pin is idempotent; documented in `docs/KUBERNETES.md`. |
| `packaging/check-discovery-drift.sh` | False alarm | Not applicable: the k3s image is a custom recipe, **not** the frozen Discovery OS (`discovery/Dockerfile.discovery` untouched). Gate re-run confirms no drift. |

---

## 6. Follow-On Slices (Out of Scope for Rev 1)

- **Slice B — Day-1 add-ons & GPU operators**: see [docs/PLANS/kubernetes-gpu-operators.md](./kubernetes-gpu-operators.md) (Rev 1) — NVIDIA CUDA & AMD ROCm GPU Operators via k3s native `HelmChart` CRDs, per-node image overrides for heterogeneous CPU CP + GPU workers, Ubuntu 24.04 demo GPU k3s recipes in `svyourmom/fastfarm-images`, Clustering UI controls, and website/doc sync.
- **Slice C — Lifecycle**: node remove/cordon-and-drain (FastFarm re-provision is the natural drain), cluster teardown, k3s version upgrades via re-provision with a new image, HA control plane exploration, `arm64` k3s image row via the mixed-arch pipeline.
- **Slice D — Alternative flavors**: Talos-style immutable image or kubeadm-based recipe as drop-in `#k8s` images (the cluster-config contract in D2 is flavor-agnostic by design).

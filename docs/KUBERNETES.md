# FastFarm — Kubernetes Clustering Guide (k3s, Slice A + GPU Operators)

> **Status**: Slice A of [PLANS/kubernetes-clustering.md](./PLANS/kubernetes-clustering.md) (k3s cluster formation, kubeconfig download, live readiness) and the **NVIDIA CUDA** path of Slice B ([PLANS/kubernetes-gpu-operators.md](./PLANS/kubernetes-gpu-operators.md)) are **implemented, merged on `main`, and live-verified** on a 5-node Proxmox cluster with VFIO RTX 3070 passthrough (`k8s-nvidia-x86_64`, Driver 580 / CUDA 13.0, `gpu_capacity=1`, `nvidia-cuda-validator`, and `pod/nvidia-smi` via downloaded kubeconfig). Ready-to-sync image recipes live in [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images): `x86_64/k8s/` (Alpine CP), `x86_64/k8s-nvidia/`, and `x86_64/k8s-rocm/` (Ubuntu 24.04 GPU workers, §6). Remaining live-hardware gates: heterogeneous Alpine CP + Ubuntu GPU worker, add-on toggle/`values_yaml` checks, and AMD ROCm hardware.

This guide covers the operator workflow: create a cluster → tag/pin nodes → boot them → `kubectl get nodes` → download the kubeconfig → enable the GPU operators (§6). Troubleshooting and airgap mirroring are in §7 and §8.

---

## 1. What Slice A Delivers

- **Single-control-plane k3s clusters**: you can define one or more clusters; each cluster has **one control-plane** + **N workers** (and each node belongs to at most one cluster), formed by PXE-booting bare-metal nodes into a **custom** `k8s` netboot image.
- **Server-computed cluster status** (D6): `provisioning` → `forming` → `ready`, derived from live OS heartbeats, per-node Kubernetes readiness, and kubeconfig availability — never stored, never user-set. An OS-online member is not necessarily Kubernetes-ready.
- **Post-boot cluster config** (D2): assigned nodes fetch `GET /api/v1/nodes/{mac}/cluster-config` after boot; the response carries the role, the full join token, and (once the control-plane heartbeats) the CP endpoint.
- **CP-uploaded kubeconfig** (D7): the control-plane posts `/etc/rancher/k3s/k3s.yaml` back to FastFarm; the UI serves it for download. Each heartbeat also reports the live `k8s_node` and `k8s_ready` values when Kubernetes state is present.
- **Plaintext join token with rotation** (D3): the token lives in SQLite (accepted for MVP, same trust model as `ssh_pubkey`); it is only ever served to assigned-node MACs, and the UI shows only a 4-char prefix. Rotation regenerates it.
- **Clock-skew & arch guards**: assigning a node verifies its architecture matches the cluster image (`400` on mismatch) and checks its reported clock skew (surfacing a warning toast and amber alert icon on the Clustering page if skew exceeds the threshold, since etcd and TLS degrade with drifted clocks).

**Not in Slice A** (later slices per the plan): high-availability / multi-control-plane, Talos/kubeadm images, arm64 k3s. **Slice B added the GPU operators** (§6): NVIDIA CUDA & AMD ROCm operator add-ons with a CP-side manifest reconciler, per-node image overrides, and the GPU Operators UI.

---

## 2. How a Node Joins

1. The node PXE-boots; tag-weighted selection picks an image — a cluster member is **pinned to the cluster's image** at assignment time, so it deterministically boots the `k8s` recipe.
2. The `k8s` image's `/sbin/init` runs `k8s-agent` (baked from `discovery/k8s-agent.sh`), which:
   - appends missing `/usr/local/sbin` and `/usr/local/bin` entries to `PATH`, then resolves `k3s` with `command -v` or falls back to `/usr/local/bin/k3s`; unless dry-run is enabled, a missing binary fails immediately instead of producing a background `not found` error;
   - starts the standard `fastfarm-ready` heartbeat agent **underneath**, so the node flips **Online** in Node Status even before a cluster assignment lands;
   - polls `GET /api/v1/nodes/{mac}/cluster-config` with capped exponential backoff (404 = "not assigned yet" → keep retrying).
3. On a 200 response the agent dispatches on role:
   - **control-plane**: atomically hands off the node name, role, k3s binary, and kubeconfig path through `/run/fastfarm/k8s-state`, launches `k3s server`, waits for the kubeconfig k3s writes, then POSTs it to `POST /api/v1/clusters/{id}/kubeconfig?mac={mac}`. An early `k3s server` exit aborts the wait immediately.
   - **worker**: re-polls until `cp_endpoint` is published (the CP may still be booting — this is the CP-late race, handled natively), then launches `k3s agent --server $cp_endpoint --token $token`. k3s retries from there on.
   - After uploading the kubeconfig the CP agent keeps running: it reconciles the GPU add-on manifests and reports operator status (§6, Track C).
4. On every 30-second heartbeat, `fastfarm-ready` safely reads that state file and reports `k8s_node` plus a live `k8s_ready` probe: the control plane checks its own node's `Ready` condition through `k3s kubectl` (or standalone `kubectl`), and a worker checks `127.0.0.1:10248/healthz`. Without a Kubernetes state file, both fields are omitted.
5. FastFarm computes cluster status from those heartbeats: no members, or a control plane that is not OS-online + `k8s_ready` + has a non-empty kubeconfig → `provisioning`; a ready control plane and every worker OS-online + `k8s_ready` → `ready`; otherwise → `forming`.

There are **no cluster events in the Live Feed** (`core.EventType` is frozen); node online/offline transitions remain the feed's source of liveness.

---

## 3. Prerequisites

- **A custom `k8s` image enabled (required — not built-in):** FastFarm's built-in `default-x86_64` / `default-arm64` starter image does **not** include `k3s` or `k8s-agent`. Selecting a built-in default (or another plain OS image) on the Clustering page will boot the nodes normally, and the cluster will stay `provisioning` forever.
  - **Fastest path:** connect [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images) on the **Images** page → **Sync All**. Syncing registers `x86_64/k8s/` (`k8s-x86_64`, pinned k3s `v1.37.3+k3s1`, SHA-256 verified, with `discovery/k8s-agent.sh` baked in) lazily as `pending` without building every recipe in the repo. Selecting it during cluster creation or node assignment queues its on-demand build automatically (or click **Build** on the **Images** page ahead of time). See §8 for airgap mirroring and version bumps.
  - **Custom recipe:** author your own `image.yaml` + `Containerfile` per [CUSTOM_IMAGES.md](./CUSTOM_IMAGES.md), installing `k3s` and embedding `discovery/k8s-agent.sh` alongside `fastfarm-ready`, and register it via Git sync or inline Containerfile.
- **Matching node architecture (`x86_64` for `k8s-x86_64`):** the backend rejects assigning a node whose architecture does not match the cluster image (`400`). The `k8s-agent.sh` script itself is arch-agnostic, while the ready-to-sync `k8s-x86_64` recipe targets `x86_64`.
- **`#k8s` tag on candidate nodes** *(optional)*: not required to assign nodes — assignment pins each member to the cluster's image (or per-node override) automatically, and the Clustering page lists all unassigned discovered nodes directly. Tagging nodes `#k8s` remains optional for the one-click **Select `#k8s`** filter and tag-based auto-selection.
- **Synchronized clocks (recommended):** etcd quorum and k3s TLS certificates are sensitive to clock skew. Check the **Time** page (`/time`); offsets within **±2 seconds** are synced. In relay mode, nodes step their in-RAM clocks from the FastFarm host over HTTP at boot, so first verify the host clock with `timedatectl` or host NTP. To use upstream NTP instead, add servers and **Save settings**; nodes try `ntpd -n -q -p` and fall back to HTTP relay if all peers fail. If skew is a whole-hour Windows local-time RTC offset, optionally use `#rtc-sync` for one boot, then save and click **Reboot OS** on the Online node.

---

## 4. Workflow: Create → Boot → kubectl

1. **Create the cluster** — Clustering page → enter a name → pick your `k8s` image (e.g. `k8s-x86_64`, sorted to the top when tagged `#k8s`; enabled `ready`, `pending`, and `building` images are selectable — picking a `pending` image queues its build on demand) → **Create cluster**. A join token is generated server-side (only its 4-char prefix is shown).
2. **Select & assign nodes** — in the cluster detail panel's **Add nodes** picker, check the unassigned nodes you want (or click **Select all** / **Select `#k8s`**). When the cluster has no control plane yet, the first non-GPU checked node defaults to **control-plane** and the rest to **worker**; `#nvidia` / `#amd` workers automatically pre-select their matching GPU `#k8s` image override when available. Click **Assign selected** (a collapsible **Enter MAC manually** form is also available for pre-seeded MACs). Assignment **pins** each node to its chosen image automatically.
3. **Reboot or PXE-boot the members.** For Online nodes still running `default-x86_64`, click **Reboot pending** (or per-member **Reboot OS**) directly on the Clustering page to soft-reboot them into their cluster images — or power-cycle offline machines. Order does not matter: if the cluster or worker image is still building, iPXE shows a build-wait screen and retries every 30 s automatically; workers that boot before the CP re-poll their config until the CP endpoint appears (§7).
4. **Watch it form** — the cluster card moves `provisioning` → `forming` → `ready`; the detail panel shows CP Kubernetes-ready, workers-joined counts, and the members table (MAC, role, node status, live k3s node name + readiness badge). An OS-online CP still waiting for k3s or kubeconfig remains `provisioning`.
5. **Use the cluster** — once the CP uploads its kubeconfig (detail panel button enables), download it and point kubectl at the cluster:

   ```console
   $ kubectl --kubeconfig alpha-kubeconfig.yaml get nodes
   NAME        STATUS   ROLES         AGE   VERSION
   node-01     Ready    control-plane 2m    v1.37.3+k3s1
   node-06     Ready    <none>        90s   v1.37.3+k3s1
   ```

6. **Node Status** shows every member with a violet cluster badge (`cluster-id · CP` / `· worker`).

---

## 5. Cluster Operations

- **Download kubeconfig** — enabled only after the CP has uploaded one (the server answers `409` before that). Both `k8s-agent` and the FastFarm API rewrite k3s's default `127.0.0.1:6443` server URL to the control-plane node's LAN IP (`--tls-san` is set on `k3s server`), so the downloaded file works directly on your LAN.
- **Rotate token** — regenerates the join token (old prefix invalidated). Nodes pick up the new token whenever they next fetch their cluster config (next boot, or worker re-poll); nodes already joined keep their established connection. After rotation, **re-provision** any worker that has not yet joined so it fetches the new token — the old one is rejected.
- **Remove a member** — the node returns to the unassigned pool (cluster columns and k8s state cleared), and its pin is cleared when it matches the cluster's image so the node rejoins normal tag selection.
- **Delete cluster** — members return to the unassigned pool; each member's pin is dropped **only** when it points at the deleted cluster's image (a cluster without an image never touches pins).
- **Single control-plane rule (D4)** — a cluster holds exactly one CP; assigning a second one is rejected with `409 cluster already has a control-plane`. Re-assigning the node that already *is* the CP is a no-op refresh. HA is a documented non-goal for Slice A.
- **Pin interaction** — if you manually re-pin a cluster member to a *different* image, the node silently leaves the cluster image on its next boot (it will fail the cluster-config fetch for its role). The Images page's Selection Preview shows **Pinned** rows so the pin state is always visible; re-assignment is idempotent and re-pins correctly.

### API reference (management + node-facing)

| Route | Purpose |
| :--- | :--- |
| `GET /api/v1/clusters` · `POST /api/v1/clusters` | List / create (201; duplicate name → 409). List rows carry `nvidia_nodes` / `amd_nodes` (GPU-tagged member counts) and the full `addons` array |
| `GET /api/v1/clusters/{id}` · `PATCH` · `DELETE` | Read / rename·re-image·rotate / delete (204) |
| `GET /api/v1/clusters/{id}/nodes` · `POST .../nodes` | Members / assign (pins to cluster image or the request's optional `image_id` override; second CP → 409) |
| `DELETE /api/v1/clusters/{id}/nodes/{mac}` | Unassign (204) |
| `GET /api/v1/clusters/{id}/kubeconfig` | Download (409 before CP upload) |
| `POST /api/v1/clusters/{id}/kubeconfig?mac=` | *Node-facing* — CP agent upload (≤256 KB) |
| `GET /api/v1/nodes/{mac}/cluster-config` | *Node-facing* — post-boot config fetch (D2) |
| `POST /api/v1/nodes/{mac}/logs?source=<source>` | *Node-facing* — bounded plain-text agent/k3s/add-on log ingest; sources: `agent`, `k8s-agent`, `k3s-server`, `k3s-agent`, `k8s-addon`, `ready` |
| `GET /api/v1/clusters/{id}/addons` | Add-on catalog state (bare `ClusterAddonDTO[]`; defaults synthesized for add-ons without a config row) |
| `PUT /api/v1/clusters/{id}/addons/{addon_id}` | Optional patch (`enabled`, `driver_mode`, `chart_version`, `values_yaml`); nil fields unchanged, a real change re-arms status (400 on bad values YAML / >32 KB / invalid driver mode) |
| `GET /api/v1/clusters/{id}/addons/manifests?mac=` | *Node-facing* — rendered HelmChart bundle with `ETag`; 200 body / 304 unchanged / 204 nothing enabled |
| `POST /api/v1/clusters/{id}/addons/status?mac=` | *Node-facing* — CP agent report (per-add-on status, message, allocatable GPU capacity) |

---

## 6. GPU Operators (NVIDIA CUDA & AMD ROCm) — Slice B

FastFarm ships a typed, curated two-operator add-on catalog for k3s clusters: **NVIDIA CUDA** and **AMD ROCm** GPU operators, delivered as native k3s `HelmChart` CRDs. Operators are **disabled by default** — enabling one never happens silently (D4), so an airgapped or CPU-only cluster never pulls gigabytes of operator containers by accident.

### Why Ubuntu GPU workers + Alpine CP

GPU driver images are heavy (Ubuntu 24.04 + kernel + driver), and real clusters rarely put GPUs on the control plane. Slice B therefore splits roles (D5):

- **Control plane** stays on the tiny Alpine `k8s-x86_64` image (~tens of MB RAM-booted) and runs the add-on reconciler.
- **Workers** boot `k8s-nvidia-x86_64` or `k8s-rocm-x86_64` (Ubuntu 24.04, pinned k3s, pre-compiled driver modules, `curl` for the reconciler) via the **per-node image override** in the assign form. Assigning still enforces `node.Arch == image.Arch` and pins the node to the chosen image.

Both GPU recipes live in [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images) (`x86_64/k8s-nvidia/`, `x86_64/k8s-rocm/`) — syncing the repo registers them lazily as `pending`, and picking one as a worker override queues its on-demand build automatically (or click **Build** manually on the **Images** page).

### Enabling an operator

1. Open the cluster's **Clustering** detail page. GPU-tagged members (`#nvidia` / `#amd`) trigger a one-click **Enable** banner.
2. In the **GPU Operators** section, toggle **NVIDIA CUDA** and/or **AMD ROCm**. Pick a **driver mode** (below) and optionally expand the `values.yaml` editor for Helm overrides (e.g. MIG / time-slicing). Save.
3. Within ~30 s the CP `k8s-agent` writes `/var/lib/rancher/k3s/server/manifests/fastfarm-addons.yaml` and k3s's native `helm-controller` reconciles the release. The status pill moves `pending → installing → ready` (or `degraded` with the agent's message), and the card shows allocatable capacity (`N × nvidia.com/gpu`). Disabling removes the manifest and cleans up the release.

### Driver modes (D3)

Stateless RAM-booted nodes should not compile kernel modules in tmpfs on every reboot, so the defaults use **host-provided drivers**:

| Add-on | Mode | What it does |
| :--- | :--- | :--- |
| `nvidia-gpu-operator` | `preinstalled` *(default)* | `driver.enabled: false`, `toolkit.enabled: false` — uses the driver and `nvidia-container-toolkit` baked into the `k8s-nvidia-x86_64` image (Ubuntu 24.04 `nvidia-headless-no-dkms-580-open` / `nvidia-utils-580`, prebuilt kernel modules, zero runtime DKMS). The image sets `FF_K3S_DEFAULT_RUNTIME=nvidia`, so k3s detects the runtime at startup without reloading containerd. |
| `nvidia-gpu-operator` | `operator` | `driver.enabled: true`, `toolkit.enabled: true` — the operator compiles/installs its own driver and runs the toolkit daemonset (needs kernel headers; for vanilla Ubuntu nodes). |
| `amd-gpu-operator` | `in-tree` *(default)* | `deviceConfig.spec.driver.enable: false`, `blacklist: false` — uses Ubuntu's in-tree `amdgpu` + firmware from `k8s-rocm-x86_64`. |
| `amd-gpu-operator` | `kmm` | `driver.enable: true` — out-of-tree ROCm DKMS build (for Instinct GPUs needing the Kernel Module Middleware). |

Operator-managed NVIDIA mode bakes k3s-safe `toolkit.env` defaults (`CONTAINERD_CONFIG=/var/lib/rancher/k3s/agent/etc/containerd/config.toml`, `CONTAINERD_SOCKET=/run/k3s/containerd/containerd.sock`, `CONTAINERD_RUNTIME_CLASS=nvidia`, `CONTAINERD_SET_AS_DEFAULT=true`) so the toolkit patches k3s's containerd instead of the ignored `/etc/containerd/config.toml` (D2). Preinstalled mode deliberately omits that daemonset configuration: the dedicated image contains the toolkit and opts into k3s's native runtime detection with `FF_K3S_DEFAULT_RUNTIME=nvidia`. Enabling **AMD** auto-renders a pinned `cert-manager` prerequisite in the same bundle (its webhooks crashloop without it).

### Smoke tests

After the operator reports **ready**, verify GPU scheduling with a copy-pasteable pod:

```yaml
# CUDA (NVIDIA): requests nvidia.com/gpu
apiVersion: v1
kind: Pod
metadata:
  name: cuda-smoke
spec:
  restartPolicy: Never
  containers:
    - name: cuda
      image: nvidia/cuda:12.4.1-base-ubuntu22.04
      command: ["nvidia-smi"]
      resources:
        limits:
          nvidia.com/gpu: 1
---
# ROCm (AMD): requests amd.com/gpu
apiVersion: v1
kind: Pod
metadata:
  name: rocm-smoke
spec:
  restartPolicy: Never
  containers:
    - name: rocm
      image: rocm/rocm-terminal:6.2.4
      command: ["rocminfo"]
      resources:
        limits:
          amd.com/gpu: 1
```

`kubectl apply -f <pod>.yaml && kubectl logs cuda-smoke` (or `rocm-smoke`) should print the GPU. `kubectl get nodes -o custom-columns=NAME:.metadata.name,NVIDIA:.status.allocatable.'nvidia\.com/gpu',AMD:.status.allocatable.'amd\.com/gpu'` shows per-node capacity.

### Airgap Helm mirroring

The chart catalog is pinned (NVIDIA `gpu-operator` **v26.7.3**, AMD `gpu-operator-charts` **v1.5.1**, cert-manager **v1.22.0** — verified against the live Helm indexes). On an airgapped LAN, host the charts on an internal mirror and override the repo URLs at build/render time — the pinned version still applies:

| Env var | Pinned default |
| :--- | :--- |
| `FF_HELM_NVIDIA_REPO` | `https://helm.ngc.nvidia.com/nvidia` |
| `FF_HELM_AMD_REPO` | `https://rocm.github.io/gpu-operator` |
| `FF_HELM_CERTMANAGER_REPO` | `https://charts.jetstack.io` |

A per-row `chart_version` override (`PUT /api/v1/clusters/{id}/addons/{addon_id}`) pins a different chart release; an empty value means the pinned catalog default.

---

## 7. Troubleshooting

| Symptom | Cause & fix |
| :--- | :--- |
| Worker boots, console shows config re-polling | Normal CP-late race: the worker waits (bounded by `FF_K8S_CP_WAIT_SEC`, default 600 s) for `cp_endpoint`. When the budget expires the agent exits loudly — the heartbeat agent keeps the node **Online**, so re-boot (or re-assign + reboot) the node once the CP is up. No bootloop, no manual intervention needed in the common case. |
| Cluster stuck `provisioning` | No members assigned, the CP is not OS-online + `k8s_ready`, its kubeconfig is empty/missing, **or the cluster points at a non-k8s image** (like `default`). Check that the cluster image includes `k3s` + `k8s-agent`, and inspect the member's k3s node name/readiness badge and Node Status; a member that never heartbeats is a PXE/network problem, not a cluster one. |
| Cluster stuck `forming` (`0` workers ready) and multiple nodes show the same IP | Duplicate DHCP Client-ID from a baked `/var/lib/dbus/machine-id` on `systemd-networkd` images (such as older Ubuntu-based `k8s-nvidia-x86_64` / `k8s-rocm-x86_64` builds): every node gets the same IP so workers dial themselves instead of the CP. Sync and rebuild the image from current `svyourmom/fastfarm-images` (which removes `/var/lib/dbus/machine-id` and sets `[DHCPv4] ClientIdentifier=mac`), then reboot the nodes. See [CUSTOM_IMAGES.md §7](./CUSTOM_IMAGES.md#7-troubleshooting-custom-images). |
| Amber clock-skew alert on a member | Open **Time** (`/time`) and follow **How to resolve clock skew**: verify the FastFarm host clock in relay mode, configure reachable upstream NTP servers if needed, and for whole-hour Windows local-time RTC offsets optionally use `#rtc-sync` for one boot. Save settings and click **Reboot OS** on the Online member (or power-cycle an offline one); rebuild older custom images first if needed. See [Time Sync & Fixing Clock Skew](./GETTING_STARTED.md#7-time-sync--fixing-clock-skew). |
| Cluster degrades after a node dies | The 90 s offline sweeper flips the node `offline`; status drops `ready` → `forming` (or `provisioning` if the CP was the dead node). Recovers on reboot. |
| Worker joins with "token rejected" | The join token was rotated after the worker last fetched its config. Re-provision the worker (§5). |
| `409 cluster already has a control-plane` | Single-CP rule (D4). Remove the existing CP from the cluster first, or pick another cluster. |
| Node boots a non-k8s image | Its pin was changed or deleted with the cluster. Re-assign it (assignment re-pins) or pin manually in Images. |
| kubeconfig button disabled | The CP has not uploaded a non-empty kubeconfig yet (`409` by design). Wait for CP **Online** + `k8s_ready`, or check the CP console. |
| GPU operator stuck `pending`/`installing` | The CP `k8s-agent` reconciler pulls the manifest every `FF_K8S_ADDON_SYNC_SEC` (30 s). Check the CP console for `addon` log lines; if it says `curl not found` the node is booting an image without curl (use `k8s-nvidia-x86_64`/`k8s-rocm-x86_64`, or add curl to a custom image) — the reconciler disables add-ons and warns. |
| NVIDIA pods `ContainerIllegal` / no `nvidia.com/gpu` capacity | The runtime is missing or k3s was started without it. Ensure `driver_mode=preinstalled` with the current `k8s-nvidia-x86_64` image, which bakes `nvidia-container-toolkit` and sets `FF_K3S_DEFAULT_RUNTIME=nvidia`; a custom image must bake the toolkit and set the same agent knob (or retain the operator-managed k3s containerd socket at `/run/k3s/containerd/containerd.sock`). |
| Worker boots GPU image but `nvidia-smi` missing | The node has a Pascal/Volta GPU — the `580-open` driver only supports Turing and newer. Rebuild `k8s-nvidia-x86_64` with `--build-arg FF_NVIDIA_FLAVOR=580` (see fastfarm-images README). |
| `nvidia-cuda-validator` fails with `vectorAdd: CPU ISA level is lower than required` (exit `127`) | On KVM/Proxmox GPU-passthrough VMs, the default virtual CPU model (`kvm64`, x86-64-v1) lacks the CPU instructions required by modern CUDA binaries. Switch the VM CPU type to `host` (e.g., `qm set <vmid> --cpu host`) and stop/start the VM so QEMU relaunches with host CPU flags. |
| AMD operator `degraded`, webhooks crashloop | `cert-manager` is still installing — FastFarm auto-renders it as a prerequisite; wait for `fastfarm-cert-manager` to be ready, then AMD reconciles. |
| AMD pods find no `/dev/kfd` / permission denied | The `amdgpu` module or firmware is missing. Use the `k8s-rocm-x86_64` image (copies `/lib/firmware/amdgpu`); confirm `/dev/kfd` + `/dev/dri/renderD*` exist on the node. |
| Airgapped cluster: charts fail to pull | Point the Helm repos at an internal mirror via `FF_HELM_*_REPO` (§6) and re-render; the pinned chart versions still apply. |

### Agent knobs (`discovery/k8s-agent.sh`, env or kernel args)

| Knob | Default | Meaning |
| :--- | :--- | :--- |
| `FF_K8S_DRY_RUN` | `0` | `1` = skip launching k3s **and** the kubeconfig wait/upload (CI/tests) |
| `FF_K8S_POLL_BASE_SEC` / `FF_K8S_POLL_MAX_SEC` | `2` / `30` | cluster-config poll backoff floor/cap (seconds) |
| `FF_K8S_CP_WAIT_SEC` | `600` | worker: max seconds to wait for `cp_endpoint` |
| `FF_K8S_JOIN_WAIT_SEC` | `300` | worker: max seconds to watch the k3s agent health endpoint; `0` skips the join watch |
| `FF_NODE_LOG_STREAM` | `0` | `1` = foreground a live `k3s-agent.log` tail after a successful worker join |
| `FF_CLUSTER_CONFIG_URL` | derived | full cluster-config URL override (tests) |
| `FF_KUBECONFIG_FILE` | `/etc/rancher/k3s/k3s.yaml` | kubeconfig path the CP waits for |
| `FF_K3S_BIN` | auto: `command -v k3s`, then `/usr/local/bin/k3s` | k3s binary override; missing binaries fail fast |
| `FF_K8S_STATE_FILE` | `/run/fastfarm/k8s-state` | atomic node/role/binary/kubeconfig handoff read by `fastfarm-ready` |
| `FF_K3S_DEFAULT_RUNTIME` | empty | optional containerd default runtime passed to both k3s server and agent; the NVIDIA image sets it to `nvidia` |
| `FF_K8S_ADDON_RUNS` | `0` | CP add-on reconcile iterations; `0` = forever (workers ignore this) |
| `FF_K8S_ADDON_SYNC_SEC` | `30` | CP add-on manifest poll interval (seconds) |
| `FF_K3S_MANIFEST_DIR` | `/var/lib/rancher/k3s/server/manifests` | k3s auto-import dir the reconciler writes `fastfarm-addons.yaml` into |

The control-plane kubeconfig wait has a 300 s maximum budget (not a knob) — k3s server writes the file, the CP agent exits early if the server process dies, or the CP tail gives up loudly at the deadline.

---

## 8. Airgap Mirroring & Version Bumps (D1)

The `x86_64/k8s/Containerfile` recipe in [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images) pins the exact k3s release and verifies its SHA-256 at build time, so builds are reproducible and drift is impossible without a deliberate edit:

```dockerfile
ARG FF_K3S_MIRROR=https://github.com/k3s-io/k3s/releases/download
ARG FF_K3S_VERSION=v1.37.3%2Bk3s1
ARG FF_K3S_SHA256=08ff1663d3e1aa392785c3d8928a33b296ccb6753037e00b490ce35a9810ec3c
```

- **Airgapped LAN**: host the binary at the same `<mirror>/<version>/k3s` path on an internal mirror and override the base at build time — the SHA-256 check still applies:

  ```console
  buildah bud --build-arg FF_K3S_MIRROR=https://mirror.internal/k3s \
    -t fastfarm-k8s <recipe-dir>/
  ```

- **Version bump**: fetch the new release's amd64 SHA-256 from the [k3s releases](https://github.com/k3s-io/k3s/releases), then update **both** `FF_K3S_VERSION` (note the `%2B` encoding for `+`) and `FF_K3S_SHA256` in the same commit. A mismatched pair fails the build loudly — by design.

---

## 9. Related Docs

- Execution plans & decisions: [PLANS/kubernetes-clustering.md](./PLANS/kubernetes-clustering.md) (Slice A) and [PLANS/kubernetes-gpu-operators.md](./PLANS/kubernetes-gpu-operators.md) (Slice B, D1–D7)
- Clustering page spec: [UI_LAYOUT.md §4.5](./UI_LAYOUT.md)
- Image contract (build/pin rules): [CUSTOM_IMAGES.md](./CUSTOM_IMAGES.md)
- Join agent: `discovery/k8s-agent.sh` (bake into your k8s recipe's Containerfile; see §2)
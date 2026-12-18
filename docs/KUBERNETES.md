# FastFarm — Kubernetes Clustering Guide (k3s, Slice A)

> **Status**: Slice A of [PLANS/kubernetes-clustering.md](./PLANS/kubernetes-clustering.md) is implemented and merged on `main`: cluster persistence, the cluster API + node-facing config endpoints, the join agent (`discovery/k8s-agent.sh`), and the working **Clustering** page. A ready-to-sync `k8s-x86_64` image recipe lives in [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images) (`x86_64/k8s/`). The live-hardware verification gate (plan §4: 3-node formation, kubeconfig download, CP-late race, late assignment, heartbeat, rotation) is **open** until run on real hardware.

This guide covers the operator workflow: create a cluster → tag/pin nodes → boot them → `kubectl get nodes` → download the kubeconfig. Troubleshooting and airgap mirroring are in §6 and §7.

---

## 1. What Slice A Delivers

- **Single-control-plane k3s clusters**: you can define one or more clusters; each cluster has **one control-plane** + **N workers** (and each node belongs to at most one cluster), formed by PXE-booting bare-metal nodes into a **custom** `k8s` netboot image.
- **Server-computed cluster status** (D6): `provisioning` → `forming` → `ready`, derived from member liveness — never stored, never user-set.
- **Post-boot cluster config** (D2): assigned nodes fetch `GET /api/v1/nodes/{mac}/cluster-config` after boot; the response carries the role, the full join token, and (once the control-plane heartbeats) the CP endpoint.
- **CP-uploaded kubeconfig** (D7): the control-plane posts `/etc/rancher/k3s/k3s.yaml` back to FastFarm; the UI serves it for download.
- **Plaintext join token with rotation** (D3): the token lives in SQLite (accepted for MVP, same trust model as `ssh_pubkey`); it is only ever served to assigned-node MACs, and the UI shows only a 4-char prefix. Rotation regenerates it.
- **Clock-skew & arch guards**: assigning a node verifies its architecture matches the cluster image (`400` on mismatch) and checks its reported clock skew (surfacing a warning toast and amber alert icon on the Clustering page if skew exceeds the threshold, since etcd and TLS degrade with drifted clocks).

**Not in Slice A** (later slices per the plan): high-availability / multi-control-plane, NVIDIA/AMD GPU Operator day-1 add-ons, Talos/kubeadm images, arm64 k3s.

---

## 2. How a Node Joins

1. The node PXE-boots; tag-weighted selection picks an image — a cluster member is **pinned to the cluster's image** at assignment time, so it deterministically boots the `k8s` recipe.
2. The `k8s` image's `/sbin/init` runs `k8s-agent` (baked from `discovery/k8s-agent.sh`), which:
   - starts the standard `fastfarm-ready` heartbeat agent **underneath**, so the node flips **Online** in Node Status even before a cluster assignment lands;
   - polls `GET /api/v1/nodes/{mac}/cluster-config` with capped exponential backoff (404 = "not assigned yet" → keep retrying).
3. On a 200 response the agent dispatches on role:
   - **control-plane**: launches `k3s server`, waits for the kubeconfig k3s writes, then POSTs it to `POST /api/v1/clusters/{id}/kubeconfig?mac={mac}`.
   - **worker**: re-polls until `cp_endpoint` is published (the CP may still be booting — this is the CP-late race, handled natively), then launches `k3s agent --server $cp_endpoint --token $token`. k3s retries from there on.
4. FastFarm computes cluster status from member heartbeats: no members or CP not online → `provisioning`; CP online and every worker online → `ready`; otherwise → `forming`.

There are **no cluster events in the Live Feed** (`core.EventType` is frozen); node online/offline transitions remain the feed's source of liveness.

---

## 3. Prerequisites

- **A custom `k8s` image built and enabled (required — not built-in):** FastFarm's built-in `default` image does **not** include `k3s` or `k8s-agent`. Selecting `default` (or another plain OS image) on the Clustering page will boot the nodes normally, and the cluster will stay `provisioning` forever.
  - **Fastest path:** connect [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images) on the **Images** page → **Sync All**. It includes `x86_64/k8s/` (`k8s-x86_64`), which bakes in the pinned k3s release (`v1.37.3+k3s1`, SHA-256 verified) and `discovery/k8s-agent.sh` (see §7 for airgap mirroring and version bumps).
  - **Custom recipe:** author your own `image.yaml` + `Containerfile` per [CUSTOM_IMAGES.md](./CUSTOM_IMAGES.md), installing `k3s` and embedding `discovery/k8s-agent.sh` alongside `fastfarm-ready`, and register it via Git sync or inline Containerfile.
- **Matching node architecture (`x86_64` for `k8s-x86_64`):** the backend rejects assigning a node whose architecture does not match the cluster image (`400`). The `k8s-agent.sh` script itself is arch-agnostic, while the ready-to-sync `k8s-x86_64` recipe targets `x86_64`.
- **`#k8s` tag on candidate nodes** (manual tag): not strictly required to assign, but it drives the Clustering page's bulk "Add all #k8s nodes" action and matches the `k8s-x86_64` image's required-tag convention.
- **Synchronized clocks (recommended):** etcd quorum and k3s TLS certificates are sensitive to clock skew. Check the **Time** page (`/time`) if the Clustering page flags a member with a clock-skew warning.

---

## 4. Workflow: Create → Boot → kubectl

1. **Create the cluster** — Clustering page → enter a name → pick your ready `k8s` image (e.g. `k8s-x86_64`, sorted to the top when tagged `#k8s`) → **Create cluster**. A join token is generated server-side (only its 4-char prefix is shown).
2. **Tag & assign nodes** — either:
   - type a node MAC + role (**control-plane** first, **worker** for the rest) and hit **Assign**, or
   - hit **Add all #k8s nodes** to bulk-assign every unassigned `#k8s`-tagged node (the first becomes control-plane when the cluster has none yet).
   Assignment **pins** each node to the cluster's image automatically.
3. **PXE-boot the members.** Order does not matter: workers that boot before the CP re-poll their config until the CP endpoint appears (§6).
4. **Watch it form** — the cluster card moves `provisioning` → `forming` → `ready`; the detail panel shows CP-online, workers-joined counts, and the members table (MAC, role, node status, k3s node name).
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
| `GET /api/v1/clusters` · `POST /api/v1/clusters` | List / create (201; duplicate name → 409) |
| `GET /api/v1/clusters/{id}` · `PATCH` · `DELETE` | Read / rename·re-image·rotate / delete (204) |
| `GET /api/v1/clusters/{id}/nodes` · `POST .../nodes` | Members / assign (pins to cluster image; second CP → 409) |
| `DELETE /api/v1/clusters/{id}/nodes/{mac}` | Unassign (204) |
| `GET /api/v1/clusters/{id}/kubeconfig` | Download (409 before CP upload) |
| `POST /api/v1/clusters/{id}/kubeconfig?mac=` | *Node-facing* — CP agent upload (≤256 KB) |
| `GET /api/v1/nodes/{mac}/cluster-config` | *Node-facing* — post-boot config fetch (D2) |

---

## 6. Troubleshooting

| Symptom | Cause & fix |
| :--- | :--- |
| Worker boots, console shows config re-polling | Normal CP-late race: the worker waits (bounded by `FF_K8S_CP_WAIT_SEC`, default 600 s) for `cp_endpoint`. When the budget expires the agent exits loudly — the heartbeat agent keeps the node **Online**, so re-boot (or re-assign + reboot) the node once the CP is up. No bootloop, no manual intervention needed in the common case. |
| Cluster stuck `provisioning` | No members assigned, the CP is not online yet, **or the cluster points at a non-k8s image** (like `default`). Check that the cluster image includes `k3s` + `k8s-agent`, and check Node Status; a member that never heartbeats is a PXE/network problem, not a cluster one. |
| Amber clock-skew alert on a member | The node's reported clock differs significantly from the cluster clock. Open **Time** (`/time`) to inspect skew and enable RTC sync if needed so etcd/TLS do not fail. |
| Cluster degrades after a node dies | The 90 s offline sweeper flips the node `offline`; status drops `ready` → `forming` (or `provisioning` if the CP was the dead node). Recovers on reboot. |
| Worker joins with "token rejected" | The join token was rotated after the worker last fetched its config. Re-provision the worker (§5). |
| `409 cluster already has a control-plane` | Single-CP rule (D4). Remove the existing CP from the cluster first, or pick another cluster. |
| Node boots a non-k8s image | Its pin was changed or deleted with the cluster. Re-assign it (assignment re-pins) or pin manually in Images. |
| kubeconfig button disabled | The CP has not uploaded yet (`409` by design). Wait for CP **Online** + k3s start, or check the CP console. |

### Agent knobs (`discovery/k8s-agent.sh`, env or kernel args)

| Knob | Default | Meaning |
| :--- | :--- | :--- |
| `FF_K8S_DRY_RUN` | `0` | `1` = skip launching k3s **and** the kubeconfig wait/upload (CI/tests) |
| `FF_K8S_POLL_BASE_SEC` / `FF_K8S_POLL_MAX_SEC` | `2` / `30` | cluster-config poll backoff floor/cap (seconds) |
| `FF_K8S_CP_WAIT_SEC` | `600` | worker: max seconds to wait for `cp_endpoint` |
| `FF_CLUSTER_CONFIG_URL` | derived | full cluster-config URL override (tests) |
| `FF_KUBECONFIG_FILE` | `/etc/rancher/k3s/k3s.yaml` | kubeconfig path the CP waits for |
| `FF_K3S_BIN` | `k3s` (image installs `/usr/local/bin/k3s`) | k3s binary override |

The control-plane kubeconfig wait itself is a hard 300 s budget (not a knob) — k3s server writes the file or the CP tail gives up loudly.

---

## 7. Airgap Mirroring & Version Bumps (D1)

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

## 8. Related Docs

- Execution plan & decisions D1–D7: [PLANS/kubernetes-clustering.md](./PLANS/kubernetes-clustering.md)
- Clustering page spec: [UI_LAYOUT.md §4.5](./UI_LAYOUT.md)
- Image contract (build/pin rules): [CUSTOM_IMAGES.md](./CUSTOM_IMAGES.md)
- Join agent: `discovery/k8s-agent.sh` (bake into your k8s recipe's Containerfile; see §2)
# Plan: Fix k3s PATH Discovery, Live `k8s_node`/`k8s_ready` Telemetry & Honest Cluster Readiness

> **Status**: ✅ **Implemented** — Tracks A–C merged to `main` (`b059644`, `ddc3d19`); verified by local `go test -race -count=1`, `shellcheck`, CI (`ci.yml`), and Heavy E2E (`e2e-heavy.yml`, run `51818710720`, 7/7 jobs green). Track D (`svyourmom/fastfarm-images` sync) and live 4-node cluster re-test will run together right after [clock-skew-fix.md](./clock-skew-fix.md) lands so custom images only need one rebuild.
> **Scope**:
> - **FastFarm repo** (`e2e/k8s-readiness-and-path-fix`): `discovery/{k8s-agent.sh,fastfarm-ready.sh,agents_test.go}`, `packaging/default-image/{fastfarm-ready.sh,Containerfile}`, `internal/core/{types,dto,ports}.go` (comments only — zero wire breaks), `internal/store/{clusters,nodes,clusters_test,nodes_test}.go`, `internal/api/{boot_handlers,cluster_test}.go`, `web/src/{api/mocks.ts,pages/ClusteringPage.tsx}`, `test/ui/smoke.spec.ts`, `docs/{KUBERNETES,UI_LAYOUT,DESIGN_SPEC}.md`, `docs/website/kubernetes.html`.
> - **Follow-up in `svyourmom/fastfarm-images`** (after FastFarm merge): `x86_64/k8s/Containerfile` (`/sbin/init` `PATH` + re-embedded `k8s-agent` & `fastfarm-ready`), `x86_64/{k8s-nvidia,k8s-rocm}/Containerfile` (re-embedded `k8s-agent` & `fastfarm-ready`), and remaining recipes' embedded `fastfarm-ready`.

---

## 1. Problem Summary (Verified Live)

Booting a 4-node cluster on `k8s-x86_64` exposed three tightly coupled defects:

1. **`k3s` is not on the agent's `PATH` (root cause of cluster boot failure):**
   - `svyourmom/fastfarm-images` `x86_64/k8s/Containerfile` installs `k3s` at `/usr/local/bin/k3s`, but its `/sbin/init` sets `export PATH=/sbin:/bin:/usr/sbin:/usr/bin` (excluding `/usr/local/bin`).
   - `discovery/k8s-agent.sh` defaults `k3s_bin=k3s` without ensuring `/usr/local/bin` is on `PATH`, without falling back to `/usr/local/bin/k3s`, and without checking that `$k3s_bin` is executable before backgrounding `"$k3s_bin" "$@" >>... 2>&1 &`.
   - On the control plane, the backgrounded subshell immediately fails with `k3s: not found`, the agent waits 300 s for `/etc/rancher/k3s/k3s.yaml`, then exits `1`; on workers, `k8s-agent` exits `0` immediately after the backgrounded launch fails. Meanwhile `fastfarm-ready` keeps running underneath so all nodes report green **Online**, port `6443` refuses connections, and `has_kubeconfig` stays `false`.
2. **`k8s_node` and `k8s_ready` are never reported by `fastfarm-ready.sh`:**
   - The database (`nodes.k8s_node`, `nodes.k8s_ready` in `002_clusters.sql`), store (`MarkK8sState`), API (`handleReady` reading `ReadyRequest.K8sNode`/`K8sReady`), DTOs, and Clustering UI (`k3s node` column) already exist end-to-end.
   - `discovery/fastfarm-ready.sh` never populates `k8s_node` or `k8s_ready`, and `discovery/k8s-agent.sh` never hands off node name / k8s readiness info to `fastfarm-ready`.
   - Additionally, `internal/store/nodes.go` (`UpdateNode`, `MarkOfflineBefore`) and reboot paths (`handleIPXEScript`, `handleCheckin`) do not clear stale `k8s_node` / `k8s_ready` when a node leaves `online`.
3. **Cluster status & worker counts conflate OS heartbeats with Kubernetes readiness:**
   - `internal/store/clusters.go` (`livenessAgg`, `ClusterLiveness`, `AllClusterLiveness`) computes `CPOnline`, `WorkerReady`, and `Status` (`provisioning` / `forming` / `ready`) strictly from OS `nodes.status = 'online'`, ignoring `nodes.k8s_ready` and `clusters.kubeconfig`.
   - Result: the Clustering UI displays **`ready`** and **`3 workers ready`** while `k3s` is not running, `6443` refuses connections, `has_kubeconfig` is `false`, and every member row shows `k3s node: —`.

### Explicit Non-Goals
- **No schema migrations and no wire/DTO field count changes:** `nodes.k8s_node`, `nodes.k8s_ready`, `clusters.kubeconfig`, `ReadyRequest.{k8s_node,k8s_ready}`, `NodeDTO.{k8s_node,k8s_ready}`, and `ClusterDTO.{status,cp_online,worker_ready,has_kubeconfig}` already exist (`audit_ddl_test.go`, `audit_contracts_test.go`, and `audit_routes_test.go` stay at exact current counts).
- **Zero overhead or payload change on non-k8s images:** When no k8s state file exists, `fastfarm-ready.sh` omits `k8s_node` and `k8s_ready` completely.
- **Keep `handleClusterConfig` (`cp_endpoint`) backward-compatible:** `cp_endpoint` continues to be returned once the control-plane node is `online` with an IP (`k3s agent` retries `:6443` natively).

---

## 2. Key Design Decisions

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| D1 | `k3s` binary discovery & fail-fast in `k8s-agent.sh` | Ensure `/usr/local/sbin:/usr/local/bin` are on `PATH` at startup. When `FF_K3S_BIN` is unset, resolve via `command -v k3s`, else `/usr/local/bin/k3s` if `[ -x /usr/local/bin/k3s ]`, else `k3s`. Unless `dry_run=1`, verify `command -v "$k3s_bin" >/dev/null 2>&1 \|\| [ -x "$k3s_bin" ]` before launching `k3s`, failing immediately with a clear stderr + log error if missing. On CP, capture `k3s_pid=$!` and check `kill -0 "$k3s_pid"` during the kubeconfig wait loop so an early `k3s server` exit fails immediately instead of waiting 300 s. | Fixes `k8s-x86_64` even before its `/sbin/init` `PATH` is updated, protects all custom `#k8s` recipes, and eliminates silent 300 s hangs and silent worker exits. |
| D2 | `k8s-agent` ↔ `fastfarm-ready` state handoff | Right before launching `k3s` (after resolving `node_name`, `role`, `k3s_bin`, `kubeconfig_file`), `k8s-agent.sh` writes an atomic key=value state file at `/run/fastfarm/k8s-state` (overridable via `FF_K8S_STATE_FILE`): `K8S_NODE`, `K8S_ROLE`, `K8S_BIN`, `K8S_KUBECONFIG`. `fastfarm-ready.sh` reads it safely with `while IFS="=" read -r k v` (never `source`/`.`). | `k8s-agent` starts `fastfarm-ready &` *before* polling `/cluster-config` or computing `node_name`. A tmpfs state file cleanly decouples startup order and requires zero IPC sockets or extra processes. |
| D3 | Live per-heartbeat `k8s_ready` probe in `fastfarm-ready.sh` | On each `post_ready()`, when `$k8s_state_file` exists and `K8S_NODE` is non-empty, probe live readiness: (a) if `FF_K8S_READY_CMD` is set (test hook), run `sh -c "$FF_K8S_READY_CMD"`; (b) else if `K8S_ROLE = control-plane`, check `[ -s "$K8S_KUBECONFIG" ]` and `timeout 5 "$K8S_BIN" kubectl --kubeconfig "$K8S_KUBECONFIG" get node "$K8S_NODE" -o jsonpath="{.status.conditions[?(@.type==\"Ready\")].status}"` equals `True`; (c) else (`worker`), check `wget -q -T 3 -O - http://127.0.0.1:10248/healthz` equals `ok`. Emit `"k8s_node":"...","k8s_ready":true\|false` in the `/ready` JSON body. | Live probing detects both startup lag and mid-flight k3s crashes (flipping `k8s_ready` back to `false` while `K8S_NODE` stays non-empty, so `handleReady` persists the transition). `k3s agent` only starts kubelet (`127.0.0.1:10248/healthz`) after authenticating with the CP and joining. |
| D4 | Honest `ClusterLiveness` semantics (refined D6) | Join `clusters` + `nodes` in `ClusterLiveness` and `AllClusterLiveness` to read `cluster_role`, `status`, `k8s_ready`, and `has_kubeconfig` (`kubeconfig IS NOT NULL AND length(kubeconfig) > 0`). Rules: `CPOnline` = CP member has `status == online && k8s_ready && has_kubeconfig`; `WorkerReady` = count of workers with `status == online && k8s_ready`; `Status` = `provisioning` if `NodeCount == 0 \|\| !CPOnline`, `ready` if `CPOnline && workers == WorkerReady`, else `forming`. | Eliminates false `ready` / `N workers ready` reports when OS heartbeats work but `k3s` failed to start, crashed, or never uploaded kubeconfig. Reuses existing `ClusterDTO` fields cleanly. |
| D5 | Stale `k8s_node` / `k8s_ready` cleanup on offline or reboot | Clear `k8s_node = NULL, k8s_ready = 0` in `MarkOfflineBefore`, in `UpdateNode` when `patch.Status != nil && *patch.Status != core.StatusOnline`, and in `handleIPXEScript` / `handleCheckin` when a known node reboots. Keep `handleReady` additive for legacy online heartbeats (`if req.K8sNode != "" \|\| req.K8sReady`). | Guarantees a rebooted or offline node cannot carry stale `k8s_ready = 1` across boots, while preserving `TestReadyPreservesK8sStateFromLegacyAgent` for an already-online node. |
| D6 | Zero single quotes in both agent scripts | Both `discovery/k8s-agent.sh` and `discovery/fastfarm-ready.sh` must contain **zero `'` characters** and pass `shellcheck -s sh` cleanly; `packaging/default-image/{fastfarm-ready.sh,Containerfile}` must remain byte-identical to `discovery/fastfarm-ready.sh` (`TestDefaultImageReadyScriptSync`). | Required for single-quoted `RUN printf '%s\n'` embedding in `Containerfile`s across both `FastFarm` and `svyourmom/fastfarm-images`. |

---

## 3. Implementation Tracks & File Ownership

Execute the FastFarm work on branch **`e2e/k8s-readiness-and-path-fix`** so pushing triggers `.github/workflows/e2e-heavy.yml` (dual-arch bundle rebuilds + 3 QEMU PXE boots + `dhcp-netns` + Playwright UI smoke).

### Track A — Agent Scripts & Unit Tests (`discovery/` + `packaging/default-image/`)
- **Owned files**:
  - `discovery/k8s-agent.sh`
  - `discovery/fastfarm-ready.sh`
  - `discovery/agents_test.go`
  - `packaging/default-image/fastfarm-ready.sh`
  - `packaging/default-image/Containerfile`
- **Deliverables**:
  1. **`discovery/k8s-agent.sh`:**
     - Ensure `/usr/local/sbin` and `/usr/local/bin` are on `PATH` (preserving any existing test-prepended `PATH` entries by appending missing `/usr/local/sbin` / `/usr/local/bin` rather than shadowing test fakes at the front of `PATH`!).
     - Add `FF_K8S_STATE_FILE` knob (default `/run/fastfarm/k8s-state`) and export it before launching `ready_agent` so `fastfarm-ready` reads the same path.
     - Resolve `k3s_bin`: if `FF_K3S_BIN` (env or cmdline) is empty, check `command -v k3s`, then `[ -x /usr/local/bin/k3s ]` → `/usr/local/bin/k3s`, else `k3s`.
     - Add `ensure_k3s_bin()` helper (called when `dry_run != 1`): check `command -v "$k3s_bin" >/dev/null 2>&1 || [ -x "$k3s_bin" ]`; if missing, print a clear error to stderr (and append to `$log_dir/k3s-<role>.log`) and `exit 1`.
     - Add `write_k8s_state()` helper: atomically write `K8S_NODE`, `K8S_ROLE`, `K8S_BIN`, `K8S_KUBECONFIG` to `$k8s_state_file` (creating parent dir, writing temp file + `mv`) right after computing `node_name` and before launching `k3s` (also write in `dry_run` mode when `FF_K8S_STATE_FILE` is set, or always after role/node_name validation — check existing `dry_run` tests so nothing breaks if `/run/fastfarm` isn't writable on macOS/non-root: guard with `mkdir -p ... 2>/dev/null || return 0`!).
     - On `control-plane`: capture `k3s_pid=$!` after launching `"$k3s_bin" "$@" >>"$log_dir/k3s-server.log" 2>&1 &`, and in the kubeconfig wait loop check `if ! kill -0 "$k3s_pid" 2>/dev/null; then echo "k8s-agent: ERROR: k3s server exited before creating $kubeconfig_file ..." >&2; exit 1; fi`.
     - Keep **zero `'` characters** and `shellcheck -s sh` clean.
  2. **`discovery/fastfarm-ready.sh` (synced to `packaging/default-image/fastfarm-ready.sh` & `Containerfile`):**
     - Add `FF_K8S_STATE_FILE` (default `/run/fastfarm/k8s-state`) and `FF_K8S_READY_CMD` (test hook) knobs.
     - Add `read_k8s_state()` (safe `while IFS="=" read -r k v` parser for `K8S_NODE`, `K8S_ROLE`, `K8S_BIN`, `K8S_KUBECONFIG`) and `check_k8s_ready()`:
       - If `FF_K8S_READY_CMD` is set: `sh -c "$FF_K8S_READY_CMD" >/dev/null 2>&1` → `true` / `false`.
       - Else if `k8s_role = control-plane`: require `[ -s "$k8s_kubeconfig" ]` and `k8s_bin` executable/on-PATH, then check `kubectl get node "$k8s_node"` Ready condition equals `True` (bounded with `timeout 5` when available).
       - Else (`worker`): check `wget -q -T 3 -O - "http://127.0.0.1:10248/healthz" 2>/dev/null` equals `ok`.
     - In `post_ready()`: if `read_k8s_state` finds non-empty `k8s_node`, append `,"k8s_node":"$(json_escape "$k8s_node")","k8s_ready":$k8s_ready_json` (`true` or `false`). When no state file exists, omit both fields completely.
     - Sync byte-for-byte to `packaging/default-image/fastfarm-ready.sh` and regenerate the `RUN printf` chunks in `packaging/default-image/Containerfile` (updating the header line-range comment if chunk count/lines change).
     - Keep **zero `'` characters** and `shellcheck -s sh` clean.
  3. **`discovery/agents_test.go`:**
     - `TestK8sAgentResolvesUsrLocalBinAndFailsFast`: verifies (a) when `FF_K3S_BIN` is unset and `k3s` is missing, `k8s-agent.sh` fails immediately (`< 5s`, non-zero exit) instead of waiting 300 s; (b) when `k3s server` exits early before writing kubeconfig, `k8s-agent.sh` aborts immediately instead of waiting 300 s; (c) `PATH` appends `/usr/local/sbin:/usr/local/bin` without shadowing caller-prepended test directories.
     - `TestK8sAgentStateAndReadyReportsK8sFields`: verifies `k8s-agent.sh` writes `FF_K8S_STATE_FILE` with `K8S_NODE`/`K8S_ROLE`/`K8S_BIN`/`K8S_KUBECONFIG`, and `fastfarm-ready.sh` sends `"k8s_node":"..."` + `"k8s_ready":true` when `FF_K8S_READY_CMD="exit 0"`, `"k8s_ready":false` when `FF_K8S_READY_CMD="exit 1"`, and omits both when no state file exists.
     - Add a zero-single-quote assertion for `discovery/k8s-agent.sh` inside `TestDefaultImageReadyScriptSync` (or a sibling `TestK8sAgentNoSingleQuotes`).

### Track B — Honest Store Liveness & Stale-State Cleanup (`internal/core/`, `internal/store/`, `internal/api/`)
- **Owned files**:
  - `internal/core/{types,dto,ports}.go` (doc-comment updates only; zero struct/field changes)
  - `internal/store/{clusters,nodes,clusters_test,nodes_test}.go`
  - `internal/api/{boot_handlers,cluster_test}.go`
- **Deliverables**:
  1. **`internal/store/clusters.go`:**
     - Update `livenessAgg` to accept `(role, status string, k8sReady bool)` and `finalize(hasKubeconfig bool)`:
       - `CPOnline = cpK8sReady && hasKubeconfig` (where `cpK8sReady` requires CP member `status == online && k8s_ready == true`).
       - `WorkerReady` counts workers with `status == online && k8s_ready == true`.
       - `Status`: `provisioning` when `NodeCount == 0 || !CPOnline`; `ready` when `CPOnline && workers == WorkerReady`; `forming` otherwise.
     - Update `ClusterLiveness` and `AllClusterLiveness` queries to join `clusters c LEFT JOIN nodes n ON n.cluster_id = c.id` and select `n.cluster_role, n.status, n.k8s_ready, (c.kubeconfig IS NOT NULL AND length(c.kubeconfig) > 0)`.
     - Preserve the zero-member cluster behavior (`ClusterLiveness` returns zero-member `provisioning` when cluster has no members; `AllClusterLiveness` includes memberless clusters as `provisioning`).
  2. **`internal/store/nodes.go` & `internal/api/boot_handlers.go`:**
     - In `MarkOfflineBefore`: clear `k8s_node = NULL, k8s_ready = 0` alongside `reboot_requested = 0`.
     - In `UpdateNode`: when `patch.Status != nil && *patch.Status != core.StatusOnline`, also clear `k8s_node = NULL, k8s_ready = 0`.
     - In `handleIPXEScript` / `handleCheckin`: clear stale `k8s_node` / `k8s_ready` on reboot into PXE or Discovery (e.g., alongside `clearStaleRebootRequest` or via a small helper calling `MarkK8sState(ctx, node.MAC, "", false)` when `node.K8sNode != "" || node.K8sReady`).
  3. **Tests (`internal/store/clusters_test.go`, `internal/store/nodes_test.go`, `internal/api/cluster_test.go`):**
     - Update `TestClusterLiveness`, `TestAllClusterLiveness`, and `TestClusterStatusComputed` for the refined D6 rules, and add explicit regression subtests:
       - CP OS online + `k8s_ready=false` + no kubeconfig → `provisioning`, `CPOnline=false`
       - CP OS online + `k8s_ready=true` + no kubeconfig → `provisioning`, `CPOnline=false`
       - CP OS online + `k8s_ready=false` + kubeconfig uploaded (k3s died) → `provisioning`, `CPOnline=false`
       - CP k8s-ready + kubeconfig, workers OS online + `k8s_ready=false` → `forming`, `WorkerReady=0`
       - CP k8s-ready + kubeconfig, all workers OS online + `k8s_ready=true` → `ready`, `WorkerReady=N`
     - Verify `MarkOfflineBefore`, non-online `UpdateNode`, and PXE/checkin reboot clear stale `k8s_node` / `k8s_ready`.
     - Verify existing `TestReady...` legacy-agent test (online node sending `/ready` without k8s fields preserves existing `k8s_node`/`k8s_ready`) remains green.

### Track C — Clustering UI Polish, Playwright Smoke & Docs (`web/`, `test/ui/`, `docs/`)
- **Owned files**:
  - `web/src/api/mocks.ts`
  - `web/src/pages/ClusteringPage.tsx`
  - `test/ui/smoke.spec.ts`
  - `docs/{KUBERNETES,UI_LAYOUT,DESIGN_SPEC}.md`
  - `docs/website/kubernetes.html`
- **Deliverables**:
  1. **`web/src/api/mocks.ts`:**
     - Update `recomputeCluster` to match the store D6 rule (`cp_online` requires CP `status === 'online' && Boolean(n.k8s_ready) && c.has_kubeconfig`; `worker_ready` counts workers with `status === 'online' && Boolean(n.k8s_ready)`). Ensure seeded mock cluster nodes have `k8s_ready: true` where expected so mock fixtures stay realistic.
  2. **`web/src/pages/ClusteringPage.tsx`:**
     - In the **Control-plane** status card: display `k3s ready` when `cluster.cp_online` is true, `waiting for k3s` when a CP member's OS is `online` but `!cluster.cp_online`, and `not online yet` otherwise.
     - In the **k3s node** member table cell: render `m.node.k8s_node` with a crisp status pill/tag:
       - `k8s_node` set & `k8s_ready === true`: `<k8s_node>` + green `ready` badge
       - `k8s_node` set & `!k8s_ready`: `<k8s_node>` + amber `joining` (or `not ready`) badge
       - `k8s_node` empty & OS `online`: `—` + muted `waiting for k3s` hint
       - otherwise: `—`
     - Keep `workerTotal` calculation accurate even when `!cluster.cp_online`: derive from `memberList.filter((m) => m.role === 'worker').length` (or fallback cleanly when members haven't loaded yet).
  3. **`test/ui/smoke.spec.ts`:**
     - Extend or add a Playwright smoke test on `/clustering` verifying:
       - A cluster with an OS-online CP and OS-online worker (no `k8s_ready` / no kubeconfig) stays **`provisioning`** (`waiting for k3s`, `0 / 1` workers joined, `—` k3s node) — never falsely **`ready`**.
       - After CP reports `k8s_node` + `k8s_ready: true` + uploads kubeconfig, status moves to **`forming`** (`k3s ready`, `0 / 1` workers joined, CP `k8s_node` + `ready` visible, Download kubeconfig enabled).
       - After worker reports `k8s_node` + `k8s_ready: true`, status moves to **`ready`** (`1 / 1` workers joined, worker `k8s_node` + `ready` visible).
  4. **Docs sync:**
     - Update `docs/KUBERNETES.md`, `docs/website/kubernetes.html`, `docs/UI_LAYOUT.md`, and `docs/DESIGN_SPEC.md` (strictly outside frozen §6 DDL!) to document live `k8s_node`/`k8s_ready` heartbeat reporting, `/usr/local/bin/k3s` resolution, and honest Kubernetes readiness rules (`k8s_ready` + `has_kubeconfig`).

### Track D — Follow-Up in `svyourmom/fastfarm-images` *(Post-Merge Sync)*
- In `x86_64/k8s/Containerfile`: update `/sbin/init` `PATH` to `/usr/local/sbin:/usr/local/bin:/sbin:/bin:/usr/sbin:/usr/bin`.
- Re-embed the updated `discovery/k8s-agent.sh` into `x86_64/{k8s,k8s-nvidia,k8s-rocm}/Containerfile` and the updated `discovery/fastfarm-ready.sh` across all 8 recipes (`x86_64/*` and `arm64/*`).
- Push to `svyourmom/fastfarm-images` `main`, then in FastFarm UI click **Sync All** → **Rebuild** on `k8s-x86_64` (and any built GPU k8s images).

---

## 4. End-to-End Verification Gates

1. **Fast automated gate (`ci.yml` + local):**
   - `gofmt -l .`, `go vet ./...`, `sh packaging/check-discovery-drift.sh`
   - `sh -n discovery/k8s-agent.sh discovery/fastfarm-ready.sh`
   - `shellcheck -s sh discovery/k8s-agent.sh discovery/fastfarm-ready.sh packaging/default-image/fastfarm-ready.sh`
   - `go test -race -count=1 ./...` (including `audit_ddl_test.go`, `audit_contracts_test.go`, `audit_routes_test.go`, `TestDefaultImageReadyScriptSync`, new `k8s-agent` + `fastfarm-ready` tests, updated `ClusterLiveness` / `TestClusterStatusComputed` tests)
   - `cd web && npm run typecheck && VITE_USE_MOCKS=false npm run build` + zero mock strings in `web/dist/assets/`
2. **Heavy E2E gate (`e2e-heavy.yml` on branch `e2e/k8s-readiness-and-path-fix`):**
   - All 7 jobs green (`bundles` `x86_64` + `arm64`, `qemu-pxe` `x86_64-uefi` + `x86_64-bios` + `arm64-uefi`, `dhcp-netns`, and `ui-playwright` including the new honest-readiness Clustering smoke test).
3. **Post-merge live-hardware check (4-node `k8s-x86_64` cluster):**
   - Sync + rebuild `k8s-x86_64`, reboot all 4 nodes via **Reboot OS**:
     - CP starts `/usr/local/bin/k3s server`, binds `:6443`, uploads kubeconfig (`has_kubeconfig: true`), and reports `k8s_node` + `k8s_ready: true`.
     - Workers join `https://<cp>:6443`, pass `127.0.0.1:10248/healthz`, and report `k8s_node` + `k8s_ready: true`.
     - Clustering UI progresses cleanly `provisioning` → `forming` → `ready` (`3 / 3 workers joined`), displays every member's `k3s node` name + `ready` badge, and **Download kubeconfig** works with `kubectl get nodes` showing all 4 nodes `Ready`.

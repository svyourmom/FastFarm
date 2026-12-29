# Plan: Unified Clustering Node Picker & Inventory Multi-Select Bulk Operations

> **Status**: ✅ **Implemented & Merged** (`cb27223` on `main`, Heavy CI + Playwright green) — `/clustering` multi-select picker and inline/bulk **Reboot OS** verified live on 5-VM Proxmox rig; `/inventory` bulk action bar + `disabled → discovering` fix covered by Playwright E2E.
> **Related**: [docs/PLANS/kubernetes-clustering.md](./kubernetes-clustering.md), [docs/PLANS/kubernetes-gpu-operators.md](./kubernetes-gpu-operators.md), [docs/PLANS/in-band-reboot-and-ready-sync.md](./in-band-reboot-and-ready-sync.md), [docs/UI_LAYOUT.md §4.3 & §4.5](../UI_LAYOUT.md)
> **Scope**:
> - **FastFarm repo** (`e2e/cluster-picker-and-inventory-bulk`):
>   - **Track A (`/clustering` picker, GPU auto-override & inline/bulk Reboot OS)**: `web/src/pages/ClusteringPage.tsx`.
>   - **Track B (`/inventory` multi-select bulk bar + `disabled → discovering` re-enable bugfix)**: `web/src/pages/InventoryPage.tsx`, `web/src/api/mocks.ts`.
>   - **Track C (Playwright smoke tests & normative docs)**: `test/ui/smoke.spec.ts`, `docs/{UI_LAYOUT,KUBERNETES,GETTING_STARTED}.md`, `docs/website/kubernetes.html`.
> - **Zero backend, schema, DTO, route, or `fastfarm-images` changes.**

---

## 1. Problem Summary & Live-Code Findings

Bootstrapping a Kubernetes cluster or reconfiguring a group of nodes currently requires repetitive per-node clicks across multiple pages:

1. **Redundant `#k8s` tagging & OS pinning for Kubernetes clusters:**
   - The backend (`internal/store/clusters.go:AssignClusterNode`) **already** pins each assigned member to the cluster's image (or per-node override) and `internal/core/selector.go` gives manual pins precedence over required-tag gating — the backend never required `#k8s` on a node.
   - However, `web/src/pages/ClusteringPage.tsx` only offers a raw MAC `<input>` or **Add all `#k8s` nodes** (`bulkAdd`, which filters strictly on `n.tags.includes('#k8s')` and passes no GPU image override). Operators therefore open every node drawer on `/inventory` to manually add `#k8s`, return to `/clustering` to assign, manually re-assign GPU workers with `k8s-nvidia-x86_64` / `k8s-rocm-x86_64`, and then return to `/inventory` again to click **Reboot OS** one node at a time because `/clustering` has no reboot controls.
2. **No bulk fleet operations on `/inventory`:**
   - Tagging multiple nodes (`#compute`, `#ubuntu`, `#doom`, `#rtc-sync`), pinning/clearing an OS image, rebooting online nodes, or disabling/re-enabling PXE boot across a rack all require opening each node's `NodeDrawer` individually.
3. **Existing live bug uncovered during audit — re-enabling a `disabled` node fails with `409 Conflict`:**
   - `internal/core/lifecycle.go:75-78` enforces that `disabled → discovering` is the **only** legal transition out of `disabled`.
   - `web/src/pages/InventoryPage.tsx:378` currently sends `{ status: 'offline' }` when switching **Boot State** from `Disabled` back to `Enabled`, which the real API (`internal/api/node_handlers.go:101`) rejects with `409 Conflict` (`core: invalid node status transition: disabled → offline`). (`mocks.ts` masked this because `mockApi.patchNode` skipped lifecycle validation.)

### Explicit Non-Goals
- **No auto-tagging `#k8s` when pinning an image:** Pinning and tag-based selection stay cleanly separated so unpinning a node never leaves behind a stale `#k8s` tag that hijacks future image selection.
- **No backend Go code, SQLite migrations, DTO changes, or new API routes:** Everything builds cleanly on existing endpoints (`GET /api/v1/nodes`, `PATCH /api/v1/nodes/{id}`, `POST/DELETE /api/v1/nodes/{id}/reboot`, `POST/DELETE /api/v1/clusters/{id}/nodes`). `test/e2e/audit_{ddl,contracts,routes}_test.go` remain at exact current counts (`7` tables, `52` server routes, `38` client routes, `1` SSE route).
- **No changes to `discovery/`, `packaging/`, or `svyourmom/fastfarm-images`.**
- **No bulk destructive Delete on `/inventory`:** Deleting nodes remains an explicit single-node Danger Zone action in `NodeDrawer` to prevent accidental fleet wipes.

---

## 2. Key Design Decisions

| # | Decision | Pinned Choice | Rationale |
| :--- | :--- | :--- | :--- |
| D1 | Replace MAC-first assignment on `/clustering` with an unassigned-node multi-select picker | Show a checklist of all discovered unassigned nodes (`!n.cluster_id` and not in `memberList`) directly inside `ClusterDetail`, displaying checkbox, hostname + MAC, status badge, arch, `#nvidia`/`#amd`/`#k8s` badges, per-row **Role** selector (`worker` \| `control-plane`), and per-row **Image** selector (`Cluster default` or matching `#k8s` image). Provide quick-select buttons: **Select all**, **Select `#k8s`**, and **Clear**, plus a compact collapsible `▸ Enter MAC manually` toggle preserving manual MAC entry for pre-seeded/unseen MACs. | Eliminates mandatory `#k8s` pre-tagging and MAC copy-pasting while keeping the `#k8s` workflow one click away and never duplicating already-assigned members in the picker (preserving `smoke.spec.ts` `getByRole('row').filter({ hasText: cpMac })`). |
| D2 | Smart role & GPU image defaults in the `/clustering` picker | When the operator checks nodes (via checkbox, **Select all**, or **Select `#k8s`**): (1) **Role default**: if the cluster has no `control-plane` (`!hasCp`) and no other checked draft row is `control-plane`, assign `control-plane` to the first checked non-GPU node (falling back to the first checked node if all checked nodes have GPUs); all other checked rows default to `worker`. Selecting `control-plane` on a different checked row automatically switches the previous draft `control-plane` back to `worker` (so the UI never submits two CPs). When `hasCp` is already true, `control-plane` is disabled on all picker rows. (2) **GPU image override default**: for any checked `worker` with `#nvidia` or `#amd`, auto-select the highest-precedence enabled `#k8s` image matching BOTH the vendor tag (`#nvidia`/`#amd`) and node arch (`!n.arch \|\| i.arch === n.arch`), preferring `ready` over `pending`/`building`. Leave `control-plane` and CPU workers on `Cluster default` unless the operator explicitly picks an override. (3) **Arch mismatch warning**: if a checked node's `arch` is non-empty and differs from the effective image's `arch`, display an inline amber badge (`arch mismatch: node <arch> vs image <arch>`) so the operator sees it before clicking **Assign selected**. | Handles heterogeneous CPU-CP + NVIDIA/AMD-worker clusters in one click without tripping the amber GPU-image mismatch warning or server-side `400` arch / `409` single-CP rejections. |
| D3 | Polling-safe draft state on `/clustering` & `/inventory` | **Clustering**: store picker state as `draft: Record<string, { selected: boolean; role: ClusterRole; imageId: string }>` keyed by normalized lowercase MAC. On 15 s `nodes` polls, never overwrite an existing entry's `selected`, `role`, or `imageId`; only prune MACs that became cluster members or disappeared from `nodes`. **Inventory**: store `selectedIds: Set<string>`; on 15 s `nodes` polls, prune only IDs no longer in `nodes` (never clearing active selections). Row checkbox cells call `e.stopPropagation()` so clicking MAC/hostname still opens `NodeDrawer`. Header select-all checkbox operates on the **currently filtered** visible rows (`filtered`), with `indeterminate` state when partially selected. | Prevents 10–15 s background `useQuery` polls from wiping in-progress operator selections or dropdown edits. |
| D4 | Assignment execution order on `/clustering` | Clicking **Assign selected (`N`)** submits sequentially via existing `assignClusterNode`: any selected `control-plane` row is submitted first, followed by selected `worker` rows. Show any `clock_warning` toasts returned, summarize `"Assigned X/N nodes"` (plus error toast on partial failure), clear assigned MACs from `draft`, and refresh `members`, `nodes`, and `onChanged()`. | Guarantees deterministic CP-first creation and clean partial-failure feedback without requiring a new batch API endpoint. |
| D5 | Inline & bulk **Reboot OS** on `/clustering` | Every member row in `ClusterDetail` gets an inline reboot control alongside **Remove** (matching `TimePage.tsx` & `InventoryPage.tsx`): if `m.node?.reboot_requested` → amber `Queued (≤30s)` pill + **Cancel** (`cancelNodeReboot(m.node.id)`); else if `m.node?.status === 'online'` → **Reboot OS** button opening `ConfirmDialog` titled **`Reboot OS (in-band)?`**. In the cluster actions bar, add **Reboot pending (`M`)** (visible/enabled whenever `M > 0`), where "pending" = `m.node?.status === 'online' && !m.node.reboot_requested && effectiveImageId !== '' && m.node.last_booted_image_id !== effectiveImageId` (Online members not yet booted into their assigned cluster image). Clicking **Reboot pending (`M`)** opens `ConfirmDialog` titled **`Reboot 1 cluster node (in-band)?`** (when `M === 1`) or **`Reboot M cluster nodes (in-band)?`** (when `M > 1`), then calls `rebootNode(m.node.id)` sequentially and shows `"Queued OS reboot for X/M nodes"`. Do **not** include the word `"Delete"` in any new button label (preserving `smoke.spec.ts:556` `getByRole('button', { name: /Delete/ })`). | Completes the end-to-end cluster bring-up on `/clustering` without bouncing to `/inventory` and without rebooting members that already booted into the cluster image. |
| D6 | Multi-select bulk action bar on `/inventory` | Add a checkbox column (desktop table) and per-card checkbox (mobile `<md` list) on `InventoryPage.tsx`. When `selectedIds.size > 0`, render a compact sticky bulk-action bar above the table showing `N selected` (plus `(K hidden by filter)` if any selected nodes are outside `filtered`), **Clear**, and five actions operating on the selected `NodeDTO`s: (1) **Add tag** (input + **Add** button; normalizes lowercase `#`-prefix, skips nodes that already have the tag in `manual_tags` or `auto_tags`, calls `patchNode(id, { manual_tags: [...n.manual_tags, tag] })`); (2) **Remove tag** (dropdown of manual tags present across selected nodes + **Remove** button; skips nodes lacking that manual tag, calls `patchNode(id, { manual_tags: n.manual_tags.filter(...) })` — auto tags are never listed so operators see clearly which tags are removable); (3) **Pin image** (select `Auto (Tag Scoring)` or any enabled `ready`/`pending`/`building` image + **Apply** button; calls `patchNode(id, { pinned_image_id: imageId })`, which also clears `pending_pinned_image` server-side); (4) **Reboot OS** (enabled when `>= 1` selected node is `online && !reboot_requested`; opens `ConfirmDialog` titled **`Reboot 1 online node (in-band)?`** when `N === 1` or **`Reboot N online nodes (in-band)?`** when `N > 1`, noting how many non-online/already-queued nodes are skipped; also offers **Cancel reboots (`Q`)** when `>= 1` selected node has `reboot_requested === true`); (5) **Disable** / **Enable** PXE boot (Disable skips already `disabled` nodes and sends `{ status: 'disabled' }`; Enable skips non-`disabled` nodes and sends `{ status: 'discovering' }`). | Covers every non-k8s fleet workflow with zero backend changes, explicit per-action skipping rules, and clear summary toasts (`"Updated X nodes (Y skipped)"`). |
| D7 | Fix single-node & mock `disabled → discovering` transition | In `InventoryPage.tsx` `NodeDrawer` Boot State selector (line 378), change re-enable payload from `{ status: 'offline' }` to `{ status: 'discovering' }` (matching `internal/core/lifecycle.go:75-78`) and update toast copy to `"PXE boot re-enabled — node returns to discovering until its next boot"`. In `web/src/api/mocks.ts:patchNode`, enforce `from === 'disabled' && to !== 'discovering' && to !== 'disabled'` rejection so mock mode matches the real backend lifecycle contract. | Fixes an existing live `409 Conflict` bug on single-node re-enable and ensures bulk Enable and mock tests match production behavior identically. |

---

## 3. Implementation Tracks & Disjoint File Ownership

Execute on branch **`e2e/cluster-picker-and-inventory-bulk`** (pushing triggers `.github/workflows/e2e-heavy.yml` including Playwright `ui-playwright`).

### Track A — Clustering Multi-Select Picker & Reboot Controls (`web/src/pages/ClusteringPage.tsx`)
- **Owned files**:
  - `web/src/pages/ClusteringPage.tsx`
- **Deliverables**:
  1. Import `ConfirmDialog`, `rebootNode`, and `cancelNodeReboot` into `ClusteringPage.tsx`.
  2. Replace the MAC-first assign form with the **Add nodes** multi-select picker section inside `ClusterDetail`:
     - Lists all unassigned nodes (`nodes.filter(n => !memberMacs.has(n.mac.toLowerCase()) && !n.cluster_id)`), sorted by hostname/MAC.
     - Header toolbar: `Select all`, `Select #k8s` (disabled if 0 unassigned `#k8s` nodes), `Clear`, and primary button `Assign selected (N)` (disabled when `N === 0 || busy`).
     - Each unassigned node row displays: checkbox (`aria-label="Select <mac>"`), hostname + MAC, `NodeStatusBadge`, arch chip, `#nvidia` / `#amd` / `#k8s` tag pills, inline **Role** `<select>` (`worker` \| `control-plane`, enforcing single-CP per D2), inline **Image** `<select>` (`Cluster default` or enabled `#k8s` images with smart GPU auto-fill per D2), and inline arch-mismatch amber warning when applicable.
     - Empty state when all discovered nodes are already assigned (`"All discovered nodes are assigned to clusters."`).
     - Keep a compact collapsible toggle (`▸ Enter MAC manually`) revealing the existing manual MAC + Role + Image override form for pre-seeded or not-yet-discovered MACs.
  3. Preserve `draft` across 15 s background polls (D3); assign CP first, then workers, refreshing `members`, `nodes`, and `onChanged()` (D4).
  4. Add member **Reboot OS** / **Queued (≤30s)** + **Cancel** controls in the `Members` table actions cell (next to **Remove**), plus **Reboot pending (`M`)** in the cluster action bar (D5), backed by `ConfirmDialog` with exact titles **`Reboot OS (in-band)?`** (single member) and **`Reboot M cluster nodes (in-band)?`** (bulk pending). Ensure no new button contains the substring `"Delete"`.
  5. Update the page subtitle and empty-cluster hint to reflect selecting discovered nodes directly (no longer implying `#k8s` pre-tagging is mandatory).

### Track B — Inventory Multi-Select Bulk Bar & Re-Enable Bugfix (`web/src/pages/InventoryPage.tsx`, `web/src/api/mocks.ts`)
- **Owned files**:
  - `web/src/pages/InventoryPage.tsx`
  - `web/src/api/mocks.ts`
- **Deliverables**:
  1. Fetch `listImages` at the `InventoryPage` level (polled every 30 s, shared or passed down so the bulk **Pin image** dropdown stays fresh without duplicating requests unnecessarily).
  2. Add `selectedIds: Set<string>` state in `InventoryPage`, pruned on `nodes` refresh only for deleted IDs (D3).
  3. Add checkbox column to the desktop table (`<th>` select-all for `filtered` with `indeterminate` support, `<td onClick={(e) => e.stopPropagation()}>` per row with `aria-label="Select <mac>"`) and checkbox control on `<md` mobile cards (stopping propagation so clicking node text/card still opens `NodeDrawer`).
  4. Render the bulk action bar whenever `selectedIds.size > 0` implementing all five actions per D6 (`Add tag`, `Remove tag`, `Pin image` / `Auto (Tag Scoring)`, `Reboot OS` + `Cancel reboots`, `Disable` / `Enable`), with `busy` lock, `ConfirmDialog` for bulk **Reboot OS** (`Reboot N online nodes (in-band)?`), and clear `"X updated (Y skipped)"` / partial-error toasts.
  5. Fix `NodeDrawer` Boot State re-enable in `InventoryPage.tsx` to send `{ status: 'discovering' }` instead of `{ status: 'offline' }` (D7).
  6. Update `mockApi.patchNode` in `web/src/api/mocks.ts` to reject `disabled → offline` (allowing only `disabled → discovering` or `disabled → disabled`) so mock mode enforces `internal/core/lifecycle.go` faithfully.

### Track C — Playwright UI Smoke Tests & Normative Docs (`test/ui/`, `docs/`)
- **Owned files**:
  - `test/ui/smoke.spec.ts`
  - `docs/UI_LAYOUT.md`
  - `docs/KUBERNETES.md`
  - `docs/GETTING_STARTED.md`
  - `docs/website/kubernetes.html`
- **Deliverables**:
  1. **`test/ui/smoke.spec.ts`**:
     - **Clustering picker + GPU auto-override + Reboot pending test**: register two unassigned `x86_64` nodes (one CPU, one with NVIDIA PCI device `vendor_id: "0x10de"`, `class: "0x030000"` so it auto-tags `#nvidia`; neither tagged `#k8s`), flip both `online` via `POST /api/v1/nodes/{mac}/ready` with `{ ip, image: "" }` (leaving `last_booted_image_id` empty so both need a reboot once assigned), and create one pending `#k8s` + `#nvidia` image via `POST /api/v1/images` (`name: "smoke-k8s-nvidia"`, `arch: "x86_64"`, `oci_ref: "example.invalid/k8s-nvidia:smoke"`, tags `#k8s` + `#nvidia`; cleaned up in `finally`). On `/clustering`, create a cluster using ready `default-x86_64`, open its detail card, click **Select all** in the unassigned picker, assert the CPU node defaulted to `control-plane` on `Cluster default` and the `#nvidia` node defaulted to `worker` on `smoke-k8s-nvidia`, click **Assign selected (2)**, and assert both appear in `Members` with zero manual `#k8s` tagging. Click **Reboot pending (2)**, confirm **`Reboot 2 cluster nodes (in-band)?`**, assert both member rows show `Queued (≤30s)`, and cancel one cleanly.
     - **Inventory bulk actions + re-enable test**: register two nodes (`online` and `disabled`), open `/inventory`, select both via checkboxes (assert clicking checkbox does NOT open `NodeDrawer`), bulk **Add tag** `#rack-test`, assert both rows display `#rack-test`; bulk **Remove tag** `#rack-test`; bulk **Pin image** to ready `default-x86_64` and clear back to `Auto (Tag Scoring)`; bulk **Enable** on selection (verifying `disabled → discovering` returns `200 OK`, not `409`); bulk **Reboot OS** (verifying `ConfirmDialog` titled **`Reboot 1 online node (in-band)?`** notes that 1 non-online node is skipped and queues the reboot cleanly).
  2. **Docs sync (`CONTRIBUTING.md` Rule 1)**:
     - `docs/UI_LAYOUT.md §4.3`: document `/inventory` multi-select checkboxes and bulk action bar (tags, pin image, in-band Reboot OS, enable/disable), and clarify re-enable transitions `disabled → discovering`.
     - `docs/UI_LAYOUT.md §4.5`, `docs/KUBERNETES.md`, `docs/website/kubernetes.html`, `docs/GETTING_STARTED.md`: document `/clustering`'s direct multi-select node picker (no `#k8s` pre-tagging needed), automatic GPU worker image override, and inline/bulk **Reboot OS** controls.

---

## 4. Test & Audit Blast Radius

| Existing Test / Audit File | Impact | Required Invariant |
| :--- | :--- | :--- |
| `test/ui/smoke.spec.ts:176-180` | Direct | Clicking MAC text on `/inventory` row must still open `NodeDrawer` (only checkbox cell calls `stopPropagation`). |
| `test/ui/smoke.spec.ts:316-346` | Direct | `NodeDrawer` `Reboot OS` button + `ConfirmDialog` (`Reboot OS (in-band)?`) selectors stay exact. |
| `test/ui/smoke.spec.ts:514-560` | Direct | `/clustering` `Create cluster`, `GPU operators`, `Enable`/`Disable`, and `getByRole('button', { name: /Delete/ })` stay unique (no other button contains `"Delete"`). |
| `test/ui/smoke.spec.ts:567-705` | Direct | `page.getByRole('row').filter({ hasText: cpMac })` stays unique (assigned members never appear in the unassigned picker). |
| `test/e2e/audit_routes_test.go` | Zero changes | `serverRoutes == 52`, `clientRoutes == 38`, `eventRoutes == 1`. |
| `test/e2e/audit_contracts_test.go` | Zero changes | Zero Go/TS DTO edits. |
| `test/e2e/audit_ddl_test.go` | Zero changes | Zero migrations or `001_init.sql` edits. |
| `cmd/fastfarm/fastfarm_test.go` | Zero changes | No banner or config edits. |
| `packaging/check-discovery-drift.sh` | Zero changes | No `discovery/` edits. |

---

## 5. End-to-End Verification Gates

1. **Fast automated gate (`ci.yml` + local):**
   - `gofmt -l .` (empty), `go vet ./...`, `go test -race -count=1 ./...` (confirming all 3 `audit_*_test.go` suites stay green with zero changes)
   - `sh packaging/check-discovery-drift.sh`
   - `cd web && npm ci --no-audit --no-fund && npm run typecheck && VITE_USE_MOCKS=false npm run build`
   - `! grep -rqE 'ff_mock|node-01|cluster-beta' web/dist/assets/`
2. **Heavy E2E gate (`e2e-heavy.yml` on branch `e2e/cluster-picker-and-inventory-bulk`):**
   - All 7 jobs green — especially `ui-playwright` running both existing tests and the two new `/clustering` picker + `/inventory` bulk-ops smoke tests.
3. **Live 5-VM Proxmox smoke gate (`./retest.sh`):**
   - Boot all 5 VMs (`pxe-node1`–`pxe-node5`, where `pxe-node4-gpu` auto-tags `#nvidia`) into `default-x86_64` with **zero manual `#k8s` tags**.
   - On `/clustering`: create a cluster on `k8s-x86_64`, select nodes directly in the picker (verifying `pxe-node4-gpu` auto-selects `k8s-nvidia-x86_64` as worker and a CPU node defaults to `control-plane`), click **Assign selected**, then click **Reboot pending** — confirming all selected VMs reboot into their cluster images cleanly without touching `/inventory`.
   - On `/inventory`: select multiple nodes, bulk add/remove a manual tag, bulk pin/unpin an image, bulk disable and re-enable (confirming `200 OK` on `disabled → discovering`), and bulk **Reboot OS**.

---

## 6. Risks & Mitigations

| Risk | Mitigation |
| :--- | :--- |
| 10–15 s `useQuery` polling resets operator checkboxes or role/image selections mid-edit | Preserve `selectedIds` / `draft` across polls and prune only deleted/already-assigned nodes (D3). |
| Bulk action partially fails (e.g., arch mismatch on 1 of 5 nodes, or node went offline mid-flight) | Run per-node API calls sequentially with `try/catch`, collect counts and first error, refresh lists afterward, and show an explicit `"X/N succeeded"` + error toast (D4, D6). |
| Clicking row checkbox on `/inventory` accidentally opens `NodeDrawer` | Call `e.stopPropagation()` on the checkbox cell/input while keeping row click behavior intact for existing Playwright tests (D3). |
| Existing Playwright selector `getByRole('button', { name: /Delete/ })` or `getByRole('row').filter({ hasText: cpMac })` breaks | Never use `"Delete"` in new `/clustering` button labels and exclude already-assigned members from the unassigned picker (D1, D5). |
| Re-enabling a disabled node fails with `409 Conflict` against real backend | Send `{ status: 'discovering' }` (the only legal exit from `disabled` in `internal/core/lifecycle.go`) in both `NodeDrawer` and bulk Enable, and align `mocks.ts` (D7). |

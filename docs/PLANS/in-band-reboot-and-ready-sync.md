# Plan: In-Band Heartbeat Reboot & `fastfarm-ready` Time/Default-Image Sync

> **Status**: ✅ **Implemented & Live-Verified** — merged to `main` (commit `4b6ac64`); verified by local `go test -race -count=1`, `shellcheck`, CI (`ci.yml`), Heavy E2E (`e2e-heavy.yml`), and live `x86_64` hardware boot + pin + **Reboot OS** re-image check (§5 item 3).
> **Scope**: `internal/store/migrations/008_reboot_requested.sql`, `internal/core/{types,ports,dto}.go`, `internal/store/nodes*.go`, `internal/api/{server,node_handlers,boot_handlers,sweeper}*`, `discovery/{fastfarm-ready.sh,agents_test.go}`, `packaging/default-image/{fastfarm-ready.sh,Containerfile}`, `web/src/{api,pages}/`, `test/e2e/audit_*_test.go`, `test/ui/smoke.spec.ts`, `docs/{CUSTOM_IMAGES,DESIGN_SPEC,GETTING_STARTED,UI_LAYOUT}.md`, `docs/website/{custom-images,getting-started}.html`.

---

## 1. Goal

Deliver two tightly coupled improvements in one clean slice:

1. **In-Band Reboot for Non-BMC Hardware (Zero SSH Credentials in FastFarm):**
   - Operators can click **Reboot OS** in **Node Inventory** (with confirmation clearly identifying it as a soft in-band agent reboot, distinct from IPMI/Redfish plugin actions) to re-image or restart any **Online** node without SSHing in and without requiring a BMC or companion plugin.
   - Works by piggybacking a one-shot `reboot_requested: true` flag onto the existing 30-second `POST /api/v1/nodes/{mac}/ready` heartbeat response, consumed atomically on delivery so nodes can never reboot-loop.
   - Operators can also **Cancel** a queued reboot before the next heartbeat fires (`DELETE /api/v1/nodes/{id}/reboot`).
2. **Sync `fastfarm-ready.sh` Across `discovery/` and `packaging/default-image/` (Fixing Time-Management Drift):**
   - `packaging/default-image/fastfarm-ready.sh` (and the copy embedded in `packaging/default-image/Containerfile`) missed the Time Management updates (`node_time_ms`/`clock_tz`/`rtc_utc` heartbeat telemetry and boot-time `/api/v1/nodes/{mac}/time-config` NTP/TZ/opt-in RTC sync) previously added to `discovery/fastfarm-ready.sh`.
   - Unify both files (single-quote-free so `Containerfile`'s `printf` embedding stays verbatim) and add an automated Go parity test so `discovery/fastfarm-ready.sh`, `packaging/default-image/fastfarm-ready.sh`, and the embedded copy in `packaging/default-image/Containerfile` can never drift apart again.

### Explicit Non-Goals
- **Does NOT replace BMC/Redfish plugins (`svyourmom/farmhand`)**: In-band reboot only works while a node's OS is **Online** and running an updated `fastfarm-ready` agent; powered-off, hung, or BIOS-locked machines still need a BMC plugin or physical power cycle.
- **No SSH private keys stored in FastFarm**: FastFarm never opens outbound SSH connections to compute nodes.
- **No edits to frozen `001_init.sql` or `docs/DESIGN_SPEC.md §6`**: All schema additions live strictly in `008_reboot_requested.sql` (`test/e2e/audit_ddl_test.go` parity stays untouched).
- **100% backwards-compatible with older custom images**: Images running an older `fastfarm-ready` script simply ignore the `/ready` response body without crashing; because FastFarm atomically clears `reboot_requested` on delivery, the UI badge never gets stuck.

---

## 2. Key Design Decisions

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| D1 | Wire shape on `/ready` | Add `RebootRequested bool` (`json:"reboot_requested,omitempty"`) to `core.Node` and `core.NodeDTO`. | `TestReadyRepliesWithRawNodeNotDTO` pins `POST /api/v1/nodes/{mac}/ready` to returning raw `core.Node`. Using `omitempty` keeps normal heartbeats (`false`) byte-identical while delivering `"reboot_requested":true` on the one reboot heartbeat. |
| D2 | Atomic consumption & stale-flag clearing | Add `ConsumeNodeReboot(ctx, id) (bool, error)` (`UPDATE nodes SET reboot_requested = 0 WHERE id = ? AND reboot_requested = 1`) called inside `handleReady`. Also clear `reboot_requested = 0` in `handleIPXEScript`, `handleCheckin`, `MarkOfflineBefore`, and when `UpdateNode` transitions status away from `online`. | Guarantees: (1) a node can never enter a reboot loop, (2) a node rebooted manually before its next heartbeat won't unexpectedly reboot again after booting its new OS, and (3) legacy custom images that ignore `/ready` don't leave a stuck "Reboot queued" badge. |
| D3 | Management routes | `POST /api/v1/nodes/{id}/reboot` (requires `node.Status == online`, else `409 Conflict`; sets `reboot_requested = 1`, returns `NodeDTO`) and `DELETE /api/v1/nodes/{id}/reboot` (idempotent cancel, clears `reboot_requested = 0`, returns `NodeDTO`). | Clean REST semantics; lets an operator abort a pending reboot within the 30 s window. |
| D4 | PID 1 reboot mechanics in `fastfarm-ready.sh` | Run `sync`, then: if `FF_REBOOT_CMD` is set (test hook), run it and exit `0`; else if `/run/systemd/system` exists and `systemctl` is on PATH, run `systemctl reboot`; else run `reboot -f`, falling back to `echo b >/proc/sysrq-trigger`. | **Critical finding:** In `default-x86_64` / `default-arm64`, PID 1 is our `/sbin/init` shell script (`while :; do sleep 3600; done`), NOT BusyBox `init`. Plain BusyBox `reboot` (without `-f`) sends `SIGTERM` to PID 1, which Linux ignores on PID 1 — silently doing nothing! `reboot -f` calls `reboot(2)` directly, while `systemctl reboot` gives a clean shutdown on systemd custom images (Ubuntu 24.04 / k8s GPU workers). |
| D5 | Single-source `fastfarm-ready.sh` parity | Remove single quotes (`'`) from `discovery/fastfarm-ready.sh` (using double quotes / POSIX patterns), make `packaging/default-image/fastfarm-ready.sh` byte-identical, re-embed into `packaging/default-image/Containerfile`, and enforce parity via a Go test in `discovery/agents_test.go`. | Eliminates future drift between the reference script, the default-image canonical script, and the Containerfile `printf` blocks. |
| D6 | Audit contract updates (exact counts) | `test/e2e/audit_contracts_test.go`: `NodeDTO` `30 → 31`. `test/e2e/audit_routes_test.go`: server `50 → 52`, client `36 → 38`. | Keeps FastFarm's Go↔TS and route-coverage tripwires green. |

---

## 3. Schema & Wire Contract (Track 0 Freeze)

### 3.1 Migration: `internal/store/migrations/008_reboot_requested.sql`

```sql
-- 008_reboot_requested.sql — One-shot in-band heartbeat reboot request flag
-- (docs/PLANS/in-band-reboot-and-ready-sync.md Track 0).

ALTER TABLE nodes ADD COLUMN reboot_requested BOOLEAN NOT NULL DEFAULT 0;
```

### 3.2 Core Types, Store Port & TS Mirror

1. **`internal/core/types.go`**:
   - `Node`: add `RebootRequested bool` (`json:"reboot_requested,omitempty"`)
   - `NodePatch`: add `RebootRequested *bool`
2. **`internal/core/dto.go`** ↔ **`web/src/api/types.ts`**:
   - `NodeDTO`: add `RebootRequested bool` (`json:"reboot_requested,omitempty"` ⇔ `reboot_requested?: boolean`)
3. **`internal/core/ports.go`**:
   - Add `ConsumeNodeReboot(ctx context.Context, id string) (bool, error)` to `core.Store` (atomically clears `reboot_requested` from `1 → 0` and returns `true` iff it was set).

---

## 4. Implementation Tracks & File Ownership

Execute on branch **`e2e/in-band-reboot`** so pushing triggers `.github/workflows/e2e-heavy.yml` (native dual-arch default-image bundle rebuilds + QEMU PXE boot across `x86_64-uefi`, `x86_64-bios`, `arm64-uefi` + Playwright UI smoke + `dhcp-netns`).

### Track 0 — Contract Freeze (Serial)
- **Owned files**:
  - new `internal/store/migrations/008_reboot_requested.sql`
  - `internal/core/{types,dto,ports}.go`
  - `web/src/api/types.ts`
  - `test/e2e/audit_contracts_test.go` (`NodeDTO` `30 → 31`)

### Track A — SQLite Store (`internal/store/`)
- **Owned files**:
  - `internal/store/nodes.go`, `internal/store/nodes_test.go`
  - `internal/store/db_test.go` (if migration count is asserted)
- **Deliverables**:
  1. Include `reboot_requested` in `nodeColumns` and `scanNode`.
  2. Support `patch.RebootRequested` in `UpdateNode`; also clear `reboot_requested = 0` whenever `patch.Status != nil && *patch.Status != core.StatusOnline` (unless `patch.RebootRequested` is explicitly supplied).
  3. Clear `reboot_requested = 0` in `MarkOfflineBefore` (`UPDATE nodes SET status = ?, reboot_requested = 0 WHERE ...`).
  4. Implement `ConsumeNodeReboot(ctx, id) (bool, error)` using `UPDATE nodes SET reboot_requested = 0 WHERE id = ? AND reboot_requested = 1` and checking `RowsAffected() > 0`.
  5. Unit tests: migration on existing v7 DB, set/clear via `UpdateNode`, atomic single-delivery `ConsumeNodeReboot` (second call returns `false`), and `MarkOfflineBefore` clearing stale requests.

### Track B — Management & Node-Facing API (`internal/api/` + Route Audit)
- **Owned files**:
  - `internal/api/server.go`
  - `internal/api/node_handlers.go`
  - `internal/api/boot_handlers.go`
  - `internal/api/helpers_test.go` (or fake stores implementing `ConsumeNodeReboot`)
  - new or extended tests in `internal/api/node_test.go` / `internal/api/boot_test.go`
  - `test/e2e/audit_routes_test.go` (server `50 → 52`, client `36 → 38`)
- **Deliverables**:
  1. Register routes in `internal/api/server.go`:
     - `POST /api/v1/nodes/{id}/reboot` → `s.handleRequestNodeReboot`
     - `DELETE /api/v1/nodes/{id}/reboot` → `s.handleCancelNodeReboot`
  2. `handleRequestNodeReboot`:
     - Look up node (`404` if missing).
     - Reject with `409 Conflict` if `node.Status != core.StatusOnline` (message explains in-band reboot requires an online node).
     - Set `RebootRequested: true` via `UpdateNode`, log + publish `EventBoot` (`"in-band reboot requested for <mac> (will execute on next heartbeat)"`), return `200 OK` with `NodeDTO`.
  3. `handleCancelNodeReboot`:
     - Look up node (`404` if missing).
     - Set `RebootRequested: false` via `UpdateNode` (idempotent), log if it was pending, return `200 OK` with `NodeDTO`.
  4. Populate `RebootRequested: n.RebootRequested` in `renderNodeDTO`.
  5. `handleReady`:
     - After `MarkHeartbeat`, call `consumed, err := s.st.ConsumeNodeReboot(ctx, node.ID)`.
     - If `consumed`, set `node.RebootRequested = true` on the returned `core.Node`, log `boot: delivered in-band reboot request to <mac>`, and publish `EventBoot` (`"delivered reboot request to <mac>"`).
  6. Clear stale `reboot_requested = 0` on `handleIPXEScript` (when serving `ScriptDiscovery`, `ScriptImage`, or `ScriptExit` to a known node whose `node.RebootRequested` is true) and on `handleCheckin` (when `node.RebootRequested` is true).
  7. API tests: `404`/`409`/happy-path request + cancel, single-shot `/ready` delivery (first `/ready` returns `"reboot_requested":true`, second `/ready` omits it), and stale-flag clearing on `/boot/{mac}.ipxe` and offline sweep.

### Track C — Unified `fastfarm-ready.sh` & Default Image Sync (`discovery/` + `packaging/default-image/`)
- **Owned files**:
  - `discovery/fastfarm-ready.sh`
  - `discovery/agents_test.go`
  - `packaging/default-image/fastfarm-ready.sh`
  - `packaging/default-image/Containerfile`
- **Deliverables**:
  1. Update `discovery/fastfarm-ready.sh` so it:
     - Contains **zero single-quote (`'`) characters** anywhere in the file (including comments), keeping strict POSIX sh (`shellcheck -s sh` clean).
     - Keeps all existing SSH-key injection and Time Management (`node_time_ms`, `clock_tz`, `rtc_utc`, `/time-config`, NTP step, opt-in RTC sync) behavior intact.
     - Captures the `POST /api/v1/nodes/$mac/ready` response body (`resp=$(wget -q -T 10 -O - ...)` instead of `-O /dev/null`) and checks `printf "%s" "$resp" | grep -Eq "\"reboot_requested\"[[:space:]]*:[[:space:]]*true"`.
     - On match: logs `"fastfarm-ready: reboot requested by FastFarm — rebooting"` to stderr, runs `sync`, and executes `trigger_reboot`:
       - If `FF_REBOOT_CMD` is set (test hook): executes `$FF_REBOOT_CMD` and exits `0`.
       - Else if `[ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1`: `systemctl reboot 2>/dev/null || reboot -f 2>/dev/null || echo b >/proc/sysrq-trigger 2>/dev/null || true`.
       - Else: `reboot -f 2>/dev/null || echo b >/proc/sysrq-trigger 2>/dev/null || true`.
  2. Copy `discovery/fastfarm-ready.sh` byte-for-byte to `packaging/default-image/fastfarm-ready.sh` and regenerate the `RUN printf '%s\n' ... > /usr/local/bin/fastfarm-ready` blocks in `packaging/default-image/Containerfile`.
  3. Add unit tests in `discovery/agents_test.go`:
     - **`TestFastfarmReadyExecutesRebootOnFlag`**: mock `/ready` returning `{"status":"online","reboot_requested":true}` with `FF_REBOOT_CMD` stub → asserts stub ran exactly once and agent exited cleanly; second test returning `{"status":"online"}` → asserts stub did NOT run.
     - **`TestDefaultImageReadyScriptSync`**: asserts `discovery/fastfarm-ready.sh` has zero `'` characters, matches `packaging/default-image/fastfarm-ready.sh` byte-for-byte, AND matches the extracted `> /usr/local/bin/fastfarm-ready` printf lines in `packaging/default-image/Containerfile` byte-for-byte!

### Track D — Web UI, Playwright Smoke & Docs (`web/`, `test/ui/`, `docs/`)
- **Owned files**:
  - `web/src/api/client.ts`, `web/src/api/mocks.ts`
  - `web/src/pages/InventoryPage.tsx`
  - `test/ui/smoke.spec.ts`
  - `docs/CUSTOM_IMAGES.md`, `docs/DESIGN_SPEC.md`, `docs/GETTING_STARTED.md`, `docs/UI_LAYOUT.md`, `docs/website/custom-images.html`, `docs/website/getting-started.html`
- **Deliverables**:
  1. `web/src/api/client.ts` & `web/src/api/mocks.ts`: add `rebootNode(id: string)` (`POST /nodes/${id}/reboot`) and `cancelNodeReboot(id: string)` (`DELETE /nodes/${id}/reboot`).
  2. `web/src/pages/InventoryPage.tsx` (`NodeDrawer` → **Controls** section):
     - Add an **OS Reboot** row below **Boot State** (visually separated from **Out-of-Band / BMC** and **Plugin Actions** below so operators never confuse in-band OS reboot with IPMI/Redfish hardware power actions):
       - When `!node.reboot_requested`: **`Reboot OS`** button (disabled when `node.status !== 'online'`, with tooltip `"In-band OS reboot requires an Online node; use a BMC/IPMI plugin or physical power cycle for offline/hung nodes."`). Clicking opens `ConfirmDialog` titled **`Reboot OS (in-band)?`** explaining: *"Queue a soft in-band OS reboot via the node's fastfarm-ready heartbeat agent (runs within ≤30 s; no SSH or IPMI/BMC used). The node will PXE-boot into its selected image."*
       - When `node.reboot_requested`: amber badge **`OS reboot queued (≤30s)`** alongside a **`Cancel`** button calling `cancelNodeReboot(nodeId)`.
     - Refresh drawer + parent list on both request and cancel, showing success/error toasts.
  3. `test/ui/smoke.spec.ts`: add Playwright test verifying:
     - On a non-online node, **Reboot OS** is disabled.
     - After `POST /api/v1/nodes/{mac}/ready`, node is `online`, **Reboot OS** enables, clicking + confirming queues reboot (`OS reboot queued (≤30s)` + **Cancel** visible).
     - Clicking **Cancel** clears the badge; requesting again and sending a `/ready` heartbeat returns `reboot_requested: true` on the wire and clears the badge on the next refresh (and a follow-up `/ready` heartbeat omits `reboot_requested`).
  4. Docs sync:
     - `docs/CUSTOM_IMAGES.md §3.3` & `docs/website/custom-images.html`: document optional `reboot_requested: true` response handling on `/ready` and note backwards compatibility.
     - `docs/DESIGN_SPEC.md §7`: document `POST /api/v1/nodes/{id}/reboot` and `DELETE /api/v1/nodes/{id}/reboot`.
     - `docs/UI_LAYOUT.md §4.3`, `docs/GETTING_STARTED.md`, `docs/website/getting-started.html`: document the **Reboot OS** control in Node Inventory (and clearly distinguish in-band agent OS reboot from out-of-band BMC/IPMI plugin power actions).

---

## 5. End-to-End Verification Gates

1. **Fast automated gate** (`ci.yml` + local):
   - `gofmt -l .`, `go vet ./...`, `sh packaging/check-discovery-drift.sh`
   - `shellcheck -s sh discovery/fastfarm-ready.sh packaging/default-image/fastfarm-ready.sh`
   - `go test -race -count=1 ./...` (all packages, including `audit_ddl_test.go`, `audit_contracts_test.go`, `audit_routes_test.go`, `TestFastfarmReadyExecutesRebootOnFlag`, `TestDefaultImageReadyScriptSync`)
   - `cd web && npm run typecheck && VITE_USE_MOCKS=false npm run build` + zero mock strings in `web/dist/assets/`
2. **Heavy CI gate** (push to **`e2e/in-band-reboot`** triggers `.github/workflows/e2e-heavy.yml`):
   - `bundles` (`x86_64` + `arm64`) rebuild default images with the synced `fastfarm-ready` (carrying Time Management + reboot handling).
   - `qemu-pxe` (`x86_64-uefi`, `x86_64-bios`, `arm64-uefi`), `dhcp-netns`, and `ui-playwright` (including the new Reboot UI smoke test) all **PASS**.
3. **Post-merge live check**:
   - Boot a node into `default-x86_64` or `default-arm64`, verify `/time` now receives live clock telemetry from the default image, pin a different image, click **Reboot OS**, and confirm the node reboots within ≤30 s into the newly pinned image without SSH or BMC.

---

## 6. Risks & Mitigations

| Risk | Mitigation |
| :--- | :--- |
| Plain `reboot` fails silently on `default-x86_64` / `default-arm64` because PID 1 is `/sbin/init` shell script | Use `systemctl reboot` only when `/run/systemd/system` exists; otherwise call `reboot -f` (direct `reboot(2)` syscall) with `sysrq` fallback (D4). |
| Double-reboot loop or stale reboot firing after manual reset | Atomic `ConsumeNodeReboot` clears the DB flag on first delivery; `handleIPXEScript`, `handleCheckin`, and `MarkOfflineBefore` also clear any stale flag (D2). |
| Single quotes sneaking into `fastfarm-ready.sh` break `Containerfile` `printf` embedding | `TestDefaultImageReadyScriptSync` enforces zero single quotes and exact byte-for-byte parity across `discovery/fastfarm-ready.sh`, `packaging/default-image/fastfarm-ready.sh`, and `packaging/default-image/Containerfile` (D5). |
| Custom images in `svyourmom/fastfarm-images` don't react to `reboot_requested` yet | Fully backwards-compatible (flag still clears on delivery, zero breakage); follow-up PR in `fastfarm-images` can update those recipes' `fastfarm-ready` script afterward. |

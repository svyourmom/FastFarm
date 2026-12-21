# Plan: Companion Plugin System (Registry, Action Proxy, Hooks & Authoritative Node BMC)

> **Status**: ✅ **Merged on `main`** — Tracks 0 and A–D complete; all 7 heavy CI jobs passed green (run `50726487191`). Live `svyourmom/farmhand` companion hardware verification (§5.3) remains open.
> **Normative Contract**: [docs/PLUGINS.md](../PLUGINS.md)
> **Scope**: [docs/DESIGN_SPEC.md §9.6](../DESIGN_SPEC.md#96-companion-plugin-system-stateless-external-executors) · [docs/WORK_PLAN.md §6](../WORK_PLAN.md#6-post-mvp-execution-queue) · [docs/UI_LAYOUT.md §4.3](../UI_LAYOUT.md)

---

## 1. Goal

Implement FastFarm's decoupled companion-plugin subsystem per [docs/PLUGINS.md](../PLUGINS.md) so stateless external containers (starting with `svyourmom/farmhand` for IPMI/BMC health & power control) can register capabilities and lifecycle hooks with **zero impact on standalone deployments**:

1. **Authoritative Node BMC fields**: Add optional `bmc_ip`, `bmc_user`, and write-only `bmc_password` columns to `nodes` (migration `005_plugins.sql`), editable via Node Inventory and `PATCH /api/v1/nodes/{id}`, never returned in `GET /api/v1/nodes*` or `POST /api/v1/nodes/{mac}/ready` or server logs.
2. **Plugin Registry & Live Status**: Persist plugin manifests in SQLite (`plugins` table) via `POST /api/v1/plugins/register` (`30s` heartbeat / `90s` TTL), expose `GET /api/v1/plugins` (`{"plugins": [...]}` with computed `online`/`offline` status) and `DELETE /api/v1/plugins/{name}` (`204 No Content`).
3. **Action Proxy with Optional `params` Validation**: `POST /api/v1/plugins/{name}/actions/{capability}` validates plugin liveness (`409` offline), capability existence (`404`), BMC readiness (`400` when `needs_bmc_creds` is true and node has no `bmc_ip`), and declared `params` (`400` on missing/invalid param), builds the authoritative `NodeContext` from SQLite (attaching `bmc` only when `needs_bmc_creds: true`), and proxies to `{callback_url}/actions/{capability}` with a `30s` timeout.
4. **Bounded Async Lifecycle Hooks**: Dispatch `node.discovered`, `node.booting`, `node.online`, `node.offline`, `node.updated`, `node.deleted`, `cluster.assigned`, `image.ready`, and `image.failed` asynchronously through a bounded worker pool (`5s` per-request timeout) strictly to `online` subscribed plugins—never blocking boot, checkin, or API calls.
5. **Zero-Footprint Web UI**: Zero plugin UI elements render when 0 plugins are registered. When ≥1 plugin is registered, render a conditional **Plugins** status/remove card + global actions, and per-node capability buttons (tag-filtered, disabled when `offline`, confirmation dialog for `confirm: true`, dynamic form modal for non-empty `params`) plus a **BMC / Out-of-Band** editor in **Node Inventory**.

### Explicit Non-Goals for This Slice
- **No built-in Redfish/IPMI client inside FastFarm**: Companion containers (like `farmhand`) own hardware protocol execution.
- **No plugin authentication / bearer tokens or DB encryption at rest**: Trusted lab LAN posture per [docs/PLUGINS.md §7](../PLUGINS.md#7-security-posture--future-hardening) (same trust model as `clusters.join_token` and `settings.ssh_pubkey`).
- **No Discovery OS IPMI auto-probing**: `bmc_ip` is operator-entered in v1; automatic SMBIOS/IPMI probing stays a future enhancement.
- **No edits to frozen `001_init.sql` or `docs/DESIGN_SPEC.md §6`**: `test/e2e/audit_ddl_test.go` enforces 1:1 parity between `001_init.sql` and `DESIGN_SPEC.md §6`. All schema additions live strictly in `005_plugins.sql`.

---

## 2. Key Design Decisions (Resolved)

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| D1 | Plugin liveness (`online` vs `offline`) | **Computed on read** (`now.Sub(p.LastSeenAt) <= 90s`), never mutated by a background DB sweeper. | Matches `ClusterLiveness` (D6): zero race between SQLite and wall clock; after a FastFarm restart, stale manifests immediately report `offline` without waiting for a sweeper tick. |
| D2 | `bmc_password` leak prevention | `core.Node.BMCPassword` carries `json:"-"`; `NodeDTO` exposes `has_bmc_password: bool` only; `PatchNodeRequest.BMCPassword` is `*string` (`nil` = keep, `""` = clear); logs redact `bmc.password`. | `POST /api/v1/nodes/{mac}/ready` returns raw `core.Node` (pinned by `TestReadyRepliesWithRawNodeNotDTO`), so `json:"-"` guarantees `bmc_password` can never leak into `/ready`, `GET /api/v1/nodes*`, SSE, or `/logs`. |
| D3 | `bmc` credential scoping | Only attach `NodeContext.BMC` when the target plugin registered with `needs_bmc_creds: true` AND `node.BMCIP != ""`. | Unrelated plugins (switch, DPU, notification hooks) never receive IPMI passwords. |
| D4 | Async hook dispatch backpressure | Dedicated `internal/plugins.Service` with a fixed pool of **4 worker goroutines** and a **64-item buffered channel**; full queue drops the hook with a warning log instead of blocking the caller. | A hung or slow plugin can never stall `/boot/{mac}.ipxe`, `/api/v1/checkin`, or leak unbounded goroutines. |
| D5 | Image build hook trigger | Add `builder.WithOnBuildComplete(func(core.Image, core.BuildStatus))` on `internal/builder.Builder`, wired in `cmd/fastfarm/main.go`. | Cleanly emits `image.ready` / `image.failed` for both UI-triggered and `gitsync`-triggered builds without coupling `internal/builder` to `internal/plugins` or scraping log strings. |
| D6 | Audit test updates (exact counts) | Update `test/e2e/audit_contracts_test.go` (`NodeDTO` `26 → 29` + new plugin DTOs) and `test/e2e/audit_routes_test.go` (server `44 → 48`, client `31 → 34`, `"POST /api/v1/plugins/register"` in `nodeFacing`). | Keeps FastFarm's automated Go↔TS and route-coverage tripwires green and enforces parity for the new plugin API surface. |
| D7 | Branching & verification | Execute on branch **`e2e/plugins`** so pushing automatically triggers [.github/workflows/e2e-heavy.yml](../../.github/workflows/e2e-heavy.yml) (QEMU PXE + `dhcp-netns` + `ui-playwright`) in addition to standard Go/Web checks. | Proves zero regression on PXE/DHCP/UI plus exercises the new Playwright plugin/BMC smoke test before merging to `main`. |

---

## 3. Schema & Wire Contract (Track 0 Freeze)

### 3.1 Migration: `internal/store/migrations/005_plugins.sql`

```sql
-- 005_plugins.sql — Companion plugin registry + authoritative node BMC fields
-- (docs/PLUGINS.md, docs/PLANS/plugins.md Track 0).

CREATE TABLE IF NOT EXISTS plugins (
    name TEXT PRIMARY KEY,
    version TEXT NOT NULL,
    callback_url TEXT NOT NULL,
    needs_bmc_creds BOOLEAN NOT NULL DEFAULT 0,
    capabilities_json TEXT NOT NULL DEFAULT '[]',
    hooks_json TEXT NOT NULL DEFAULT '[]',
    last_seen_at DATETIME NOT NULL,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

ALTER TABLE nodes ADD COLUMN bmc_ip TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN bmc_user TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN bmc_password TEXT NOT NULL DEFAULT '';
```

### 3.2 Core Types (`internal/core/types.go`), DTOs (`internal/core/dto.go`) & TS Mirror (`web/src/api/types.ts`)

1. **`core.Node`** (+3 fields):
   - `BMCIP string` (`json:"bmc_ip,omitempty"`)
   - `BMCUser string` (`json:"bmc_user,omitempty"`)
   - `BMCPassword string` (`json:"-"`) — **MUST be `json:"-"`** (D2)
2. **`core.NodePatch`** (+3 pointer fields):
   - `BMCIP *string`, `BMCUser *string`, `BMCPassword *string`
3. **`core.NodeDTO`** (26 → **29** fields; mirror in `web/src/api/types.ts` with matching optionality):
   - `BMCIP string` (`json:"bmc_ip,omitempty"` ⇔ `bmc_ip?: string`)
   - `BMCUser string` (`json:"bmc_user,omitempty"` ⇔ `bmc_user?: string`)
   - `HasBMCPassword bool` (`json:"has_bmc_password"` ⇔ `has_bmc_password: boolean`)
4. **`core.PatchNodeRequest`** (+3 fields; mirror in `web/src/api/types.ts`):
   - `BMCIP *string` (`json:"bmc_ip,omitempty"` ⇔ `bmc_ip?: string`)
   - `BMCUser *string` (`json:"bmc_user,omitempty"` ⇔ `bmc_user?: string`)
   - `BMCPassword *string` (`json:"bmc_password,omitempty"` ⇔ `bmc_password?: string`)
5. **Plugin domain types (`internal/core/types.go`)**:
   - `PluginStatus` (`"online"` | `"offline"`)
   - `PluginScope` (`"node"` | `"global"`)
   - `PluginParamType` (`"string"` | `"url"` | `"number"` | `"boolean"` | `"select"`)
   - `PluginParam`: `Name`, `Label`, `Type`, `Required`, `Default`, `Placeholder`, `Options`
   - `PluginCapability`: `ID`, `Label`, `Scope`, `Confirm`, `Danger`, `RequiresTags`, `Params`
   - `Plugin`: `Name`, `Version`, `CallbackURL`, `NeedsBMCCreds`, `Capabilities`, `Hooks`, `LastSeenAt`, `CreatedAt`, `UpdatedAt`
   - `PluginBMCContext`: `IP`, `Username`, `Password`
   - `PluginNodeContext`: exact §5.2 JSON tags (`node_id`, `mac`, `hostname`, `ip`, `arch`, `status`, `last_booted_image`, `pinned_image`, `tags`, `cluster_id`, `cluster_role`, `bmc`, `extra`)
   - `PluginImageContext`: `image_id`, `name`, `arch`, `extra`
6. **Plugin DTOs (`internal/core/dto.go` ↔ `web/src/api/types.ts`)**:
   - `RegisterPluginRequest`: `name`, `version`, `callback_url`, `needs_bmc_creds` (`omitempty`), `capabilities`, `hooks` (`omitempty`)
   - `PluginParamDTO`: `name`, `label`, `type`, `required` (`omitempty`), `default` (`omitempty`), `placeholder` (`omitempty`), `options` (`omitempty`)
   - `PluginCapabilityDTO`: `id`, `label`, `scope`, `confirm` (`omitempty`), `danger` (`omitempty`), `requires_tags` (`omitempty`), `params` (`omitempty`)
   - `PluginDTO`: `name`, `version`, `callback_url`, `needs_bmc_creds`, `status`, `capabilities`, `hooks`, `last_seen_at`
   - `PluginListResponse`: `plugins` (`[]PluginDTO`)
   - `PluginActionRequest`: `node_id` (`omitempty`), `mac` (`omitempty`), `extra` (`omitempty`)
   - `PluginActionResponse`: `status` (`omitempty`), `detail` (`omitempty`) — note: proxy relays raw plugin JSON body verbatim on `200`/`4xx`/`5xx`, so extra plugin fields (like Farmhand's `profile`) pass through untouched.
7. **`core.Store` additions (`internal/core/ports.go`)**:
   - `UpsertPlugin(ctx context.Context, p Plugin) (*Plugin, error)`
   - `GetPluginByName(ctx context.Context, name string) (*Plugin, error)`
   - `ListPlugins(ctx context.Context) ([]Plugin, error)`
   - `DeletePlugin(ctx context.Context, name string) error`

---

## 4. Parallel Track Breakdown & File Ownership

Track 0 lands first (serial contract freeze); Tracks A–D then have strictly disjoint file ownership:

### Track 0 — Contract Freeze (serial; lands first)

- **Owned paths**:
  - new `internal/store/migrations/005_plugins.sql`
  - `internal/core/types.go`, `internal/core/dto.go`, `internal/core/ports.go`
  - `web/src/api/types.ts`
  - `test/e2e/audit_contracts_test.go`
- **Deliverables**:
  1. Add `005_plugins.sql` (exact DDL from §3.1).
  2. Add BMC fields to `Node`, `NodePatch`, `NodeDTO`, `PatchNodeRequest` (ensuring `Node.BMCPassword` has `json:"-"`).
  3. Add all plugin domain types, DTOs, and `core.Store` plugin methods from §3.2.
  4. Mirror all DTO updates 1:1 in `web/src/api/types.ts` (matching `omitempty ⇔ ?` exactly).
  5. Update `test/e2e/audit_contracts_test.go`: `NodeDTO` `26 → 29` + add cases for `PluginDTO`, `PluginCapabilityDTO`, `PluginParamDTO`, `PluginListResponse`, `PluginActionRequest`.
- **Exit Gate**: `go test ./internal/core/...`; `cd web && npm run typecheck`. (Note: `internal/store` & fake stores in `internal/api` / `test/e2e` will need the 4 new `Store` methods stubbed/implemented in Tracks A & C before full `go test ./...` passes; if running serially in one agent, land Track 0 + Track A together before running full tests.)

### Track A — SQLite Store Persistence

- **Owned paths**:
  - new `internal/store/plugins.go`, new `internal/store/plugins_test.go`
  - `internal/store/nodes.go`, `internal/store/nodes_test.go`
  - `internal/store/db_test.go` (if migration count is asserted)
- **Deliverables**:
  1. `internal/store/plugins.go`: implement `UpsertPlugin` (inserts or updates `version`, `callback_url`, `needs_bmc_creds`, `capabilities_json`, `hooks_json`, `last_seen_at`, `updated_at`), `GetPluginByName` (`sql.ErrNoRows` when missing), `ListPlugins` (ordered by `name ASC`), `DeletePlugin` (`sql.ErrNoRows` when missing).
  2. `internal/store/nodes.go`: update `nodeCols` and `scanNode` to read `bmc_ip`, `bmc_user`, `bmc_password`; extend `UpdateNode` to apply non-nil `patch.BMCIP`, `patch.BMCUser`, `patch.BMCPassword`.
  3. Tests: plugin upsert/refresh/list/delete round-trip (including `capabilities` with `params` and `hooks`), `sql.ErrNoRows` checks, node BMC patch (`nil` keeps existing, `""` clears, non-empty updates), and migration idempotency on an existing v4 DB.
- **Exit Gate**: `go test -race -count=1 ./internal/store/...`.

### Track B — Plugin Engine (`internal/plugins`)

- **Owned paths**:
  - new `internal/plugins/validate.go`, new `internal/plugins/validate_test.go`
  - new `internal/plugins/service.go`, new `internal/plugins/service_test.go`
- **Deliverables**:
  1. `validate.go`:
     - `ValidateManifest(req core.RegisterPluginRequest) error`: validates `name` (`^[a-z0-9][a-z0-9-]*$`, 1–64 chars), `version` (non-empty), `callback_url` (`http` or `https`, non-empty host, no trailing slash, no userinfo/query/fragment), `capabilities` (non-nil slice; unique `id` matching `^[a-z0-9][a-z0-9._-]*$`; non-empty `label`; `scope` in `node|global`; valid `params`: unique `name` `^[a-z0-9][a-z0-9_-]*$`, non-empty `label`, `type` in `string|url|number|boolean|select`, non-empty `options` when `select`, `default` type match if present), `hooks` (every entry in the 9 supported hook names).
     - `ValidateActionParams(cap core.PluginCapability, extra map[string]any) error`: enforces `required` params (present and non-empty), `url` (`http://` or `https://` with host), `number` (JSON numeric), `boolean` (bool), and `select` (value in `options`). Extra undeclared keys pass through untouched.
  2. `service.go`:
     - `DefaultTTL = 90 * time.Second`, `DefaultActionTimeout = 30 * time.Second`, `DefaultHookTimeout = 5 * time.Second`.
     - `New(st core.Store, opts ...Option) *Service` with injectable `WithNow`, `WithTTL`, `WithActionClient`, `WithHookClient`, `WithLogger`.
     - `Start(ctx)` / `Close()` lifecycle managing 4 bounded hook workers + 64-slot buffered channel (dropping with warning log when full; never blocking callers).
     - `Register(ctx, req) (core.PluginDTO, error)`, `List(ctx) ([]core.PluginDTO, error)`, `Delete(ctx, name) error`, `Status(p core.Plugin) core.PluginStatus` (computed from `now().Sub(p.LastSeenAt) <= ttl`, D1).
     - `ProxyAction(ctx, pluginName, capID, req core.PluginActionRequest) (int, []byte, error)`:
       - Resolves plugin (`ErrPluginNotFound` → 404), checks online (`ErrPluginOffline` → 409), locates capability (`ErrCapabilityNotFound` → 404), validates `params` (`ErrBadRequest` → 400).
       - For `scope == "node"`: resolves node by `node_id` or normalized `mac` (`ErrNodeNotFound` → 404), enforces `node.BMCIP != ""` when `p.NeedsBMCCreds` (`ErrBMCRequired` → 400), builds authoritative `PluginNodeContext` (loading tags & image names from `st`, attaching `bmc` **only** when `p.NeedsBMCCreds && node.BMCIP != ""`).
       - For `scope == "global"`: sends `{"extra": ...}`.
       - POSTs to `{callback_url}/actions/{capID}` with `30s` timeout and relays status code + raw JSON response body verbatim (never logs `bmc.password`). Maps network error → `502`, timeout → `504`.
     - `EmitNodeHook(event string, node core.Node)` and `EmitImageHook(event string, img core.Image)`: enqueues non-blocking work; worker resolves online plugins subscribed to `event`, builds context (attaching `bmc` only for `needs_bmc_creds: true`), POSTs to `{callback_url}/hooks/{event}` with `5s` timeout, and logs failures with credentials redacted.
  3. Unit tests (`httptest.NewServer`): manifest/param validation matrix, TTL online→offline flip, `ProxyAction` happy path (node + global + `params` + `bmc` scoping: sent when `needs_bmc_creds: true`, omitted when `false`), `404`/`409`/`400`/`502`/`504` responses, async hook delivery (including slow/failing hook server never blocking caller), and password redaction.
- **Exit Gate**: `go test -race -count=1 ./internal/plugins/...`.

### Track C — API Routes, Hook Triggers, Builder Callback & Wiring

- **Owned paths**:
  - new `internal/api/plugin_handlers.go`, new `internal/api/plugin_test.go`
  - `internal/api/server.go`, `internal/api/node_handlers.go`, `internal/api/boot_handlers.go`, `internal/api/cluster_handlers.go`, `internal/api/sweeper.go`
  - `internal/builder/pipeline.go` (add `WithOnBuildComplete` option + test in `internal/builder/builder_test.go`)
  - `cmd/fastfarm/main.go`
  - `test/e2e/audit_routes_test.go` (plus any fake `core.Store` in `internal/api/helpers_test.go` if needed)
- **Deliverables**:
  1. Register the 4 plugin routes in `internal/api/server.go`:
     - `POST /api/v1/plugins/register`
     - `GET /api/v1/plugins`
     - `DELETE /api/v1/plugins/{name}`
     - `POST /api/v1/plugins/{name}/actions/{capability}`
     Add `WithPlugins(p *plugins.Service)` option on `api.Server` (returns `501` if nil).
  2. Update `internal/api/node_handlers.go`:
     - `toNodeDTO`: populate `BMCIP`, `BMCUser`, `HasBMCPassword: node.BMCPassword != ""`.
     - `handlePatchNode`: forward `req.BMCIP`, `req.BMCUser`, `req.BMCPassword` into `core.NodePatch`, emit `node.updated` hook.
     - `handleDeleteNode`: snapshot node before `DeleteNode`, emit `node.deleted` hook on success.
  3. Wire remaining lifecycle hook emissions (all nil-safe when `s.plugins == nil`):
     - `node.discovered` in `handleCheckin`
     - `node.booting` in `handleIPXEScript` (when serving `ScriptImage`)
     - `node.online` in `handleReady` (on transition into `StatusOnline`)
     - `node.offline` in `OfflineSweeper.SweepOnce` (via optional `WithOnNodeOffline` callback)
     - `cluster.assigned` in `handleAssignClusterNode`
     - `image.ready` / `image.failed` via `builder.WithOnBuildComplete` wired in `cmd/fastfarm/main.go`
  4. Wire `pluginsSvc := plugins.New(st)` in `cmd/fastfarm/main.go` (`Start(ctx)` + `defer Close()`), pass to `api.WithPlugins`, `OfflineSweeper`, and `builder.WithOnBuildComplete`.
  5. Update `test/e2e/audit_routes_test.go`: server routes `44 → 48`, client routes `31 → 34` (paired with Track D), add `"POST /api/v1/plugins/register": true` to `nodeFacing`.
  6. API tests (`plugin_test.go`): full register → list → proxy action (with mock `httptest` Farmhand-shaped companion!) → TTL expiry (`offline` → `409`) → delete (`204`), plus verify `GET /api/v1/nodes` and `POST /api/v1/nodes/{mac}/ready` never return `bmc_password`.
- **Exit Gate**: `go test -race -count=1 ./internal/api/... ./internal/builder/... ./cmd/... ./test/e2e/...`.

### Track D — Web UI, Playwright Smoke & Doc Status Sync

- **Owned paths**:
  - `web/src/api/client.ts`, `web/src/api/mocks.ts`
  - new `web/src/components/PluginActions.tsx`
  - `web/src/pages/InventoryPage.tsx`
  - `test/ui/smoke.spec.ts`
  - `docs/PLUGINS.md`, `docs/DESIGN_SPEC.md`, `docs/WORK_PLAN.md`, `docs/UI_LAYOUT.md`
- **Deliverables**:
  1. `web/src/api/client.ts` & `web/src/api/mocks.ts`: add `listPlugins()`, `deletePlugin(name)`, `runPluginAction(name, capability, body)`.
  2. `web/src/components/PluginActions.tsx`:
     - **`NodePluginActions` component**: filters plugins' capabilities where `scope === 'node'` and every `requires_tags` tag is on `node.tags`. Renders nothing when zero matching capabilities exist. Offline plugins' buttons render disabled/greyed out with tooltip `"Plugin <name> is offline"`. Clicking a zero-param capability runs immediately (or via `ConfirmDialog` when `confirm: true`); clicking a parameterized capability opens a clean modal rendering inputs for `string`, `url`, `number`, `boolean`, and `select` (pre-filled with `default`, validating `required` before submit). Surfaces `detail` from the plugin response in a success/error toast.
     - **`PluginsStatusCard` component**: returns `null` when `plugins.length === 0` (**strict zero standalone impact**). When ≥1 plugin is registered, shows plugin name, version, `online` (green) / `offline` (amber/slate) badge, last-seen relative time, any `scope === 'global'` capability buttons, and a **Remove** button (`ConfirmDialog` → `deletePlugin`).
  3. `web/src/pages/InventoryPage.tsx`:
     - Add an **Out-of-Band / BMC** form section in the node inspector (`BMC IP`, `BMC Username`, write-only `BMC Password` input showing configured badge + Clear button when `node.has_bmc_password` is true, Save button calling `patchNode`).
     - Render `<NodePluginActions node={selected} plugins={plugins} />` inside the node inspector and `<PluginsStatusCard plugins={plugins} onChanged={refreshPlugins} />` on Inventory (hidden when 0 plugins exist).
  4. `test/ui/smoke.spec.ts`: add Playwright smoke test verifying:
     - Zero plugin UI elements appear on Inventory when 0 plugins are registered.
     - Saving BMC IP/user/password in Inventory updates the node and `GET /api/v1/nodes` reports `has_bmc_password: true` without ever returning the raw password string.
     - Registering a plugin with a zero-param action and a parameterized action (via `POST /api/v1/plugins/register`) surfaces the Plugins card and node action buttons; opening the param modal renders the declared inputs; clicking **Remove** deletes the plugin and restores zero-plugin state.
  5. Docs sync (once tests pass): flip status headers in `docs/PLUGINS.md`, `docs/DESIGN_SPEC.md §9.6`, `docs/WORK_PLAN.md §6`, and `docs/PLANS/plugins.md` to implemented/merged; document the Inventory BMC section & conditional Plugins card in `docs/UI_LAYOUT.md`.
- **Exit Gate**: `cd web && npm run typecheck && VITE_USE_MOCKS=false npm run build` (plus mock-leak grep); Playwright `test/ui/run-ui-smoke.sh` green; all 7 jobs in `.github/workflows/e2e-heavy.yml` green on branch `e2e/plugins`.

---

## 5. End-to-End Verification Gate (Pre-Merge & Live)

1. **Fast automated gate** (local + `ci.yml`):
   - `gofmt -l .` clean
   - `go vet ./...` clean
   - `go test -race -count=1 ./...` green (including `audit_ddl_test.go`, `audit_contracts_test.go`, `audit_routes_test.go`)
   - `sh packaging/check-discovery-drift.sh` clean
   - `cd web && npm run typecheck && VITE_USE_MOCKS=false npm run build` green + zero mock strings in `web/dist/assets/`
2. **Heavy CI gate** (push to **`e2e/plugins`** triggers `.github/workflows/e2e-heavy.yml`):
   - `dhcp-netns`, `ui-playwright` (including the new plugin + BMC smoke test), `bundles` × 2, and `qemu-pxe` (`x86_64-uefi`, `x86_64-bios`, `arm64-uefi`) all **PASS**.
3. **Live companion integration gate** (post-merge on homelab):
   - Launch `svyourmom/farmhand` alongside FastFarm (`FASTFARM_URL=http://host.docker.internal:8080`, `PLUGIN_CALLBACK_URL=http://127.0.0.1:8081`).
   - Confirm `farmhand` auto-registers within 5s and appears `online` in Inventory.
   - Enter a test node's `bmc_ip` / `bmc_user` / `bmc_password` in Inventory → click **Profile node health** (`node.profile`) and **PXE boot once** (`boot.pxe_once`) → verify success toast and zero passwords in `/logs`.
   - Stop `farmhand` → wait >90s → confirm it flips `offline` with actions disabled → click **Remove** → confirm zero plugin UI remains.

---

## 6. Risks & Mitigations

| Risk | Mitigation |
| :--- | :--- |
| `bmc_password` accidentally serialized by `POST /api/v1/nodes/{mac}/ready` or `GET /api/v1/nodes*` | `core.Node.BMCPassword` tagged `json:"-"`; `NodeDTO` only exposes `has_bmc_password`; explicit negative assertions in `plugin_test.go` and `smoke.spec.ts`. |
| Editing `001_init.sql` breaks `audit_ddl_test.go` | All new DDL lives strictly in `005_plugins.sql`; `001_init.sql` and `DESIGN_SPEC.md §6` remain untouched. |
| Go DTO ↔ TypeScript optionality or route-count mismatch breaks `test/e2e/audit_*_test.go` | Track 0 explicitly updates `audit_contracts_test.go` and Track C+D update `audit_routes_test.go`; full `go test -race ./test/e2e/...` runs as a mandatory gate. |
| Slow or dead companion plugin stalls PXE boot / checkin handlers | Hooks dispatch asynchronously via a 4-worker bounded queue (size 64) with a `5s` timeout; full queue drops with a warning log instead of blocking. |
| `farmhand` currently rejects unknown fields in `NodeContext` | Documented in `PLUGINS.md §5.2`; FastFarm strictly emits only the documented §5.2 `NodeContext` fields in v1 so `farmhand` works out of the box even before `farmhand` drops `DisallowUnknownFields()`. |

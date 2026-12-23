# Plan: Inventory YAML Export / Import, Pending Pins & Pre-Seeded Nodes (PR 2 of 2)

> **Status**: ✅ **Merged on `main`** — Tracks 0 and A–C complete + review hardening (`e4cc028`), all heavy CI checks green. Paired with [PLANS/on-demand-builds.md](./on-demand-builds.md) (PR 1, merged). Optional homelab smoke check (§5.3) remains open.
> **Scope**: [docs/DESIGN_SPEC.md](../DESIGN_SPEC.md) · [docs/UI_LAYOUT.md](../UI_LAYOUT.md) · [docs/GETTING_STARTED.md](../GETTING_STARTED.md) · [docs/WORK_PLAN.md](../WORK_PLAN.md) · [docs/website/getting-started.html](../website/getting-started.html) · [docs/website/index.html](../website/index.html)

---

## 1. Goal

Let operators save their node configuration work (hostnames, manual `#tags`, pinned images, disabled state, and IPMI/BMC details) as a portable YAML file directly from the **Node Inventory** page — and upload a YAML file to restore a server or bulk-import a brand-new cluster before nodes ever PXE-boot:

1. **Portable YAML Export (`GET /api/v1/inventory/export`):**
   - Downloads a deterministic, MAC-sorted `fastfarm-nodes.yaml` (`version: 1`, nodes only — no cluster fields).
   - Keys nodes by normalized `mac` and pins by **image name** (never internal SQLite UUIDs), so exports restore cleanly onto a fresh FastFarm database.
   - **BMC passwords are omitted by default** (safe for Git/sharing), with an explicit opt-in checkbox (`?include_bmc_passwords=true`) for private full backups.
2. **Validated Dry-Run & Atomic YAML Import (`POST /api/v1/inventory/import?dry_run=true|false`):**
   - Strictly validates YAML (`KnownFields(true)` catches typos like `pinned_images:` or `tag:`), normalizes MACs and `#tags`, rejects duplicate MACs in the same file, and previews exact creates, updates, unchanged rows, queued builds, and warnings before modifying SQLite.
   - Applies all changes in a **single SQLite transaction** (all-or-nothing), using **upsert-by-MAC** semantics (never silently deletes existing nodes omitted from the file).
   - Blank or omitted `bmc.password` **preserves** any existing stored password; a non-empty value sets/updates it.
   - Emits `node.updated` plugin hooks for each created or updated node so companion containers (like `farmhand`) stay notified.
3. **Pending Pins (Order-Independent Restore):**
   - If an imported node sets `pinned_image: "k8s-nvidia-x86_64"` and that image does **not** exist locally yet, FastFarm stores `pending_pinned_image = "k8s-nvidia-x86_64"` (migration `007_inventory_yaml.sql`), shows an amber `pending: k8s-nvidia-x86_64` badge in Inventory & Node Inspector, and preserves `pinned_image` on re-export.
   - The instant an image with that name is created, renamed, or synced from a Git repo (PR 1), FastFarm automatically binds `pinned_image_id`, clears `pending_pinned_image`, and feeds that image into PR 1's 1-at-a-time on-demand build queue.
   - If the node PXE-boots before the image exists in any repo, selection falls back cleanly to Auto / Tag Scoring (`default-<arch>`).
4. **Pre-Seeded (Unseen) Nodes:**
   - Importing a MAC that has never PXE-booted creates a pre-seeded row (`arch = ""`, `status = "discovering"` — or `"disabled"` if `disabled: true`, `last_seen_at = NULL`, zero `node_reports`).
   - On its first PXE boot, `GET /boot/{mac}.ipxe` still sends a pre-seeded non-disabled node into **Discovery OS** (collecting CPU/RAM/GPU hardware report, `arch`, `system_uuid`, and auto-tags) while `UpsertDiscoveredNode` **preserves** every imported operator field (`hostname`, `manual_tags`, `pinned_image_id` / `pending_pinned_image`, `bmc_*`).
5. **Docs & Website parity:** Document the YAML schema, Export/Import workflow, BMC password safety, pending pins, and pre-seeding racks across FastFarm's docs and public website.

### Explicit Non-Goals for PR 2
- **YAML only:** No CSV or JSON import/export in v1.
- **Nodes only (no cluster membership, cluster definitions, Git repos, or global settings):** Keeps the Inventory Export/Import mental model clean and decoupled from cluster FKs. The top-level `version: 1` + `nodes:` envelope leaves room for future optional top-level keys without breaking v1 files.
- **No arbitrary custom `vars` map:** Only the standard FastFarm node fields listed in §3.1.
- **No edits to frozen `001_init.sql` or `docs/DESIGN_SPEC.md §6`:** `test/e2e/audit_ddl_test.go` enforces 1:1 parity between `001_init.sql` and `DESIGN_SPEC.md §6`. Schema additions live strictly in `007_inventory_yaml.sql`.

---

## 2. Key Design Decisions (Resolved)

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| D1 | Native core vs. companion plugin | **Native FastFarm core** (Inventory UI + `/api/v1/inventory/{export,import}` REST API). | Zero extra container required; direct transactional SQLite access; opt-in `bmc_password` backup without weakening `GET /api/v1/nodes*` write-only hygiene; future external plugins (NetBox/GitOps) can call the same endpoints. |
| D2 | YAML schema & portability | `version: 1` + `nodes: [...]`, keyed by normalized lowercase `mac`, referencing images by `name` (never UUIDs), exported sorted by `mac ASC`. | Human-editable, minimal Git diffs, restores cleanly onto brand-new FastFarm DBs. |
| D3 | Strict YAML parsing | `yaml.NewDecoder` with `KnownFields(true)` + 4 MiB body cap (`maxRequestBody`). | Catches typos (`hostname_override:`, `tags:` vs `manual_tags:`) loudly as `400 Bad Request` errors instead of silently dropping operator intent. |
| D4 | Missing pinned image handling | **Pending Pin** (`nodes.pending_pinned_image TEXT NOT NULL DEFAULT ''`, migration `007_inventory_yaml.sql`) with auto-bind on image create / rename / Git sync + PR 1 on-demand build trigger. | Makes restore order completely flexible (import `nodes.yaml` first, connect `fastfarm-images` second, and only the pinned images build automatically). |
| D5 | Pre-seeded node detection | Pre-seeded rows store `arch = ""` and `last_seen_at = NULL`. `handleIPXEScript` checks `node.Status == StatusDisabled` first (`ScriptExit`), then `node.Arch == ""` → serve Discovery OS using `?arch=` from `autoexec.ipxe`. `UpsertDiscoveredNode` fills empty `arch` and `system_uuid` on first check-in without touching operator fields. | Cleanest zero-column way to distinguish pre-seeded rows from discovered rows (`handleCheckin` already enforces non-empty `arch`). |
| D6 | BMC password safety | Export omits `bmc.password` unless `?include_bmc_passwords=true` (UI checkbox unchecked by default). Import preserves existing password when `bmc.password` is omitted/empty, sets/updates when non-empty. Never log imported YAML or `bmc.password`. | Prevents accidental plaintext secret commits while still allowing explicit full local backups. |
| D7 | Audit test updates (exact counts) | `internal/store/db_test.go` (`6 → 7` migrations); `test/e2e/audit_contracts_test.go` (`NodeDTO` `29 → 30`, `PatchNodeRequest` `7 → 8`, +3 inventory import DTOs); `test/e2e/audit_routes_test.go` (server `48 → 50`, client `34 → 36`; ensure `parseClientRoutes` recognizes YAML POST cleanly). | Keeps all Go↔TS and route-coverage tripwires green. |
| D8 | Branching & verification | Execute on branch **`e2e/inventory-yaml`** (branched off `main` after PR 1 merges) so pushing automatically triggers all 7 jobs in [.github/workflows/e2e-heavy.yml](../../.github/workflows/e2e-heavy.yml). | Verifies full end-to-end compatibility with QEMU PXE, DHCP, and Playwright UI smoke tests. |

---

## 3. Schema & Wire Contract (Track 0 Freeze)

### 3.1 Portable Node Inventory YAML Format (`version: 1`)

```yaml
# FastFarm Node Inventory Export
version: 1
nodes:
  - mac: "aa:bb:cc:dd:ee:ff"
    hostname: "gpu-01"
    manual_tags:
      - "#k8s"
      - "#rack-a"
    pinned_image: "k8s-nvidia-x86_64"
    disabled: false
    bmc:
      ip: "192.168.10.150"
      user: "root"
      # password omitted by default; include via ?include_bmc_passwords=true
```

**Field semantics:**
- `mac` (`string`, required): normalized to lowercase colon-separated (`aa:bb:cc:dd:ee:ff`); duplicate MACs in one file are rejected.
- `hostname` (`string`, optional): sets hostname; omitted/empty clears or leaves empty on create (explicitly `""` clears on update; omitting the key leaves existing hostname unchanged? **Important clarity:** for a declarative backup/config file, every node entry represents the desired operator config for that node — `hostname`, `manual_tags`, `pinned_image`, `disabled`, `bmc.ip`, `bmc.user` apply the declared values (empty clears), **except** `bmc.password`, where omitted/empty preserves any stored password so password-free exports can be re-imported safely without wiping BMC credentials!).
- `manual_tags` (`string[]`, optional): normalized (lowercase, leading `#`, deduplicated); collisions with existing `auto` tags on a discovered node are silently dropped just like `PATCH /api/v1/nodes/{id}`.
- `pinned_image` (`string`, optional): image **name** (e.g., `k8s-nvidia-x86_64`). Empty `""` unpins (clears both `pinned_image_id` and `pending_pinned_image`). Matches existing image → binds `pinned_image_id` (and queues PR 1 on-demand build if `pending`); unknown image name → saves `pending_pinned_image` + emits warning.
- `disabled` (`bool`, optional, default `false`):
  - `true` → transitions/creates node as `status = disabled`.
  - `false` → if existing node is `disabled`, re-enables it (`offline` if `arch != ""`, else `discovering`); if existing node is `online` / `booting` / `offline` / `discovering`, leaves live status untouched; if new pre-seeded node, creates as `discovering`.
- `bmc` (`object`, optional): `{ ip, user, password }`. On export, omitted entirely when `ip == "" && user == "" && (!includePasswords || password == "")`. On import, `bmc.password` omitted or `""` preserves existing stored password; non-empty updates it.

### 3.2 Migration: `internal/store/migrations/007_inventory_yaml.sql`

```sql
-- 007_inventory_yaml.sql — Pending image pin by name for portable node
-- inventory YAML import (docs/PLANS/inventory-yaml.md Track 0).

ALTER TABLE nodes ADD COLUMN pending_pinned_image TEXT NOT NULL DEFAULT '';
```

### 3.3 Core Types (`internal/core/types.go`, `ports.go`, `dto.go`) & TS Mirror (`web/src/api/types.ts`)

1. **`core.Node`** (+1 field):
   - `PendingPinnedImage string` (`json:"pending_pinned_image,omitempty"`)
2. **`core.NodePatch`** (+1 field):
   - `PendingPinnedImage *string` (`""` clears pending pin)
3. **`core.NodeDTO`** (29 → **30** fields; mirror in `web/src/api/types.ts`):
   - `PendingPinnedImage string` (`json:"pending_pinned_image,omitempty"` ⇔ `pending_pinned_image?: string`)
4. **`core.PatchNodeRequest`** (7 → **8** fields; mirror in `web/src/api/types.ts`):
   - `PendingPinnedImage *string` (`json:"pending_pinned_image,omitempty"` ⇔ `pending_pinned_image?: string`)
5. **Inventory Import Result DTOs (`internal/core/dto.go` ↔ `web/src/api/types.ts`):**
   - `InventoryImportIssueDTO`:
     - `MAC string` (`json:"mac,omitempty"` ⇔ `mac?: string`)
     - `Field string` (`json:"field,omitempty"` ⇔ `field?: string`)
     - `Message string` (`json:"message"` ⇔ `message: string`)
   - `InventoryImportItemDTO`:
     - `MAC string` (`json:"mac"` ⇔ `mac: string`)
     - `Action string` (`json:"action"` ⇔ `action: 'create' | 'update' | 'unchanged'`)
     - `Hostname string` (`json:"hostname,omitempty"` ⇔ `hostname?: string`)
     - `PinnedImage string` (`json:"pinned_image,omitempty"` ⇔ `pinned_image?: string`)
     - `PendingPin bool` (`json:"pending_pin,omitempty"` ⇔ `pending_pin?: boolean`)
   - `InventoryImportResultDTO`:
     - `DryRun bool` (`json:"dry_run"` ⇔ `dry_run: boolean`)
     - `Created int` (`json:"created"` ⇔ `created: number`)
     - `Updated int` (`json:"updated"` ⇔ `updated: number`)
     - `Unchanged int` (`json:"unchanged"` ⇔ `unchanged: number`)
     - `BuildsQueued []string` (`json:"builds_queued"` ⇔ `builds_queued: string[]`)
     - `Warnings []InventoryImportIssueDTO` (`json:"warnings"` ⇔ `warnings: InventoryImportIssueDTO[]`)
     - `Errors []InventoryImportIssueDTO` (`json:"errors"` ⇔ `errors: InventoryImportIssueDTO[]`)
     - `Nodes []InventoryImportItemDTO` (`json:"nodes"` ⇔ `nodes: InventoryImportItemDTO[]`)
6. **`core.Store` additions (`internal/core/ports.go`):**
   - `ApplyInventoryImport(ctx context.Context, entries []InventoryNodeUpsert) ([]Node, error)` — transactional upsert of all validated node entries + manual tags in one SQLite transaction, returning the resulting rows (so the API can emit `node.updated` hooks and trigger PR 1 on-demand builds after commit).
   - `ResolvePendingPinsForImage(ctx context.Context, imageName, imageID string) (int, error)` — atomically binds matching `pending_pinned_image` rows to `pinned_image_id` and returns the count bound.

---

## 4. Track Breakdown & File Ownership

Track 0 lands first (serial contract freeze); Tracks A–C follow cleanly:

### Track 0 — Contract Freeze

- **Owned paths**:
  - new `internal/store/migrations/007_inventory_yaml.sql`
  - `internal/core/types.go`, `internal/core/ports.go`, `internal/core/dto.go`
  - `web/src/api/types.ts`
  - `test/e2e/audit_contracts_test.go`
- **Deliverables**:
  1. Add `007_inventory_yaml.sql` (§3.2).
  2. Add `PendingPinnedImage` to `Node`, `NodePatch`, `NodeDTO`, `PatchNodeRequest`, plus `InventoryNodeUpsert` and the 3 `InventoryImport*DTO` structs (§3.3).
  3. Add `ApplyInventoryImport` and `ResolvePendingPinsForImage` to `core.Store` (`internal/core/ports.go`).
  4. Mirror all DTO updates 1:1 in `web/src/api/types.ts`.
  5. Update `test/e2e/audit_contracts_test.go`: `NodeDTO` `29 → 30`, `PatchNodeRequest` `7 → 8`, and add cases for `InventoryImportResultDTO`, `InventoryImportItemDTO`, `InventoryImportIssueDTO`.
- **Exit Gate**: `go test ./internal/core/...`; `cd web && npm run typecheck`.

### Track A — SQLite Store Persistence & Pre-Seeded Discovery Merge

- **Owned paths**:
  - `internal/store/nodes.go`, `internal/store/nodes_test.go`
  - `internal/store/db_test.go`
- **Deliverables**:
  1. Update `nodeColumns`, `scanNode`, and `UpdateNode` in `internal/store/nodes.go` to read/write `pending_pinned_image`.
  2. Update `UpsertDiscoveredNode` in `internal/store/nodes.go`:
     ```sql
     INSERT INTO nodes (id, mac, system_uuid, arch, status, last_seen_at, created_at)
     VALUES (?, ?, ?, ?, ?, ?, ?)
     ON CONFLICT(mac) DO UPDATE SET
         last_seen_at = excluded.last_seen_at,
         arch = CASE WHEN nodes.arch = '' THEN excluded.arch ELSE nodes.arch END,
         system_uuid = COALESCE(NULLIF(nodes.system_uuid, ''), excluded.system_uuid)
     ```
     Ensures pre-seeded nodes (`arch = ''`) pick up their real hardware `arch` and `system_uuid` on first Discovery check-in while keeping `hostname`, `bmc_*`, `pinned_image_id`, `pending_pinned_image`, and `manual_tags` intact.
  3. Implement `ApplyInventoryImport(ctx, entries)` in one transaction:
     - For each entry: insert new pre-seeded row (`arch = ''`, `last_seen_at = NULL`, `status = discovering|disabled`) OR update existing row (preserving live non-disabled status when `disabled == false`; preserving `bmc_password` when `entry.UpdateBMCPassword == false`), and replace manual tags (dropping any collision with existing `auto` tags).
  4. Implement `ResolvePendingPinsForImage(ctx, imageName, imageID)`:
     ```sql
     UPDATE nodes
     SET pinned_image_id = ?, pending_pinned_image = ''
     WHERE pending_pinned_image = ? AND pinned_image_id IS NULL
     ```
  5. Update `internal/store/db_test.go` migration count `6 → 7` (`{7, "007_inventory_yaml.sql"}`).
  6. Unit tests in `nodes_test.go`: pre-seeded insert → `UpsertDiscoveredNode` fills `arch`/`system_uuid` and preserves operator fields; `ApplyInventoryImport` transactional rollback on error; password preservation when omitted/blank; `ResolvePendingPinsForImage` binds matching rows and leaves explicit pins untouched.
- **Exit Gate**: `go test -race -count=1 ./internal/store/...`.

### Track B — Inventory YAML Codec, API Handlers, Pending Pin Resolution & Boot Integration

- **Owned paths**:
  - new `internal/api/inventory_handlers.go`, new `internal/api/inventory_test.go`
  - `internal/api/server.go`, `internal/api/node_handlers.go`, `internal/api/boot_handlers.go`, `internal/api/image_handlers.go`
  - `cmd/fastfarm/main.go`
  - `test/e2e/audit_routes_test.go` (plus fake `core.Store` stubs if any exist in test helpers)
- **Deliverables**:
  1. **Register 2 new routes in `internal/api/server.go`:**
     - `GET /api/v1/inventory/export`
     - `POST /api/v1/inventory/import`
  2. **Export handler (`GET /api/v1/inventory/export`):**
     - Parses optional `?include_bmc_passwords=true` (strictly `false` by default).
     - Loads nodes, tags, and images; sorts nodes by `mac ASC`; encodes clean `version: 1` YAML with header comment `# FastFarm Node Inventory Export`; uses resolved `image.Name` or `node.PendingPinnedImage` for `pinned_image`; omits empty fields and omits `bmc.password` unless opted in.
     - Answers `200 OK`, `Content-Type: application/yaml; charset=utf-8`, `Content-Disposition: attachment; filename="fastfarm-nodes.yaml"`.
  3. **Import handler (`POST /api/v1/inventory/import?dry_run=true|false`):**
     - Reads bounded body (`maxRequestBody` = 4 MiB), decodes with `yaml.NewDecoder` + `KnownFields(true)`.
     - Validates `version == 1`, non-empty normalized MACs, no duplicate MACs in file, tag normalization, BMC IP sanity.
     - Compares against current nodes & images to compute `action` (`create | update | unchanged`), warnings (e.g., unknown `pinned_image` saved as pending pin; foreign-arch/unbuildable note if applicable), and `builds_queued` preview.
     - If `len(errors) > 0`: returns `400 Bad Request` with `InventoryImportResultDTO` and touches nothing.
     - If `dry_run=true`: returns `200 OK` with `InventoryImportResultDTO` and touches nothing.
     - If `dry_run=false`: calls `st.ApplyInventoryImport`, emits `node.updated` plugin hooks for each created/updated node, and runs PR 1's on-demand build trigger (`ReconcilePendingBuilds` / `ensureDesiredBuild`) for any newly-needed `pending` images! Never logs raw YAML or `bmc.password`.
  4. **Pending pin lifecycle wiring:**
     - `node_handlers.go`: populate `NodeDTO.PendingPinnedImage`; in `handlePatchNode`, whenever `req.PinnedImageID != nil`, automatically clear `pending_pinned_image = ""` (and honor explicit `req.PendingPinnedImage`).
     - `image_handlers.go`: after `CreateImage` and `UpdateImage` (when name changes), call `s.resolvePendingPinsAndQueue(ctx, img)` → `st.ResolvePendingPinsForImage` + PR 1 `ensureDesiredBuild` if ≥1 node was bound and image is `pending`.
     - `cmd/fastfarm/main.go`: in `gitsync.WithOnSyncComplete`, call `srv.ResolvePendingPinsForImages(ctx, synced)` **before** `srv.ReconcilePendingBuilds(ctx)` — so importing `nodes.yaml` *before* connecting `fastfarm-images` binds all pending pins and builds ONLY the needed image(s)!
  5. **Pre-seeded node boot path (`internal/api/boot_handlers.go`):**
     - In `handleIPXEScript`: after loading `node` by MAC, check `if node.Status == core.StatusDisabled { return ScriptExit }` first; then `if node.Arch == ""` (pre-seeded, never discovered yet), resolve Discovery OS via `requestedArch` (`?arch=`) and serve `ScriptDiscovery` (emitting `EventDiscovery` with `"pre-seeded MAC <mac> booted into Discovery OS"`).
     - After Discovery check-in (`POST /api/v1/checkin`), `UpsertDiscoveredNode` populates `arch` + `system_uuid` while preserving all imported fields, `SelectDesiredImage` sees the imported pin/tags, and PR 1's on-demand build / wait flow takes over seamlessly.
  6. **Audit test updates (`test/e2e/audit_routes_test.go`):**
     - Server routes `48 → 50`, client routes `34 → 36`.
     - Note: `parseClientRoutes` in `audit_routes_test.go` currently checks `strings.Contains(line, "jsonPost")` to infer `POST`; extend it to also recognize `method: 'POST'` (or a `yamlPost` helper) so `importInventory` is detected as `POST /api/v1/inventory/import`.
  7. **API tests (`internal/api/inventory_test.go`):**
     - Export default omits `bmc.password`; `?include_bmc_passwords=true` includes it; deterministic MAC sort; exports `pending_pinned_image` as `pinned_image`.
     - Import strict unknown-field rejection (`400`), duplicate MAC rejection (`400`), bad MAC (`400`), unsupported `version` (`400`).
     - Dry-run reports exact `created`/`updated`/`unchanged`/`warnings` and leaves DB unmodified.
     - Apply creates pre-seeded nodes, updates existing nodes, preserves stored `bmc_password` when omitted/blank, updates `bmc_password` when supplied, never deletes omitted nodes.
     - Pre-seeded node PXE boot flow: `GET /boot/{mac}.ipxe?arch=x86_64` → Discovery OS → `POST /api/v1/checkin` fills `arch` + auto-tags while keeping imported `hostname`, `manual_tags`, `bmc_ip`, and `pinned_image`!
     - Order-independent flow: import with missing `pinned_image` → saved as `pending_pinned_image` → create/sync matching `pending` image → pin auto-resolves AND triggers PR 1 on-demand build!
- **Exit Gate**: `go test -race -count=1 ./internal/api/... ./cmd/... ./test/e2e/...`.

### Track C — Inventory Page UI, Playwright Smoke, Docs & Website

- **Owned paths**:
  - `web/src/api/client.ts`, `web/src/api/mocks.ts`
  - new `web/src/components/InventoryYamlModals.tsx`
  - `web/src/pages/InventoryPage.tsx`
  - `test/ui/smoke.spec.ts`
  - `docs/DESIGN_SPEC.md`, `docs/UI_LAYOUT.md`, `docs/GETTING_STARTED.md`, `docs/WORK_PLAN.md`
  - `docs/website/getting-started.html`, `docs/website/index.html`
- **Deliverables**:
  1. **API client (`web/src/api/client.ts` + `mocks.ts`):**
     - `exportInventory(includeBMCPasswords = false): Promise<Blob>` (`GET /inventory/export...`, `raw = true` — same pattern as kubeconfig download).
     - `importInventory(yamlText: string, dryRun: boolean): Promise<InventoryImportResultDTO>` (`POST /inventory/import?dry_run=...` with `Content-Type: application/yaml`).
  2. **Inventory UI (`InventoryYamlModals.tsx` + `InventoryPage.tsx`):**
     - Add **Export YAML** and **Import YAML** buttons in the Inventory page header toolbar (next to Search and Tag Filter).
     - **Export dialog:** concise summary of what's exported, unchecked **"Include BMC passwords (plaintext)"** checkbox (with a clear safety hint), and **Download `fastfarm-nodes.yaml`** button.
     - **Import modal:** file picker (`.yaml` / `.yml`) **or** paste textarea → **Preview Import** button (`dry_run=true`) → renders create/update/unchanged counts, per-node action table, amber warnings (missing pinned images saved as pending pins), queued on-demand builds, and red validation errors → **Apply Import** button (disabled if errors exist) → refreshes Inventory table and toasts summary.
     - **Pending Pin & Pre-Seeded display in `InventoryPage.tsx`:**
       - In the Inventory table `Pinned` column and Node Inspector drawer: when `pending_pinned_image` is set, display an amber badge `pending: <name>` (with a one-click **Clear** action in the Inspector).
       - Pre-seeded nodes (`arch === ''`) render `—` cleanly in Arch/CPU/RAM/GPUs/Storage columns with a subtle tooltip *"Pre-seeded — awaits first Discovery PXE boot"*.
  3. **Playwright smoke (`test/ui/smoke.spec.ts`):**
     - End-to-end UI test: open **Import YAML** on `/inventory`, paste a 1-node YAML with hostname, manual tag, BMC IP/user, and a missing `pinned_image`, click **Preview**, assert warning + create count, click **Apply**, assert node appears in Inventory with amber `pending:` badge, then export YAML and confirm round-trip content (with `password` omitted by default).
  4. **Docs & Website:**
     - [docs/DESIGN_SPEC.md](../DESIGN_SPEC.md) (outside frozen §6!), [docs/UI_LAYOUT.md](../UI_LAYOUT.md), [docs/GETTING_STARTED.md](../GETTING_STARTED.md), [docs/WORK_PLAN.md](../WORK_PLAN.md): document the YAML export/import endpoints, portable schema, BMC password opt-in, pending pins, and pre-seeding racks.
     - [docs/website/getting-started.html](../website/getting-started.html) & [docs/website/index.html](../website/index.html): highlight backing up node configs and bulk-importing racks via YAML on the public website.
- **Exit Gate**: `cd web && npm run typecheck && npm run build`; `go test -race -count=1 ./...`; `bash scripts/check-discovery-drift.sh`.

---

## 5. Verification Gates

1. **Local verification before pushing `e2e/inventory-yaml`:**
   - `gofmt -l ./cmd ./internal ./test` (empty)
   - `go vet ./...`
   - `go test -race -count=1 ./...`
   - `cd web && npm run typecheck && npm run build`
   - `bash scripts/check-discovery-drift.sh`
2. **Heavy CI gate (`.github/workflows/e2e-heavy.yml` on `e2e/inventory-yaml`):**
   - All 7 jobs green (`go-checks`, `web-checks`, `dhcp-netns`, `qemu-pxe (x86_64-uefi)`, `qemu-pxe (x86_64-bios)`, `qemu-pxe (arm64-uefi)`, `ui-playwright`).
3. **Manual homelab smoke (optional post-merge):**
   - Configure 2 nodes (hostname, manual tags, IPMI, pinned image) → Export YAML (default & with passwords) → Wipe DB → Import YAML *before* adding `fastfarm-images` → confirm amber pending pins → connect `fastfarm-images` → confirm ONLY the pinned image auto-builds → power on nodes and verify Discovery preserves all imported fields and boots straight into the pinned image.

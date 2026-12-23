# Plan: On-Demand Image Builds & Serialized Build Queue (PR 1 of 2)

> **Status**: ✅ **Merged on `main`** — Tracks 0 and A–C complete + review hardening (`3805798`). Paired with [PLANS/inventory-yaml.md](./inventory-yaml.md) (PR 2). Optional homelab smoke check (§5.3) remains open.
> **Scope**: [docs/CUSTOM_IMAGES.md](../CUSTOM_IMAGES.md) · [docs/DESIGN_SPEC.md](../DESIGN_SPEC.md) · [docs/UI_LAYOUT.md](../UI_LAYOUT.md) · [docs/website/custom-images.html](../website/custom-images.html) · [docs/website/getting-started.html](../website/getting-started.html)

---

## 1. Goal

Make connecting large Git image repositories (e.g., `svyourmom/fastfarm-images` with many example recipes) fast, lightweight, and predictable:

1. **Lazy Git Sync (zero eager builds):** Adding or syncing a Git repo clones/fetches, parses every `image.yaml`, and registers recipes into SQLite as `pending` **without** triggering builds. Connecting an 8-image repo finishes in seconds instead of building every recipe up front.
2. **Never auto-rebuild already-built images:** When a Git repo receives new commits, already-`ready` images stay `ready` (continuing to serve their working netboot artifacts) and never rebuild automatically. FastFarm records `built_commit` vs `git_commit` so the Web UI displays an **"Update available"** badge until the operator explicitly clicks **Build / Rebuild**.
3. **On-demand first builds ("if a node needs it, it gets built"):** When a `pending` (never-built) image becomes the **desired** image for at least one node — via node pin, cluster image assignment, manual tag change, Discovery check-in, PXE boot, or post-sync reconciliation against existing nodes — FastFarm automatically enqueues its build (while skipping foreign-arch Containerfile recipes via the existing `hostArch` guard). `failed` images are never auto-retried on boot loops; the operator fixes and clicks **Build**.
4. **Serialized 1-at-a-time FIFO build queue:** All builds (both manual **Build** clicks and on-demand triggers) run sequentially (**max concurrency = 1**) through a deduplicated FIFO queue so homelab RAM/disk is never overwhelmed by parallel `buildah` runs.
5. **Graceful PXE boot while building:** If a node requests `GET /boot/{mac}.ipxe` while its desired image is `pending` (just queued) or `building`, FastFarm serves a clean **30-second iPXE wait-and-retry loop** instead of booting the wrong OS; once the build flips `ready`, the next retry boots straight into the target image. If the build is `failed` (or unbuildable foreign-arch), FastFarm falls back to the best `ready` image (`default-<arch>`) so a broken recipe never traps a node.
6. **Docs & Website parity:** Update FastFarm's docs and website pages to explain lazy repo sync, on-demand building, the 1-at-a-time queue, and manual rebuild semantics.

### Explicit Non-Goals for PR 1
- **No Inventory YAML Export/Import or Pending Pins yet:** Those land cleanly on top of this PR in [PLANS/inventory-yaml.md](./inventory-yaml.md) (PR 2).
- **No per-repo `auto_build` toggle:** Rebuilding an already-`ready` image is strictly operator-triggered via **Build / Rebuild**.
- **No changes to Discovery OS (`discovery/init`):** `discovery/init` already polls `/api/v1/checkin` with capped backoff up to `FF_NO_IMAGE_WAIT` (300s) when `CheckinResponse.Image` is `nil` (image still building), so returning `Image: nil` while the desired image builds works with zero Discovery OS changes.
- **No edits to frozen `001_init.sql` or `docs/DESIGN_SPEC.md §6`:** `test/e2e/audit_ddl_test.go` enforces 1:1 parity between `001_init.sql` and `DESIGN_SPEC.md §6`. Schema additions live strictly in `006_on_demand_builds.sql`.

---

## 2. Key Design Decisions (Resolved)

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| D1 | Git sync build policy | **Lazy catalog registration only** — `gitsync.Sync` never calls `dispatchBuilds` and never resets `ready`/`failed` images back to `pending`. | Connecting a multi-example repo takes seconds; live nodes never lose working `ready` artifacts on an upstream commit. |
| D2 | Tracking upstream recipe updates | Migration `006_on_demand_builds.sql` adds `images.built_commit TEXT`. `Builder.Build` records `img.GitCommit` into `built_commit` on `BuildReady`. `ImageDTO.UpdateAvailable` is computed on read (`source == "git" && build_status == "ready" && git_commit != "" && built_commit != "" && git_commit != built_commit`). | Preserves working artifacts while making stale Git images obvious in the UI for one-click manual rebuild. |
| D3 | Build queue architecture | Single-worker **FIFO queue (concurrency = 1)** in `internal/builder/queue.go` (exposed via a slim `core.BuildQueue` / `api.BuildQueue` interface or directly owned by `builder.Queue`), wired in `cmd/fastfarm/main.go` and defaulted in `api.NewServer` whenever `WithBuilder` is supplied. | Guarantees at most one `buildah`/`skopeo`/`mksquashfs` run at a time across both manual and on-demand triggers; preserves existing `newTestServer(..., WithBuilder(b))` tests with zero boilerplate. |
| D4 | Queue state persistence | **In-memory only (`build_queued` computed on read)**; SQLite `build_status` stays the 4 existing values (`pending \| building \| ready \| failed`). | Prevents stale "queued" rows after a container restart (same computed-on-read principle as `ClusterStatus` and `PluginStatus`). When the queue is idle, `POST /api/v1/images/{id}/build` claims `building` synchronously before returning `202` (preserving `TestBuildImage`). When busy, it enqueues without clobbering an existing `ready` image until that build's turn begins, and duplicate `POST /build` returns `409 Conflict`. |
| D5 | Desired vs. bootable selection | Add `core.SelectDesiredImage(nodeTags, arch, images, pinnedImageID)` alongside frozen `core.SelectImage`. `SelectDesiredImage` evaluates `enabled` images in `ready \| pending \| building` (and pinned images in `ready \| pending \| building`); `failed` images are excluded so they fall through to `SelectImage` against `ready` images. | Cleanly separates *"what should this node run (and should we build it)?"* from *"what can it boot right now?"* without breaking `SelectImage`'s existing pure contract or causing infinite retries on broken Containerfiles. |
| D6 | PXE boot while building | Add `pxe.ScriptBuildWait` + `pxe.RenderBuildWait(imageName, retryURL, retrySec)` (`retrySec = 30`). Served by `GET /boot/{mac}.ipxe` when desired image is `pending` (just queued) or `building`/`queued`. Sanitize `imageName` like `sanitizeArchForEcho`. | Node waits cleanly on the iPXE screen and boots straight into the desired OS the instant the build finishes — zero wrong-OS boots, zero manual reboots. If the node is disabled or the build fails, the very next 30s retry exits to disk or falls back to `default-<arch>`. |
| D7 | Post-sync demand reconciliation | Add `gitsync.WithOnSyncComplete(func(ctx context.Context, synced []core.Image))` wired in `cmd/fastfarm/main.go` to `srv.ReconcilePendingBuilds(ctx)`. | If a node already exists with matching tags (or a resolved pin from PR 2) when a repo is connected, ONLY the specific `pending` image(s) needed by existing nodes get enqueued — all unused examples stay `pending`. |
| D8 | Branching & verification | Execute on branch **`e2e/on-demand-builds`** so pushing automatically triggers [.github/workflows/e2e-heavy.yml](../../.github/workflows/e2e-heavy.yml) (all 7 jobs: Go unit/race, Web build/typecheck, `dhcp-netns`, 3× QEMU PXE boots, `ui-playwright`). | Proves zero regression on PXE boot / Discovery / DHCP / UI before merging to `main`. |

---

## 3. Schema & Wire Contract (Track 0 Freeze)

### 3.1 Migration: `internal/store/migrations/006_on_demand_builds.sql`

```sql
-- 006_on_demand_builds.sql — Track the git commit that produced the current
-- built artifacts so lazy Git sync never auto-rebuilds already-ready images
-- (docs/PLANS/on-demand-builds.md Track 0).

ALTER TABLE images ADD COLUMN built_commit TEXT;

-- Backfill existing ready Git-sourced images so upgrading servers do not
-- display spurious "update available" badges.
UPDATE images
SET built_commit = git_commit
WHERE build_status = 'ready'
  AND git_commit IS NOT NULL
  AND git_commit <> '';
```

### 3.2 Core Types (`internal/core/types.go`, `ports.go`, `dto.go`) & TS Mirror (`web/src/api/types.ts`)

1. **`core.Image`** (`internal/core/types.go`):
   - Add `BuiltCommit string` (`json:"built_commit,omitempty"`).
2. **`core.ImageBuildPatch`** (`internal/core/ports.go`):
   - Add `BuiltCommit *string`.
3. **`core.ImageDTO`** (`internal/core/dto.go` ↔ `web/src/api/types.ts`, 15 → **18** fields):
   - `BuiltCommit string` (`json:"built_commit,omitempty"` ⇔ `built_commit?: string`)
   - `UpdateAvailable bool` (`json:"update_available,omitempty"` ⇔ `update_available?: boolean`)
   - `BuildQueued bool` (`json:"build_queued,omitempty"` ⇔ `build_queued?: boolean`)
4. **`core.PreviewRowDTO`** (`internal/core/dto.go` ↔ `web/src/api/types.ts`, 10 → **12** fields):
   - `NextImageStatus BuildStatus` (`json:"next_image_status,omitempty"` ⇔ `next_image_status?: BuildStatus`)
   - `NextImageQueued bool` (`json:"next_image_queued,omitempty"` ⇔ `next_image_queued?: boolean`)
5. **No new HTTP routes in PR 1:** `test/e2e/audit_routes_test.go` remains **48** server routes / **34** client routes.
6. **Contract audit additions (`test/e2e/audit_contracts_test.go`):**
   - Add `ImageDTO` (18 fields) and `PreviewRowDTO` (12 fields) to `TestGoDTOsMatchTypeScript` so Go↔TS parity is automatically enforced for the new fields going forward.

---

## 4. Track Breakdown & File Ownership

Track 0 lands first (serial contract freeze); Tracks A–D follow cleanly:

### Track 0 — Contract Freeze & Selection Primitives

- **Owned paths**:
  - new `internal/store/migrations/006_on_demand_builds.sql`
  - `internal/core/types.go`, `internal/core/ports.go`, `internal/core/dto.go`
  - `internal/core/selector.go`, `internal/core/selector_test.go`
  - `web/src/api/types.ts`
  - `test/e2e/audit_contracts_test.go`
- **Deliverables**:
  1. Add `006_on_demand_builds.sql` (§3.1).
  2. Add `BuiltCommit` to `core.Image` and `core.ImageBuildPatch`, plus the additive `ImageDTO` and `PreviewRowDTO` fields (§3.2) and their 1:1 TypeScript mirrors in `web/src/api/types.ts`.
  3. Add `core.SelectDesiredImage(nodeTags []string, arch string, images []Image, pinnedImageID string) (Image, int, string, bool)` in `internal/core/selector.go`:
     - Same precedence and tie-break chain as `SelectImage`, except eligible statuses are `BuildReady | BuildPending | BuildBuilding` (still excluding `BuildFailed` and disabled images for tag scoring; manual pin still overrides `enabled`/`arch`/`required-tags` as long as `BuildStatus != BuildFailed`).
     - Add `core.PreviewDesiredSelection(nodes []PreviewNode, allImages []Image, queued map[string]bool, generatedAt time.Time) SelectionPreviewDTO` (or extend `PreviewSelection` helper while keeping existing `PreviewSelection` signature intact for backwards compatibility with unit tests) populating `NextImageStatus` and `NextImageQueued`.
  4. Unit tests in `selector_test.go`: pinned `pending` image wins over `ready` default; tag-matched `pending` image beats lower-scoring `ready` default; `failed` pinned/matched image falls back to `ready` default; `ready` image with higher score beats `pending` image.
  5. Update `test/e2e/audit_contracts_test.go` with `ImageDTO` (18) and `PreviewRowDTO` (12).
- **Exit Gate**: `go test -race -count=1 ./internal/core/...`; `cd web && npm run typecheck`.

### Track A — Store Persistence, Serialized Build Queue & Lazy GitSync

- **Owned paths**:
  - `internal/store/images.go`, `internal/store/images_test.go`, `internal/store/db_test.go`
  - `internal/builder/pipeline.go`, new `internal/builder/queue.go`, new `internal/builder/queue_test.go`, `internal/builder/builder_test.go`
  - `internal/gitsync/service.go`, `internal/gitsync/service_test.go`, `internal/gitsync/service_poll_test.go`
- **Deliverables**:
  1. **Store (`internal/store/images.go`):**
     - Include `built_commit` in `imageColumns`, `CreateImage`, `scanImage`, and `UpdateImageBuild`.
     - Update `internal/store/db_test.go` migration count `5 → 6` (`{6, "006_on_demand_builds.sql"}`).
     - Unit test: `built_commit` round-trip, backfill migration on v5 DB, `UpdateImageBuild` sets `built_commit` cleanly.
  2. **Builder (`internal/builder/pipeline.go` + `queue.go`):**
     - On `BuildReady` in `Builder.Build`, also persist `BuiltCommit: strPtr(img.GitCommit)` when `img.GitCommit != ""`.
     - Implement `builder.Queue` (1-at-a-time FIFO worker):
       - `NewQueue(st core.Store, b core.ImageBuilder, opts ...QueueOption) *Queue` (`WithQueueEventBus`, `WithQueueHostArch`, `WithQueueNow`).
       - `Start(ctx)` / `Close()` (gracefully cancels active build and drains worker goroutine on shutdown).
       - `EnqueueManual(ctx context.Context, imageID string) (img *core.Image, queued bool, err error)`:
         - Rejects `builtin` (`ErrBuiltinImage`), already active or already queued (`ErrAlreadyBuilding`), or unknown (`sql.ErrNoRows`).
         - When worker is idle: calls `ClaimImageBuild` synchronously (so HTTP `202` immediately reflects `build_status: "building"`, `queued: false`), marks `activeID`, and signals worker.
         - When worker is busy: appends to FIFO slice (`queued: true`), does **not** clobber an existing `ready` status until the worker dequeues and calls `ClaimImageBuild`, emits `EventBuild` (`"build queued for <name>"`).
       - `EnsurePending(ctx context.Context, imageID, reason string) (enqueued bool, skippedForeign bool, err error)`:
         - Loads image; returns `(false, false, nil)` unless `img.BuildStatus == core.BuildPending && img.Source != core.SourceBuiltin`.
         - Checks `isForeignContainerfile(img, hostArch)`: if foreign-arch Containerfile, logs once + publishes `EventBuild` note and returns `(false, true, nil)` without queuing.
         - If already `activeID` or in `queuedSet`, returns `(false, false, nil)` (idempotent).
         - Otherwise enqueues into the same 1-at-a-time FIFO worker and publishes `EventBuild` (`"on-demand build queued for <name> (<reason>)"`).
       - `IsQueued(imageID string) bool` / `QueuedIDs() map[string]bool` (for `ImageDTO.BuildQueued`, `PreviewRowDTO.NextImageQueued`, and iPXE wait checks).
     - Unit tests (`queue_test.go`): strict FIFO serialization (verify max concurrent `Build()` calls == 1 via atomic counter), duplicate enqueue deduplication, `EnsurePending` ignores `ready`/`failed`/`builtin`, `EnsurePending` skips foreign-arch Containerfile but allows foreign-arch `oci_ref`, `EnqueueManual` rebuilds `ready`/`failed` and rejects concurrent/queued with `ErrAlreadyBuilding`, clean `Close()` shutdown.
  3. **Lazy GitSync (`internal/gitsync/service.go`):**
     - Remove `s.markPending(ctx, synced)` and `s.dispatchBuilds(buildable)` from `Sync()`!
     - `upsertImage` creates brand-new Git images with `BuildStatus = core.BuildPending`, and updates existing Git images' metadata (`arch`, `kernel_args`, `priority`, `git_commit`, `git_path`, `tags`, source) **without** resetting `build_status` (already-`ready` images stay `ready`; `pending` stays `pending`; `failed` stays `failed`).
     - Publish a concise `EventBuild` summary when a new commit is synced (e.g., `"synced N image definitions from <repo> at <sha> (on-demand builds)"`).
     - Add `WithOnSyncComplete(fn func(ctx context.Context, synced []core.Image))` invoked after `upsertImages` succeeds.
     - Update `gitsync` unit tests to assert:
       - Syncing a new repo registers all images as `pending` and triggers **zero** builds.
       - Syncing a new commit updates `git_commit` while keeping previously-`ready` images `ready` (with `built_commit` unchanged) and triggers **zero** builds.
       - `OnSyncComplete` callback fires with the synced slice on commit changes.
- **Exit Gate**: `go test -race -count=1 ./internal/store/... ./internal/builder/... ./internal/gitsync/...`.

### Track B — iPXE Build-Wait Renderer, API On-Demand Hooks & Wiring

- **Owned paths**:
  - `internal/pxe/ipxe.go`, `internal/pxe/ipxe_test.go`
  - `internal/api/server.go`, `internal/api/image_handlers.go`, `internal/api/node_handlers.go`, `internal/api/boot_handlers.go`, `internal/api/cluster_handlers.go`
  - `internal/api/api_test.go`, `internal/api/boot_test.go`, `internal/api/cluster_test.go`, new `internal/api/ondemand_test.go`
  - `cmd/fastfarm/main.go`
- **Deliverables**:
  1. **iPXE Wait-Retry (`internal/pxe/ipxe.go`):**
     - Add `ScriptBuildWait ScriptKind = "build_wait"` and `RenderBuildWait(imageName, retryURL string, retrySec int) string`:
       ```ipxe
       #!ipxe
       echo FastFarm: building image "<sanitizedName>" -- retrying in 30s...
       sleep 30
       chain <retryURL>
       ```
     - Sanitize `imageName` (same safe charset rule as `sanitizeArchForEcho`) and default `retrySec` to `30` when `<= 0`.
     - Unit tests in `ipxe_test.go`: exact script output, sanitization of hostile image names, default retry interval.
  2. **API Build Queue Integration (`internal/api/server.go` + `image_handlers.go`):**
     - Add `WithBuildQueue(q *builder.Queue)` and `WithHostArch(arch string)` options on `api.Server`. If `WithBuilder(b)` is set without `WithBuildQueue`, `NewServer` constructs an internal `builder.Queue` automatically (started lazily or on `NewServer`, closed via `Server.Close()`), so every existing test keeps passing seamlessly.
     - Route `POST /api/v1/images/{id}/build` through `queue.EnqueueManual`: `202 Accepted` with `ImageDTO` (`build_status: "building"` when idle, or `build_queued: true` when waiting behind another build), `409 Conflict` when already building/queued or `builtin`.
     - Populate `BuiltCommit`, `UpdateAvailable`, and `BuildQueued` in `imageDTO()`.
     - Expose `ReconcilePendingBuilds(ctx context.Context)` on `api.Server`: iterates non-disabled nodes (`arch != ""`), runs `SelectDesiredImage`, and calls `ensureDesiredBuild` for any `pending` desired image; also checks clusters whose `image_id` points to a `pending` image.
     - Update `handleSelectionPreview` (`GET /api/v1/selection/preview`): load all images (`ListImages`) and compute desired selection (`PreviewDesiredSelection`) so operators see pending/building/queued winners right in Selection Preview!
  3. **On-Demand Trigger Points:**
     - `handlePatchNode` (`PATCH /api/v1/nodes/{id}`): after saving `pinned_image_id` or `manual_tags` (for non-disabled nodes), evaluate `SelectDesiredImage` and call `ensureDesiredBuild` if desired image is `pending`.
     - `handleCreateCluster` / `handleUpdateCluster` / `handleAssignClusterNode`: if the target cluster/member `image_id` points to a `pending` image, call `ensureDesiredBuild`.
     - `handleCheckin` (`POST /api/v1/checkin`):
       - Evaluate `SelectDesiredImage` against all images (`ListImages`).
       - If desired image is `pending`, call `ensureDesiredBuild` (checking `skippedForeign`).
       - If desired image is `pending` (queued) or `building` (and not `skippedForeign`), return `CheckinResponse{..., Status: node.Status, Image: nil}` so `discovery/init` polls cleanly via `FF_NO_IMAGE_WAIT`!
       - If desired image is `ready`, assign it immediately (existing behavior).
       - If desired image is `failed` or `skippedForeign`, fall back to `SelectImage` against `ready` images (`default-<arch>`).
     - `handleIPXEScript` (`GET /boot/{mac}.ipxe`):
       - Disabled node → `ScriptExit` (unchanged).
       - Known node: evaluate `SelectDesiredImage` against all images (`ListImages`):
         - If desired image is `ready` → serve `ScriptImage` (unchanged).
         - If desired image is `pending` → call `ensureDesiredBuild`; if enqueued (not `skippedForeign`), serve `RenderBuildWait(desired.Name, selfBootURL, 30)`!
         - If desired image is `building` or `queue.IsQueued(desired.ID)` → serve `RenderBuildWait(desired.Name, selfBootURL, 30)`!
         - Otherwise (`failed`, `skippedForeign`, or no desired image) → fall back to `SelectImage` against `ready` images (`default-<arch>`), else `ScriptDiscovery`.
  4. **Main Wiring (`cmd/fastfarm/main.go`):**
     - Construct `buildQueue := builder.NewQueue(st, imgBuilder, builder.WithQueueEventBus(bus), builder.WithQueueHostArch(core.HostArch()))`, start with `ctx`, `defer buildQueue.Close()`.
     - Wire `api.WithBuildQueue(buildQueue)` and `api.WithHostArch(core.HostArch())`.
     - Wire `gitsync.WithOnSyncComplete(func(ctx context.Context, _ []core.Image) { srv.ReconcilePendingBuilds(ctx) })` (and remove `gitsync.WithBuilder(imgBuilder)` since `gitsync` no longer builds directly!).
  5. **Comprehensive API Tests (`internal/api/ondemand_test.go`):**
     - Pinning a node to a `pending` image triggers 1 build; `/boot/{mac}.ipxe` serves `RenderBuildWait` while building and `ScriptImage` once `ready`.
     - Building 2 images concurrently serializes 1-at-a-time; second image shows `build_queued: true` until first finishes.
     - Failed desired image falls back to `default-x86_64` on `/boot/{mac}.ipxe` and `/api/v1/checkin` (zero infinite retry loop).
     - Foreign-arch Containerfile skips on-demand build and falls back cleanly.
     - `handleSelectionPreview` reports `next_image_status: "pending"` / `"building"` and `next_image_queued`.
     - Existing `ready` Git image with newer `git_commit` reports `update_available: true` and keeps booting until operator manually calls `POST /api/v1/images/{id}/build`.
- **Exit Gate**: `go test -race -count=1 ./internal/pxe/... ./internal/api/... ./cmd/... ./test/e2e/...`.

### Track C — Web UI, Playwright Smoke, Docs & Website

- **Owned paths**:
  - `web/src/components/StatusBadge.tsx`, `web/src/components/PreviewSelection.tsx`, `web/src/components/GitRepos.tsx`
  - `web/src/pages/ImagesPage.tsx`, `web/src/pages/InventoryPage.tsx`, `web/src/pages/ClusteringPage.tsx`
  - `web/src/api/mocks.ts`
  - `test/ui/smoke.spec.ts`
  - `docs/CUSTOM_IMAGES.md`, `docs/DESIGN_SPEC.md`, `docs/UI_LAYOUT.md`, `docs/WORK_PLAN.md`
  - `docs/website/custom-images.html`, `docs/website/getting-started.html`
- **Deliverables**:
  1. **Images page (`ImagesPage.tsx`, `StatusBadge.tsx`, `GitRepos.tsx`):**
     - Show `queued` badge when `img.build_queued` is true (and disable duplicate Build button while `building` or `build_queued`, polling build logs while `building || build_queued`).
     - Show subtle amber **"Update available"** chip next to `ready` Git images when `img.update_available` is true, with the action button tooltip/label clearly offering **Rebuild**.
     - Update GitRepos helper copy: connecting/syncing a repo registers image recipes on demand without auto-building every example; existing built images only rebuild when you click **Build**.
  2. **Pin & Cluster image pickers (`InventoryPage.tsx`, `ClusteringPage.tsx`):**
     - Allow selecting enabled `pending` and `building` images in **Pin Image** (`InventoryPage.tsx`) and **Cluster Image** (`ClusteringPage.tsx`), labeling unbuilt entries clearly: e.g. `k8s-nvidia-x86_64 (not built — builds on demand)` / `(building…)`.
     - Toast message when pinning to a `pending` image: `Pinned to <name> — on-demand build queued`.
  3. **Selection Preview (`PreviewSelection.tsx`):**
     - Render status badge next to `next_image` when `next_image_status !== 'ready'` (`pending — builds on demand`, `queued`, `building`).
  4. **Playwright smoke (`test/ui/smoke.spec.ts`):**
     - Verify a newly created `pending` image appears in the Inventory **Pin Image** dropdown (labeled as on-demand) and in Selection Preview with its `pending` badge.
  5. **Docs & Website:**
     - [docs/CUSTOM_IMAGES.md](../CUSTOM_IMAGES.md): document lazy Git sync, on-demand building, 1-at-a-time FIFO queue, manual-only rebuilds for upstream commits, and the 30s iPXE wait-retry behavior.
     - [docs/DESIGN_SPEC.md](../DESIGN_SPEC.md) (outside frozen §6!) & [docs/UI_LAYOUT.md](../UI_LAYOUT.md): reflect on-demand builds, `queued` / `update available` badges, and selectable pending pins.
     - [docs/WORK_PLAN.md](../WORK_PLAN.md): record PR 1 in the post-MVP queue.
     - [docs/website/custom-images.html](../website/custom-images.html) & [docs/website/getting-started.html](../website/getting-started.html): update Git repo & build workflow copy so the public site accurately describes connecting `fastfarm-images` without building every recipe up front.
- **Exit Gate**: `cd web && npm run typecheck && npm run build`; `go test -race -count=1 ./...`; `bash scripts/check-discovery-drift.sh`.

---

## 5. Verification Gates

1. **Local verification before pushing `e2e/on-demand-builds`:**
   - `gofmt -l ./cmd ./internal ./test` (empty)
   - `go vet ./...`
   - `go test -race -count=1 ./...`
   - `cd web && npm run typecheck && npm run build`
   - `bash scripts/check-discovery-drift.sh`
2. **Heavy CI gate (`.github/workflows/e2e-heavy.yml` on `e2e/on-demand-builds`):**
   - All 7 jobs green (`go-checks`, `web-checks`, `dhcp-netns`, `qemu-pxe (x86_64-uefi)`, `qemu-pxe (x86_64-bios)`, `qemu-pxe (arm64-uefi)`, `ui-playwright`).
3. **Manual smoke check (optional post-merge on homelab):**
   - Connect `https://github.com/svyourmom/fastfarm-images` → confirm 0 builds start and all recipes appear `pending` within seconds → pin one node to `k8s-nvidia-x86_64` → confirm ONLY `k8s-nvidia-x86_64` builds → PXE-boot that node mid-build and confirm 30s iPXE wait screen transitions cleanly into boot once ready.

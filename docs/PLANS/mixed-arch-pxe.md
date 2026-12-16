# Plan: Mixed-Architecture PXE (Dual-Arch Discovery + `default` Bundles, Arch-Aware Boot Chain)

> **Status**: ✅ **Implemented** — Tracks 0–D merged to `main` (`6526b4c`…`92b34bf`) plus review fixes (`e16afdc`, `3fb2688`); CI green. **Pending**: the §4 end-to-end live verification gates (Legacy BIOS + `arm64` UEFI smoke checks) on real hardware/VMs.
> **Scope**: [docs/WORK_PLAN.md](../WORK_PLAN.md#priority-1-next-up--mixed-arch-pxe-x86_64--arm64-from-any-host) · [docs/DESIGN_SPEC.md §4 & §7](../DESIGN_SPEC.md#7-api-surface-mvp) · [docs/CUSTOM_IMAGES.md](../CUSTOM_IMAGES.md) · [docs/PLANS/custom-images-e2e.md](custom-images-e2e.md) (house plan pattern).

---

## 1. Goal

Serve **`x86_64`** and **`arm64`** nodes simultaneously from any FastFarm host (`x86_64` or `arm64`): one container, one TFTP root, one SQLite database. A booting client's architecture must be resolved early enough to serve the right Discovery OS kernel/initramfs and the right built-in starter OS — including for **unknown MACs** (before `POST /api/v1/checkin` ever reports hardware) and **64-bit x86 servers booting in Legacy BIOS mode**.

**Strategy**:
- CI prebuilds both-arch **Discovery OS** and **`default` starter OS** bundles and embeds them into the multi-arch runtime image with **content-hash layer caching** (no Git-SHA cache busting; local `docker build .` still works cleanly without pre-running CI scripts).
- `autoexec.ipxe` reports the client's 64-bit architecture via `?arch=${arch}`, using iPXE's `cpuid --ext 29` check so 64-bit x86 Legacy BIOS nodes (`undionly.kpxe`) resolve cleanly to `x86_64` while true 32-bit x86 / `arm32` / unsupported clients get a clean diagnostic error script.
- The built-in starter OS is registered as **two standard per-architecture rows** (`default-x86_64` and `default-arm64`), keeping `internal/core/selector.go`, `internal/store/`, and the `GET /assets/{image_id}/{file}` route completely free of special cases.

**Explicit non-goals for this slice**:
- **32-bit OS images (`i386` / `arm32`)**: FastFarm only builds and boots 64-bit **`x86_64`** and **`arm64`** OS images. True 32-bit-only x86 CPUs, `arm32` boards, and other architectures receive a clear diagnostic iPXE error script (`ScriptArchMissing`) rather than a wrong-arch kernel hang.
- **Cross-arch `Containerfile` builds on-node**: `buildah bud` remains native-arch per host unless the operator installs host QEMU `binfmt_misc`. Cross-arch custom images remain single-arch per [docs/CUSTOM_IMAGES.md](../CUSTOM_IMAGES.md) (operators publish/pull multi-arch `oci_ref` images or build per-arch recipes on matching hosts).
- **Embedded DHCP / ProxyDHCP daemon**: FastFarm ships Option 66/67/93 per-arch bootfile guidance (dnsmasq & ISC DHCP/Kea snippets in the UI and docs); an optional ProxyDHCP daemon stays in the v2+ roadmap.

### Key Design Decisions (Resolved)

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| **D1** | Bundle distribution & caching | **Embed both arches in the runtime image** at `/opt/fastfarm/bundles/{discovery,default}/<arch>/` (~115–125 MB/arch), **stamped by recipe input SHA-256** (never Git SHA) and ordered **before** `COPY --from=server /fastfarm` in `Dockerfile`. Track an empty `bundles/.keep` and keep Stage 3 inline `discovery` as fallback. | Self-contained, offline-capable, fastest first boot (~2 s copy). Input-hash stamping + layer ordering lets Docker reuse the ~235 MB layer across Go/UI commits (small `docker compose pull` diffs), CI `actions/cache` skips rebuilds when recipes don't change, and plain local `docker build .` continues to work without pre-running CI scripts. |
| **D2** | Built-in `default` DB model | **Two standard per-arch built-in rows**: `default-x86_64` (`arch: "x86_64"`, `kernel_args: "console=tty0 console=ttyS0,115200"`) and `default-arm64` (`arch: "arm64"`, `kernel_args: "console=tty0 console=ttyAMA0,115200"`), both `source = "builtin"`, `is_default = true`, `enabled = true`. | Zero `ArchAny` concept, **zero** changes to `internal/core/selector.go` or `internal/store/`, **zero** route widening for image assets, independent per-arch `kernel_args` (`ttyS0` vs `ttyAMA0`), independent custom defaults (e.g. `ubuntu-24.04` default for `x86_64` while `default-arm64` serves ARM), clear per-arch readiness in the Images table, and **clean rollback** to `:previous` with no manual SQL fixups. |
| **D3** | Asset URLs & routes | Keep `GET /assets/{image_id}/{file}` **unchanged**. Per-arch Discovery URLs use `/assets/discovery-x86_64/{vmlinuz,initrd.img}` and `/assets/discovery-arm64/{vmlinuz,initrd.img}` (backed by `/data/discovery/<arch>/`), keeping `/assets/discovery/{vmlinuz,initrd.img}` as a legacy host-arch alias. Defaults use standard `/assets/default-x86_64/*` and `/assets/default-arm64/*`. | Zero mux/route-pattern churn (`test/e2e/audit_routes_test.go` stays clean), existing single-segment traversal guard stays intact, and existing SPA asset routing is unaffected. |
| **D4** | Arch resolution & Legacy BIOS support | `autoexec.ipxe` promotes 64-bit Legacy BIOS clients before chaining: `set arch ${buildarch}` + `iseq ${buildarch} i386 && cpuid --ext 29 && set arch x86_64 \|\|` → `chain http://${next-server}:${fastfarm-port}/boot/${mac:hexraw}.ipxe?arch=${arch}`. Server `core.NormalizeArch` accepts **only** `{x86, x86_64, amd64}→x86_64` and `{aarch64, arm64}→arm64`. Anything else (`i386` on true 32-bit CPUs, `arm32`, unknown) → `ScriptArchMissing` + `EventError`. Empty `?arch=` → legacy host-arch Discovery fallback + warn log. Known nodes use `node.Arch` from hardware checkin. Discovery kernel args are arch-aware (`ttyS0,115200 earlyprintk=efi` for `x86_64`; `ttyAMA0,115200` for `arm64`). | Preserves Legacy BIOS support for 64-bit x86 servers (conforming to [GETTING_STARTED.md](../GETTING_STARTED.md) & [DESIGN_SPEC.md](../DESIGN_SPEC.md)) with **zero extra OS image types**, while rejecting true 32-bit/unsupported hardware loudly instead of hanging. |
| **D5** | Missing bundle or unsupported arch | Serve `pxe.ScriptArchMissing` (`#!ipxe`, diagnostic `echo` lines naming requested arch + available Discovery arches, `exit 1`) and publish `core.EventError` — never serve a wrong-arch kernel. | Silent wrong-arch hangs are undebuggable; a console message plus a visible Live Feed / PXE error entry is immediately actionable. |
| **D6** | TFTP bootloaders | Stage all three named bootloaders in `/data/bootloaders/`: `undionly.kpxe` (Legacy BIOS), `ipxe-x86_64.efi` (UEFI x86_64), and `ipxe-arm64.efi` (UEFI arm64), plus keep `ipxe.efi` as a host-arch (or `FF_IPXE_ARCH`) alias for existing single-arch Option-67 configs. | TFTP's `resolve()` already serves any file under its root (zero Go TFTP server changes). Existing deployments keep working bit-for-bit until operators adopt Option 93 per-arch rules. |
| **D7** | Single seeding ownership & migration | **`packaging/entrypoint.sh`** owns **only** `/data/bootloaders/` and `/data/discovery/` (per-arch subdirs + host-arch flat alias). **Go (`builder.EnsureDefaults`)** owns `/data/images/default-{x86_64,arm64}/` completely, seeding from `FF_BUNDLES_DIR` (`/opt/fastfarm/bundles`) via atomic swap + `.source-sha256` stamp, and falling back to host-arch `WithDefaultSource` (`buildah`) **only when zero prebuilt default bundles exist**. On startup, `cmd/fastfarm` idempotently migrates any legacy `id = "default"` SQLite row into `default-<legacy.Arch>` (preserving operator edits and re-pointing node pin/last-booted references) while leaving `/data/images/default/` intact on disk for clean `:previous` rollback. | Eliminates duplicated shell+Go seeding logic; preserves dev/local-build behavior; upgrades existing deployments seamlessly without leaving 3 built-in rows or breaking `:previous` downgrade. |

---

## 2. Concrete Defects & Gaps Addressed

| Priority | Area | Defect / Gap | Fix |
| :--- | :--- | :--- | :--- |
| **P0** | PXE (`autoexec.go` + `boot_handlers.go`) | Unknown-MAC boot serves one host-arch Discovery kernel with x86-only args (`ttyS0`, `earlyprintk=efi`) — booting an `arm64` node from an `x86_64` host (or vice versa) hangs silently with no checkin or error. | `?arch=${arch}` with `cpuid --ext 29` Legacy BIOS detection; `core.NormalizeArch`; per-arch Discovery asset paths (`/assets/discovery-<arch>/*`) and per-arch kernel args; `ScriptArchMissing` + `EventError` on unsupported/missing arch. |
| **P0** | Builder (`default_image.go`) + `cmd/fastfarm` | Built-in `default` is built on-node via `buildah` for host arch only — a mixed-arch cluster cannot produce foreign-arch `default` images on startup without QEMU. | CI prebuilds both-arch `default` bundles into `/opt/fastfarm/bundles/default/<arch>/`; `builder.EnsureDefaults` seeds `/data/images/default-{x86_64,arm64}/` atomically with `.source-sha256` caching and registers both standard rows (`default-x86_64`, `default-arm64`). |
| **P1** | Packaging (`entrypoint.sh`) | Only one UEFI `ipxe.efi` (host arch) and one flat Discovery OS are staged — mixed UEFI fleets cannot PXE both arches. | Stage `undionly.kpxe`, `ipxe-x86_64.efi`, `ipxe-arm64.efi`, and legacy `ipxe.efi` alias; stage `/data/discovery/{x86_64,arm64}/` from bundles (falling back to Stage 3 `/opt/fastfarm/discovery/` on local builds) plus legacy host-arch flat alias. |
| **P1** | CI (`.github/workflows/ci.yml`, `Dockerfile`) | Runtime image inlines only host-arch Discovery and ships no prebuilt `default` bundles; naive bundle copying would bust Docker layer cache on every commit. | Add `bundles` matrix job (`ubuntu-24.04` + `ubuntu-24.04-arm`, cached by recipe hashes) producing `bundles/{discovery,default}/<arch>/` with `.source-sha256`; copy `bundles/` before the Go binary layer; keep inline Stage 3 + `check-discovery-drift.sh` intact for local `docker build .`. |
| **P1** | Health DTO (`dto.go`, `health.go`, `types.ts`) | `PXEHealth` only reports one `bootloaders_uefi`, one `discovery_os`, and one `default_image` (checking only `/data/images/default`). | Add additive per-arch fields (`option_67_uefi_x86_64`, `option_67_uefi_arm64`, `bootloaders_uefi_x86_64`, `bootloaders_uefi_arm64`, `discovery_os_by_arch`, `default_image_by_arch`) and aggregate top-level readiness across per-arch dirs. |
| **P2** | UI (`PxePage.tsx`) + Docs | Router DHCP card shows a single UEFI bootfile with no Option 93 guidance; no mixed-arch setup guide exists. | Update `PxePage.tsx` with per-arch bootfile rows, per-arch bundle badges, and copyable dnsmasq + ISC DHCP snippets (matching Option 93 types `7` **and** `9` for x86_64 UEFI, `11` for arm64 UEFI); add `docs/MIXED_ARCH_PXE.md` and sync normative docs. |

---

## 3. Parallel Track Breakdown & File Ownership

**Track 0** lands first (serial contract freeze). **Tracks A–D** then have strictly disjoint file ownership and can run in parallel branches/worktrees.

### Track 0 — Contract Freeze *(Serial; merges before Tracks A–D fan out)*

Freezes the architecture normalization helper, the additive `PXEHealth` wire fields in Go and TypeScript, and the `bundles/` gitignore placeholder so Tracks A, B, C, and D compile cleanly without touching shared files.

- **Owned paths**:
  - `internal/core/types.go`, `internal/core/arch_test.go` *(new)*
  - `internal/core/dto.go`
  - `web/src/api/types.ts`
  - `.gitignore`, `bundles/.keep` *(new)*
- **Deliverables**:
  1. `internal/core/types.go`:
     - Export `ArchX86_64 = "x86_64"`, `ArchARM64 = "arm64"`, `SupportedArches = []string{ArchX86_64, ArchARM64}`.
     - Export `NormalizeArch(s string) (string, bool)`: trimmed, case-insensitive mapping `{x86, x86_64, amd64} → ("x86_64", true)`, `{arm64, aarch64} → ("arm64", true)`; all other inputs (`""`, `"i386"`, `"arm32"`, `"armv7l"`, etc.) → `("", false)`.
     - Unit tests in `internal/core/arch_test.go`.
  2. `internal/core/dto.go`: extend `PXEHealth` with 6 additive `omitempty` fields (keeping all existing fields untouched):
     ```go
     Option67UEFIX86_64    string                    `json:"option_67_uefi_x86_64,omitempty"`
     Option67UEFIARM64     string                    `json:"option_67_uefi_arm64,omitempty"`
     BootloadersUEFIX86_64 string                    `json:"bootloaders_uefi_x86_64,omitempty"`
     BootloadersUEFIARM64  string                    `json:"bootloaders_uefi_arm64,omitempty"`
     DiscoveryOSByArch     map[string]AssetReadiness `json:"discovery_os_by_arch,omitempty"`
     DefaultImageByArch    map[string]AssetReadiness `json:"default_image_by_arch,omitempty"`
     ```
  3. `web/src/api/types.ts`: mirror the exact 6 optional fields onto `PXEHealth`.
  4. `.gitignore` + `bundles/.keep`: ignore `bundles/*` with `!bundles/.keep` so CI bundle artifacts are never accidentally committed while `COPY bundles/ /opt/fastfarm/bundles/` always succeeds on clean checkouts.
- **Exit Gate**: `gofmt -l .`, `go vet ./...`, `go test -race ./internal/core/...`, `cd web && npm run typecheck`.

---

### Track A — Arch-Aware Boot Chain *(Go PXE + HTTP Boot/Asset Handlers)*

- **Owned paths**:
  - `internal/pxe/autoexec.go`, `internal/pxe/autoexec_test.go`
  - `internal/pxe/ipxe.go`, `internal/pxe/ipxe_test.go`
  - `internal/api/boot_handlers.go`, `internal/api/boot_test.go`, `internal/api/assets_test.go`
- **Deliverables**:
  1. `internal/pxe/autoexec.go`: update `RenderAutoexec(httpPort)` to detect 64-bit CPUs under Legacy BIOS and append `?arch=${arch}`:
     ```ipxe
     set fastfarm-port <port>
     dhcp
     isset ${next-server} || exit 1
     set arch ${buildarch}
     iseq ${buildarch} i386 && cpuid --ext 29 && set arch x86_64 ||
     chain http://${next-server}:${fastfarm-port}/boot/${mac:hexraw}.ipxe?arch=${arch}
     ```
     Update comments and `autoexec_test.go`.
  2. `internal/pxe/ipxe.go`: add `ScriptArchMissing ScriptKind = "arch_missing"` and `RenderArchMissing(requestedArch string, availableArches []string) string` (outputs `#!ipxe`, clear `echo` diagnostics naming the requested arch, supported arches `x86_64`/`arm64`, and currently staged Discovery arches, followed by `exit 1`). Keep existing `RenderScript` signature compatible (or add `RenderArchMissing` directly called by `boot_handlers.go` so zero external callers break). Add unit tests in `ipxe_test.go`.
  3. `internal/api/boot_handlers.go`:
     - Add `discoveryKernelArgs(arch, baseURL)`:
       - `x86_64` → `"console=tty0 console=ttyS0,115200 earlyprintk=efi FF_SERVER=" + baseURL`
       - `arm64` → `"console=tty0 console=ttyAMA0,115200 FF_SERVER=" + baseURL`
     - Add `resolveDiscovery(requestedArch string)`:
       - Empty `requestedArch` → warn log (when non-empty host fallback is needed) and return legacy flat `/assets/discovery/{vmlinuz,initrd.img}` with host-arch kernel args (preserves legacy `autoexec.ipxe` and existing E2E tests).
       - Unsupported `requestedArch` (`!core.NormalizeArch`) → return `missing` so caller serves `ScriptArchMissing` + publishes `core.EventError`.
       - Supported `arch` (`x86_64` or `arm64`):
         1. If `<discoveryDir>/<arch>/{vmlinuz,initrd.img}` both exist → serve `/assets/discovery-<arch>/{vmlinuz,initrd.img}` + `discoveryKernelArgs(arch, base)`.
         2. Else if `arch == hostArch()` AND legacy flat `<discoveryDir>/{vmlinuz,initrd.img}` both exist → serve `/assets/discovery/{vmlinuz,initrd.img}` + `discoveryKernelArgs(arch, base)` (keeps local `docker build .` & E2E harness working).
         3. Else → serve `ScriptArchMissing` (listing whichever arches *are* present on disk) + publish `core.EventError`.
     - Unknown MAC in `handleIPXEScript`: resolve Discovery using `r.URL.Query().Get("arch")`.
     - Known node with no eligible image (falling back to Discovery): resolve Discovery using `node.Arch` (ignoring `?arch=`).
     - Known node with a selected image: unchanged — `sel.ID` is already arch-specific (`default-x86_64`, `default-arm64`, or any custom image), so `/assets/<sel.ID>/{vmlinuz,initrd.img,rootfs.squashfs}` works with zero special cases.
     - `handleAsset`: keep the existing `GET /assets/{image_id}/{file}` route unchanged; map `imageID == "discovery-x86_64"` → `<discoveryDir>/x86_64/<file>`, `imageID == "discovery-arm64"` → `<discoveryDir>/arm64/<file>`, and keep `imageID == "discovery"` → `<discoveryDir>/<file>` (traversal guard remains `<discoveryDir>/` prefix check).
  4. Tests in `boot_test.go` and `assets_test.go`: cover `?arch=x86_64`, `?arch=arm64`, `?arch=aarch64`, `?arch=i386` (rejected), `?arch=arm32` (rejected), empty `?arch=` (fallback), missing arm64 bundle → `ScriptArchMissing` + `EventError`, known node ignoring `?arch=`, per-arch Discovery kernel args, and `/assets/discovery-{x86_64,arm64}/{vmlinuz,initrd.img}` + traversal rejection.
- **Exit Gate**: `gofmt -l .`, `go vet ./...`, `go test -race ./internal/pxe/... ./internal/api/... ./test/e2e/...`.

---

### Track B — Bootloader/Discovery Staging, Dual-Arch Default Seeding, Migration & Health

- **Owned paths**:
  - `packaging/entrypoint.sh`
  - `internal/pxe/health.go`, `internal/pxe/health_test.go`
  - `internal/builder/pipeline.go`, `internal/builder/default_image.go`, `internal/builder/default_image_test.go`
  - `cmd/fastfarm/config.go`, `cmd/fastfarm/main.go`, `cmd/fastfarm/fastfarm_test.go`
- **Deliverables**:
  1. `packaging/entrypoint.sh` *(POSIX sh only; single owner of `/data/bootloaders/` and `/data/discovery/` — NEVER copies `/data/images/default-*`)*:
     - Always stage all three named bootloaders into `$FF_DATA_DIR/bootloaders/`:
       - `undionly.kpxe`
       - `ipxe-x86_64.efi` (from `x86_64-efi/ipxe.efi`)
       - `ipxe-arm64.efi` (from `arm64-efi/ipxe.efi`)
       - Legacy alias `ipxe.efi` (from `select_uefi_bootloader`, honoring `FF_IPXE_ARCH` or `uname -m`).
     - Stage Discovery OS:
       - For each arch in `x86_64 arm64`: if `$FF_BUNDLES_DIR/discovery/$arch/{vmlinuz,initrd.img}` exists (default `FF_BUNDLES_DIR=$FF_SRC_DIR/bundles`), stage to `$FF_DATA_DIR/discovery/$arch/{vmlinuz,initrd.img}` using `stage_file` (`cmp -s` avoids unnecessary copies).
       - Stage legacy flat host-arch alias `$FF_DATA_DIR/discovery/{vmlinuz,initrd.img}` from the host-arch bundle if present, else fall back to Stage 3 `$FF_SRC_DIR/discovery/{vmlinuz,initrd.img}` (keeping local `docker build .` working cleanly!).
       - Fail fast if neither a bundle nor Stage 3 Discovery OS exists for at least one arch.
  2. `internal/builder/pipeline.go` & `internal/builder/default_image.go`:
     - Add `WithBundlesDir(dir string) Option` to `Builder`.
     - Add `DefaultImageIDForArch(arch string) string` → `"default-" + arch` (`default-x86_64`, `default-arm64`) and `defaultKernelArgsForArch(arch string)` (`x86_64` → `"console=tty0 console=ttyS0,115200"`, `arm64` → `"console=tty0 console=ttyAMA0,115200"`).
     - Add `EnsureDefaults(ctx context.Context) ([]*core.Image, error)` *(keeping existing `EnsureDefault(ctx)` intact for interface/test compatibility)*:
       - If `b.bundlesDir` contains one or more valid `default/<arch>/{vmlinuz,initrd.img,rootfs.squashfs}` directories (`arch` in `core.SupportedArches`):
         - For each present arch, read the bundle's `.source-sha256` stamp (or compute SHA-256 over the 3 bundle files if absent).
         - Fast path: if `<dataDir>/default-<arch>/` passes `validateArtifacts` and `.source-sha256` matches → return ready `*core.Image` with zero copy.
         - Otherwise copy into staging dir, write `.source-sha256`, `validateArtifacts`, `swapIntoPlace` into `<dataDir>/default-<arch>/`, emit `EventBuild`, and return `*core.Image` (`ID: "default-"+arch`, `Name: "default-"+arch`, `Arch: arch`, `KernelArgs: defaultKernelArgsForArch(arch)`, `IsDefault: true`, `Enabled: true`, `Source: core.SourceBuiltin`).
       - If **zero** prebuilt default bundles exist under `b.bundlesDir`: fall back cleanly to building the host-arch default (`default-<hostArch>`) from `b.defaultSource` via the existing `buildah`/`skopeo` pipeline (or return `ErrNoDefaultSource` if `defaultSource == ""`).
     - Full unit tests in `default_image_test.go` covering: both-arch seeding, idempotent fast path (zero recopy), stamp change re-seeding, single-arch bundle, empty bundles dir falling back to `WithDefaultSource`, and concurrent calls.
  3. `cmd/fastfarm/config.go` & `cmd/fastfarm/main.go`:
     - Add `BundlesDir` (`FF_BUNDLES_DIR`, default `"/opt/fastfarm/bundles"` when present on disk, else `""`) to `Config`.
     - Pass `builder.WithBundlesDir(cfg.BundlesDir)` to `builder.New` and `ImageDir: cfg.ImageDir` to `pxe.NewHealthProvider`.
     - Startup goroutine calls `imgBuilder.EnsureDefaults(ctx)`, registers each returned built-in image idempotently via `registerDefaultImage(ctx, st, img)`, and runs `migrateLegacyDefaultImage(ctx, st)`:
       - If a legacy `id = "default"` row with `source == core.SourceBuiltin` exists and `default-<legacy.Arch>` is now registered:
         - Copy operator-editable fields (`is_default`, `enabled`, `priority`, `kernel_args`, `tags`) from legacy `default` onto `default-<legacy.Arch>` if newly created.
         - Re-point any node whose `PinnedImageID == "default"` or `LastBootedImageID == "default"` to `default-<legacy.Arch>`.
         - Delete legacy row `id = "default"` from SQLite (leaving `/data/images/default/` untouched on disk so `:previous` rollback stays instant).
     - **Keep `renderBanner(...)` unchanged** so `TestBannerMatchesGettingStartedDoc` stays green.
     - Add migration + multi-arch default registration tests in `fastfarm_test.go`.
  4. `internal/pxe/health.go` & `internal/pxe/health_test.go`:
     - Add `BootloaderUEFIX86_64Name = "ipxe-x86_64.efi"`, `BootloaderUEFIARM64Name = "ipxe-arm64.efi"`.
     - Add optional `ImageDir string` to `HealthConfig` (default `/data/images`).
     - Populate `Option67UEFIX86_64`, `Option67UEFIARM64`, `BootloadersUEFIX86_64`, `BootloadersUEFIARM64`, `DiscoveryOSByArch` (`x86_64`, `arm64` checking `<DiscoveryDir>/<arch>` with host-arch flat fallback), and `DefaultImageByArch` (`x86_64`, `arm64` checking `<ImageDir>/default-<arch>` with legacy `DefaultImageDir` fallback).
     - Keep aggregate `DiscoveryOS` / `DefaultImage` accurate across per-arch dirs (ready if at least one arch is ready, preparing if any dir is mid-flight, missing if none).
- **Exit Gate**: `sh -n packaging/entrypoint.sh`, `gofmt -l .`, `go vet ./...`, `go test -race ./internal/pxe/... ./internal/builder/... ./cmd/... ./test/e2e/...`.

---

### Track C — CI Dual-Arch Bundle Pipeline & Hash-Cached `Dockerfile`

- **Owned paths**:
  - `packaging/build-discovery.sh` *(new)*
  - `packaging/build-default.sh` *(new)*
  - `Dockerfile`
  - `.github/workflows/ci.yml`
- **Deliverables**:
  1. `packaging/build-discovery.sh <arch> <out-dir>`:
     - Builds Discovery OS directly from the **frozen** `discovery/Dockerfile.discovery` (single source of truth; never edits the frozen file) for `--platform linux/amd64` (`x86_64`) or `--platform linux/arm64` (`arm64`), extracts `/vmlinuz` + `/initrd.img`, verifies non-empty + `< 40 MB` initrd gate, and writes `.source-sha256` computed purely from `discovery/Dockerfile.discovery` and `discovery/{init,scan.sh,fastfarm-ready.sh,default.script}`.
     - Note: extract kernel from `linux-lts` in the same container/layer as `discovery/Dockerfile.discovery` (or a small build wrapper target) so the kernel and initramfs modules always match exact version.
  2. `packaging/build-default.sh <arch> <out-dir>`:
     - Builds `packaging/default-image/Containerfile` natively on the runner via `docker build --platform linux/<oci-arch>` + `docker create`/`docker export` + `mksquashfs -comp zstd -noappend` (excluding `/boot`, `/tmp`, `/var/cache/apk`, matching `internal/builder/pack.go` verbatim — no privileged nested `buildah` needed in CI!).
     - Extracts `/boot/vmlinuz*` → `vmlinuz` and `/boot/initramfs*`/`initrd*` → `initrd.img`, verifies all 3 artifacts exist and are non-empty, and writes `.source-sha256` with `file:<sha256(packaging/default-image/Containerfile)>` (exact same stamp format as `internal/builder/default_image.go`).
     - **No Git SHA or timestamp metadata** inside `<out-dir>` (normalize timestamps if practical or keep outputs deterministic per cache key so Docker layer caching stays warm).
  3. `Dockerfile` (Stage 4 `runtime`):
     - **Keep** Stage 3 `discovery` (inline frozen recipe) untouched so `packaging/check-discovery-drift.sh` stays green AND plain local `docker build .` works without pre-running bundle scripts.
     - Reorder Stage 4 `COPY`s for optimal Docker layer reuse:
       1. `apk add` + `containers.conf`
       2. `COPY packaging/bootloaders/ /opt/fastfarm/bootloaders/` + `sha256sum -c SHA256SUMS`
       3. `COPY --from=discovery /vmlinuz /opt/fastfarm/discovery/vmlinuz` + `initrd.img`
       4. `COPY bundles/ /opt/fastfarm/bundles/` *(reused across every Go/UI commit because `bundles/` only changes when recipes change!)*
       5. `COPY packaging/default-image/Containerfile /opt/fastfarm/default-image/Containerfile`
       6. `COPY --from=server /fastfarm /opt/fastfarm/fastfarm` + `COPY packaging/entrypoint.sh /opt/fastfarm/entrypoint.sh` *(last — changes most often)*
  4. `.github/workflows/ci.yml`:
     - Add `bundles` job (`needs: go-test`) with a 2-row native matrix:
       - `{ arch: x86_64, runner: ubuntu-24.04 }`
       - `{ arch: arm64, runner: ubuntu-24.04-arm }`
     - Wrap `bundles/{discovery,default}/<arch>` in `actions/cache@v4` keyed by `bundles-v1-<arch>-${{ hashFiles('discovery/**', 'packaging/default-image/**', 'packaging/build-discovery.sh', 'packaging/build-default.sh') }}`: on cache hit, skip building and upload the cached directory as a workflow artifact in seconds!
     - `container` job (`needs: [go-test, bundles]`) downloads both arch artifacts into `bundles/`, runs `sh packaging/check-discovery-drift.sh`, and runs `docker/build-push-action@v6` (PR validation `linux/amd64` no-push; `main` push multi-arch `linux/amd64,linux/arm64` to GHCR).
- **Exit Gate**: `sh -n packaging/build-discovery.sh packaging/build-default.sh`, `sh packaging/check-discovery-drift.sh`, YAML syntax valid on `.github/workflows/ci.yml`, and verify `docker build .` succeeds both with empty `bundles/` (`.keep` only) and with populated `bundles/`.

---

### Track D — Web UI (`PxePage`) & Normative Documentation

- **Owned paths**:
  - `web/src/pages/PxePage.tsx`, `web/src/api/mocks.ts`
  - `docs/MIXED_ARCH_PXE.md` *(new)*
  - `docs/DESIGN_SPEC.md`, `docs/GETTING_STARTED.md`, `docs/UI_LAYOUT.md`, `docs/WORK_PLAN.md`
- **Deliverables**:
  1. `web/src/pages/PxePage.tsx` (+ matching mock values in `web/src/api/mocks.ts`):
     - **Router DHCP Settings** card:
       - Keep Option 66 copy row.
       - Show all 3 Option 67 bootfile rows:
         - `UEFI x86_64` (`Option 93 = 7 or 9`): `health.option_67_uefi_x86_64 ?? 'ipxe-x86_64.efi'`
         - `UEFI arm64` (`Option 93 = 11`): `health.option_67_uefi_arm64 ?? 'ipxe-arm64.efi'`
         - `Legacy BIOS x86_64` (`Option 93 = 0`): `health.option_67_bios` (`undionly.kpxe`)
         - Brief note that `ipxe.efi` stays staged as a host-arch alias for single-arch routers.
       - Add a collapsible/tabbed **Mixed-Arch DHCP Snippets** block with Copy buttons for:
         - **dnsmasq** (matching **both** client-arch `7` and `9` → `ipxe-x86_64.efi`, `11` → `ipxe-arm64.efi`, default → `undionly.kpxe`, using live `health.ip_address`).
         - **ISC DHCP (`dhcpd.conf`)** (matching Option 93 `00:07` / `00:09` → `ipxe-x86_64.efi`, `00:0b` → `ipxe-arm64.efi`, else `undionly.kpxe`).
     - **Bootloaders & Built-in Images** card:
       - Show readiness for `undionly.kpxe (BIOS)`, `ipxe-x86_64.efi (UEFI x86_64)`, and `ipxe-arm64.efi (UEFI arm64)`.
       - Show per-arch readiness pills (`x86_64` and `arm64`) for **Discovery OS** (`discovery_os_by_arch`) and **Default Starter Image** (`default_image_by_arch`), falling back gracefully to top-level `discovery_os` / `default_image` if the maps are absent.
  2. `docs/MIXED_ARCH_PXE.md` *(new user guide)*:
     - Explains how mixed `x86_64` + `arm64` PXE works from a single FastFarm host (UEFI `x86_64`, UEFI `arm64`, and Legacy BIOS 64-bit `x86_64` via `cpuid`).
     - Full router DHCP Option 93 setup examples (dnsmasq, ISC DHCP, Kea, plus guidance for pfSense/OPNsense and UniFi).
     - Explains unsupported architecture handling (`i386` 32-bit-only / `arm32` → `ScriptArchMissing`).
     - Links to [docs/CUSTOM_IMAGES.md](../CUSTOM_IMAGES.md) with a clear note on `Containerfile` (host-arch native) vs `oci_ref` (cross-arch pull on any host).
  3. Normative doc updates (`CONTRIBUTING.md` Rule 1):
     - `docs/DESIGN_SPEC.md`: update §4 (Default Starter Image → `default-x86_64` & `default-arm64`), §7 (`/assets/discovery-<arch>/*`, `?arch=${arch}`, `PXEHealth` per-arch fields).
     - `docs/GETTING_STARTED.md`: add brief mixed-arch note and link to `docs/MIXED_ARCH_PXE.md`. **DO NOT modify the startup banner block** (`TestBannerMatchesGettingStartedDoc` asserts an exact match against `renderBanner`).
     - `docs/UI_LAYOUT.md`: update §4.4 PXE Boot Server layout for per-arch bootfiles/bundles and DHCP snippets.
     - `docs/WORK_PLAN.md`: link `docs/PLANS/mixed-arch-pxe.md` under Priority 1 (leave the two remaining Smoke Gate checkboxes unchecked until live hardware testing passes).
- **Exit Gate**: `cd web && npm run typecheck && npm run build`, `go test -race ./cmd/fastfarm -run TestBannerMatchesGettingStartedDoc`.

---

## 4. End-to-End Live Verification Gate (Post-Merge)

Run after CI builds and pushes the dual-arch runtime image to GHCR:

1. **Upgrade & Migration Check (Existing `x86_64` Host)**:
   - Pull the new image on `<fastfarm-host>` (`docker compose pull && docker compose up -d`).
   - Verify startup logs show both `default-x86_64` and `default-arm64` seeded in seconds from `/opt/fastfarm/bundles/` (zero `buildah` run), and legacy `default` migrated cleanly without leaving 3 built-in rows.
   - Open `/pxe` → confirm `undionly.kpxe`, `ipxe-x86_64.efi`, `ipxe-arm64.efi`, Discovery OS (`x86_64` + `arm64`), and Default Starter Image (`x86_64` + `arm64`) are all green (`Ready`).
   - Open `/images` → confirm `default-x86_64` and `default-arm64` both show `Built-in`, `Default`, `Ready`.
2. **`x86_64` UEFI Regression Gate**:
   - Point DHCP Option 93 (`7`/`9`) → `ipxe-x86_64.efi` (and confirm legacy `ipxe.efi` alias still works).
   - Boot an `x86_64` UEFI VM/node → verify `autoexec.ipxe` chains `?arch=x86_64` → Discovery OS (`/assets/discovery-x86_64/*`) → `checkin` → `default-x86_64` → **Online** + SSH login.
3. **`x86_64` Legacy BIOS Gate** *(checks off `WORK_PLAN.md` Smoke Gate item 3)*:
   - Boot a 64-bit `x86_64` VM/node in Legacy BIOS mode (`undionly.kpxe`) → confirm `cpuid --ext 29` promotes `i386` → `?arch=x86_64` → Discovery OS → `checkin` → `default-x86_64` → **Online** + SSH login.
4. **`arm64` UEFI Cross-Arch Gate** *(checks off `WORK_PLAN.md` Smoke Gate item 4)*:
   - On an `x86_64` FastFarm host (or vice versa), point DHCP Option 93 (`11`) → `ipxe-arm64.efi`.
   - Boot an `arm64` UEFI machine/VM → confirm `autoexec.ipxe` chains `?arch=arm64` → `/assets/discovery-arm64/*` (with `console=ttyAMA0,115200`) → `checkin` (`arch=arm64`) → `default-arm64` → **Online** + SSH login.
5. **Unsupported / Missing Arch Failure Path**:
   - Request `GET http://<host-ip>:<port>/boot/aa:bb:cc:dd:ee:ff.ipxe?arch=i386` and `?arch=arm32` → verify response is `ScriptArchMissing` (`#!ipxe`, diagnostic `echo`, `exit 1`) and an `error` event appears in the Live Feed.
   - Start a throwaway container with an empty `FF_BUNDLES_DIR` (or arm64 discovery removed) and request `?arch=arm64` → verify `ScriptArchMissing` + `error` event (never serves an `x86_64` kernel).
6. **Cache Reuse & Rollback Check**:
   - Push a trivial Go/UI commit and confirm CI `bundles` job hits cache and `docker compose pull` reuses the cached bundle layer.
   - Roll back temporarily to the `:previous` image tag → confirm existing `x86_64` nodes still select `default-x86_64` and boot cleanly with **zero manual SQL intervention**.

---

## 5. Risks & Mitigations

| Risk | Mitigation |
| :--- | :--- |
| `ubuntu-24.04-arm` GitHub runner temporarily unavailable | `build-discovery.sh` / `build-default.sh` accept `--platform` so CI can fall back to `ubuntu-24.04` + `docker/setup-qemu-action@v3` without changing scripts. |
| Docker layer cache misses on Go/UI commits causing ~250 MB re-downloads | `bundles/` contains **zero** Git-SHA metadata (stamped only by recipe SHA-256), `actions/cache` restores identical bundle outputs on non-recipe commits, and `COPY bundles/` sits *before* `COPY --from=server /fastfarm`. |
| Local `docker build .` fails when `bundles/` hasn't been populated | Tracked `bundles/.keep` keeps `COPY bundles/` valid; Stage 3 inline `discovery` stays in `Dockerfile`; `entrypoint.sh` and `builder.EnsureDefaults` gracefully fall back to Stage 3 Discovery + `WithDefaultSource` (`buildah`) when bundles are absent. |
| Legacy `default` SQLite row collides with `default-x86_64` on upgrade | Startup migration in `cmd/fastfarm` preserves operator edits, re-points node pins/last-booted IDs to `default-<legacy.Arch>`, deletes the legacy `default` row, and leaves `/data/images/default/` on disk for clean `:previous` rollback. |
| Existing single-arch DHCP routers only configured with `ipxe.efi` | `ipxe.efi` host-arch alias is preserved alongside `ipxe-x86_64.efi` and `ipxe-arm64.efi` (D6); zero disruption to existing deployments. |
| Operators try building a foreign-arch `Containerfile` on-node | Explicitly documented in `docs/MIXED_ARCH_PXE.md` and `docs/CUSTOM_IMAGES.md`: `Containerfile` builds are host-arch native unless host `binfmt_misc` is configured; cross-arch custom images should use multi-arch `oci_ref` images. |

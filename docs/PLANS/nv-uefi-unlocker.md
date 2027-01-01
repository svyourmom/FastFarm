# Plan: Diskless NVIDIA UEFI Unlocker (`nv-uefi-unlocker`) & `k8s-nvdriver` Integration

> **Status**: 🚧 **Implemented in FastFarm** (`e2e/nv-uefi-unlocker` branch: Tracks 0–E complete; Track F companion PR in `svyourmom/fastfarm-images` and bare-metal silicon verification open).
> **Scope**: [docs/DESIGN_SPEC.md §4 & §7](../DESIGN_SPEC.md) · [docs/CUSTOM_IMAGES.md](../CUSTOM_IMAGES.md) · [docs/KUBERNETES.md](../KUBERNETES.md) · [docs/UI_LAYOUT.md §4.3–§4.4](../UI_LAYOUT.md) · [physicsdolphin/nv-uefi-unlocker](https://github.com/physicsdolphin/nv-uefi-unlocker) · [svyourmom/fastfarm-images (`x86_64/k8s-nvdriver`)](https://github.com/svyourmom/fastfarm-images/tree/main/x86_64/k8s-nvdriver).

---

## 1. Goal

Add opt-in, zero-disk **UEFI pre-driver NVIDIA GPU unlocking** (`physicsdolphin/nv-uefi-unlocker`) to FastFarm's iPXE boot chain so bare-metal `x86_64` UEFI nodes — especially Kubernetes GPU nodes booting `k8s-nvdriver-x86_64` (`nvidia_rs.ko` + GSP-RM firmware) — unlock their NVIDIA GeForce GPUs automatically on every cold boot or reboot:

1. **Zero USB sticks & zero local disk writes**: iPXE loads `BOOTX64.EFI`, a generated `\tx.ini`, and only the `.bin` firmware/payload assets matching the node's discovered GPU family(ies) into RAM via `imgfetch`, executes `BOOTX64.EFI` with `exit_fw = true` + `no_log = true`, reclaims the NIC when `BOOTX64.EFI` returns `EFI_SUCCESS`, frees the assets with `imgfree`, and immediately boots Linux (`k8s-nvdriver-x86_64` or any other assigned `x86_64` image).
2. **Bundled toolchain, zero proprietary blobs in git/GHCR**: FastFarm's `Dockerfile` compiles `nv-uefi-unlocker`'s `assets` CLI (native `amd64`/`arm64` musl) and `BOOTX64.EFI` (`x86_64-unknown-uefi`, `--features tx`) from a pinned upstream ref. Proprietary NVIDIA firmware inputs are **never** committed or baked into the container image; instead, FastFarm downloads, SHA-256-verifies, and extracts them on-demand into `/data/unlocker/` (also supporting offline drop-in).
3. **Global opt-in + per-node flexibility**: Disabled by default (`mode = "off"`). Operators choose `off` | `tagged` (`#nv-unlock` manual tag) | `all` (every eligible UEFI `x86_64` node with an in-scope GPU), with `#no-nv-unlock` as an unconditional per-node deny tag. Clean UI controls cover safe universal knobs (`countdown_sec`, `reconnect`, `quadro`), paired with a syntax-validated optional **Extra `tx.ini` lines** field (global + per-node override) so community testers can exercise ReBAR (`rebar = auto`), Turing core recovery (`tpc_unlock = all-off`, `gpc_unlock = all-off`), `msix`, or `select_bdf` without waiting on new FastFarm UI widgets.
4. **End-to-end `k8s-nvdriver` verification, Inventory verdict badge & Kubernetes scheduling**: `x86_64/k8s-nvdriver` prevents Linux PCIe D3cold relock via udev, runs pinned read-only `diag-unlock.py` when `FF_NV_UNLOCK=1` is passed on `/proc/cmdline`, ships per-GPU `UNLOCKED`/`LOCKED` verdicts to FastFarm's unified `/logs`, reports the live per-boot verdict (`unlocked` | `locked` | `partial` | `error` + detail) via `fastfarm-ready` heartbeats so **Node Inventory** displays an **Unlock Verdict** badge directly in the Node Inspector (cleared on reboot/offline since unlock state is volatile), and exposes `fastfarm.dev/nv-unlocked=true` as a k3s node label so workloads can target verified-unlocked GPUs via `nodeSelector`.

### Explicit Non-Goals for v1

- **Legacy BIOS (`undionly.kpxe`) or `arm64` unlocking**: `nv-uefi-unlocker` is `x86_64` UEFI only (`BOOTX64.EFI`). FastFarm guards the iPXE preamble with `iseq ${platform} efi || goto ff_boot` and only injects it for `node.Arch == "x86_64"`, so Legacy BIOS and `arm64` nodes boot unaffected.
- **Secure Boot signing / shim / `.sbat` automation**: FastFarm's vendored `ipxe-x86_64.efi` is already unsigned; Secure Boot-enabled fleets remain out of scope for v1.
- **Distributing NVIDIA firmware blobs in git or GHCR**: Strictly prohibited (upstream Constitution §6 and NVIDIA licensing). All NVIDIA-derived `.bin` assets are generated on-demand into `/data/unlocker/` on the operator's host from SHA-256-pinned public URLs, or supplied offline by the operator.
- **Unsupported NVIDIA architectures**: Pascal and older, GA100 (`0x20b0`/`0x20c2`/`0x20f1`), Hopper (`0x23xx`), and Blackwell RTX 50 (`0x2bxx+`) are outside `nv-uefi-unlocker`'s scope and are skipped cleanly with zero GPU writes.
- **Edits to frozen `001_init.sql` or `docs/DESIGN_SPEC.md §6`**: All schema changes live in a new additive migration (`009_nv_unlocker.sql`), keeping `test/e2e/audit_ddl_test.go` green.

---

## 2. Key Design Decisions (Resolved)

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| **D1** | Delivery mechanism (zero-disk PXE) | **iPXE virtual `EFI_SIMPLE_FILE_SYSTEM_PROTOCOL` (`efi_file.c`) + `chain` (no `--replace`) + `exit_fw = true` + `no_log = true` + `imgfree`**. | Verified against upstream `ipxe/ipxe` (`src/interface/efi/efi_file.c`, `src/image/efi_image.c`, `src/hci/commands/image_cmd.c`) and `nv-uefi-unlocker` (`loader/src/{main,chainload,config,tx,logging}.rs`). `BOOTX64.EFI` reads `\tx.ini` and `\<asset>_<family>.bin` directly from iPXE's RAM images, skips writing `\loader.log`, skips ESP chainloading, returns `EFI_SUCCESS`, lets iPXE reclaim SNP (`efi_snp_claim()`), and hands control to the next line of the iPXE script (`imgfree` → Linux boot). |
| **D2** | Unlocker binary & firmware staging | **Compile `assets` (native host musl, `amd64`/`arm64`) + `BOOTX64.EFI` (`x86_64-unknown-uefi --features tx`) from a pinned ref in `Dockerfile` Stage `unlocker-builder`**. Stage NVIDIA firmware `.bin` assets on-demand into `/data/unlocker/` via an in-process Go manager (`internal/unlocker`), verifying every input & output SHA-256; also detect offline pre-staged files in `/data/unlocker/assets/`. | Guarantees `BOOTX64.EFI` and `assets` are version-locked, works natively on both `amd64` and `arm64` Alpine/musl FastFarm containers (upstream's prebuilt `assets-x86_64-linux` requires glibc ≥ 2.34 on x86_64), and keeps proprietary NVIDIA blobs completely out of git and GHCR. |
| **D3** | Opt-in & scoping model | **Global master switch (`off` \| `tagged` \| `all`, default `off`)** stored in SQLite `settings`, paired with manual node tags **`#nv-unlock`** (opt-in when `mode == "tagged"`) and **`#no-nv-unlock`** (always skip, even when `mode == "all"`). No `image.yaml` schema changes. | Matches FastFarm's non-destructive `#rtc-sync` opt-in model (`docs/DESIGN_SPEC.md §9.8`). Allows testing on one node before rolling out to a cluster, without coupling image definitions to hardware unlock policy. |
| **D4** | Per-node GPU family selection | Pure PCI Device ID matcher in `internal/unlocker` over `HardwareReport.PCIDevices` (vendor `0x10de`, class `0x03xx`), mirroring `loader/src/main.rs::asset_family()` verbatim (`tu10x`, `tu11x`, `ga102`, `ad102`). | A node only downloads assets for the GPU family(ies) physically installed (~29 MB Turing / ~85 MB Ampere or Ada — < 1 s over 1 GbE HTTP). Mixed-generation rigs get the deduplicated union (e.g., shared `scrubber_ad10x.bin`); non-GPU or out-of-scope GPU nodes skip the unlocker cleanly. |
| **D5** | `tx.ini` configuration surface | Safe structured global knobs (`countdown_sec`, `reconnect`, `quadro`, `fail_policy`) + **optional `extra_tx_ini` text** (global default + per-node override on `nodes.unlocker_tx_ini`, migration `009`), validated by Go before saving and merged cleanly at render time (`GET /boot/{mac}/unlocker.ini`). Always enforces `exit_fw = true` and `no_log = true`; refuses `output = quiet` (which upstream rejects when `no_log = true`) and reserved keys. | Keeps the UI clean for 95% of users while letting open-source testers immediately try any upstream `tx.ini` feature (`rebar = auto`, `rebar_realloc = best-effort`, `tpc_unlock = all-off`, `gpc_unlock = all-off`, `msix = true`, `select_bdf = ...`) per node without FastFarm UI churn. |
| **D6** | NIC / early-reconnect & fail-safe posture | Always stage a 1-byte `tx-no-early-reconnect.txt` alongside `tx.ini` (bench marker skipping `reconnect_block_devices("EARLY")`, no `tx.ini` conflict). Default `fail_policy = "continue"` (`|| goto ff_unlock_fail` → `imgfree` → normal Linux boot); optional `"halt"` for strict validation benches. | Prevents unnecessary recursive `ConnectController` churn over PCI/NIC handles before returning to iPXE, and guarantees a transient HTTP or EFI error never leaves a headless node unbootable. |
| **D7** | `k8s-nvdriver` verification, Inventory verdict badge & K8s label | Bake pinned `diag-unlock.py` into `x86_64/k8s-nvdriver` (`/usr/local/sbin/nv-diag-unlock`), add a udev rule keeping NVIDIA PCIe devices in `D0` (`power/control="on"`), run `nv-unlock-verify.service` when `FF_NV_UNLOCK=1` is on `/proc/cmdline` (shipping per-GPU verdicts to `/api/v1/nodes/{mac}/logs?source=agent` and writing `/run/fastfarm/nv-unlock-state` for `fastfarm-ready` heartbeats), and pass `--node-label fastfarm.dev/nv-unlocked=true` from `k8s-agent` when verified unlocked. FastFarm persists the per-boot verdict (`nodes.nv_unlock_status` / `nodes.nv_unlock_detail`), surfaces it as a badge in `InventoryPage`, and clears it on PXE/Discovery re-entry and `MarkOfflineBefore` (mirroring `k8s_ready`). | Solves headless D3cold relock automatically, closes the UX loop right in `InventoryPage` (no jumping to `/logs` or `kubectl` after toggling `#nv-unlock` and rebooting), never shows stale badges across cold power-cycles, and lets Kubernetes users schedule GPU workloads onto verified-unlocked nodes. |
| **D8** | Audit & regression gates | Update `test/e2e/audit_routes_test.go` and `test/e2e/audit_contracts_test.go` with exact new route/DTO counts; add an OVMF QEMU dry-run (`dry_run = true` + `exit_fw = true`) PXE smoke test proving iPXE → `BOOTX64.EFI` → `EFI_SUCCESS` → `imgfree` → Linux boot end-to-end without requiring physical NVIDIA hardware in CI. | Preserves FastFarm's automated Go↔TS and route-coverage tripwires and gives CI real UEFI execution coverage of the iPXE chain-and-return path. |

---

## 3. Technical Reference: Boot Contract & Asset Map

### 3.1 PCI Device ID → Asset Family Mapping (`internal/unlocker/families.go`)

Exact mirror of `nv-uefi-unlocker/loader/src/main.rs::asset_family`:

| Family | GPUs | PCI Device ID Ranges (`vendor == 0x10de`, base class `0x03`) | Required Assets |
| :--- | :--- | :--- | :--- |
| `tu10x` | RTX 20 (TU102/104/106, TITAN/Quadro RTX, CMP 40/50HX) | `0x1e02..=0x1f80` | `booter_load_tu10x.bin`, `gsp_boot_desc_tu10x.bin`, `gsp_boot_tu10x.bin`, `fwimage_tu10x.bin`, `fwsignature_tu10x.bin`, `sec2_bl_tu10x.bin`, `v67-tu10x-four-plm.bin` *(plus `v67-cmp40hx-gen3.bin`, always staged alongside `tu10x` and fetched by iPXE when `cmp_gen3` is active in the node's effective `tx.ini`)* |
| `tu11x` | GTX 16 (TU116/117), CMP 30HX | `0x1f81..=0x1fff`, `0x2182..=0x21d1` | `booter_load_tu11x.bin`, `gsp_boot_desc_tu11x.bin`, `gsp_boot_tu11x.bin`, `fwimage_tu11x.bin`, `fwsignature_tu11x.bin`, `sec2_bl_tu11x.bin`, `v67-tu11x-four-plm.bin` |
| `ga102` | RTX 30 (GA102/103/104/106/107, CMP 70/90HX) | `0x2200..=0x223f`, `0x2400..=0x25ff` | `booter_load_ga102.bin`, `gsp_boot_desc_ga102.bin`, `gsp_boot_ga102.bin`, `fwimage_ga102.bin`, `fwsignature_ga102.bin`, `scrubber_ad10x.bin`, `v67-ga102-four-plm.bin` |
| `ad102` | RTX 40 (AD102/103/104/106/107) | `0x2600..=0x28ff` | `booter_load_ad102.bin`, `gsp_boot_desc_ad102.bin`, `gsp_boot_ad102.bin`, `fwimage_ad102.bin`, `fwsignature_ad102.bin`, `scrubber_ad10x.bin`, `v67-ad102-four-plm.bin` |

Common files fetched on every unlock boot:
- `BOOTX64.EFI` (from `/opt/fastfarm/unlocker/BOOTX64.EFI`, staged into `/data/unlocker/assets/BOOTX64.EFI`)
- `tx.ini` (rendered dynamically per MAC at `GET /boot/{mac}/unlocker.ini`)
- `tx-no-early-reconnect.txt` (1-byte `\n` sentinel served at `GET /assets/unlocker/tx-no-early-reconnect.txt`)

### 3.2 Rendered `\tx.ini` Contract (`GET /boot/{mac}/unlocker.ini`)

UTF-8 (no BOM), LF line endings, max 64 KiB:

```ini
# Generated by FastFarm for aa:bb:cc:dd:ee:01 — do not edit.
i_know_what_i_am_doing = 0
exit_fw = true
no_log = true
console = on
reconnect = on
quadro = true
# --- operator extra_tx_ini (validated, deduplicated) ---
```

**Validation rules enforced on save (`PATCH /api/v1/unlocker` and `PATCH /api/v1/nodes/{id}`)**:
- Valid UTF-8, ≤ 16 KiB, no UTF-16 BOM.
- Every non-blank, non-comment (`#`/`;`) line must match `key` or `key = value` with key charset `[A-Za-z0-9_-]+` (matching `txini/src/lib.rs`).
- **Reserved keys refused** (FastFarm owns them): `exit_fw`, `no_log`, `preserve_log`, `log_commit`, `chain_target`, `chain_target_disk`.
- **Conflicting keys refused**: `output = quiet` (incompatible with `no_log = true`), duplicate non-repeatable keys (only `ignore_key`, `input_reset`, `gop_hide`, `rebar`, `rebar_place_at` may repeat, mirroring `txini::REPEATABLE_KEYS`).
- Per-node `extra_tx_ini` overrides global `extra_tx_ini` for matching keys (non-repeatable keys replace; repeatable keys replace that key's list) so a node can cleanly override a global default (e.g., `reconnect = off` on one headless board).

### 3.3 Rendered iPXE Boot Script (`internal/pxe/ipxe.go`)

When `ImageParams.Unlocker == nil` (default), `RenderImage` is **unchanged**. When `ImageParams.Unlocker != nil`:

```ipxe
#!ipxe
iseq ${platform} efi || goto ff_boot
echo FastFarm: running nv-uefi-unlocker (families: ga102)...
imgfetch --name tx.ini http://<host>:<port>/boot/<mac>/unlocker.ini || goto ff_unlock_fail
imgfetch --name tx-no-early-reconnect.txt http://<host>:<port>/assets/unlocker/tx-no-early-reconnect.txt || goto ff_unlock_fail
imgfetch --name booter_load_ga102.bin http://<host>:<port>/assets/unlocker/booter_load_ga102.bin || goto ff_unlock_fail
imgfetch --name gsp_boot_desc_ga102.bin http://<host>:<port>/assets/unlocker/gsp_boot_desc_ga102.bin || goto ff_unlock_fail
imgfetch --name gsp_boot_ga102.bin http://<host>:<port>/assets/unlocker/gsp_boot_ga102.bin || goto ff_unlock_fail
imgfetch --name fwimage_ga102.bin http://<host>:<port>/assets/unlocker/fwimage_ga102.bin || goto ff_unlock_fail
imgfetch --name fwsignature_ga102.bin http://<host>:<port>/assets/unlocker/fwsignature_ga102.bin || goto ff_unlock_fail
imgfetch --name scrubber_ad10x.bin http://<host>:<port>/assets/unlocker/scrubber_ad10x.bin || goto ff_unlock_fail
imgfetch --name v67-ga102-four-plm.bin http://<host>:<port>/assets/unlocker/v67-ga102-four-plm.bin || goto ff_unlock_fail
chain http://<host>:<port>/assets/unlocker/BOOTX64.EFI || goto ff_unlock_fail
imgfree
goto ff_boot
:ff_unlock_fail
echo FastFarm: WARNING nv-uefi-unlocker failed -- continuing OS boot
imgfree
:ff_boot
kernel http://<host>:<port>/assets/<image_id>/vmlinuz <kernel_args> FF_SERVER=... FF_IMAGE=... FF_MAC=... FF_NV_UNLOCK=1 rootfs=...
initrd http://<host>:<port>/assets/<image_id>/initrd.img
boot
```

*(When `fail_policy == "halt"`, `:ff_unlock_fail` runs `imgfree`, prints an error, and executes `exit 1` instead of falling through to `:ff_boot`. When `fail_policy == "continue"`, `:ff_unlock_fail` intentionally falls through to `:ff_boot` with `FF_NV_UNLOCK=1` still on `/proc/cmdline`: this causes `nv-unlock-verify.service` to run read-only `nv-diag-unlock`, log `LOCKED` to `/logs`, and report `nv_unlock_status: "locked"` back to **Node Inventory** instead of staying silent. `docs/UEFI_UNLOCKER.md` explicitly documents that a `LOCKED` verdict can therefore mean either a pre-boot UEFI failure/skip or an in-OS driver FLR / D3cold relock.)*

---

## 4. Schema & Wire Contract (Track 0 Freeze)

### 4.1 Migration: `internal/store/migrations/009_nv_unlocker.sql`

```sql
-- 009_nv_unlocker.sql — Per-node optional nv-uefi-unlocker tx.ini overrides
-- and per-boot live unlock verdict telemetry (docs/PLANS/nv-uefi-unlocker.md).
-- Global unlocker config lives in the existing key/value settings table.

ALTER TABLE nodes ADD COLUMN unlocker_tx_ini TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN nv_unlock_status TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN nv_unlock_detail TEXT NOT NULL DEFAULT '';
```

Global settings keys persisted in the existing `settings` table (`internal/core/types.go`):
- `nv_unlocker_mode` — `"off"` (default) | `"tagged"` | `"all"`
- `nv_unlocker_countdown_sec` — `"0"`..`"30"` (default `"0"`)
- `nv_unlocker_reconnect` — `"on"` (default) | `"off"`
- `nv_unlocker_quadro` — `"true"` (default) | `"false"`
- `nv_unlocker_fail_policy` — `"continue"` (default) | `"halt"`
- `nv_unlocker_extra_tx_ini` — optional validated global `tx.ini` lines (default `""`)
- `nv_unlocker_tu10x_payload` — `"all-gates"` (default) | `"ss"`

Manual node tag constants (`internal/core/types.go`):
- `NvUnlockTag = "#nv-unlock"`
- `NoNvUnlockTag = "#no-nv-unlock"`

### 4.2 Core Types (`internal/core/types.go`), DTOs (`internal/core/dto.go`) & TS Mirror (`web/src/api/types.ts`)

1. **`core.Node`** (+3 fields):
   - `UnlockerTxINI string` (`json:"unlocker_tx_ini,omitempty"`)
   - `NvUnlockStatus string` (`json:"nv_unlock_status,omitempty"` — `""` | `"unlocked"` | `"locked"` | `"partial"` | `"error"`; cleared on PXE/Discovery re-entry and `MarkOfflineBefore`)
   - `NvUnlockDetail string` (`json:"nv_unlock_detail,omitempty"` — bounded ≤ 256 chars, sanitized)
2. **`core.ReadyRequest`** (+2 additive `omitempty` fields — old agents omit both unchanged):
   - `NvUnlockStatus string` (`json:"nv_unlock_status,omitempty"`)
   - `NvUnlockDetail string` (`json:"nv_unlock_detail,omitempty"`)
3. **`core.NodePatch`** (+1 pointer field):
   - `UnlockerTxINI *string`
4. **`core.NodeDTO`** (`31 → 35` fields; mirror 1:1 in `web/src/api/types.ts`):
   - `UnlockerFamilies []string` (`json:"unlocker_families,omitempty"` — derived on read from latest `HardwareReport` when present)
   - `UnlockerTxINI string` (`json:"unlocker_tx_ini,omitempty"`)
   - `NvUnlockStatus string` (`json:"nv_unlock_status,omitempty"`)
   - `NvUnlockDetail string` (`json:"nv_unlock_detail,omitempty"`)
5. **`core.PatchNodeRequest`** (`8 → 9` fields; mirror 1:1 in `web/src/api/types.ts`):
   - `UnlockerTxINI *string` (`json:"unlocker_tx_ini,omitempty"`)
6. **`core.Store` (`internal/core/ports.go`)** (+1 method, mirroring `MarkK8sState`):
   - `MarkNvUnlockState(ctx context.Context, mac, status, detail string) error`
7. **Unlocker DTOs (`internal/core/dto.go` ↔ `web/src/api/types.ts`)**:
   - `UnlockerConfigDTO` (7 fields): `mode`, `countdown_sec`, `reconnect`, `quadro`, `fail_policy`, `tu10x_payload`, `extra_tx_ini`
   - `UpdateUnlockerConfigRequest` (7 optional pointer fields matching `UnlockerConfigDTO`)
   - `UnlockerFamilyStatusDTO` (4 fields): `family`, `ready`, `missing_files`, `total_bytes`
   - `UnlockerPrepareRequest` (2 fields): `families` (`[]string`, optional — defaults to all 4), `utils_source` (`string`, optional — `"auto"` | `"arch"` | `"run"`)
   - `UnlockerStatusDTO` (8 fields): `available` (bool — `BOOTX64.EFI` + `nvuu-assets` binary present), `version` (pinned upstream ref/version), `preparing` (bool), `last_error` (`string,omitempty`), `boot_efi_ready` (bool), `families` (`[]UnlockerFamilyStatusDTO`), `config` (`UnlockerConfigDTO`), `eligible_nodes` (int)

---

## 5. Parallel Track Breakdown & File Ownership

**Track 0** lands first (serial contract freeze). **Tracks A–E** then have strictly disjoint file ownership and can run in parallel branches/worktrees; **Track F** runs in the companion `svyourmom/fastfarm-images` repository.

### Track 0 — Contract Freeze *(Serial; lands first)*

- **Owned paths**:
  - `internal/store/migrations/009_nv_unlocker.sql` *(new)*
  - `internal/core/types.go`
  - `internal/core/dto.go`
  - `internal/core/ports.go`
  - `web/src/api/types.ts`
  - `test/e2e/audit_contracts_test.go`
- **Deliverables**:
  1. Add `009_nv_unlocker.sql`.
  2. Add setting/tag constants, `Node.{UnlockerTxINI,NvUnlockStatus,NvUnlockDetail}`, `ReadyRequest.{NvUnlockStatus,NvUnlockDetail}`, `NodePatch.UnlockerTxINI`, `Store.MarkNvUnlockState`, and the 5 unlocker DTOs to `internal/core/{types,dto,ports}.go`.
  3. Mirror all new/updated interfaces 1:1 in `web/src/api/types.ts`.
  4. Update `test/e2e/audit_contracts_test.go` (`NodeDTO` `31 → 35`, `PatchNodeRequest` `8 → 9`, plus the 5 new unlocker DTOs).
- **Exit Gate**: `gofmt -l .`, `go vet ./...`, `go test -race ./internal/core/... ./test/e2e -run TestGoDTOsMatchTypeScript`, `cd web && npm run typecheck`.

---

### Track A — `internal/unlocker` Domain Package & Store Persistence

- **Owned paths**:
  - `internal/unlocker/families.go`, `internal/unlocker/families_test.go` *(new)*
  - `internal/unlocker/txini.go`, `internal/unlocker/txini_test.go` *(new)*
  - `internal/unlocker/manifest.go` *(new)* — pinned NVIDIA source URLs, SHA-256 hashes, V67 payload readback pins (mirroring `nv-uefi-unlocker/assets/src/manifest.rs` + `make-usbroot.sh`)
  - `internal/unlocker/manager.go`, `internal/unlocker/manager_test.go` *(new)* — resumable HTTP download + SHA-256 gate + `nvuu-assets` execution + readback verification + atomic swap into `/data/unlocker/assets/` + offline drop-in detection
  - `internal/store/nodes.go`, `internal/store/nodes_test.go` (persist & patch `nodes.unlocker_tx_ini`, implement `MarkNvUnlockState`, and clear `nv_unlock_status`/`nv_unlock_detail` in `MarkOfflineBefore`)
- **Deliverables**:
  1. `DetectFamilies(report core.HardwareReport) []string` and `FilesForFamilies(families []string, cmpGen3 bool) []string` with full unit tests covering every boundary PCI ID (`0x1e02`, `0x1f80`, `0x1f81`, `0x1fff`, `0x2182`, `0x21d1`, `0x2200`, `0x223f`, `0x2240` audio excluded, `0x2330` Hopper excluded, `0x20b0` GA100 excluded, `0x2600..0x28ff`, `0x2b85` Blackwell excluded, mixed-gen rigs).
  2. `ValidateExtraTxINI(raw string) error` and `RenderTxINI(global core.UnlockerConfigDTO, nodeOverride string) (string, error)` with unit tests for UTF-16 BOM rejection, reserved key refusal, `output = quiet` refusal, duplicate non-repeatable key refusal, repeatable key preservation, and per-node key override semantics.
  3. `Manager`:
     - Resumable HTTP download (`Range` header + `.part` files) with automatic fallback across pinned `nvidia-utils` transports (`arch` → `run`) and `gsp_rm_boot_dbg.bin` mirrors.
     - Single-flight mutex so concurrent `Prepare` calls return `ErrPrepareInProgress` (`409 Conflict`) cleanly.
     - Executes `<assetsBin>` (`fw`/`fw-run`, `extract-scrub`, `extract*`, `gsp-sections`, `generate*`, `slice-proven-rm-boot`), removes intermediates (`gsp_ga10x.bin`, `gsp_tu10x.bin`, `fwimage_{ga10x,ad10x}.bin`), verifies every staged file's readback SHA-256 against pinned hashes, and swaps atomically into `<dataDir>/unlocker/assets/`.
     - Streams progress lines into Go's standard `log` (automatically captured by FastFarm's `/logs` ring buffer) and emits `core.EventBuild` / `core.EventError` on the EventBus.
     - **Offline drop-in**: `Status()` scans `<dataDir>/unlocker/assets/` directly, so files copied in externally from `make-usbroot.sh` are immediately recognized as ready after hash/presence checks.
- **Exit Gate**: `go test -race ./internal/unlocker/... ./internal/store/...`, `gofmt`, `go vet`.

---

### Track B — iPXE Renderer, Boot/Asset Handlers, Management API & Wiring

- **Owned paths**:
  - `internal/pxe/ipxe.go`, `internal/pxe/ipxe_test.go`
  - `internal/api/server.go`, `internal/api/boot_handlers.go`, `internal/api/boot_test.go`, `internal/api/assets_test.go`, `internal/api/node_handlers.go`
  - `internal/api/unlocker_handlers.go`, `internal/api/unlocker_test.go` *(new)*
  - `cmd/fastfarm/config.go`, `cmd/fastfarm/main.go`, `cmd/fastfarm/fastfarm_test.go`
  - `test/e2e/audit_routes_test.go`
- **Deliverables**:
  1. `internal/pxe/ipxe.go`: add `UnlockerParams` (`BaseURL`, `TxINIPath`, `AssetFiles`, `Families`, `FailHalt`) to `ImageParams`; render the `iseq ${platform} efi` guarded preamble + `imgfetch` + `chain` + `imgfree` + `:ff_boot` flow when non-nil (leaving existing output byte-identical when nil).
  2. `internal/api/boot_handlers.go`:
     - In `handleIPXEScript`: when serving `ScriptImage` for an `x86_64` node, evaluate unlocker eligibility (`mode`, `#nv-unlock` / `#no-nv-unlock`, latest `HardwareReport` families, staged asset readiness). When eligible, populate `imgParams.Unlocker`, append `FF_NV_UNLOCK=1` to `KernelArgs`, and log/publish the selected family list. If opted in (`#nv-unlock`) but assets for its family are missing, log a clear warning and boot normally (never brick a node).
     - Add `clearStaleNvUnlockState` (called right alongside `clearStaleK8sState` on PXE/Discovery re-entry) so volatile unlock badges never linger across reboots.
     - In `handleReady`: accept additive `req.NvUnlockStatus` (validated against `unlocked`|`locked`|`partial`|`error`) + `req.NvUnlockDetail` (sanitized & capped to 256 chars) and persist best-effort via `s.st.MarkNvUnlockState`, logging transitions.
     - Add `GET /boot/{mac}/unlocker.ini` returning rendered `text/plain` `\tx.ini` (`404` for unknown MAC).
     - Extend `GET /assets/{image_id}/{file}` to accept `imageID == "unlocker"` with a strict whitelist of known unlocker asset filenames (`BOOTX64.EFI`, `tx-no-early-reconnect.txt`, and the exact per-family `.bin` set), keeping single-segment path traversal guards intact and `handleSPA` unaffected.
  3. `internal/api/unlocker_handlers.go`:
     - `GET /api/v1/unlocker` — live status + staged family readiness + eligible node count + config.
     - `PATCH /api/v1/unlocker` — validate & persist global settings in SQLite `settings`.
     - `POST /api/v1/unlocker/prepare` — start background `Manager.Prepare(...)` (`202 Accepted`, `409` if already running, `501` if unwired).
  4. `internal/api/node_handlers.go`:
     - Populate `NodeDTO.UnlockerFamilies` (from latest `HardwareReport`), `NodeDTO.UnlockerTxINI`, `NodeDTO.NvUnlockStatus`, and `NodeDTO.NvUnlockDetail`.
     - Validate `PatchNodeRequest.UnlockerTxINI` via `unlocker.ValidateExtraTxINI` before persisting.
  5. `cmd/fastfarm/{config,main}.go`:
     - Add `UnlockerDir` (`<data>/unlocker`), `UnlockerBinDir` (`FF_UNLOCKER_BIN_DIR`, default `/opt/fastfarm/unlocker` when present).
     - Wire `unlocker.NewManager(...)` into `api.WithUnlocker(...)`.
  6. Update `test/e2e/audit_routes_test.go` (server routes `53 → 57`: `GET /boot/{mac}/unlocker.ini` covered by `/boot/` prefix + 3 management routes; client routes `38 → 41`).
- **Exit Gate**: `go test -race ./internal/pxe/... ./internal/api/... ./cmd/... ./test/e2e/...`, `gofmt`, `go vet`.

---

### Track C — Container Packaging (`Dockerfile` + `entrypoint.sh` + CI)

- **Owned paths**:
  - `Dockerfile`
  - `packaging/entrypoint.sh`
  - `.github/workflows/ci.yml`
- **Deliverables**:
  1. `Dockerfile`: add Stage `unlocker-builder` (`FROM mirror.gcr.io/library/rust:1.85-alpine AS unlocker-builder`, pinning exact toolchain matching upstream `Cargo.lock`):
     - Pins `ARG FF_NVUU_REPO=https://github.com/physicsdolphin/nv-uefi-unlocker.git` and `ARG FF_NVUU_REF=<pinned-tag-or-commit-sha>` (zero floating `main`).
     - Installs `git musl-dev gcc` and `rustup target add x86_64-unknown-uefi`.
     - Compiles:
       - `cargo build --release -p assets` → `/opt/fastfarm/unlocker/nvuu-assets` (native host arch: `amd64` on `linux/amd64`, `arm64` on `linux/arm64`).
       - `cargo build --release -p loader --target x86_64-unknown-uefi --features tx` → `/opt/fastfarm/unlocker/BOOTX64.EFI` (cross-compiled cleanly on both `amd64` and `arm64` builders).
       - Records `/opt/fastfarm/unlocker/VERSION` (pinned tag + commit SHA).
     - Copies `/opt/fastfarm/unlocker/` into Stage `runtime` **before** `COPY --from=server /fastfarm` so Docker layer cache stays warm across Go/UI commits.
     - **Zero** NVIDIA firmware files are downloaded or copied in `Dockerfile`.
  2. `packaging/entrypoint.sh`:
     - Idempotently stages `/opt/fastfarm/unlocker/BOOTX64.EFI` → `$FF_DATA_DIR/unlocker/assets/BOOTX64.EFI` when present (so upgrades automatically refresh `BOOTX64.EFI` in lockstep with `nvuu-assets`, while keeping plain local builds without `unlocker-builder` graceful).
     - Stages the 1-byte `$FF_DATA_DIR/unlocker/assets/tx-no-early-reconnect.txt` sentinel.
  3. `.github/workflows/ci.yml`:
     - Confirm multi-arch (`linux/amd64`, `linux/arm64`) build succeeds with `unlocker-builder` cached via BuildKit GHA cache.
- **Exit Gate**: `sh -n packaging/entrypoint.sh`, `sh packaging/check-discovery-drift.sh`, multi-arch `docker build` passes and `nvuu-assets --help` runs cleanly inside the runtime container.

---

### Track D — Web UI (`PxePage` + `InventoryPage`) & Normative Docs

- **Owned paths**:
  - `web/src/api/client.ts`, `web/src/api/mocks.ts`
  - `web/src/pages/PxePage.tsx`
  - `web/src/pages/InventoryPage.tsx`
  - `docs/UEFI_UNLOCKER.md` *(new user & troubleshooting guide)*
  - `docs/DESIGN_SPEC.md`, `docs/UI_LAYOUT.md`, `docs/KUBERNETES.md`, `docs/WORK_PLAN.md`
- **Deliverables**:
  1. `web/src/api/client.ts`: add `getUnlockerStatus()`, `updateUnlockerConfig(patch)`, and `prepareUnlockerAssets(req)`.
  2. `web/src/pages/PxePage.tsx`: add **NVIDIA UEFI Unlocker** card:
     - Shows pinned `nv-uefi-unlocker` version, `BOOTX64.EFI` readiness, per-family status pills (`tu10x` RTX 20, `tu11x` GTX 16, `ga102` RTX 30, `ad102` RTX 40), and count of eligible `#nvidia` nodes.
     - **Stage Assets** button (with family picker or `All Families`, live `Preparing…` indicator, link to `/logs` for download/SHA-256 progress).
     - Global **Mode** selector (`Off` / `Tagged Nodes (#nv-unlock)` / `All Eligible UEFI x86_64`), **Countdown (0–30s)**, **GOP Reconnect (`on`/`off`)**, **Quadro Override (`on`/`off`)**, **Failure Policy (`continue`/`halt`)**, and collapsible **Advanced** section containing:
       - **TU10x Payload (`tu10x_payload`)**: `All-Gates (default — required for TPC/GPC unlock)` | `SS-Only (conservative 2-write)` with a note that changing it requires re-staging `tu10x` assets.
       - **Extra `tx.ini` Lines** textarea with inline server validation feedback.
     - Explicit caution banner noting volatile per-boot replay, Secure Boot off requirement, and cold power-cycle recovery on hardware faults.
  3. `web/src/pages/InventoryPage.tsx`:
     - In the Node Inspector for eligible `#nvidia` `x86_64` nodes: display detected unlocker family badge(s) (e.g. `ga102`), live **Unlock Verdict badge** (`Unlocked` green / `Partial` amber / `Locked` red / `Error` red, with `nv_unlock_detail` tooltip/subtext when reported; omitted when unset), quick toggle button to add/remove `#nv-unlock` (or `#no-nv-unlock`), and a collapsible **Per-Node `tx.ini` Override** editor (calling `PATCH /api/v1/nodes/{id}` with `unlocker_tx_ini`).
     - In the Node Inventory table row: show a compact unlock verdict chip alongside the node status when `nv_unlock_status` is non-empty so fleet unlock health is visible at a glance without leaving `/inventory`.
  4. `docs/UEFI_UNLOCKER.md` + normative doc sync:
     - Document supported/unsupported GPU matrix, zero-disk iPXE boot flow, offline drop-in path (`/data/unlocker/assets/`), safe `tx.ini` recipes (ReBAR, Turing `tpc_unlock`/`gpc_unlock`, `tu10x_payload` all-gates vs `ss`, headless `reconnect = off`, multi-GPU `select_bdf`), `k8s-nvdriver` verification & `fastfarm.dev/nv-unlocked=true` pod scheduling, and cold-power-off recovery.
     - Explicitly explain that with `fail_policy = "continue"`, `FF_NV_UNLOCK=1` is still passed on fallback so `nv-unlock-verify.service` reports `LOCKED` cleanly — and therefore seeing **`LOCKED`** in `/logs` or on the Inventory badge can mean **either** a pre-boot UEFI failure/skip (asset fetch error, `BOOTX64.EFI` failure, or Legacy BIOS skip) **or** an in-OS relock (driver FLR on Turing or PCIe D3cold), with step-by-step instructions for distinguishing the two via UEFI console logs vs `dmesg`.
- **Exit Gate**: `cd web && npm run typecheck && npm run build`, `go test -race ./test/e2e/...`.

---

### Track E — Node Agents (`discovery/fastfarm-ready.sh` & `discovery/k8s-agent.sh`) *(FastFarm repo)*

- **Owned paths**:
  - `discovery/fastfarm-ready.sh`, `packaging/default-image/fastfarm-ready.sh` *(kept byte-identical per `docs/CUSTOM_IMAGES.md`)*
  - `discovery/k8s-agent.sh`
  - `discovery/agents_test.go`
- **Deliverables**:
  1. `discovery/fastfarm-ready.sh` (mirrored byte-identically to `packaging/default-image/fastfarm-ready.sh`, zero single-quote characters):
     - Read optional `/run/fastfarm/nv-unlock-state` (overrideable via `FF_NV_UNLOCK_STATE_FILE`) using the same non-sourced `key=value` parser pattern as `/run/fastfarm/k8s-state` (`NV_UNLOCK_STATUS`, `NV_UNLOCK_DETAIL`).
     - When `NV_UNLOCK_STATUS` is non-empty, include `"nv_unlock_status"` and `"nv_unlock_detail"` in `POST /api/v1/nodes/{mac}/ready` heartbeats (omitted unchanged when the file is absent).
  2. `discovery/k8s-agent.sh` (zero single-quote characters):
     - Add support for an optional runtime node-label file (`/run/fastfarm/k3s-node-labels`, overrideable via `FF_K3S_NODE_LABELS_FILE`) containing `key=value` lines (strictly validated `[A-Za-z0-9._/-]+=[A-Za-z0-9._-]+`).
     - When launching `k3s server` or `k3s agent`, append `--node-label <k>=<v>` for each valid entry (e.g. `fastfarm.dev/nv-unlocked=true`).
  3. Unit tests in `discovery/agents_test.go` asserting `nv-unlock-state` heartbeat reporting (and clean omission when absent), valid k3s label forwarding to both `k3s server` and `k3s agent`, malformed-line rejection, and `packaging/default-image/fastfarm-ready.sh` parity.
- **Exit Gate**: `go test -race ./discovery/...`, `cmp -s discovery/fastfarm-ready.sh packaging/default-image/fastfarm-ready.sh`, zero single-quote check on both scripts.

---

### Track F — `svyourmom/fastfarm-images` (`x86_64/k8s-nvdriver`) *(Companion Repo)*

- **Owned paths** (in `svyourmom/fastfarm-images`):
  - `x86_64/k8s-nvdriver/Containerfile`
  - `x86_64/k8s-nvdriver/README.md` *(or top-level repo README notes)*
- **Deliverables**:
  1. **Keep NVIDIA PCIe devices out of D3cold** — add `/etc/udev/rules.d/71-nvdriver-no-rtd3.rules`:
     ```udev
     ACTION=="add", SUBSYSTEM=="pci", ATTR{vendor}=="0x10de", TEST=="power/control", ATTR{power/control}="on"
     ```
  2. **Bake SHA-256-pinned `diag-unlock.py`** (from the matching `nv-uefi-unlocker` release) to `/usr/local/sbin/nv-diag-unlock` (`chmod 0755`).
  3. **Add `/usr/local/sbin/nv-unlock-verify` + `nv-unlock-verify.service`**:
     - `After=nvdriver-devnodes.service` and `Before=k8s-agent.service` (fast read-only check, bounded `timeout 15`, non-fatal `|| true` so it can never block cluster join).
     - Exits `0` immediately unless `FF_NV_UNLOCK=1` is present in `/proc/cmdline` and at least one `0x10de` PCI device exists.
     - Runs `python3 /usr/local/sbin/nv-diag-unlock` (read-only BAR0 MMIO check), extracts per-GPU status (`UNLOCKED` / `LOCKED` / `OUT-OF-SCOPE`, device ID, BDF), and ships a concise summary to FastFarm via `POST $FF_SERVER/api/v1/nodes/$FF_MAC/logs?source=agent`.
     - Writes `/run/fastfarm/nv-unlock-state` (`NV_UNLOCK_STATUS=unlocked|partial|locked|error` + concise `NV_UNLOCK_DETAIL=...`) so `fastfarm-ready` reports the live per-boot verdict to FastFarm's **Node Inventory** badge.
     - If ≥1 GPU reports `UNLOCKED`, writes `fastfarm.dev/nv-unlocked=true` to `/run/fastfarm/k3s-node-labels` (consumed by updated `k8s-agent` from Track E).
  4. **Refresh embedded `fastfarm-ready` and `k8s-agent`** in `x86_64/k8s-nvdriver/Containerfile` from Track E's `discovery/fastfarm-ready.sh` and `discovery/k8s-agent.sh` (picking up `/run/fastfarm/nv-unlock-state` and `/run/fastfarm/k3s-node-labels`).
  5. **Optional Ada 40-series OVR hook (strictly opt-in)**: document `FF_NV_OVR_RACE=1` as a follow-up/experimental opt-in only after baseline `SS0`/`SS1` + `nvidia_rs.ko` verification is complete on real 40-series silicon.

---

## 6. Verification Plan & Live Hardware Gates

### Automated CI Gates (Zero Physical GPU Required)
1. **Unit & contract audits**: `go test -race ./...`, `test/e2e/audit_routes_test.go`, `test/e2e/audit_contracts_test.go`, `test/e2e/audit_ddl_test.go`, `cd web && npm run typecheck && npm run build`.
2. **OVMF UEFI PXE Dry-Run E2E (`test/qemu/`)**:
   - Stage `BOOTX64.EFI` + mock/empty family assets and serve `dry_run = true`, `exit_fw = true`, `no_log = true`, `i_know_what_i_am_doing = 0`.
   - Boot an OVMF UEFI QEMU VM via FastFarm iPXE → confirm `BOOTX64.EFI` reads `\tx.ini` from iPXE's virtual `SimpleFileSystem`, logs `TX-DRY-RUN` + `exit-to-fw` on UEFI serial console, returns `EFI_SUCCESS` to iPXE, executes `imgfree`, and cleanly boots Linux into `Online` state.
3. **Failure-path tests**:
   - Legacy BIOS VM (`undionly.kpxe`): confirm `iseq ${platform} efi || goto ff_boot` skips `BOOTX64.EFI` cleanly and boots Linux.
   - Missing asset / HTTP 404 with `fail_policy = "continue"`: confirm `:ff_unlock_fail` logs warning, runs `imgfree`, and still boots Linux.

### Community / Bare-Metal Hardware Matrix (Post-Merge)
Because this is an open-source project without pre-assigned local GPUs, track community verification across the four families paired with `k8s-nvdriver-x86_64` (`nvidia_rs.ko` + 580.178.04 GSP-RM):

| Family | Hardware Check | What to Confirm |
| :--- | :--- | :--- |
| `ga102` (RTX 30) | Any RTX 3060–3090 Ti | `nv-diag-unlock` reports `UNLOCKED` after `nvidia_rs.ko` + GSP-RM load; FP16/BF16/TF32 GEMM ~1.5–2× uplift; `fastfarm.dev/nv-unlocked=true` node label present; survives idle period (no D3cold relock). |
| `ad102` (RTX 40) | Any RTX 4060–4090 | Same as `ga102`, plus FP8 GEMM uplift; confirm `nvidia_rs` + `nv-uefi-unlocker` `scrubber_ad10x.bin` chain succeeds cleanly. |
| `tu10x` (RTX 20) | Any RTX 2060–2080 Ti | **Critical probe**: confirm `nvidia_rs.ko`'s initial GSP-RM probe does **not** issue an unconditional PCIe FLR (since Turing `FEAT_OVR` does not survive FLR); confirm `nv-diag-unlock` reports `UNLOCKED` post-boot. |
| `tu11x` (GTX 16 / CMP 30HX) | GTX 1650/1660 / CMP 30HX | Confirm `tu11x` 4-gate + clean post-Gen3 FLR flow returns cleanly to iPXE and initializes under `nvidia_rs.ko`. |
| Headless BMC/SOL & Multi-GPU | Server board w/o monitor, mixed-gen GPUs | Confirm `reconnect = on` vs `reconnect = off` behavior on headless boards, and confirm mixed-gen rigs fetch deduplicated union of assets and unlock all in-scope cards. |

---

## 7. Risks & Mitigations

| Risk | Mitigation |
| :--- | :--- |
| `nvidia_rs.ko` issues a PCIe FLR during probe on Turing (`tu10x`/`tu11x`), wiping `FEAT_OVR` | Explicitly flagged in the community hardware verification gate; `nv-unlock-verify.service` detects this immediately via read-only `nv-diag-unlock` and logs `LOCKED` rather than silently claiming `fastfarm.dev/nv-unlocked=true`. |
| Headless server hangs during native GOP rebuild (`reconnect = on`) before returning to iPXE | Expose `reconnect = on\|off` directly in the UI and per-node override (`tx.ini`) as a one-click escape hatch. |
| Node GPU faults during UEFI transaction | `nv-uefi-unlocker` unwinds via emergency FLR and returns cleanly; document that a **full power-off / BMC chassis power cycle** (e.g. via `farmhand` plugin) is required before retrying — never warm-reboot into a second attempt. |
| Upstream `nv-uefi-unlocker` release changes `tx.ini` keys or asset filenames | Pin exact `FF_NVUU_REF` commit SHA in `Dockerfile` and match `internal/unlocker/manifest.go` pins to that exact commit; upgrading `nv-uefi-unlocker` is a deliberate, reviewed PR updating both together. |
| Upstream `nvidia-utils-610.43.03` mirror temporarily unreachable | `Manager` tries Arch Linux Archive first, then falls back to NVIDIA's append-only first-party `.run` installer (both verified to yield bit-identical GSP ELFs), with resumable HTTP Range transfers and full offline drop-in support in `/data/unlocker/assets/`. |
| FastFarm Docker image size growth from `unlocker-builder` | Multi-stage `Dockerfile` copies **only** the two compiled binaries (`nvuu-assets` ~4 MB + `BOOTX64.EFI` ~1.8 MB = ~6 MB total) into the runtime image; zero Rust toolchain or NVIDIA blobs enter Stage 4. |

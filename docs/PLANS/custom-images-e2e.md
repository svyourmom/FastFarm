# Plan: End-to-End Custom Images (Option A — Contract + Bug Fixes + Working Recipe)

> **Status**: ✅ **Completed** — implemented and merged to `main` at `aff7977`; live-verified on `x86_64` UEFI with inline `alpine-compute` and Git-synced `alpine-compute`, `ubuntu-24.04` LTS (`systemd`), and `doom` from [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images).
> **Normative Contract**: [docs/CUSTOM_IMAGES.md](../CUSTOM_IMAGES.md) · [docs/DESIGN_SPEC.md §4](../DESIGN_SPEC.md#4-image-management--tag-based-selection) · [docs/UI_LAYOUT.md §4.2](../UI_LAYOUT.md#42-image-management-images)

---

## 1. Goal

Make creating, building, rebuilding, previewing, and netbooting a custom tagged OS image work cleanly end-to-end (both via **Web UI inline `Containerfile` / `oci_ref`** and via **Git repository sync**), with every shipped example recipe and UI/API flow strictly conforming to [docs/CUSTOM_IMAGES.md](../CUSTOM_IMAGES.md).

**Explicit non-goal for this slice**: Automatic FastFarm initramfs/agent injection into arbitrary stock distro Containerfiles (deferred to v2+ per [DESIGN_SPEC.md §9.4](../DESIGN_SPEC.md#94-image-import-export--automatic-netboot-injection)). In this slice, custom images supply their own netboot initramfs and `fastfarm-ready` callback per `CUSTOM_IMAGES.md §3`.

---

## 2. Concrete Defects & Gaps Addressed

| Priority | Area | Defect / Gap | Fix |
| :--- | :--- | :--- | :--- |
| **P0** | API + Builder | `stageContainerfile` writes inline UI Containerfiles to `/data/images/<id>/Containerfile`, which `swapIntoPlace` deletes on the first successful build — every 2nd build fails with `no such file or directory`. | Stage inline Containerfiles under `/data/sources/<id>/Containerfile` (outside `/data/images/<id>/`); wire `SourcesDir` in `cmd/fastfarm/config.go` + `api.WithSourcesDir`. |
| **P1** | API + Builder + UI | Clicking **Build** on the builtin `default` row fails (`neither oci_ref nor containerfile_path`) and flips `default` to `build_status = failed`. | Reject `POST /api/v1/images/{id}/build` on `source == "builtin"` with `409 Conflict` (or route cleanly to `EnsureDefault`), and disable the Build button on `builtin` rows in `ImagesPage.tsx` with an explanatory tooltip. *(Recommended: `409` + disabled button in v1; `EnsureDefault` already auto-rebuilds on `.source-sha256` change.)* |
| **P1** | Builder (`oci.go`) | `extractOCILayout` only unpacks gzip/uncompressed layers; modern GHCR/BuildKit zstd-compressed OCI images fail extraction. | Pass `--dest-decompress` to `skopeo copy` in `internal/builder/oci.go` so `skopeo` decompresses zstd/gzip layers to plain tar during pull (zero extra Go dependencies). |
| **P1** | API (`git_handlers.go`) | `Store.DeleteGitRepo` exists in `core.Store`, but no `DELETE /api/v1/git/repos/{id}` route or UI control exists to remove a mistyped repository. | Register `DELETE /api/v1/git/repos/{id}` in `internal/api/server.go` + `git_handlers.go` and add a remove button in `web/src/components/GitRepos.tsx`. |
| **P1** | API (`image_handlers.go`) | `PATCH /api/v1/images/{id}` allows setting both `oci_ref` and `containerfile` simultaneously (violating the mutually-exclusive source rule in `CUSTOM_IMAGES.md §1`). | Validate the resulting `(oci_ref, containerfile_path)` pair on `PATCH` and return `400 Bad Request` if both are non-empty. |
| **P1** | Web UI (`ImagesPage.tsx`, `GitRepos.tsx`) | `NewImageModal` lacks the **Arch** selector (always defaults to `x86_64`), lacks a source-mode toggle (OCI Ref vs. Containerfile per `UI_LAYOUT.md §4.2`), and lacks per-tag **Required** toggles (`required: false` hardcoded). `GitRepos.tsx` displays stale `"live here in v1.1+"` copy. | Add Arch selector (`x86_64` / `arm64`), source-mode toggle, and per-tag Required chip editor to `NewImageModal`; clean up `GitRepos.tsx` empty-state text and wire repo delete; disable Build on `source === 'builtin'`. |
| **P0** | Examples (`examples/images/`) | `examples/images/gpu-cuda/Containerfile` installs stock Ubuntu `initramfs-tools` with no `rootfs=<url>` handler and no `fastfarm-ready`, so it cannot netboot; no CPU-only working example exists to test custom-image booting on a standard VM. | Add a minimal, boot-tested `examples/images/alpine-compute/` (`image.yaml` + `Containerfile` conforming to `CUSTOM_IMAGES.md §3`, targeting `#x86_64` / optional manual tag `#compute`) and clearly document or update `examples/images/gpu-cuda/` so no example contradicts `CUSTOM_IMAGES.md`. |

---

## 3. Parallel Track Breakdown & File Ownership

Tracks have strictly disjoint ownership so they can execute in parallel worktrees:

### Track A — Backend Builder, Config & API Fixes
- **Owned paths**:
  - `cmd/fastfarm/config.go`, `cmd/fastfarm/main.go`, `cmd/fastfarm/fastfarm_test.go`
  - `internal/builder/oci.go`, `internal/builder/oci_test.go`
  - `internal/api/server.go`, `internal/api/image_handlers.go`, `internal/api/git_handlers.go`, `internal/api/api_test.go`
- **Deliverables**:
  1. Add `SourcesDir` (`<data>/sources`) to `Config`, create in `ensureDirs()`, pass `api.WithSourcesDir(cfg.SourcesDir)` to `api.NewServer` (default `/data/sources`). Update `stageContainerfile` to write inline Containerfiles to `<sourcesDir>/<imageID>/Containerfile` and clean up `<sourcesDir>/<imageID>` on `DELETE /api/v1/images/{id}`.
  2. In `handleBuildImage`, return `409 Conflict` when `img.Source == core.SourceBuiltin`.
  3. In `handleUpdateImage`, reject updates that leave both `OCIRef` and `ContainerfilePath` non-empty (`400 Bad Request`).
  4. In `internal/builder/oci.go`, pass `--dest-decompress` to `skopeo copy` and update `oci_test.go`.
  5. Add `DELETE /api/v1/git/repos/{id}` in `server.go` + `git_handlers.go` (`204 No Content` / `404 Not Found`) + contract test in `api_test.go`.
- **Exit Gate**: `gofmt -l .`, `go vet ./...`, `go test -race ./cmd/... ./internal/builder/... ./internal/api/... ./test/e2e/...`.

### Track B — Web UI Image & Git Repo Polish
- **Owned paths**:
  - `web/src/api/client.ts`
  - `web/src/pages/ImagesPage.tsx`
  - `web/src/components/EditImageModal.tsx`
  - `web/src/components/GitRepos.tsx`
- **Deliverables**:
  1. Add `deleteGitRepo(id)` (`DELETE /api/v1/git/repos/{id}`) in `web/src/api/client.ts` (plus mock handler in `web/src/api/mocks.ts` if needed — keep `mocks.ts` owned by Track B).
  2. Update `NewImageModal` in `ImagesPage.tsx`:
     - Arch selector (`x86_64` / `arm64`).
     - Source-mode toggle (`OCI Reference` vs. `Containerfile`), clearing the inactive field on submit.
     - Tag chip editor with per-tag **Required** checkbox (matching `EditImageModal`).
  3. Disable **Build** button on `img.source === 'builtin'` in `ImagesPage.tsx` with clear tooltip.
  4. Update `EditImageModal.tsx` to use the same source-mode toggle so users don't accidentally send both `oci_ref` and `containerfile`.
  5. Update `GitRepos.tsx`: replace stale `"live here in v1.1+"` text with a concise `image.yaml` hint, add a Delete repo button with `ConfirmDialog`.
- **Exit Gate**: `cd web && npm run typecheck && npm run build`.

### Track C — Working Custom Image Examples (`examples/images/`)
- **Owned paths**:
  - `examples/images/alpine-compute/image.yaml`
  - `examples/images/alpine-compute/Containerfile`
  - `examples/images/gpu-cuda/Containerfile` (and `examples/images/gpu-cuda/README.md` if needed)
- **Deliverables**:
  1. Create `examples/images/alpine-compute/` conforming to [docs/CUSTOM_IMAGES.md](../CUSTOM_IMAGES.md):
     - `image.yaml`: `name: alpine-compute`, `arch: x86_64`, `priority: 10`, `source.containerfile: ./Containerfile`, `tags: ["#compute"]`, `required_tags: ["#compute"]`, `kernel_args: "console=tty0 console=ttyS0,115200"`. *(Using `#compute` as a required manual tag means nodes won't switch automatically until an operator adds `#compute` to a node in Node Inventory or pins it!)*
     - `Containerfile`: Alpine 3.20 + `linux-lts` + `linux-firmware-none` + NIC firmware + custom netboot initramfs (`af_packet`, `loop`, `squashfs`, `overlay`, `virtio_net`, NIC drivers, `ld-musl`, `udhcpc` + `default.script` + `/init`) + `openssh-server` + `fastfarm-ready` + sample compute utilities (e.g., `htop`, `stress-ng` or `python3`, `iperf3`) + marker `/etc/motd` identifying `alpine-compute`.
  2. Update `examples/images/gpu-cuda/Containerfile` (or clearly add the FastFarm netboot initramfs + `fastfarm-ready` contract note/hooks) so no file under `examples/images/` silently violates `CUSTOM_IMAGES.md`.
- **Exit Gate**: `gitsync.ParseManifestFile` succeeds on every `examples/images/*/image.yaml`; `sh -n` passes on all embedded scripts; zero single-quote violations if using `printf` embedding.

---

## 4. End-to-End Live Verification Gate (Post-Merge)

Run on the `x86_64` host + KubeVirt UEFI VM (`92:31:90:c7:20:43`):

1. **Inline Containerfile Build & Rebuild**:
   - Create `alpine-compute` via Web UI **`+ Add Image`** (pasting `examples/images/alpine-compute/Containerfile`, tag `#compute` marked **Required**, arch `x86_64`).
   - Click **Build** → confirm status turns **Ready** and logs appear in the Logs modal.
   - Click **Build** a **second time** → confirm rebuild succeeds (verifying inline `Containerfile` survived `swapIntoPlace`!).
2. **Tag Selection & Preview**:
   - Open **Preview Selection** → confirm VM still selects `default` (because it lacks `#compute`).
   - Add manual tag `#compute` to the VM in **Node Inventory** → re-open **Preview Selection** → confirm VM highlights amber switching `default` → `alpine-compute`.
3. **Live Netboot & SSH**:
   - Reboot the VM → verify it skips Discovery OS, fetches `/assets/<id>/{vmlinuz,initrd.img,rootfs.squashfs}`, boots into `alpine-compute`, turns **Green (`Online`)** with **Active Image: `alpine-compute`**, and `ssh root@<ip>` shows the `alpine-compute` MOTD / installed tools.
4. **Git Repo Sync & Delete**:
   - Connect the FastFarm Git repo (or a test image repo) under **Connected Git Repositories** → **Sync All** → verify `alpine-compute` / `gpu-cuda-ubuntu24` manifests import cleanly → verify deleting the test repo via the UI removes it cleanly.

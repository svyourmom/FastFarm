# Plan: Heavy CI E2E Suite (QEMU PXE + Real Linux `netns` DHCP/NAT + Playwright UI)

> **Status**: ✅ **Merged on `main`** — All 7 heavy CI jobs passed green on run `50574937195` (`bundles` × 2, `dhcp-netns`, `ui-playwright`, `qemu-pxe` across `x86_64-uefi`, `x86_64-bios`, and `arm64-uefi`), surfacing and fixing 3 real P0 bugs before merge: Legacy BIOS `undionly.kpxe` Option 175 chainload loop, `AF_PACKET` rogue-DHCP probe on addressless NICs, and bumping `probeTimeout` from 2s → 5s to clear router 3s ping-conflict checks.
> **Scope**: [docs/WORK_PLAN.md §5–6](../WORK_PLAN.md#5-how-to-execute-changes-modern-agent-workflow) · [docs/MIXED_ARCH_PXE.md](../MIXED_ARCH_PXE.md) · [docs/DHCP_GATEWAY.md](../DHCP_GATEWAY.md) · [.github/workflows/ci.yml](../../.github/workflows/ci.yml)

---

## 1. Goal

Automate the real-boot, real-network, and real-browser verification gates that unit tests cannot cover—without slowing down everyday PRs or risking broken `:latest` publishes on `main`:

1. **Real QEMU PXE Netboot Matrix** against the actual built FastFarm container (`FF_DHCP_ENABLED=true` inside an isolated Linux network namespace):
   - `x86_64` **UEFI** (`OVMF` + `ipxe-x86_64.efi`) → Discovery OS → checkin → `default-x86_64` → **Online** → `ssh root@<ip> uname -m`
   - `x86_64` **Legacy BIOS** (`SeaBIOS` + `undionly.kpxe` + `cpuid` 64-bit check) → Discovery OS → `default-x86_64` → **Online** → `ssh`
   - `arm64` **UEFI** (`AAVMF` + `ipxe-arm64.efi` on native `ubuntu-24.04-arm`) → Discovery OS → `default-arm64` → **Online** → `ssh`
2. **Real Linux `netns` Integration Tests for `internal/dhcp/`**:
   - Exercises real `dnsmasq --test` and live `dnsmasq` startup, real `ip addr replace`, real `iptables` `FASTFARM_*` NAT + `FORWARD` rule creation & clean teardown on `SIGTERM`, **both** unconfigured-NIC + `FF_DHCP_CIDR` startup and pre-configured NIC startup, and a real competing `dnsmasq` on the peer `veth` proving the **rogue-DHCP guardrail** aborts on the wire.
3. **Playwright Headless Web UI Smoke Suite**:
   - Runs against the real compiled `fastfarm` binary (embedded `web/dist`, mocks stripped) over a temp SQLite DB and verifies every route (`/`, `/images`, `/inventory`, `/pxe`, `/clustering`, `/logs`, `/time`) renders with zero console/page errors and exercises core interactive flows (image preview, cluster creation + GPU operator toggle, SSH key save, live SSE connection).
4. **Branch-First Heavy-CI Workflow**:
   - Lives in a **separate workflow** (`.github/workflows/e2e-heavy.yml`) triggered on `push` to `staging` and `e2e/**` plus `workflow_dispatch`.
   - Everyday PRs keep using the fast [.github/workflows/ci.yml](../../.github/workflows/ci.yml) untouched.
   - Bugfixes uncovered by heavy CI are stacked and verified directly on `e2e/*` or `staging`, then merged once to `main` (producing a single clean multi-arch GHCR publish).

### Explicit Non-Goals for This Slice
- **Real GPU passthrough (`k8s-nvidia` / `k8s-rocm`)**: GitHub-hosted runners have no PCI GPUs; real GPU operator pod scheduling stays on local homelab / Proxmox hardware.
- **Modifying `ci.yml` PR gating**: `ci.yml` stays fast and unchanged (except sharing the exact `bundles-v1-*` cache key convention).
- **Self-hosted GitHub Actions runners**: Not needed for this slice; everything runs on free GitHub-hosted `ubuntu-24.04` and `ubuntu-24.04-arm` runners.

---

## 2. Key Design Decisions (Resolved)

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| D1 | Workflow separation & triggers | New `.github/workflows/e2e-heavy.yml` triggered on `push: branches: [staging, 'e2e/**']` + `workflow_dispatch`. | Keeps normal feature PRs fast, lets us test the workflow and batch bugfixes directly on `e2e/heavy-ci` without touching `main` or publishing `:latest` to GHCR. |
| D2 | Container isolation for QEMU PXE | Use the **actual built `fastfarm:e2e` container** with `--privileged --network=container:ff-net`, where `ff-net` is a `--network=none` pause container running `sleep infinity` from the same `fastfarm:e2e` image. Plumb `wan0` (`10.99.0.2/24`, default route via `10.99.0.1`) + unconfigured bridge `br-ff` + TAP `tap-vm` into `ff-net`'s netns. | Zero extra image pulls (no Docker Hub dependency), zero impact on the runner's host `eth0`, and tests the **exact shipped runtime image** (`entrypoint.sh`, Alpine `dnsmasq`/`iptables`/`iproute2`, vendored iPXE bootloaders, `/opt/fastfarm/bundles/`, Go binary) in true 2-NIC Head-Node Mode (`det.IP = 10.99.0.2`, `assetIP = 10.77.0.1`). |
| D3 | Bundle reuse | Share the exact `bundles-v1-${arch}-${hashFiles(...)}` cache key from `ci.yml` in `e2e-heavy.yml`, falling back to `packaging/build-{discovery,default}.sh` on a miss. | Go, UI, `internal/dhcp`, or script bugfixes hit cache in ~10s and skip rebuilding Alpine/Discovery/SquashFS. |
| D4 | KVM vs TCG acceleration | Auto-detect `/dev/kvm` at runtime (`-enable-kvm -cpu host` when readable, else `-accel tcg` with conservative timeouts). | `ubuntu-24.04` supports KVM (~20s boot); if `ubuntu-24.04-arm` lacks `/dev/kvm`, automatic TCG fallback keeps `arm64` UEFI green (~60–90s) instead of failing on runner quirks. |
| D5 | Failure diagnostics contract | Every QEMU job uploads an artifact bundle (`if: always()`): QEMU `serial.log`, `docker logs` of FastFarm, `GET /api/v1/logs`, `GET /api/v1/nodes`, `GET /api/v1/pxe/health`, and `ip a` / `ip route` / `iptables-save` inside `ff-net`. | Eliminates blind debugging; both humans and agents can read the exact iPXE/kernel/initramfs/dnsmasq failure directly from the failed CI run. |
| D6 | Linux `netns` integration test isolation | Go tests tagged `//go:build linux && integration` under `internal/dhcp/integration_linux_test.go`, skipped unless `FF_RUN_NETNS_TESTS=1` and running as root (`os.Geteuid() == 0`). Executed inside a fresh `unshare -n` namespace. | `go test ./...` stays 100% unprivileged and macOS-safe; heavy CI runs `sudo unshare -n env FF_RUN_NETNS_TESTS=1 go test -v -race -tags=integration ./internal/dhcp/...`. |
| D7 | Known risk to probe first | Explicitly test **unconfigured NIC (`FF_DHCP_CIDR` assigned by FastFarm) during guardrail-4 `ProbeConflict`** in Track A. | `internal/dhcp/probe_linux.go` currently sends `255.255.255.255:67` on an `AF_INET` UDP socket before `EnsureAddr` assigns an IPv4 address. Linux may reject `sendto` with `ENETUNREACH`/`EADDRNOTAVAIL` on an addressless interface; Track A will verify real kernel behavior and, if it fails, fix `probe_linux.go` right on this branch (e.g., `AF_PACKET` raw frame or link-local/temporary probe ordering). |

---

## 3. Parallel Track Breakdown & File Ownership

Tracks have strictly disjoint file ownership and can run sequentially or in parallel worktrees on branch `e2e/heavy-ci`:

### Track A — Real Linux `netns` DHCP / NAT / Rogue-DHCP Integration Tests

- **Owned paths**:
  - new `internal/dhcp/integration_linux_test.go`
  - *(only if Track A exposes a real kernel/runtime bug)*: `internal/dhcp/probe_linux.go`, `internal/dhcp/dnsmasq.go`, `internal/dhcp/nat.go`, `internal/dhcp/guardrails.go`
- **Deliverables**:
  1. `//go:build linux && integration` test suite gated on `FF_RUN_NETNS_TESTS=1` and `os.Geteuid() == 0`, designed to run inside `unshare -n`:
     - **Case 1 — Clean 2-NIC Head-Node lifecycle (unconfigured cluster NIC)**: create `wan0` (`10.99.0.2/24`, default route via `10.99.0.1`) + unconfigured `veth-cl0`/`veth-cl1` pair (both `UP`, no IPv4 on `veth-cl0`). Start `dhcp.New(...)` with `FF_DHCP_CIDR=10.77.0.1/24`, `NAT=true`. Assert:
       - Guardrails pass, `10.77.0.1/24` is assigned to `veth-cl0`.
       - Real `dnsmasq` stays running, `Health().State == "active"`.
       - Real `iptables-save` contains `FASTFARM_NAT` (MASQUERADE out `wan0`) and `FASTFARM_FWD` rules, and `/proc/sys/net/ipv4/ip_forward` is `1`.
       - Calling `svc.Close()` stops `dnsmasq` AND removes every `FASTFARM_*` chain/jump cleanly (`iptables-save` returns to clean baseline).
     - **Case 2 — Rogue DHCP server on the wire (guardrail 4)**: start a real `dnsmasq` serving `10.77.0.100–150` on the peer `veth-cl1` (`10.77.0.254/24`). Start FastFarm's `dhcp.Service` on `veth-cl0`. Assert `Start()` **fails closed** with a conflict error naming `10.77.0.254`, and leaves zero `FASTFARM_*` iptables rules behind.
     - **Case 3 — Airgapped mode (`NAT=false`, no default route)**: verify `Start()` succeeds in a netns with **no default route**, brings up `dnsmasq`, and installs zero NAT chains.
     - **Case 4 — Default-route refusal (guardrail 2)**: pointing `Interface` at `wan0` fails closed unless `AllowDefaultRoute=true`.
     - **Case 5 — Real DHCPv4 + Option 93 lease exchange**: optional `udhcpc`/raw DISCOVER on `veth-cl1` with Option 93 (`0x0007` x86_64 EFI, `0x000b` arm64 EFI, `0x0000` BIOS) asserting `dnsmasq` replies with `ipxe-x86_64.efi`, `ipxe-arm64.efi`, and `undionly.kpxe` respectively.
- **Exit Gate**:
  - `go test -race ./internal/dhcp/...` (macOS/Linux unprivileged unit tests stay green).
  - In Linux CI: `sudo unshare -n env FF_RUN_NETNS_TESTS=1 go test -v -race -tags=integration ./internal/dhcp/...`.

### Track B — QEMU/KVM Real PXE E2E Harness (`x86_64` UEFI + Legacy BIOS + `arm64` UEFI)

- **Owned paths**:
  - new `test/qemu/run-pxe-e2e.sh`
  - new `test/qemu/README.md`
- **Deliverables**:
  1. Self-contained POSIX/bash harness `test/qemu/run-pxe-e2e.sh <mode>` supporting three modes:
     - `x86_64-uefi` — `qemu-system-x86_64` + `OVMF` (`OVMF_CODE_4M.fd` + writable `OVMF_VARS_4M.fd` copy), virtio-net-pci with PXE ROM, `-nographic -serial file:<artdir>/serial.log`
     - `x86_64-bios` — `qemu-system-x86_64` + SeaBIOS + `e1000` or `virtio-net-pci` PXE ROM (`undionly.kpxe`), serial console via `-nographic -serial file:...`
     - `arm64-uefi` — `qemu-system-aarch64 -M virt` + `AAVMF` (`QEMU_EFI.fd` + writable varstore), `virtio-net-pci`, `-nographic -serial file:...`
  2. Network & container setup inside `run-pxe-e2e.sh`:
     - Generates an ephemeral Ed25519 SSH keypair (`id_ed25519` / `id_ed25519.pub`) in a temp dir.
     - Starts pause container `ff-net` from `fastfarm:e2e` (`--network=none --entrypoint sh -c 'sleep infinity'`), binds `/var/run/netns/ff-net`.
     - Creates `veth-wan-host` (`10.99.0.1/24`) ↔ `wan0` (`10.99.0.2/24`, default route via `10.99.0.1` inside `ff-net`), bridge `br-ff`, and TAP `tap-vm` enslaved to `br-ff` (with a dummy `veth-carrier` pair if needed so `br-ff` has carrier `UP` before QEMU opens `tap-vm`).
     - Starts `fastfarm:e2e` with `--privileged --network=container:ff-net`, `FF_DHCP_ENABLED=true`, `FF_DHCP_INTERFACE=br-ff`, `FF_DHCP_CIDR=10.77.0.1/24`, `FF_SSH_PUBKEY=<ephemeral pubkey>`, `FF_DATA_DIR=/data`.
     - Waits for `GET http://10.77.0.1:8080/api/v1/pxe/health` to report `tftp.state == "listening"`, `dhcp.state == "active"`, and `default-<arch>` image `ready` (from embedded bundles).
  3. Boot & end-to-end assertions (bounded timeout: 240s KVM / 420s TCG):
     - Starts QEMU inside `ip netns exec ff-net` with fixed test MAC (e.g., `52:54:00:ff:00:01`), 1536 MB RAM, 2 vCPUs, zero local disks (pure diskless PXE boot).
     - Polls `GET http://10.77.0.1:8080/api/v1/nodes` until the test MAC transitions through Discovery → `default-<arch>` → `status == "online"` with a non-empty `ip_address` in `10.77.0.0/24`.
     - Verifies derived tags include `#x86_64` or `#arm64` matching the mode.
     - Connects via `ip netns exec ff-net ssh -i id_ed25519 -o StrictHostKeyChecking=no root@<ip> uname -m` and asserts exact architecture match (`x86_64` or `aarch64`).
     - Verifies `GET /api/v1/pxe/health` counters show non-zero TFTP & iPXE requests and active DHCP lease count ≥ 1.
     - On exit (`trap ... EXIT`), ALWAYS dumps diagnostics into `<artdir>/` (`serial.log`, `fastfarm-docker.log`, `api-logs.json`, `api-nodes.json`, `api-pxe-health.json`, `net-state.txt`), stops QEMU & containers, and deletes the netns/veths cleanly.
- **Exit Gate**:
  - `sh -n` / `bash -n` and `shellcheck` clean on `test/qemu/run-pxe-e2e.sh`.
  - Live green run in `.github/workflows/e2e-heavy.yml` across all 3 modes (`x86_64-uefi`, `x86_64-bios`, `arm64-uefi`).

### Track C — Playwright Headless Web UI Smoke Suite

- **Owned paths**:
  - new `test/ui/package.json`, `test/ui/package-lock.json`, `test/ui/playwright.config.ts`, `test/ui/smoke.spec.ts`
  - *(keep Playwright devDependencies in `test/ui/` rather than `web/package.json` so `Dockerfile` Stage 1 `npm ci` stays tiny and unaffected!)*
- **Deliverables**:
  1. Standalone `test/ui/` Playwright package (`@playwright/test`, Chromium only) — zero impact on `web/` build speed or container image size.
  2. `smoke.spec.ts` running against a freshly started `fastfarm` binary (built with real `web/dist` embedded, `VITE_USE_MOCKS=false`, temp `FF_DATA_DIR`, ephemeral port):
     - Visits every nav route (`/`, `/images`, `/inventory`, `/pxe`, `/clustering`, `/logs`, `/time`) and asserts zero uncaught `pageerror`s, zero `console.error`s, and zero HTTP 5xx responses.
     - Verifies the **HealthBar** renders and saving an SSH public key persists across reload (`PUT /api/v1/settings/ssh_pubkey`).
     - Verifies **Images** page loads, opens New Image modal, validates form, and runs tag-selection preview cleanly.
     - Verifies **PXE** page renders bootfile copy targets (`undionly.kpxe`, `ipxe-x86_64.efi`, `ipxe-arm64.efi`) and DHCP guidance snippets.
     - Verifies **Clustering** page can create a cluster, toggle NVIDIA/AMD GPU Operator add-ons, and delete the cluster cleanly.
     - Verifies **Logs** and **Time** pages load real API responses and SSE status connects (`SSE: Live`).
- **Exit Gate**:
  - `cd test/ui && npm ci && npx playwright test` passes against the real compiled binary.

### Track D — Heavy CI Workflow & Docs

- **Owned paths**:
  - new `.github/workflows/e2e-heavy.yml`
  - `docs/WORK_PLAN.md` (document the heavy CI workflow + tick smoke gates once verified green)
- **Deliverables**:
  1. `.github/workflows/e2e-heavy.yml`:
     - Triggers:
       ```yaml
       on:
         push:
           branches: [staging, "e2e/**"]
         workflow_dispatch:
       ```
     - `concurrency`: cancel in-progress runs on the same branch (`group: e2e-heavy-${{ github.ref }}`, `cancel-in-progress: true`).
     - Jobs:
       1. **`dhcp-netns`** (`ubuntu-24.04`): installs `dnsmasq`, `iptables`, `iproute2`; runs `sudo unshare -n env FF_RUN_NETNS_TESTS=1 go test -v -race -tags=integration ./internal/dhcp/...`.
       2. **`ui-playwright`** (`ubuntu-24.04`): builds `web/dist` (`VITE_USE_MOCKS=false`) + `fastfarm` binary, installs Chromium via `npx playwright install --with-deps chromium`, starts `fastfarm` on a temp `FF_DATA_DIR`, runs `test/ui/` Playwright suite; uploads Playwright trace/screenshots on failure.
       3. **`bundles`** (matrix: `x86_64` on `ubuntu-24.04`, `arm64` on `ubuntu-24.04-arm`): identical `bundles-v1-*` cache key to `ci.yml` so code-only iterations hit cache immediately.
       4. **`qemu-pxe`** (`needs: [bundles]`, matrix):
          - `x86_64-uefi` on `ubuntu-24.04`
          - `x86_64-bios` on `ubuntu-24.04`
          - `arm64-uefi` on `ubuntu-24.04-arm`
          - Downloads both arch bundles into `bundles/`, builds local `fastfarm:e2e` for the runner's native arch (`docker build -t fastfarm:e2e .` — zero QEMU binfmt needed for container build!), installs `qemu-system-*` + `ovmf` / `qemu-efi-aarch64` + `iproute2` + `openssh-client`, executes `sudo bash test/qemu/run-pxe-e2e.sh <mode>`, and uploads `<artdir>/` via `actions/upload-artifact@v4` with `if: always()`.
  2. Update `docs/WORK_PLAN.md` §5/§6 once green to reference `.github/workflows/e2e-heavy.yml` and check off any smoke gates verified by real QEMU boots (clearly distinguishing virtualized KVM/QEMU gates from physical bare-metal / real GPU gates).
- **Exit Gate**:
  - Push to `e2e/heavy-ci` triggers `.github/workflows/e2e-heavy.yml` and all 4 jobs (`dhcp-netns`, `ui-playwright`, `bundles`, `qemu-pxe` × 3) pass green.

---

## 4. Batch-and-Merge Execution Workflow

1. **Develop & iterate on `e2e/heavy-ci`** (or a long-lived `staging` branch):
   - Implement Tracks A–D on `e2e/heavy-ci` and push to trigger `.github/workflows/e2e-heavy.yml`.
   - Any real-boot, `dnsmasq`, `probe_linux.go`, `iptables`, initramfs, or UI bugs exposed by the heavy runs are fixed directly as commits on `e2e/heavy-ci` and re-verified on push.
2. **Keep `main` & GHCR clean while iterating**:
   - Because `ci.yml` only pushes `ghcr.io/svyourmom/fastfarm:latest` on `main`, zero broken images are published during debugging.
3. **Merge once green**:
   - Once all heavy CI jobs + standard `ci.yml` pass on `e2e/heavy-ci`, open a PR (or merge) into `main` so all fixes land together cleanly and trigger a single multi-arch GHCR release.
   - Afterwards, whenever you stack future changes on `staging` or any `e2e/*` branch—or click **Run workflow** (`workflow_dispatch`)—the full heavy suite runs on demand.

---

## 5. Risks & Mitigations

| Risk | Mitigation |
| :--- | :--- |
| `probe_linux.go` fails `sendto(255.255.255.255:67)` on an addressless `br-ff` before `EnsureAddr` runs (D7) | Track A specifically tests unconfigured-NIC startup in a real Linux netns; if Linux returns `ENETUNREACH`/`EADDRNOTAVAIL`, we fix `probe_linux.go` cleanly on this branch before merging to `main`. |
| `ubuntu-24.04-arm` runner lacks `/dev/kvm` | `run-pxe-e2e.sh` detects `/dev/kvm` dynamically and falls back to QEMU TCG with a higher timeout (420s) so `arm64-uefi` still completes reliably. |
| OVMF / AAVMF firmware paths differ slightly across Ubuntu versions | `run-pxe-e2e.sh` probes standard Debian/Ubuntu paths (`/usr/share/OVMF/OVMF_CODE_4M.fd`, `/usr/share/OVMF/OVMF_CODE.fd`, `/usr/share/AAVMF/AAVMF_CODE.fd`, `/usr/share/qemu-efi-aarch64/QEMU_EFI.fd`) and fails fast with a clear message if none exist. |
| SeaBIOS `virtio-net` PXE ROM missing or flaky under older QEMU | Package `ipxe-qemu` (standard Ubuntu dependency of `qemu-system-x86`) provides both `e1000` and `virtio-net` PXE ROMs; `run-pxe-e2e.sh` asserts the ROM exists and logs QEMU `-boot order=n,menu=off` serial output on failure. |
| `br-ff` has `NO-CARRIER` before QEMU opens `tap-vm`, causing `dnsmasq` or `probe_linux.go` quirks | Attach a lightweight `veth-dummy-a`/`veth-dummy-b` pair (both `UP`) to `br-ff` during setup so bridge carrier is unconditionally `UP` before FastFarm starts. |
| `docker build` in `qemu-pxe` pulls base images from Docker Hub | All base images in `Dockerfile` already point at `public.ecr.aws/docker/library/*` (no Docker Hub pulls). |
| Playwright slows down `Dockerfile` Stage 1 (`web/`) | Playwright lives exclusively in `test/ui/`, completely isolated from `web/package.json`. |

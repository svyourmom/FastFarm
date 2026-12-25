# Plan: Fix Cluster Clock Skew Sync (NTP + Relay Mode), BusyBox Quantization False Positives & `/time` Remediation UX/Docs

> **Status**: ✅ **Implemented** — Tracks 0, A, B, and C merged to `main` (`d505990`); verified by local `go test -race -count=1`, `shellcheck`, `web` typecheck/build, and Heavy E2E (`e2e-heavy.yml`, run `51826777701`, 7/7 jobs green). Post-merge `svyourmom/fastfarm-images` sync follows immediately in one combined pass with [k8s-readiness-and-path-fix.md](./k8s-readiness-and-path-fix.md).
> **Scope**:
> - **FastFarm repo** (`e2e/clock-skew-fix`): `internal/core/{dto,clock,clock_test}.go`, `internal/api/{time_handlers,time_handlers_test}.go`, `discovery/{fastfarm-ready.sh,scan.sh,agents_test.go}`, `packaging/default-image/{fastfarm-ready.sh,Containerfile}`, `web/src/{api/types.ts,api/mocks.ts,pages/TimePage.tsx}`, `test/e2e/audit_contracts_test.go`, `test/ui/smoke.spec.ts`, `docs/{GETTING_STARTED,KUBERNETES,UI_LAYOUT,DESIGN_SPEC}.md`, `docs/website/{troubleshooting,kubernetes,getting-started}.html`.
> - **Post-merge sync in `svyourmom/fastfarm-images`** (combined with Track D of [k8s-readiness-and-path-fix.md](./k8s-readiness-and-path-fix.md)): sync updated `k8s-agent.sh` + `fastfarm-ready.sh` + `/sbin/init` `PATH` across all 8 recipes in one clean pass.

---

## 1. Problem Summary (Verified Live)

Live inspection of `/time` on a 4-node cluster (`-778ms`, `-783ms`, `-1.1s`, `-1.2s`, all amber **`skewed`**) exposed four bugs plus a UX/documentation gap:

1. **BusyBox `ntpd` is invoked with the wrong CLI syntax (`-p` flag missing):**
   - `discovery/fastfarm-ready.sh` runs `timeout 10 "$ntp_bin" -n -q "$srv" 2>/dev/null || true`.
   - BusyBox `ntpd` (Alpine Linux) requires **`-p "$srv"`** (`ntpd -n -q -p "$srv"`). Passing `"$srv"` as a positional argument exits immediately with a usage error (silenced by `2>/dev/null`), so **even with upstream NTP servers configured on `/time`, Alpine nodes never sync**.
   - On Ubuntu 24.04 recipes (`ubuntu-24.04`, `k8s-nvidia`, `k8s-rocm`), `ntpd` is not on `PATH` at all, even though `/bin/busybox` is installed and provides `busybox ntpd -n -q -p "$srv"`.
2. **Default "Relay Mode" (empty `ntp_servers`) performs zero clock sync:**
   - By default `time_ntp_servers` is empty. `/time` describes this as *"relay mode"*, yet FastFarm serves no NTP and `GET /api/v1/nodes/{mac}/time-config` returns `"ntp_servers":[]`, so `apply_time_config()` skips clock stepping completely. Every node stays on its raw BIOS/UEFI RTC time.
3. **BusyBox 1-second timestamp truncation vs `ClockSkewThresholdMS = 500 ms` triggers >50% false-positive skew:**
   - Alpine BusyBox compiles without `CONFIG_FEATURE_DATE_NANO`, so `date +%s%3N` fails and `now_ms()` in `discovery/fastfarm-ready.sh` and `discovery/scan.sh` emits `${s}000` (floored by `0` to `-999 ms`, plus ~20–200 ms shell/HTTP latency).
   - Against `ClockSkewThresholdMS = 500` (`internal/core/dto.go`), even a **0 ms perfectly synced** Alpine node reports `-501 ms` to `-1200 ms` and flags amber **`skewed`**.
4. **No remediation UX on `/time` and no user guide for resolving skew:**
   - When nodes are skewed, `/time` gives no explanation of how to fix skew and offers no inline reboot trigger — causing operators to mistakenly check **Write system time to the hardware RTC**, which does not fix skew unless NTP or relay sync actually stepped the OS clock first.
   - Neither `docs/` nor `docs/website/` has a clear step-by-step **"Fixing Clock Skew"** guide.

### Explicit Non-Goals
- **No UDP/123 NTP server daemon inside FastFarm:** Relay mode syncs nodes cleanly over the existing HTTP `GET /api/v1/nodes/{mac}/time-config` endpoint (`server_time_ms`) — zero extra host ports, zero port-123 conflicts with host `chronyd`/`systemd-timesyncd`, and works in airgapped LANs.
- **No live mid-flight clock stepping on running Kubernetes nodes:** Clock stepping stays boot-time-only (applied before `k3s` / workloads run), paired with FastFarm's one-shot **Reboot OS** control directly on `/time` so operators apply settings cleanly without crashing `etcd`.
- **No schema migrations (`001_init.sql` and `docs/DESIGN_SPEC.md §6` untouched)** and **no new HTTP routes** (`test/e2e/audit_routes_test.go` stays at `52` server / `38` client routes).

---

## 2. Key Design Decisions

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| D1 | Relay-mode & NTP-fallback HTTP clock step | Add `ServerTimeMS int64` (`json:"server_time_ms,omitempty"`) to `core.TimeConfigDTO`, populated from `s.now().UnixMilli()` in `handleNodeTimeConfig`. In `fastfarm-ready.sh`: try each configured NTP server via `ntpd -n -q -p "$srv"` (falling back to `busybox ntpd -n -q -p "$srv"` when `ntpd` is not on `PATH`); if `ntp_servers` is empty (relay mode) **or** every NTP server fails, step the in-RAM clock to `server_time_ms` via `"$date_bin" -u -s "@$sec"` (`FF_DATE_BIN` test hook, default `date`). | Makes default relay mode and airgapped LANs actually sync nodes to the FastFarm host clock out of the box with zero extra ports or host `ntpd` conflicts, while real NTP servers still take precedence whenever configured and reachable. |
| D2 | Fix BusyBox 1-second quantization & skew threshold | (1) In `now_ms()` (`discovery/fastfarm-ready.sh` and `discovery/scan.sh`), emit `${s}500` (1-second bucket midpoint) instead of `${s}000` when `date +%s%3N` is unsupported. (2) Raise `ClockSkewThresholdMS` in `internal/core/dto.go` from `500` → **`2000`** (`±2 s`). | Combined BusyBox `date -u -s "@$sec"` (relay mode) + BusyBox `date +%s` reporting + HTTP jitter can reach `~1.0–1.5 s` even on a cleanly synced node. `±2000 ms` eliminates false-positive flapping on Alpine/BusyBox while still catching every real BIOS/CMOS/local-RTC drift (seconds/minutes/hours) well before `etcd` or TLS are affected. |
| D3 | Inline **Reboot OS** action on `/time` | Add `RebootRequested bool` (`json:"reboot_requested,omitempty"`) to `core.NodeClockDTO` (populated from `n.RebootRequested` in `handleGetTime`). In `TimePage.tsx`, add an **Action** column to **Node clocks** offering **Reboot OS** (with the same **Reboot OS (in-band)?** `ConfirmDialog`) or amber **Queued** + **Cancel** for Online nodes, reusing existing `rebootNode` / `cancelNodeReboot` client helpers. | Lets an operator save time settings and soft-reboot skewed Online nodes in two clicks right from `/time`, without hunting across pages and without adding new API endpoints. |
| D4 | Contract audit counts (exact) | `test/e2e/audit_contracts_test.go`: `NodeClockDTO` `11 → 12` (`reboot_requested?: boolean`), `TimeConfigDTO` `3 → 4` (`server_time_ms?: number`). `audit_routes_test.go`: unchanged (`52` server, `38` client). | Keeps Go↔TS wire parity enforced cleanly. |
| D5 | Actionable `/time` remediation guidance | Render a dynamic amber **"How to resolve clock skew"** guidance card above **Node clocks** whenever any node has `reported && !synced` or non-empty `issues`, covering: (1) relay mode vs upstream NTP, (2) hours-off BIOS/Windows local-time RTC → opt-in `#rtc-sync` for one boot, (3) saving settings and clicking **Reboot OS** (plus rebuilding older custom images if needed). Also clarify on the RTC checkbox that it only persists an already-synced clock to BIOS and does not fix skew on its own. | Directly eliminates operator confusion on `/time` (including accidental toggling of the hardware RTC switch). |
| D6 | Zero single quotes & 3-way `fastfarm-ready.sh` parity | Keep zero `'` characters and `shellcheck -s sh` clean in `discovery/fastfarm-ready.sh` and `discovery/scan.sh`; keep `packaging/default-image/{fastfarm-ready.sh,Containerfile}` byte-identical (`TestDefaultImageReadyScriptSync`). | Required for single-quoted `RUN printf` embedding in `Containerfile`s. |

---

## 3. Implementation Tracks & File Ownership

Execute on branch **`e2e/clock-skew-fix`** so pushing triggers `.github/workflows/e2e-heavy.yml` (native dual-arch default-image rebuilds + 3 QEMU PXE boots + `dhcp-netns` + Playwright UI smoke).

### Track 0 — Contract Freeze (Serial)
- **Owned files**:
  - `internal/core/dto.go` (`ClockSkewThresholdMS = 2000`; add `RebootRequested bool` to `NodeClockDTO`; add `ServerTimeMS int64` to `TimeConfigDTO`)
  - `web/src/api/types.ts` (mirror `reboot_requested?: boolean` on `NodeClockDTO` and `server_time_ms?: number` on `TimeConfigDTO`)
  - `test/e2e/audit_contracts_test.go` (`NodeClockDTO` `11 → 12`, `TimeConfigDTO` `3 → 4`)

### Track A — Backend Clock Threshold & Time Handlers (`internal/core/`, `internal/api/`)
- **Owned files**:
  - `internal/core/clock.go`, `internal/core/clock_test.go`
  - `internal/api/time_handlers.go`, `internal/api/time_handlers_test.go`
- **Deliverables**:
  1. Update `internal/core/clock_test.go`:
     - Update the hardcoded `"clock skew +2500ms exceeds ±500ms"` expectation to `±2000ms` (and verify `±1200ms` is now `synced`, while `±2500ms` is `skewed`).
  2. Update `internal/api/time_handlers.go`:
     - In `handleGetTime`: set `RebootRequested: n.RebootRequested` on each `core.NodeClockDTO`.
     - In `handleNodeTimeConfig`: set `ServerTimeMS: s.now().UnixMilli()` on `core.TimeConfigDTO`.
  3. Update `internal/api/time_handlers_test.go`:
     - Assert `GET /api/v1/nodes/{mac}/time-config` returns `server_time_ms` matching the server clock (`WithNow`).
     - Assert `GET /api/v1/time` exposes `reboot_requested` on `NodeClockDTO` and treats `±1200ms` as synced while `±2500ms` remains skewed.

### Track B — Agent Clock Sync & Quantization Fix (`discovery/` + `packaging/default-image/`)
- **Owned files**:
  - `discovery/fastfarm-ready.sh`
  - `discovery/scan.sh`
  - `discovery/agents_test.go`
  - `packaging/default-image/fastfarm-ready.sh`
  - `packaging/default-image/Containerfile`
- **Deliverables**:
  1. **`discovery/scan.sh` & `discovery/fastfarm-ready.sh` (`now_ms()`):**
     - When `date +%s%3N` does not yield 13 digits (BusyBox 1-second resolution), emit `${s}500` instead of `${s}000`.
  2. **`discovery/fastfarm-ready.sh`:**
     - Add `FF_DATE_BIN` env override (default `date`, test hook for asserting HTTP relay clock-step calls without needing `CAP_SYS_TIME`).
     - In `fetch_time_config()`: also parse `"server_time_ms":<digits>` into `ff_server_time_ms` (pure POSIX `sed`, zero single quotes).
     - In `apply_time_config()`:
       - Track `synced=0`.
       - If `ff_ntp_servers` is non-empty:
         - Resolve NTP runner: if `command -v "$ntp_bin" >/dev/null 2>&1` use `"$ntp_bin"`; else if `[ "$ntp_bin" = "ntpd" ]` and `command -v busybox >/dev/null 2>&1` use `busybox ntpd`.
         - For each server `$srv`, run **with `-p "$srv"`**:
           `timeout 10 ... -n -q -p "$srv"` (or without `timeout` if absent). If any server exits `0`, set `synced=1` and break (no need to stall on remaining fallback peers once synced!). Log a concise stderr warning if all configured NTP servers fail.
       - **Relay mode / NTP-unreachable fallback:** if `[ "$synced" != "1" ]` and `ff_server_time_ms` is numeric (`>= 1000000000000`), derive rounded UTC seconds `srv_sec=$(( (ff_server_time_ms + 500) / 1000 ))` (cuts stepping quantization error in half, from `0..999 ms` to `±500 ms`) and step the in-RAM clock via `"$date_bin" -u -s "@$srv_sec" >/dev/null 2>&1` (supported identically by Alpine BusyBox `date` and GNU coreutils `date`; setting `synced=1` on success and logging to stderr on failure without failing boot).
       - Apply `export TZ="$ff_default_tz"` when non-empty.
       - If `ff_rtc_sync = 1`: run `"$hwclock_bin" --systohc --utc` (now persisting the actually synced clock!).
     - Keep **zero `'` characters** and `shellcheck -s sh` clean.
     - Sync byte-for-byte to `packaging/default-image/fastfarm-ready.sh` and regenerate the `RUN printf '%s\n' ... > /usr/local/bin/fastfarm-ready` chunks in `packaging/default-image/Containerfile` (keeping header chunk line-range comment accurate and `TestDefaultImageReadyScriptSync` green).
  3. **`discovery/agents_test.go`:**
     - Keep `postServer`'s default empty `timeResp` without `server_time_ms` so unrelated tests never invoke the host `date -u -s` binary.
     - Update existing `TestReadyShAppliesTimeConfig` (which uses a fake `ntpd`) to verify `-n -q -p 10.0.0.9` is passed to `FF_NTPD_BIN`!
     - Add subtests / tests covering:
       - **Relay mode HTTP clock step:** `time-config` returns `{"ntp_servers":[],"default_tz":"UTC","rtc_sync":false,"server_time_ms":1798212457600}` → asserts `FF_DATE_BIN` was invoked with `-u -s @1798212458` (rounded to nearest second) and `FF_NTPD_BIN` was not invoked.
       - **NTP failure falls back to `server_time_ms`:** `FF_NTPD_BIN` exits `1` → asserts `FF_DATE_BIN` was invoked with `-u -s @<sec>`.
       - **NTP success skips HTTP `date -s` fallback:** `FF_NTPD_BIN` exits `0` → asserts `FF_DATE_BIN` was NOT invoked with `-s`.

### Track C — `/time` Remediation UX, Playwright Smoke & User Docs (`web/`, `test/ui/`, `docs/`)
- **Owned files**:
  - `web/src/api/mocks.ts`
  - `web/src/pages/TimePage.tsx`
  - `test/ui/smoke.spec.ts`
  - `docs/{GETTING_STARTED,KUBERNETES,UI_LAYOUT,DESIGN_SPEC}.md`
  - `docs/website/{troubleshooting,kubernetes,getting-started}.html`
- **Deliverables**:
  1. **`web/src/api/mocks.ts`:**
     - Include `reboot_requested: n.reboot_requested` in `mockApi.getTime()`'s `NodeClockDTO` rows and update mock skew threshold to `2000` ms (`±2s`) so mock mode matches the real backend.
  2. **`web/src/pages/TimePage.tsx`:**
     - Update `UpstreamCard` helper copy: accurately explain that in **relay mode** (empty NTP list), nodes step their in-RAM clock from FastFarm's host clock over HTTP at boot, and configuring upstream NTP servers (`pool.ntp.org`, `time.cloudflare.com`, or LAN router IP) switches nodes to NTP (`ntpd -n -q -p`) with HTTP relay fallback.
     - Clarify the **Write system time to the hardware RTC (opt-in)** checkbox text: explain it only persists the synced OS time to BIOS/UEFI (useful for nodes skewed by whole hours from Windows local-time RTCs) and does **not** sync clocks on its own without NTP or relay sync.
     - Add a **`SkewResolutionCard`** (rendered whenever any row has `(r.reported && !r.synced) || r.issues.length > 0`) above **Node clocks** with concise, numbered steps:
       1. **Verify time source:** In relay mode, verify the FastFarm host's own clock is accurate (`timedatectl` / host NTP); for sub-second precision, add upstream NTP servers above and click **Save settings**.
       2. **Hours-off BIOS clock (optional):** If skew is a multiple of 1 hour (e.g., `-5h`/`-6h` from Windows local-time RTC), enable hardware RTC sync globally or tag that node `#rtc-sync` for one boot, then turn it back off.
       3. **Apply on boot:** Time settings apply when a node boots — click **Reboot OS** on any Online skewed node below (or power-cycle offline nodes). If a custom image predates this update, click **Sync All → Rebuild** on the **Images** page first.
     - Add an **Action** column to `ClockTable` for Online nodes:
       - If `r.reboot_requested`: amber `Queued (≤30s)` pill + **Cancel** button (`cancelNodeReboot`).
       - Else if `r.status === 'online'` and `(!r.synced || r.issues.length > 0)`: **Reboot OS** button opening the standard `ConfirmDialog` titled **`Reboot OS (in-band)?`** (same soft in-band agent wording as `InventoryPage.tsx`, distinct from BMC/IPMI).
       - Else: `—`.
     - Sync `SettingsCard` local state if server settings change externally (keep `dirty` guard clean).
  3. **`test/ui/smoke.spec.ts`:**
     - Add a Playwright smoke test on `/time` verifying:
       - A node reporting a `±5000 ms` clock offset appears **`skewed`**, renders the **"How to resolve clock skew"** guidance banner, and exposes an enabled **Reboot OS** action (which opens **`Reboot OS (in-band)?`**, queues the reboot, shows **Cancel**, and cancels cleanly).
       - A follow-up `/ready` heartbeat within `±2000 ms` (e.g., `-1000 ms` or `0 ms`) flips the node to **`synced`** and hides the skew banner.
  4. **User Documentation (repo docs + static website):**
     - `docs/GETTING_STARTED.md`: add a clear **"Time Sync & Fixing Clock Skew"** subsection covering relay mode vs upstream NTP, the `±2 s` threshold, diagnosing hours-off BIOS local-time RTCs (`#rtc-sync`), and applying fixes via **Reboot OS**.
     - `docs/website/troubleshooting.html`: add a dedicated **"Time & clock skew"** section (symptom-by-symptom: all nodes skewed in relay mode / host clock drift / hours-off local-time BIOS RTC / upstream NTP unreachable / custom image not syncing).
     - `docs/website/getting-started.html`: expand the `/time` bullet to mention HTTP relay sync, upstream NTP, and inline **Reboot OS** remediation.
     - `docs/KUBERNETES.md` & `docs/website/kubernetes.html`: expand the clock-skew troubleshooting row with concrete fix steps and link to `/time` / troubleshooting guide.
     - `docs/UI_LAYOUT.md §4.7` & `docs/DESIGN_SPEC.md §9.5` (strictly outside frozen §6 DDL and pinned startup banners!): document HTTP relay-mode sync (`server_time_ms`), `±2 s` threshold, skew resolution card, and inline **Reboot OS** controls on `/time`.

---

## 4. End-to-End Verification Gates

1. **Fast automated gate (`ci.yml` + local):**
   - `gofmt -l .`, `go vet ./...`, `sh packaging/check-discovery-drift.sh`
   - `sh -n discovery/fastfarm-ready.sh discovery/scan.sh`
   - `shellcheck -s sh discovery/fastfarm-ready.sh discovery/scan.sh packaging/default-image/fastfarm-ready.sh`
   - `go test -race -count=1 ./...` (including `audit_ddl_test.go`, `audit_contracts_test.go`, `audit_routes_test.go`, `TestDefaultImageReadyScriptSync`, `TestClockSynced`, `TestClockIssues`, `TestNodeTimeConfig`, `TestReadyShAppliesTimeConfig`)
   - `cd web && npm run typecheck && VITE_USE_MOCKS=false npm run build` + zero mock strings in `web/dist/assets/`
2. **Heavy E2E gate (`e2e-heavy.yml` on branch `e2e/clock-skew-fix`):**
   - All 7 jobs green (`bundles` `x86_64` + `arm64`, `qemu-pxe` `x86_64-uefi` + `x86_64-bios` + `arm64-uefi`, `dhcp-netns`, and `ui-playwright` including the new `/time` skew-remediation test).
3. **Post-merge `svyourmom/fastfarm-images` sync & live-hardware check:**
   - Sync both `k8s-agent.sh` (from `k8s-readiness-and-path-fix`) and `fastfarm-ready.sh` (with NTP `-p`, HTTP relay fallback, `${s}500` midpoint, `k8s-state`, and `/dev/tty0` banner) + `x86_64/k8s/Containerfile` `/sbin/init` `PATH` into `svyourmom/fastfarm-images`.
   - Rebuild `k8s-x86_64`, reboot all 4 cluster nodes via **Reboot OS**:
     - `/time` shows all 4 nodes green **`synced`** (both in relay mode and with upstream NTP configured).
     - `/clustering` shows `ready` (`3 / 3 workers joined`), every member's `k3s node` name + `ready` badge, and working **Download kubeconfig**.

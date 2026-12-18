# Plan: Built-In DHCP, DNS & NAT Gateway (2-NIC Head-Node Mode)

> **Status**: 🔧 **Implemented (Rev 1)** — Tracks 0, A–D complete on branch `feat/builtin-dhcp-gateway` (pending review/merge); the §4 end-to-end live verification gates run post-merge on real 2-NIC hardware.
> **Normative User Guide**: [docs/DHCP_GATEWAY.md](../DHCP_GATEWAY.md)
> **Scope**: [docs/DESIGN_SPEC.md §9.1](../DESIGN_SPEC.md#91-dual-network-support--built-in-dhcpnat-gateway) · [docs/WORK_PLAN.md §6](../WORK_PLAN.md#6-post-mvp-execution-queue) · [docs/UI_LAYOUT.md §4.4](../UI_LAYOUT.md#44-pxe-management-pxe) · `docs/website/`.

---

## 1. Goal

Add an **opt-in Head-Node Mode** (`FF_DHCP_ENABLED=true`, strictly **off by default**) so a 2-NIC Linux host running FastFarm can manage an isolated bare-metal cluster switch with **zero router DHCP configuration**:

1. FastFarm binds a managed **`dnsmasq`** subprocess strictly to an operator-specified cluster NIC (`FF_DHCP_INTERFACE`, never auto-detected) serving DHCPv4, RFC 4578 Option 93 mixed-arch PXE bootfiles (`undionly.kpxe`, `ipxe-x86_64.efi`, `ipxe-arm64.efi`), and DNS forwarding.
2. FastFarm optionally configures the cluster NIC's static IPv4 (`FF_DHCP_CIDR`, e.g. `10.77.0.1/24`) if not already assigned by the host OS.
3. FastFarm configures kernel IPv4 forwarding + scoped NAT masquerade (`FF_DHCP_INTERFACE` → `FF_DHCP_UPSTREAM`, enabled by default in DHCP mode and toggleable off via `FF_DHCP_NAT=false` for airgapped labs), handling hosts where Docker sets the `FORWARD` chain policy to `DROP` and cleaning up its own rules on shutdown.
4. Hard safety guardrails refuse to start DHCP if `FF_DHCP_INTERFACE` is empty, carries the host's default route, overlaps the upstream subnet, or has an existing DHCP server answering on the wire.
5. **Staged Website & Doc Polish (carried into this MR)**: adds the full Docker Compose `FF_*` configuration table to `docs/website/getting-started.html`, adds the Head-Node Mode guide to `docs/website/pxe-setup.html`, fixes the `550-open` → `580-open` typo in `docs/website/kubernetes.html`, and syncs the merged status headers in `docs/KUBERNETES.md`, `docs/PLANS/kubernetes-gpu-operators.md`, and `docs/WORK_PLAN.md`.

**Explicit non-goals for this slice:**

- **ProxyDHCP mode** (single-NIC shared LAN without handing out IP leases) — explicitly out of scope per design decision (2026-12-18).
- **DHCPv6 / SLAAC / IPv6 PXE** — IPv4 only, matching FastFarm's TFTP/HTTP/Discovery stack.
- **Static MAC→IP DHCP reservations managed from the Web UI** — leases are dynamic and persisted in `/data/dhcp/dnsmasq.leases`; reservations can be a clean follow-up slice if needed.
- **Interactive vendor router API integrations** (UniFi/pfSense/MikroTik APIs) — separate roadmap item.

### Key Design Decisions (Resolved)

| # | Decision | Choice | Rationale |
| :--- | :--- | :--- | :--- |
| **D1** | Scope of network mode | **Full built-in DHCP + DNS + NAT only** (2-NIC isolated cluster head node, off by default via `FF_DHCP_ENABLED=false`). No ProxyDHCP in this slice. | Keeps the UX and failure modes unambiguous: either your router owns DHCP/PXE (default) or FastFarm owns an isolated cluster NIC end-to-end. |
| **D2** | DHCP/DNS engine | **Managed `dnsmasq` subprocess** (installed via `apk add dnsmasq` in `Dockerfile`, ~400 KB), with TFTP **disabled** inside `dnsmasq`. | Battle-tested DHCPv4 + RFC 4578 Option 93 mixed-arch tagging + DNS forwarding + persistent lease file (`/data/dhcp/dnsmasq.leases`) with zero custom protocol bugs. Keeping TFTP disabled in `dnsmasq` preserves FastFarm's embedded Go TFTP server so every RRQ/OACK stays in the Live PXE Activity Feed and `/logs`. |
| **D3** | Cluster NIC IP assignment | **Auto-configure via `FF_DHCP_CIDR` when set** (e.g. `10.77.0.1/24` via `ip addr replace` + `ip link set up`), or validate and reuse the existing IPv4 on `FF_DHCP_INTERFACE` if `FF_DHCP_CIDR` is unset. | Gives true zero-host-config bring-up when desired while still supporting operators who manage interface IPs declaratively in Netplan / `systemd-networkd`. |
| **D4** | Dual-NIC boot address resolution | When `FF_DHCP_ENABLED=true`, FastFarm's PXE `next-server`, `autoexec.ipxe`, `FF_SERVER`, and asset URLs automatically resolve to **`FF_DHCP_INTERFACE`'s IP** (`10.77.0.1`), while the HTTP server continues listening on `0.0.0.0:<FF_HTTP_PORT>` so the Web UI remains reachable on the upstream NIC (`192.168.1.10:8080`). | Prevents nodes on the isolated cluster switch from being handed an unreachable upstream IP (`192.168.1.10`) in their boot scripts while keeping laptop UI access seamless. |
| **D5** | Five mandatory safety guardrails | Startup aborts DHCP (fail-closed) if: (1) `FF_DHCP_INTERFACE` is empty; (2) `FF_DHCP_INTERFACE` carries the host's default route `0.0.0.0/0` (unless `FF_DHCP_ALLOW_DEFAULT_ROUTE=true`); (3) cluster subnet overlaps upstream NIC subnet; (4) a 2-second `DHCPDISCOVER` probe sent out `FF_DHCP_INTERFACE` (`SO_BINDTODEVICE`) receives any `DHCPOFFER` (unless `FF_DHCP_SKIP_CONFLICT_CHECK=true`); (5) `dnsmasq` always runs with `--interface=<iface> --bind-interfaces --except-interface=lo --listen-address=<cluster-ip>`. | Makes accidental rogue DHCP on a home/office LAN practically impossible and avoids port 53 conflicts with host `systemd-resolved` (`127.0.0.53`). |
| **D6** | NAT masquerade & forwarding | Managed in dedicated firewall chains (`FASTFARM_POSTROUTING` in `nat` table, `FASTFARM_FORWARD` in `filter` table via `iptables` / `iptables-nft`, falling back gracefully if `FF_DHCP_NAT=false`). Enables `net.ipv4.ip_forward=1`, explicitly allows `cluster ↔ upstream` forwarding (critical because Docker sets `FORWARD` default policy to `DROP`), and **flushes/unlinks its dedicated chains on shutdown**. | Never clobbers host or Docker firewall rules, works out of the box on Docker hosts with `FORWARD DROP`, and leaves the host clean when the container stops. |
| **D7** | Subprocess injection & testability | All host-mutating operations (`ip`, `iptables`, `dnsmasq`, `/proc/sys/net/ipv4/ip_forward`, raw-socket conflict probe) sit behind small injectable interfaces in a new `internal/dhcp` package (mirroring `internal/builder.CommandRunner` and `internal/gitsync`), so the entire guardrail, config-generation, lease-parsing, and NAT lifecycle suite unit-tests hermetically with `go test -race` and zero root/network privileges. | Keeps CI fast, deterministic, and rootless while guaranteeing every safety check and rollback path has regression coverage. |

---

## 2. Concrete Gaps Addressed

| Priority | Area | Gap | Fix |
| :--- | :--- | :--- | :--- |
| **P0** | Networking (`internal/dhcp`) | Operators without configurable routers (or building isolated rack/bench switches) cannot boot nodes without manually setting up `dnsmasq` + NAT on the Linux host. | Managed `dnsmasq` DHCP/Option-93/DNS service + scoped IPv4 NAT masquerade + `FF_DHCP_CIDR` interface setup, off by default. |
| **P0** | Safety | Enabling a host-network DHCP server on the wrong NIC breaks an entire LAN. | 5 fail-closed guardrails (off by default, explicit NIC, default-route refusal, subnet-overlap refusal, 2 s `DHCPDISCOVER` conflict probe, strict `bind-interfaces`). |
| **P0** | Boot routing (`cmd/fastfarm`) | Single-NIC `pxe.Detect()` picks the default-route IP; on a 2-NIC head node that IP is on the upstream NIC, not the cluster switch. | When `FF_DHCP_ENABLED=true`, bind PXE/boot `next-server` + `FF_SERVER` to the cluster NIC IP while reporting both management and cluster IPs in the startup banner & health DTO. |
| **P1** | Packaging (`Dockerfile`) | Runtime image lacks `dnsmasq` and `iptables` (`iproute2` / `ip` check needed too). | Install `dnsmasq`, `iptables`, `iproute2` in Stage 4 runtime image; update `docker-compose.yml` comments with `NET_ADMIN`/`NET_RAW` + optional `FF_DHCP_*` reference. |
| **P1** | API & Web UI (`PxePage.tsx`) | PXE health DTO has no visibility into built-in DHCP status, active leases, NAT state, or dual-NIC info. | Additive `DHCP *DHCPHealthDTO` on `core.PXEHealth` + `GET /api/v1/dhcp/leases` (or embedded in health/leases); new **Built-In DHCP & Gateway** card + live leases table on `PxePage.tsx`. |
| **P2** | Docs & Website | Website lacks a consolidated Docker Compose `FF_*` config table, has a `550→580` typo on `kubernetes.html`, 3 docs still say Slice B is "pending review/merge", and Head-Node Mode needs clear website docs. | Update `docs/website/{getting-started,pxe-setup,kubernetes}.html`, `docs/GETTING_STARTED.md`, `docs/KUBERNETES.md`, `docs/UI_LAYOUT.md`, `docs/DESIGN_SPEC.md`, `docs/WORK_PLAN.md`. |

---

## 3. Parallel Track Breakdown & File Ownership

**Track 0** lands first (serial contract freeze). **Tracks A–E** then have strictly disjoint per-file ownership and can run in parallel worktrees.

### Track 0 — Contract Freeze *(Serial; merges before Tracks A–E fan out)*

- **Owned paths**:
  - `internal/core/dto.go`
  - `internal/core/ports.go`
  - `web/src/api/types.ts`
- **Deliverables**:
  1. `internal/core/dto.go` (all additive, `omitempty` so single-NIC / `FF_DHCP_ENABLED=false` payloads stay backwards-compatible):
     ```go
     type DHCPLeaseDTO struct {
         MAC       string    `json:"mac"`
         IP        string    `json:"ip"`
         Hostname  string    `json:"hostname,omitempty"`
         ExpiresAt time.Time `json:"expires_at"`
     }
     type DHCPHealthDTO struct {
         Enabled       bool           `json:"enabled"`
         Status        string         `json:"status"` // disabled | active | error
         Error         string         `json:"error,omitempty"`
         Interface     string         `json:"interface,omitempty"`
         CIDR          string         `json:"cidr,omitempty"`
         RangeStart    string         `json:"range_start,omitempty"`
         RangeEnd      string         `json:"range_end,omitempty"`
         LeaseTime     string         `json:"lease_time,omitempty"`
         NATEnabled    bool           `json:"nat_enabled"`
         NATStatus     string         `json:"nat_status,omitempty"` // disabled | active | error
         UpstreamIface string         `json:"upstream_interface,omitempty"`
         UpstreamIP    string         `json:"upstream_ip,omitempty"`
         DNSAddress    string         `json:"dns_address,omitempty"`
         LeaseCount    int            `json:"lease_count"`
         Leases        []DHCPLeaseDTO `json:"leases,omitempty"`
     }
     ```
     Add `DHCP *DHCPHealthDTO` (`json:"dhcp,omitempty"`) to `core.PXEHealth`.
  2. `internal/core/ports.go`: add optional `DHCPHealthProvider` interface (`Health() *DHCPHealthDTO`).
  3. `web/src/api/types.ts`: mirror `DHCPLeaseDTO`, `DHCPHealthDTO`, and `PXEHealth.dhcp?: DHCPHealthDTO`.
- **Exit Gate**: `gofmt -l .`, `go vet ./...`, `go test -race ./internal/core/...`, `cd web && npm run typecheck`.

### Track A — `internal/dhcp` Package (Guardrails, `dnsmasq`, NAT, Leases)

- **Owned paths**:
  - `internal/dhcp/config.go` *(new)*
  - `internal/dhcp/guardrails.go` *(new)* — default-route check, subnet-overlap check, 2 s `DHCPDISCOVER` probe (raw UDP socket with `SO_BINDTODEVICE` on Linux, stubbed on non-Linux)
  - `internal/dhcp/dnsmasq.go` *(new)* — deterministic `dnsmasq.conf` renderer (Option 93 mixed-arch rules matching `docs/MIXED_ARCH_PXE.md`, strict `--interface`/`--bind-interfaces`/`--except-interface=lo`, `--port=53`, no TFTP), subprocess supervision with log forwarding to `logring`, lease file parser (`/data/dhcp/dnsmasq.leases`)
  - `internal/dhcp/nat.go` *(new)* — `FF_DHCP_CIDR` interface setup (`ip addr replace` + `ip link set up`), `ip_forward` toggle, dedicated `FASTFARM_POSTROUTING` & `FASTFARM_FORWARD` iptables chains with idempotent setup and clean `Close()` teardown
  - `internal/dhcp/service.go` *(new)* — orchestrator implementing `core.DHCPHealthProvider`
  - `internal/dhcp/*_test.go` *(new)* — full hermetic unit tests with fake command runner, fake probe, and sample lease files
- **Exit Gate**: `go test -race ./internal/dhcp/...`, `gofmt`, `go vet`.

### Track B — Wiring, Config, PXE Health & Packaging

- **Owned paths**:
  - `cmd/fastfarm/config.go`, `cmd/fastfarm/main.go`, `cmd/fastfarm/fastfarm_test.go`
  - `internal/pxe/health.go`, `internal/pxe/health_test.go`
  - `Dockerfile`, `docker-compose.yml`
- **Deliverables**:
  1. `cmd/fastfarm/config.go`: parse all `FF_DHCP_*` env vars (`FF_DHCP_ENABLED`, `FF_DHCP_INTERFACE`, `FF_DHCP_CIDR`, `FF_DHCP_RANGE_START`, `FF_DHCP_RANGE_END`, `FF_DHCP_LEASE_TIME`, `FF_DHCP_NAT`, `FF_DHCP_UPSTREAM`, `FF_DHCP_DNS`, `FF_DHCP_ALLOW_DEFAULT_ROUTE`, `FF_DHCP_SKIP_CONFLICT_CHECK`).
  2. `cmd/fastfarm/main.go`:
     - When `FF_DHCP_ENABLED=true`: start `internal/dhcp.Service` (running all 5 guardrails, optional CIDR setup, NAT, and `dnsmasq`), defer `dhcpSvc.Close()` on shutdown, route PXE `next-server` / `FF_SERVER` to the cluster NIC IP (D4), wire `DHCPHealthProvider` into `pxe.Health`, and print the dual-NIC Head-Node startup banner.
     - When `FF_DHCP_ENABLED=false` (default): zero behavior change; existing banner and single-NIC `pxe.Detect()` untouched.
  3. `Dockerfile`: add `dnsmasq`, `iptables`, `iproute2` to Stage 4 `apk add`.
  4. `docker-compose.yml`: document `NET_ADMIN`/`NET_RAW` and commented optional `FF_DHCP_*` block (off by default).
- **Exit Gate**: `go test -race ./cmd/... ./internal/pxe/... ./internal/api/... ./test/e2e/...`, `sh packaging/check-discovery-drift.sh`.

### Track C — Web UI (`PxePage.tsx`)

- **Owned paths**:
  - `web/src/pages/PxePage.tsx`
  - `web/src/api/mocks.ts`
- **Deliverables**:
  1. When `health.dhcp?.enabled` is `true`:
     - Render a **Built-In DHCP & Gateway (Head-Node Mode)** panel above/alongside the PXE cards showing status badge, cluster NIC + CIDR, pool range, DNS forwarder address, NAT gateway direction (`enp2s0 → enp1s0` or `Disabled (Airgapped)`), and upstream management IP.
     - Render an **Active DHCP Leases** table (`MAC`, `IP`, `Hostname`, `Expires`) with count badge.
     - Render a **Laptop Access Helper** card with copyable `ssh -J` and static-route commands pre-filled with `upstream_ip` and cluster subnet.
     - Collapse or annotate the Router Option 66/67/93 card ("Not needed — FastFarm's built-in DHCP server is active on `<iface>`").
  2. When `health.dhcp?.enabled` is `false` or omitted: keep `PxePage.tsx` visually unchanged, with a brief footnote link mentioning Head-Node Mode (`FF_DHCP_ENABLED=true`) for isolated 2-NIC setups.
- **Exit Gate**: `cd web && npm run typecheck && npm run build`.

### Track D — Normative Docs & Staged Website Polish

- **Owned paths**:
  - `docs/DHCP_GATEWAY.md` *(sync any final flag/default tweaks)*
  - `docs/GETTING_STARTED.md` *(add brief cross-link to `DHCP_GATEWAY.md` + `FF_*` table)*
  - `docs/UI_LAYOUT.md` (§4.4 PXE page Head-Node card)
  - `docs/DESIGN_SPEC.md` (§8 Compose env table + §9.1 status)
  - `docs/KUBERNETES.md`, `docs/PLANS/kubernetes-gpu-operators.md`, `docs/WORK_PLAN.md` *(staged status sync: Slice B merged, Time Management merged, Slice DHCP status)*
  - `docs/website/getting-started.html` *(staged: full Docker Compose `FF_*` environment variable reference table + Head-Node Mode link)*
  - `docs/website/pxe-setup.html` *(add Head-Node Mode / Built-in DHCP + NAT Gateway section with safety callout)*
  - `docs/website/kubernetes.html` *(staged: fix `550-open` / `FF_NVIDIA_FLAVOR=550` → `580-open` / `FF_NVIDIA_FLAVOR=580`)*
- **Exit Gate**: link check across `docs/` and `docs/website/`, `git diff` review.

---

## 4. End-to-End Live Verification Gate (Post-Merge)

Required on a real 2-NIC Linux host or 2-NIC VM lab before marking complete:

1. **Default-off regression**: Start with default `docker-compose.yml` (`FF_DHCP_ENABLED` unset) → confirm no `dnsmasq` process, no `FASTFARM_*` iptables chains, identical startup banner and single-NIC PXE boot.
2. **Safety guardrail checks**:
   - `FF_DHCP_ENABLED=true` with empty `FF_DHCP_INTERFACE` → fails fast on startup.
   - `FF_DHCP_INTERFACE=<default-route-nic>` → refuses to start with clear error.
   - Plug cluster NIC into a port with an existing DHCP server → 2 s conflict probe detects the `DHCPOFFER`, logs server IP/MAC, and aborts startup.
   - Set `FF_DHCP_CIDR` overlapping upstream subnet → refuses to start.
3. **2-NIC Head-Node boot (x86_64 + arm64)**:
   - Unconfigured second NIC `enp2s0` + `FF_DHCP_CIDR=10.77.0.1/24` + `FF_DHCP_ENABLED=true`.
   - Boot a bare-metal/VM node on the isolated switch → receives IP in `10.77.0.50–250`, Option 93 selects `ipxe-x86_64.efi` (or `ipxe-arm64.efi` / `undionly.kpxe`), TFTP serves bootloader (visible in Live PXE Activity Feed), boots Discovery → `default`, turns **Online**, and appears in the **Active DHCP Leases** table on `/pxe`.
4. **NAT & DNS forwarding**:
   - From the booted node (`10.77.0.50`), verify `nslookup github.com` and `curl -I https://github.com` succeed.
   - Re-test with `FF_DHCP_NAT=false` → verify node boots and turns **Online** locally while outbound internet is blocked.
5. **Clean teardown**:
   - Run `docker compose down` → verify `FASTFARM_POSTROUTING` and `FASTFARM_FORWARD` chains are removed cleanly and Docker/host firewall rules remain intact.

---

## 5. Risks & Mitigations

| Risk | Impact | Mitigation |
| :--- | :--- | :--- |
| Accidental rogue DHCP on a shared home/office LAN | Breaks connectivity for unrelated machines | Off by default + required explicit `FF_DHCP_INTERFACE` + default-route interface refusal + 2 s `DHCPDISCOVER` conflict probe + `--bind-interfaces`. |
| Docker sets host `FORWARD` chain policy to `DROP` | Nodes get DHCP + boot, but NAT internet silently times out | Explicitly insert `FASTFARM_FORWARD` jump rule allowing `cluster → upstream` and `ESTABLISHED,RELATED` return traffic; test on a real Docker host. |
| Host `systemd-resolved` holds port 53 | `dnsmasq` fails to start | `dnsmasq` binds exclusively to `--listen-address=<cluster-ip> --bind-interfaces --except-interface=lo`, never touching `127.0.0.53:53`. |
| Host NetworkManager / `systemd-networkd` flushes `FF_DHCP_CIDR` | Cluster NIC drops `10.77.0.1/24` after boot | Document marking the cluster NIC unmanaged or configuring its static IP in host OS (`FF_DHCP_CIDR=""`); log a warning if the NIC IP disappears. |
| `iptables-legacy` vs `iptables-nft` mismatch on host kernel | NAT rules invisible to host netfilter | Alpine's `iptables` package ships `iptables-nft` (default on modern Linux kernels); log active backend on startup and detect errors loudly. |
| Orphaned firewall rules on `SIGKILL` / host crash | Stale rules linger across restarts | Dedicated `FASTFARM_POSTROUTING` / `FASTFARM_FORWARD` chains are flushed idempotently at the start of every boot and cleanly deleted on graceful `SIGTERM`/`SIGINT`. |
| Laptop cannot directly SSH/kubectl to `10.77.0.x` | User confusion after nodes turn Online | Prominent documentation in `docs/DHCP_GATEWAY.md` and copyable `ssh -J` + router static-route snippets right on the `/pxe` page. |

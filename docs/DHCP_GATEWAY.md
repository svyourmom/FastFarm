# FastFarm — Built-In DHCP, DNS & NAT Gateway (Head-Node Mode)

> **Status**: ✅ **Merged on `main`** (`919dd83`) — execution plan at [PLANS/builtin-dhcp-gateway.md](./PLANS/builtin-dhcp-gateway.md). Strictly off by default (`FF_DHCP_ENABLED=false`); this document is the normative user-workflow and safety contract for the feature. The end-to-end live verification gates (plan §4) remain open on real 2-NIC hardware.

By default, FastFarm **never runs a DHCP server** and assumes your existing router hands out IP addresses and PXE Options `66`/`67`/`93`.

**Head-Node Mode** (`FF_DHCP_ENABLED=true`) is an **opt-in** mode for a Linux host with **two network interfaces**: one connected to your existing LAN/internet (management + upstream), and a second dedicated interface plugged into an **isolated switch** (or direct cable) connecting your bare-metal compute nodes. In this mode, FastFarm acts as a self-contained cluster head node:

- **DHCPv4 + Mixed-Arch PXE** on the isolated cluster NIC (`undionly.kpxe`, `ipxe-x86_64.efi`, `ipxe-arm64.efi` via RFC 4578 Option 93 — **zero router configuration needed**).
- **Local DNS forwarding** on the cluster NIC so booted nodes can resolve both internet domains (for k3s Helm charts, OCI registries, `apt`/`apk`) and local cluster hostnames.
- **IPv4 NAT Masquerade** from the isolated cluster NIC out the upstream NIC so compute nodes have outbound internet access while remaining cleanly isolated from your main LAN (can be disabled for airgapped labs).

---

## 1. Safety Warning & Built-In Guardrails

> [!CAUTION]
> **A misconfigured DHCP server can take down an entire LAN.**
> If you enable `FF_DHCP_ENABLED=true` on a network that already has a router or corporate DHCP server, FastFarm will race that server, hand out conflicting IP addresses and default gateways, and break network connectivity for other machines on that network.
> **Only point `FF_DHCP_INTERFACE` at a physically isolated switch, VLAN, or direct point-to-point link dedicated to FastFarm compute nodes.**

Because FastFarm runs with `network_mode: host` and `privileged: true`, it enforces **five hard guardrails** before starting DHCP:

1. **Off by default**: `FF_DHCP_ENABLED` defaults to `false`. Leaving it unset or `false` guarantees zero DHCP, DNS, or firewall changes.
2. **Explicit interface required (no auto-detection)**: When `FF_DHCP_ENABLED=true`, you **must** specify `FF_DHCP_INTERFACE` (e.g. `enp2s0`). FastFarm will **never** auto-detect or guess a DHCP interface; an empty value fails startup immediately.
3. **Default-route interface refusal**: FastFarm checks the host's routing table. If `FF_DHCP_INTERFACE` is the same interface carrying the host's default route (`0.0.0.0/0`), FastFarm **refuses to start** — protecting your home/office/corporate LAN from accidental rogue DHCP. *(Only overrideable via `FF_DHCP_ALLOW_DEFAULT_ROUTE=true` for truly isolated single-NIC lab switches with no upstream router.)*
4. **Pre-flight rogue DHCP conflict probe**: Before binding `dnsmasq`, FastFarm transmits a 5-second `DHCPDISCOVER` probe strictly out `FF_DHCP_INTERFACE` over an `AF_PACKET` socket (works even before an IPv4 address is assigned, and clears routers that run a 3-second ping-conflict check before offering). If **any** existing DHCP server responds with a `DHCPOFFER` on that wire, FastFarm **aborts startup** and logs the conflicting server's IP and MAC address. *(Bypassable only with `FF_DHCP_SKIP_CONFLICT_CHECK=true` — strongly discouraged.)*
5. **Subnet overlap & strict interface binding**:
   - FastFarm refuses to start if the cluster subnet (`FF_DHCP_CIDR` or host IP on `FF_DHCP_INTERFACE`) overlaps with the upstream interface's subnet.
   - `dnsmasq` runs with `--interface=<FF_DHCP_INTERFACE> --bind-interfaces --except-interface=lo`, ensuring DHCP (`UDP/67`) and DNS (`UDP+TCP/53`) sockets never bind to your management/upstream NIC or conflict with host `systemd-resolved` (`127.0.0.53:53`).
   - NAT rules live in dedicated FastFarm chains/tables that are created idempotently on startup and **torn down cleanly on container stop** without modifying Docker's own firewall rules.

---

## 2. Network Architecture (2-NIC Head Node)

```mermaid
flowchart LR
    Internet["Internet / Home or Office Router<br/>192.168.1.0/24"]
    Laptop["Operator Laptop<br/>192.168.1.50"]

    subgraph Host["FastFarm Head Node (network_mode: host, privileged: true)"]
        UpNIC["Upstream NIC (enp1s0)<br/>192.168.1.10/24 (default route)"]
        UI["FastFarm Web UI & API (:8080)<br/>Embedded TFTP (:69)"]
        NAT["Kernel IPv4 Forward +<br/>NAT Masquerade (enp2s0 → enp1s0)"]
        Dnsmasq["Managed dnsmasq<br/>DHCP (:67) + Opt 93 + DNS (:53)<br/>Bound strictly to enp2s0"]
        ClNIC["Cluster NIC (enp2s0)<br/>10.77.0.1/24 (isolated)"]
    end

    Switch["Dedicated Cluster Switch<br/>10.77.0.0/24 (no other DHCP server)"]
    Nodes["Bare-Metal Nodes (x86_64 & arm64)<br/>10.77.0.50 – 10.77.0.250"]

    Internet <--> UpNIC
    Laptop -->|"Web UI http://192.168.1.10:8080"| UpNIC
    UpNIC <--> UI
    UpNIC <--> NAT
    NAT <--> ClNIC
    Dnsmasq <--> ClNIC
    UI <-->|"TFTP + HTTP Boot (10.77.0.1)"| ClNIC
    ClNIC <--> Switch
    Switch <--> Nodes
```

### How Traffic Flows
- **Web UI (your laptop)**: Open `http://192.168.1.10:8080` on the upstream NIC as usual.
- **PXE & OS Boot (nodes)**: Nodes broadcast DHCP on `enp2s0`. FastFarm's `dnsmasq` hands out an IP in `10.77.0.50–10.77.0.250`, sets `next-server` = `10.77.0.1`, picks the right bootfile (`undionly.kpxe`, `ipxe-x86_64.efi`, or `ipxe-arm64.efi`) via RFC 4578 Option 93, and points `gateway` + `DNS` at `10.77.0.1`. FastFarm's own embedded TFTP (`:69`) and HTTP (`:8080`) serve the bootloaders, Discovery OS, and squashfs images over `10.77.0.1` — so every boot event still appears in the Live PXE Activity Feed and `/logs`.
- **Node → Internet**: Outbound traffic from `10.77.0.x` routes to `10.77.0.1`, resolves DNS via `dnsmasq` (forwarding to upstream resolvers), and is NAT-masqueraded out `enp1s0` (unless `FF_DHCP_NAT=false`).

---

## 3. Prerequisites & Host NIC Preparation

1. **Identify your two network interfaces** on the Linux head node:
   ```bash
   ip -br addr
   ip route show default
   ```
   Example output:
   ```text
   enp1s0   UP   192.168.1.10/24   # Upstream / LAN (default route) — DO NOT use for DHCP
   enp2s0   UP                      # Isolated cluster switch NIC — use for FF_DHCP_INTERFACE
   ```
2. **Plug `enp2s0` into an isolated switch** (or directly into a node) with **no other router or DHCP server attached**.
3. **Host OS network manager check** *(important when using `FF_DHCP_CIDR`)*:
   - If your host runs **NetworkManager** or **systemd-networkd** with a DHCP client active on `enp2s0`, the host OS may periodically flush an IP that FastFarm assigns.
   - **Recommended**: either mark `enp2s0` as unmanaged in NetworkManager (`nmcli dev set enp2s0 managed no`) / omit it from Netplan so FastFarm owns `FF_DHCP_CIDR` cleanly, **or** assign `10.77.0.1/24` statically in your host OS (Netplan / `systemd-networkd`) and leave `FF_DHCP_CIDR` empty.

---

## 4. Docker Compose Configuration

### Standard 2-NIC Head Node (Auto-Configured IP + NAT + DNS)

```yaml
services:
  fastfarm:
    image: ghcr.io/svyourmom/fastfarm:latest
    container_name: fastfarm
    network_mode: host
    restart: unless-stopped
    privileged: true
    cap_add:
      - NET_BIND_SERVICE
      - NET_ADMIN
      - NET_RAW
    environment:
      # Core FastFarm settings
      FF_HTTP_PORT: 8080
      FF_SSH_PUBKEY: ""
      FF_DATA_DIR: /data

      # Built-in DHCP + DNS + NAT Gateway (OFF by default)
      FF_DHCP_ENABLED: "true"
      FF_DHCP_INTERFACE: "enp2s0"         # REQUIRED: isolated cluster NIC (never auto-detected)
      FF_DHCP_CIDR: "10.77.0.1/24"        # Optional: auto-assigns IP if NIC has none (or validates existing)
      FF_DHCP_RANGE_START: "10.77.0.50"   # Optional: defaults to <subnet>.50
      FF_DHCP_RANGE_END: "10.77.0.250"    # Optional: defaults to <subnet>.250
      FF_DHCP_LEASE_TIME: "12h"           # Optional: DHCP lease duration
      FF_DHCP_NAT: "true"                 # Optional: NAT masquerade cluster -> upstream (default true)
      FF_DHCP_UPSTREAM: ""                # Optional: auto-detects default-route NIC (e.g. enp1s0)
      FF_DHCP_DNS: ""                     # Optional: upstream DNS servers (default: host /etc/resolv.conf)
    volumes:
      - ./data:/data
```

### Airgapped Cluster Variant (No Internet Egress)

To boot nodes on an isolated lab network with **zero** routing to the upstream LAN or internet, set:

```yaml
      FF_DHCP_ENABLED: "true"
      FF_DHCP_INTERFACE: "enp2s0"
      FF_DHCP_CIDR: "10.77.0.1/24"
      FF_DHCP_NAT: "false"
```

### Complete `FF_DHCP_*` Environment Reference

| Variable | Default | Purpose & Validation |
| :--- | :--- | :--- |
| `FF_DHCP_ENABLED` | `false` | Master switch for Head-Node Mode (`true` / `false`). Must be explicitly enabled. |
| `FF_DHCP_INTERFACE` | `""` *(required when enabled)* | Exact Linux interface name facing the isolated compute switch (e.g. `enp2s0`). Never auto-detected. |
| `FF_DHCP_CIDR` | `""` | Optional IPv4 address + prefix length to assign to `FF_DHCP_INTERFACE` on startup (e.g. `10.77.0.1/24`). If empty, uses the existing IPv4 configured on `FF_DHCP_INTERFACE` by the host OS. Fails if neither exists or if it overlaps the upstream subnet. |
| `FF_DHCP_RANGE_START` | `<subnet>.50` *(for /24)* | First IPv4 in the DHCP pool. Must be inside the cluster subnet and not equal to the gateway IP. |
| `FF_DHCP_RANGE_END` | `<subnet>.250` *(for /24)* | Last IPv4 in the DHCP pool. Must be ≥ `FF_DHCP_RANGE_START` and inside the cluster subnet. |
| `FF_DHCP_LEASE_TIME` | `12h` | Lease duration handed to clients (e.g. `1h`, `12h`, `24h`). Leases persist in `/data/dhcp/dnsmasq.leases`. |
| `FF_DHCP_NAT` | `true` *(when DHCP enabled)* | Enables `net.ipv4.ip_forward=1`, scoped `FORWARD` rules (working even when Docker sets `FORWARD` policy to `DROP`), and `MASQUERADE` from `FF_DHCP_INTERFACE` out `FF_DHCP_UPSTREAM`. Set `false` for airgapped clusters. |
| `FF_DHCP_UPSTREAM` | *(auto: default-route NIC)* | Upstream interface used for NAT masquerade (e.g. `enp1s0`). Must differ from `FF_DHCP_INTERFACE`. |
| `FF_DHCP_DNS` | *(host `/etc/resolv.conf`)* | Comma-separated upstream DNS resolvers for `dnsmasq` forwarding (e.g. `1.1.1.1,8.8.8.8`). |
| `FF_DHCP_ALLOW_DEFAULT_ROUTE` | `false` | **Danger override:** allows running DHCP on the default-route interface (for single-NIC truly airgapped switches with no router). |
| `FF_DHCP_SKIP_CONFLICT_CHECK` | `false` | **Danger override:** skips the 5-second pre-flight `DHCPDISCOVER` rogue-DHCP check. |

### Startup Banner (Head-Node Mode)

When `FF_DHCP_ENABLED=true`, `docker compose logs -f fastfarm` confirms both interfaces and safety status:

```text
FastFarm ready (Head-Node Mode)
Web UI:       http://192.168.1.10:8080  (management: enp1s0)
Cluster NIC:  enp2s0 (10.77.0.1/24)
DHCP:         active (10.77.0.50–10.77.0.250, lease 12h, Option 93 mixed-arch)
DNS:          forwarding on 10.77.0.1:53
NAT Gateway:  active (enp2s0 -> enp1s0, MASQUERADE)
TFTP:         udp://0.0.0.0:69 (next-server: 10.77.0.1)
Bootfiles:    undionly.kpxe (BIOS) | ipxe-x86_64.efi | ipxe-arm64.efi
Default OS:   ready
```

---

## 5. Reaching Cluster Nodes from Your Laptop (SSH & `kubectl`)

Because your compute nodes live on the isolated `10.77.0.0/24` subnet behind the FastFarm head node (`192.168.1.10`):

- **FastFarm Web UI** works directly at `http://192.168.1.10:8080` with no extra setup.
- **Nodes → Internet** works automatically via NAT masquerade.
- **Your Laptop → Nodes (`ssh` and `kubectl`)** needs one of two simple options:

### Option A — Zero Router Changes (SSH ProxyJump & Tunnel)

Jump through the FastFarm Linux host:

```bash
# SSH directly into a cluster node via the FastFarm host
ssh -J <host-user>@192.168.1.10 root@10.77.0.50

# Access a k3s cluster API running on control-plane 10.77.0.50
ssh -N -L 6443:10.77.0.50:6443 <host-user>@192.168.1.10
# Then point kubectl at https://127.0.0.1:6443 (or use --server=https://127.0.0.1:6443)
```

### Option B — One Static Route on Your Router (Seamless LAN Access)

Add a single static route on your home/office router:

- **Destination network**: `10.77.0.0/24` (mask `255.255.255.0`)
- **Next-hop / Gateway**: `192.168.1.10` (your FastFarm host's upstream IP)

With that one route in place (and FastFarm's `FORWARD` rule permitting `enp1s0 → enp2s0`), `ssh root@10.77.0.50` and downloaded k3s `kubeconfig` files work directly from every workstation on your LAN with no tunneling.

---

## 6. Web UI Integration (`/pxe`)

When `FF_DHCP_ENABLED=true`, the **PXE Management** page (`/pxe`) displays a **Built-In DHCP & Gateway** panel alongside TFTP/HTTP health:

- **Service Health**: `dnsmasq` running state, pre-flight conflict check result, NAT masquerade state, and DNS forwarder address.
- **Network Summary**: Cluster NIC (`enp2s0`), gateway CIDR (`10.77.0.1/24`), pool range, and upstream NIC (`enp1s0`).
- **Active DHCP Leases**: Live table parsed from `/data/dhcp/dnsmasq.leases` (MAC address, assigned IP, hostname, lease expiry).
- **Laptop Access Helper**: Copyable `ssh -J` and static-route snippets using your actual upstream IP and cluster CIDR.

---

## 7. Troubleshooting

| Symptom | Cause & Fix |
| :--- | :--- |
| Startup fails: `FF_DHCP_INTERFACE is required when FF_DHCP_ENABLED=true` | FastFarm never auto-detects a DHCP interface. Set `FF_DHCP_INTERFACE=<cluster-nic>` explicitly. |
| Startup fails: `refusing to run DHCP on default-route interface enp1s0` | You passed your main LAN NIC instead of the isolated cluster NIC. Check `ip -br addr` and `ip route show default`, and pass the second NIC. |
| Startup fails: `existing DHCP server detected on enp2s0 (server=192.168.1.1)` | Another DHCP server (router/switch) answered FastFarm's pre-flight `DHCPDISCOVER` on that port. Disconnect the upstream router from the cluster switch before enabling DHCP. |
| Startup fails: `cluster subnet 192.168.1.0/24 overlaps upstream enp1s0` | Pick a distinct RFC 1918 subnet for `FF_DHCP_CIDR` (e.g. `10.77.0.1/24` or `172.30.0.1/24`). |
| Startup fails: `dnsmasq failed to bind port 53 (address already in use)` | Another DNS daemon is bound to `0.0.0.0:53` or `<cluster-ip>:53` on the host. (`systemd-resolved` binds `127.0.0.53:53`, which does *not* conflict because FastFarm binds only `<cluster-ip>:53`.) Check `ss -ulnp 'sport = :53'`. |
| Nodes PXE-boot and turn Online, but cannot pull container images or reach the internet | Confirm `FF_DHCP_NAT=true` and `FF_DHCP_UPSTREAM` resolved to the NIC with internet access. Check `docker compose logs fastfarm` for `iptables`/`nft` errors and verify host firewall (`ufw`/`firewalld`) isn't blocking forwarded traffic from `enp2s0`. |
| `enp2s0` loses its `10.77.0.1/24` IP a minute after startup | Host NetworkManager or `systemd-networkd` is managing `enp2s0`. Mark `enp2s0` unmanaged (or configure `10.77.0.1/24` statically in the host OS and leave `FF_DHCP_CIDR` empty). |
| Laptop cannot `ssh root@10.77.0.50` directly | Nodes are behind NAT on `10.77.0.0/24`. Use `ssh -J <host-user>@<upstream-ip> root@10.77.0.50` or add a static route for `10.77.0.0/24` via `<upstream-ip>` on your router (§5). |

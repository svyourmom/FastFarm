# FastFarm — Getting Started & User Workflow

> **Documentation-Driven Contract**: This guide defines the exact end-to-end user experience FastFarm must deliver. All code, defaults, API responses, and Web UI states must conform to the behaviors documented here.

---

## 1. Prerequisites

- A Linux host on the same Layer-2 network (VLAN/subnet) as the bare-metal nodes you want to boot.
- Docker and Docker Compose v2 (`docker compose`).
- At least one target node with PXE/Network Boot enabled in BIOS/UEFI. *(Mixed-arch PXE is supported: a single FastFarm host serves `x86_64` and `arm64` nodes — UEFI and Legacy BIOS — at the same time. See [MIXED_ARCH_PXE.md](./MIXED_ARCH_PXE.md) for the router DHCP Option 93 setup.)*
- An existing router/DHCP server configured to point PXE boot requests (DHCP Options `66` and `67`) at your FastFarm host IP — **or**, on a 2-NIC host with a dedicated isolated cluster switch, you can opt into FastFarm's built-in DHCP + DNS + NAT **Head-Node Mode** (`FF_DHCP_ENABLED=true`, off by default; see [DHCP_GATEWAY.md](./DHCP_GATEWAY.md)).

---

## 2. Launch FastFarm (Zero-Config Default)

Create a `docker-compose.yml` file:

```yaml
services:
  fastfarm:
    image: ghcr.io/svyourmom/fastfarm:latest
    container_name: fastfarm
    network_mode: host
    restart: unless-stopped
    # Required: the built-in image builder (buildah) creates containers
    # inside this one. FastFarm itself needs only NET_BIND_SERVICE (TFTP).
    privileged: true
    cap_add:
      - NET_BIND_SERVICE
    volumes:
      - ./data:/data
```

Start the container:

```bash
docker compose up -d
```

### Optional Docker Compose Environment Variables

| Variable | Default | Purpose |
| :--- | :--- | :--- |
| `FF_BIND_INTERFACE` | `""` *(auto-detect)* | Pin FastFarm to a specific LAN NIC (e.g. `enp3s0`) on multi-homed hosts. |
| `FF_HTTP_PORT` | `8080` | TCP port for the Web UI, API, and iPXE HTTP boot/asset server. |
| `FF_SSH_PUBKEY` | `""` *(unset)* | Operator SSH public key seeded on first boot and injected into nodes booting the default image. |
| `FF_DATA_DIR` | `/data` | Persistent data root inside the container (mounted from `./data:/data`). |
| `FF_BUNDLES_DIR` | `/opt/fastfarm/bundles` *(when present)* | Prebuilt dual-arch Discovery & `default-*` bundle directory (auto-detected in CI images). |
| `FF_IPXE_ARCH` | `$(uname -m)` | Override which architecture the legacy `ipxe.efi` alias serves (`x86_64` or `aarch64`). |

*(For optional 2-NIC Head-Node Mode — built-in DHCP, DNS, and NAT on an isolated cluster NIC — see the `FF_DHCP_*` options and safety guardrails in [DHCP_GATEWAY.md](./DHCP_GATEWAY.md). For airgap Kubernetes GPU Operator chart mirrors, see `FF_HELM_*_REPO` in [KUBERNETES.md](./KUBERNETES.md).)*

### What Happens Automatically on Startup
1. **Network Auto-Detection**: If `FF_BIND_INTERFACE` is not set, FastFarm automatically detects the host's primary LAN interface and IPv4 address (override with `FF_BIND_INTERFACE=enp3s0` if your host has multiple NICs).
2. **PXE Boot Services Start**: Embedded TFTP (`UDP/69`) and HTTP (`TCP/8080`) bind automatically and stage the BIOS (`undionly.kpxe`), UEFI x86_64 (`ipxe-x86_64.efi`) and UEFI arm64 (`ipxe-arm64.efi`) bootloaders (plus the `ipxe.efi` host-arch alias for single-arch routers).
3. **Built-In Images Ready**:
   - The **Discovery OS** is bundled inside the container and staged to `/data/discovery/` immediately.
   - The **Default Starter Image** rows (`default-x86_64`, `default-arm64`) are automatically prepared into `/data/images/default-<arch>/` on first launch — seeded from the per-arch bundles when present, otherwise built natively (~1–2 minutes; live build progress is visible on the **Logs** page and in `docker compose logs`).
4. **Startup Log Output**: Running `docker compose logs -f fastfarm` prints a clear banner:
   ```text
   FastFarm ready
   Web UI:      http://<host-ip>:8080  (no login required)
   Interface:   <detected-iface> (<host-ip>)
   TFTP:        udp://0.0.0.0:69 (next-server: <host-ip>)
   Bootfiles:   undionly.kpxe (BIOS) | ipxe.efi (UEFI)
   Default OS:  ready
   ```

---

## 3. Configure Your Router & Verify PXE Health

Open `http://<host-ip>:8080` in your browser. No login is required.

1. Open the **PXE** page to check detailed service health and copy your router settings:
   - **TFTP Server (`UDP/69`)**: Green (`Listening`). If another service holds UDP 69, a yellow warning identifies the conflict.
   - **HTTP Boot Server (`TCP/8080`)**: Green (`Reachable at http://<host-ip>:8080`).
   - **Detected Interface / IP**: Shows `<detected-iface>` and `<host-ip>` (with override hint if multi-homed).
   - **Bootloaders & Images**: Confirms `undionly.kpxe`, `ipxe.efi`, Discovery OS, and Default Image are `Ready` (showing progress if Default Image is still preparing on first run).
   - **Router DHCP Settings Card**: Displays the exact values to set in your router's DHCP server:
     - **Option 66 (TFTP / Next-Server)**: `<host-ip>`
     - **Option 67 (Bootfile Name)**: `ipxe-x86_64.efi` / `ipxe-arm64.efi` (or host-arch `ipxe.efi` alias) for UEFI, `undionly.kpxe` for Legacy BIOS — see [MIXED_ARCH_PXE.md](./MIXED_ARCH_PXE.md) for Option 93 rules.
2. *(Optional)* **Default SSH Key**: Click `+ Set Default SSH Key` in the top **System Health** bar (or set `FF_SSH_PUBKEY` in Compose) so every node booting the default image accepts your SSH login automatically.
3. *(Optional)* Open the **Logs** page (`/logs`) if you want to watch the first-run `default` image build or live TFTP/HTTP boot requests in real time without running `docker compose logs`.

Once all indicators on the **PXE** page (and top **System Health** bar) are green and your router points PXE at `<host-ip>`, FastFarm is ready to boot nodes.

---

## 4. Boot Your First Node (End-to-End Workflow)

Power on a bare-metal node and trigger **PXE / Network Boot** (BIOS or UEFI). You do not need to pre-register its MAC address.

Watch the **Node Status Dashboard** and the **Live PXE Activity Feed** as the node moves through four clear, automatic states:

| Step | Node State Badge | What the Node Is Doing | What You See in the Web UI |
| :--- | :--- | :--- | :--- |
| **1** | `Discovering` (Blue) | Router points node to FastFarm TFTP; iPXE chains to HTTP, downloads Discovery OS, and scans CPU, RAM, PCI/GPUs, NICs, and disks. | Node appears immediately by MAC address; activity feed logs `TFTP/iPXE request -> serving Discovery OS`. |
| **2** | `Booting` (Amber) | Discovery OS posts hardware JSON to `/api/v1/checkin`, receives its image assignment (`default-x86_64` / `default-arm64` or matching `#tag` image), and reboots into it. | Hardware summary and derived `#tags` (e.g., `#x86_64`, `#nvidia`, `#nvme`) populate; activity feed logs `Assigned image: default-x86_64 -> fetching kernel/rootfs`. |
| **3** | `Online` (Green) | Target OS finishes booting into RAM and sends a `POST /api/v1/nodes/{mac}/ready` callback (plus periodic heartbeats) with its live IP address and booted image. | Badge turns **Green (`Online`)**, showing the node's **IP address**, **booted image name (`default-x86_64` / `default-arm64`)**, uptime, and a one-click copyable `ssh root@<node-ip>` command. |
| **4** | `Offline` (Gray) | Node is powered off or has missed heartbeats for > 90 seconds. | Badge transitions to `Offline` while preserving its last hardware inventory and `#tags`. |

### Confirming the Node Booted Successfully
You know with certainty that a node has booted into at least the default image when:
1. Its status badge on the **Node Status Dashboard** is **Green (`Online`)**.
2. Its **Active Image** column displays `default-x86_64` / `default-arm64` (or a matching custom image name).
3. Its **IP Address** is populated and clicking the copy icon gives you a working `ssh root@<node-ip>` session.

---

## 5. Inspect Inventory or Force Re-Discovery

1. Open the **Node Inventory** page and click any node to inspect its full hardware report (CPU model/cores, RAM, GPUs/PCI devices, NICs, disks) and auto-derived `#tags`.
2. To add a manual tag (e.g., `#rack-1`) or pin a specific image, edit directly in the node drawer — or check multiple nodes in the **Node Inventory** table to use the sticky bulk bar (**Add tag**, **Remove tag**, **Pin image**, **Reboot OS**, **Disable / Enable**). An imported image name that does not exist yet appears as an amber `pending: <name>` badge; creating, renaming, or Git-syncing that image binds it and queues the required on-demand build.
3. For an **Online** node, click **Reboot OS** to queue a soft in-band reboot through its `fastfarm-ready` heartbeat (within ≤30 s). Confirm **Reboot OS (in-band)?**; the amber **OS reboot queued (≤30s)** badge offers **Cancel** before delivery. This uses no SSH, IPMI, or BMC action and PXE-boots into the selected image. It is not an out-of-band power action: offline or hung nodes need a BMC/IPMI plugin or physical power cycle.
4. Use **Export YAML** to back up portable node configuration. The download is deterministic and MAC-sorted and contains hostnames, manual tags, image-name pins, disabled state, and BMC details. **BMC passwords are omitted by default**. If you explicitly check **Include BMC passwords (plaintext)** for a private full backup, the YAML will contain plaintext secrets—do not commit that file to a shared repository.
5. Use **Import YAML** to restore a backup or pre-seed a rack before machines PXE-boot. Choose a `.yaml`/`.yml` file or paste the document, then click **Preview Import**. Review creates, updates, unchanged rows, warnings, queued builds, and any validation errors; **Apply Import** is enabled only for a valid preview. Import is atomic and upserts by MAC without deleting nodes omitted from the file.
6. A newly imported MAC is pre-seeded with no architecture or hardware report. Its first PXE boot runs Discovery OS and fills in hardware details while preserving the imported hostname, tags, pins, disabled state, and BMC settings. Blank or omitted BMC passwords preserve an existing stored password; a non-empty password replaces it. See the [portable YAML schema and API contract](./DESIGN_SPEC.md#5-web-interface-mvp).
7. If you change hardware (e.g., install a GPU or NIC) or want a clean re-scan, click **Delete Node**. On its next PXE boot, FastFarm treats it as unknown and automatically runs the Discovery OS again.

---

## 6. Troubleshooting Quick Reference

- **Node never appears in Live PXE Activity Feed**: Open the **Logs** page (`/logs`) to see raw TFTP `RRQ`/`OACK` and HTTP `/boot/...` requests, check the **PXE** page to confirm TFTP (`UDP/69`) is green, verify your router's DHCP Option 66 (`next-server`) matches `<host-ip>` and Option 67 matches your node's boot mode (`ipxe.efi` for UEFI, `undionly.kpxe` for BIOS), and ensure the host firewall allows `UDP/69` and `TCP/8080`.
- **Node stuck in `Discovering`**: Check the **Logs** page and Live PXE Activity Feed for HTTP fetch or `checkin` errors; ensure `FF_BIND_INTERFACE` resolved to the interface facing the compute nodes (not a Tailscale/Docker/loopback interface).
- **Node stuck in `Booting` (never turns `Online`)**: Check the **Logs** page for `GET /assets/<id>/rootfs.squashfs` and `ready` callbacks, confirm the node's booted OS can reach `http://<host-ip>:8080/api/v1/nodes/{mac}/ready`, and check serial/console output (`tty0` / `ttyS0,115200`) on the node.

---

## 7. Time Sync & Fixing Clock Skew

Open the **Time** page (`/time`) to inspect the FastFarm host UTC reference and each node's reported offset. A node is **synced** within **±2 seconds**; larger offsets and timezone/RTC discrepancies are shown as amber issues.

- **Relay mode (empty upstream NTP list):** at boot, the node fetches `server_time_ms` from FastFarm and steps its in-RAM clock to the FastFarm host clock over HTTP. No UDP/123 NTP server is started by FastFarm. The FastFarm host itself must be accurate; check it with `timedatectl` or your host NTP service.
- **Upstream NTP:** add servers such as `pool.ntp.org`, `time.cloudflare.com`, or a LAN router IP and click **Save settings**. At boot nodes try `ntpd -n -q -p <server>` (including the BusyBox fallback) and use the HTTP relay clock if every NTP peer fails.

To fix skew:

1. If all nodes are skewed in relay mode, correct the FastFarm host clock first, then save the time settings and reboot the nodes.
2. If an offset is a multiple of one hour (for example `-5h` or `-6h` after a Windows local-time RTC), the BIOS/UEFI clock may be the cause. Optionally enable **Write system time to the hardware RTC (opt-in)** globally or tag one node `#rtc-sync` for one boot, then turn it back off. This only persists an already-synced OS clock; it does not fix skew without NTP or relay sync.
3. Save the settings and click **Reboot OS** on an Online skewed node (or power-cycle an offline node). The amber **Queued (≤30s)** state can be cancelled before the heartbeat delivers it. If a custom image predates this update, click **Sync All → Rebuild** on the **Images** page first.

---

## Next Steps

Once your first node boots cleanly into the built-in default starter image and reports **Online**:
- **Custom Images**: See [CUSTOM_IMAGES.md](./CUSTOM_IMAGES.md) to author, sync, and build tagged OS images (via the Web UI, OCI registries, or Git repositories — synced lazily and built on demand).
- **Kubernetes & GPU Operators**: See [KUBERNETES.md](./KUBERNETES.md) to bootstrap a k3s cluster with optional NVIDIA CUDA & AMD ROCm GPU operators (and check the **Time** page `/time` if clock-skew warnings appear).
- **2-NIC Head-Node Mode**: See [DHCP_GATEWAY.md](./DHCP_GATEWAY.md) to run FastFarm's opt-in built-in DHCP, DNS, and NAT gateway on an isolated cluster switch.
- **Companion Plugins**: See [PLUGINS.md](./PLUGINS.md) to pair optional stateless companion containers (such as [svyourmom/farmhand](https://github.com/svyourmom/farmhand) for Redfish/IPMI out-of-band power & virtual-media actions) with node BMC credentials stored in **Node Inventory**.

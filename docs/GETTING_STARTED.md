# FastFarm — Getting Started & User Workflow

> **Documentation-Driven Contract**: This guide defines the exact end-to-end user experience FastFarm must deliver. All code, defaults, API responses, and Web UI states must conform to the behaviors documented here.

---

## 1. Prerequisites

- A Linux host on the same Layer-2 network (VLAN/subnet) as the bare-metal nodes you want to boot.
- Docker and Docker Compose v2 (`docker compose`).
- At least one target node with PXE/Network Boot enabled in BIOS/UEFI. *(Current v1 MVP limitation: host and target node must share the same CPU architecture — e.g. `x86_64` host for `x86_64` nodes, `arm64` host for `arm64` nodes. Mixed-arch PXE is planned next.)*
- An existing router/DHCP server configured to point PXE boot requests (DHCP Options `66` and `67`) at your FastFarm host IP.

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

### What Happens Automatically on Startup
1. **Network Auto-Detection**: If `FF_BIND_INTERFACE` is not set, FastFarm automatically detects the host's primary LAN interface and IPv4 address (override with `FF_BIND_INTERFACE=enp3s0` if your host has multiple NICs).
2. **PXE Boot Services Start**: Embedded TFTP (`UDP/69`) and HTTP (`TCP/8080`) bind automatically and stage BIOS (`undionly.kpxe`) and UEFI (`ipxe.efi`) bootloaders.
3. **Built-In Images Ready**:
   - The **Discovery OS** is bundled inside the container and staged to `/data/discovery/` immediately.
   - The **Default Starter Image** (`default`) is automatically prepared into `/data/images/default/` on first launch (takes ~1–2 minutes on first run; live build progress is visible on the **Logs** page and in `docker compose logs`).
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
     - **Option 67 (Bootfile Name)**: `ipxe.efi` (UEFI) or `undionly.kpxe` (Legacy BIOS)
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
| **2** | `Booting` (Amber) | Discovery OS posts hardware JSON to `/api/v1/checkin`, receives its image assignment (`default` or matching `#tag` image), and reboots into it. | Hardware summary and derived `#tags` (e.g., `#x86_64`, `#nvidia`, `#nvme`) populate; activity feed logs `Assigned image: default -> fetching kernel/rootfs`. |
| **3** | `Online` (Green) | Target OS finishes booting into RAM and sends a `POST /api/v1/nodes/{mac}/ready` callback (plus periodic heartbeats) with its live IP address and booted image. | Badge turns **Green (`Online`)**, showing the node's **IP address**, **booted image name (`default`)**, uptime, and a one-click copyable `ssh root@<node-ip>` command. |
| **4** | `Offline` (Gray) | Node is powered off or has missed heartbeats for > 90 seconds. | Badge transitions to `Offline` while preserving its last hardware inventory and `#tags`. |

### Confirming the Node Booted Successfully
You know with certainty that a node has booted into at least the default image when:
1. Its status badge on the **Node Status Dashboard** is **Green (`Online`)**.
2. Its **Active Image** column displays `default` (or a matching custom image name).
3. Its **IP Address** is populated and clicking the copy icon gives you a working `ssh root@<node-ip>` session.

---

## 5. Inspect Inventory or Force Re-Discovery

1. Open the **Node Inventory** page and click any node to inspect its full hardware report (CPU model/cores, RAM, GPUs/PCI devices, NICs, disks) and auto-derived `#tags`.
2. To add a manual tag (e.g., `#rack-1`) or pin a specific image, edit directly in the node drawer.
3. If you change hardware (e.g., install a GPU or NIC) or want a clean re-scan, click **Delete Node**. On its next PXE boot, FastFarm treats it as unknown and automatically runs the Discovery OS again.

---

## 6. Add a Custom Tagged Image (e.g., `#nvidia`)

1. Open **Image Management**.
2. Click **Add Image** (or **Connect Git Repo** containing `image.yaml` + `Containerfile`):
   - Provide a name (e.g., `gpu-ubuntu24`), an OCI image reference (`ghcr.io/...`) or `Containerfile`, and tags such as `#nvidia`.
   - Optionally mark `#nvidia` as **Required** so CPU-only nodes never select it.
3. Click **Build / Pull** and watch the build status turn `Ready` (with live build logs available inline).
4. Click **Preview Selection** to verify which discovered nodes will switch to the new image on their next reboot.
5. Reboot a `#nvidia` node—it skips Discovery OS, boots straight into `gpu-ubuntu24`, and reports back as **Green (`Online`)** with `Active Image: gpu-ubuntu24`.

---

## 7. Troubleshooting Quick Reference

- **Node never appears in Live PXE Activity Feed**: Open the **Logs** page (`/logs`) to see raw TFTP `RRQ`/`OACK` and HTTP `/boot/...` requests, check the **PXE** page to confirm TFTP (`UDP/69`) is green, verify your router's DHCP Option 66 (`next-server`) matches `<host-ip>` and Option 67 matches your node's boot mode (`ipxe.efi` for UEFI, `undionly.kpxe` for BIOS), and ensure the host firewall allows `UDP/69` and `TCP/8080`.
- **Node stuck in `Discovering`**: Check the **Logs** page and Live PXE Activity Feed for HTTP fetch or `checkin` errors; ensure `FF_BIND_INTERFACE` resolved to the interface facing the compute nodes (not a Tailscale/Docker/loopback interface).
- **Node stuck in `Booting` (never turns `Online`)**: Check the **Logs** page for `GET /assets/<id>/rootfs.squashfs` and `ready` callbacks, confirm the node's booted OS can reach `http://<host-ip>:8080/api/v1/nodes/{mac}/ready`, and check serial/console output (`tty0` / `ttyS0,115200`) on the node.

# FastFarm — Custom Images Contract & Authoring Guide

> **Normative Contract**: This document is the authoritative specification for building, registering, and netbooting custom OS images in FastFarm. [DESIGN_SPEC.md](./DESIGN_SPEC.md) treats this file as a normative contract alongside [GETTING_STARTED.md](./GETTING_STARTED.md): the image builder (`internal/builder`), Git sync (`internal/gitsync`), API (`internal/api`), Web UI (`web/`), and all community image recipes must conform to the rules defined here.

---

## 1. How FastFarm Builds & Boots a Custom Image

Every custom image starts as either:
- a **`Containerfile`** (built locally inside FastFarm via `buildah`), or
- an **OCI Registry Reference** (`oci_ref`, pulled via `skopeo`).

FastFarm's build pipeline (`internal/builder`) converts that container rootfs into three static HTTP-served netboot artifacts under `/data/images/<image_id>/`:

1. **Acquire Rootfs**:
   - `Containerfile`: runs `buildah bud --isolation=chroot --network=host --platform linux/<arch>` using the `Containerfile`'s parent directory as the build context, mounts the resulting container, and copies its rootfs (preserving symlinks, dropping special device/socket/FIFO files).
   - `oci_ref`: pulls the manifest/layers for the image's `arch` via `skopeo copy` and unpacks them into a rootfs directory.
2. **Extract Boot Artifacts**:
   - Locates the kernel under `/boot/` matching `vmlinuz*` → copied to `vmlinuz`.
   - Locates the initial ramdisk under `/boot/` matching (in preference order) `initrd.img*`, `initramfs*`, `initrd-*`, `initrd*` → copied to `initrd.img`.
   - Files ending in `.old`, `.bak`, `.disabled`, `.save`, `.pcpwm`, or `.sur` are ignored.
   - **Rule**: Ensure `/boot/` contains **exactly one** active kernel and **exactly one** netboot-capable initramfs (remove any stock distro-generated initramfs such as Alpine's `/boot/initramfs-lts` if you build a custom initramfs, so the glob picks the right file deterministically).
3. **Pack Rootfs (`rootfs.squashfs`)**:
   - Runs `mksquashfs <rootfs> rootfs.squashfs -comp zstd -noappend`, automatically excluding:
     - `/boot`
     - `/tmp` (build-time contents excluded; an empty `1777` `/tmp` mountpoint is preserved via `-p "tmp d 1777 0 0"`)
     - `/var/cache/apt`, `/var/cache/dnf`, `/var/cache/yum`, `/var/cache/pacman/pkg`, `/var/cache/apk`
4. **Validate & Atomic Swap**:
   - Verifies all three artifacts (`vmlinuz`, `initrd.img`, `rootfs.squashfs`) exist and are non-empty, then atomically swaps the staging directory into `/data/images/<image_id>/`.

> **Current v1 Scope**: FastFarm extracts `/boot/vmlinuz*` and `/boot/initrd*`/`initramfs*` **verbatim**—it does **not** automatically rewrite or inject a netboot initramfs or `fastfarm-ready` agent into arbitrary distro images. Every custom image MUST satisfy the boot contracts in Sections 2 and 3 below. *(Automatic FastFarm initramfs/agent injection for standard distro Containerfiles is tracked as a future enhancement in [DESIGN_SPEC.md §9](./DESIGN_SPEC.md#9-future-roadmap-v2).)*

---

## 2. Boot-Time Kernel Arguments Contract

When a known node requests `GET /boot/{mac}.ipxe` and selects a custom image, FastFarm serves an iPXE script of the exact form:

```ipxe
#!ipxe
kernel http://<host>:<port>/assets/<image_id>/vmlinuz <kernel_args> FF_SERVER=http://<host>:<port> FF_IMAGE=<image_name> FF_MAC=<mac> rootfs=http://<host>:<port>/assets/<image_id>/rootfs.squashfs
initrd http://<host>:<port>/assets/<image_id>/initrd.img
boot
```

Every custom image receives these parameters on `/proc/cmdline` (and as PID 1 environment variables for `KEY=VALUE` tokens recognized by the Linux kernel):

| Parameter | Set By | Description |
| :--- | :--- | :--- |
| `rootfs=<url>` | FastFarm (always) | Absolute HTTP URL to `/assets/<image_id>/rootfs.squashfs`. The initramfs MUST download and mount this squashfs as the live root filesystem. |
| `FF_SERVER=<url>` | FastFarm (always) | Base URL of the FastFarm HTTP server (e.g. `http://192.168.1.50:8080`). Used for `/boot/ssh_pubkey` and `/api/v1/nodes/{mac}/ready`. |
| `FF_IMAGE=<name>` | FastFarm (always) | Name of the selected image (e.g. `gpu-cuda-ubuntu24`). Echoed back in the `/ready` callback payload. |
| `FF_MAC=<mac>` | FastFarm (always) | Lowercase colon-separated boot MAC address (e.g. `aa:bb:cc:dd:ee:01`). |
| `<kernel_args>` | Image definition (optional) | Operator-defined kernel arguments from `image.yaml` or Web UI (e.g. `console=tty0 console=ttyS0,115200`). |

> **Console Tip**: Putting `console=tty0 console=ttyS0,115200` (with `ttyS0` last) mirrors kernel output to both VGA and serial while attaching `/dev/console` (PID 1 stdout/stderr and debug shells) to the serial console on headless servers and VMs.

---

## 3. Image Runtime Contracts (Required for Every Custom Image)

A custom image conforms to FastFarm when it fulfills all four contracts below. Working, live-verified reference recipes are available in:
- [`packaging/default-image/Containerfile`](../packaging/default-image/Containerfile) & [`packaging/default-image/fastfarm-ready.sh`](../packaging/default-image/fastfarm-ready.sh) (built-in Alpine 3.23 starter image)
- **[svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images)** (ready-to-connect Git repository shipping live-verified `alpine-compute`, **`ubuntu-24.04`** LTS with `linux-image-generic` + real `systemd`, and direct-framebuffer `doom` recipes)

### 3.1 Netboot Initramfs Contract (`/boot/initramfs-*` or `/boot/initrd*`)
The initramfs extracted into `initrd.img` MUST:
1. **Mount pseudo-filesystems**: `/proc`, `/sys`, `/dev` (`devtmpfs`), `/dev/pts`, and a real **`tmpfs`** on `/tmp` (e.g. `mount -t tmpfs -o size=80% tmpfs /tmp`). *Note: `overlayfs` refuses the initramfs rootfs as `upperdir`/`workdir`, so `/tmp` MUST be a separate `tmpfs` mount.*
2. **Load required kernel modules** (or have them built into the kernel):
   - Storage/mount stack: `loop`, `squashfs`, `overlay`
   - DHCP raw-socket protocol: `af_packet` *(loadable module on Alpine `linux-lts`; without it `udhcpc` fails with `AF_PACKET: Address family not supported by protocol`)*
   - Target NIC drivers (e.g. `virtio_net`, `virtio_pci`, `e1000e`, `igb`, `igc`, `ixgbe`, `r8169`, `tg3`, `mlx5_core`, `i40e`, `ice`, `bnxt_en`, `atlantic`, plus any required NIC firmware blobs). Stage needed `/lib/firmware` blobs into the initramfs (including compressed `rtl_nic` and `tigon` blobs) when the driver requires external firmware.
   - Dynamic loader if using dynamically linked BusyBox (e.g. `/lib/ld-musl-*.so.1` on Alpine).
3. **Acquire a network lease**: Bring each non-loopback NIC up (including on `udhcpc` `deconfig` events!) and obtain an IPv4 address via DHCP (unless an opt-out arg like `FF_SKIP_NET=1` is set).
4. **Fetch & Mount `rootfs=<url>`**:
   - Read `rootfs=` from `/proc/cmdline`.
   - Download `rootfs.squashfs` into the `tmpfs` mount (e.g. `/tmp/rootfs.squashfs`).
   - Attach it via `losetup` / `-o loop`, mount read-only as `squashfs` (`lowerdir`), and stack a writable `overlayfs` (`upperdir` + `workdir` on `tmpfs`) onto `/newroot`.
5. **Hand off to target PID 1**: `exec switch_root /newroot /sbin/init` (or the distro's init binary such as `/lib/systemd/systemd`).
6. **Fail loudly**: On any hard error, print a diagnostic banner, recent `dmesg`, and `/proc/net/dev`, then drop to a shell on `/dev/console` (or halt) rather than kernel-panicking silently.

### 3.2 Target Rootfs PID 1 & Networking Contract
After `switch_root`, the target image's init system MUST:
- Bring up loopback and configure networking (DHCP) on active interfaces so the node keeps a routable IPv4 address in the target OS.
- Support a **read-only squashfs lower layer + ephemeral RAM overlay** (no writes to persistent local disks required).

### 3.3 Boot-Ready Callback & Heartbeat Contract (`fastfarm-ready`)
To transition the node from `Booting` (Amber) to **`Online` (Green)** in FastFarm and keep it online, the booted OS MUST run a boot-ready agent (either [`packaging/default-image/fastfarm-ready.sh`](../packaging/default-image/fastfarm-ready.sh) or an equivalent systemd unit / service) that:
1. Waits for a global IPv4 address on a non-loopback interface.
2. Reads `FF_SERVER`, `FF_MAC`, and `FF_IMAGE` from the environment or `/proc/cmdline`.
3. Sends an HTTP `POST` to `$FF_SERVER/api/v1/nodes/$FF_MAC/ready` with `Content-Type: application/json`:
   ```json
   {
     "ip": "192.168.1.42",
     "image": "my-custom-image",
     "uptime_sec": 18,
     "node_time_ms": 1735084800000,
     "clock_tz": "UTC",
     "rtc_utc": true
   }
   ```
   - `ip` is **required** (non-empty IPv4 string).
   - `image` records the node's `last_booted_image` in FastFarm.
   - `uptime_sec` is optional integer seconds.
   - `node_time_ms`, `clock_tz`, and `rtc_utc` are optional Time Management telemetry fields (paired with an optional boot-time `GET $FF_SERVER/api/v1/nodes/$FF_MAC/time-config` fetch for stateless NTP/TZ and opt-in RTC sync; see [`discovery/fastfarm-ready.sh`](../discovery/fastfarm-ready.sh)).
4. Repeats the `POST` every **30 seconds** as a heartbeat. FastFarm's background sweeper marks a node **`Offline`** if no heartbeat arrives for **> 90 seconds**.

Optionally, the agent may inspect the `/ready` response body for `"reboot_requested": true` and perform a soft in-band OS reboot (after `sync`). This is delivered at most once: FastFarm atomically consumes the flag, so later heartbeats omit it and the node must not reboot-loop. The reboot uses no SSH, IPMI, or BMC action and PXE-boots into the currently selected image. Older custom-image agents may ignore the response body without failing; FastFarm still clears the flag on delivery, so they do not leave a stale queued-reboot badge.

Kubernetes agents can also ship diagnostics with `POST $FF_SERVER/api/v1/nodes/$FF_MAC/logs?source=<source>` using a plain-text body. The allowed sources are `agent`, `k8s-agent`, `k3s-server`, `k3s-agent`, `k8s-addon`, and `ready`; the server sanitizes and bounds each request. `FF_K8S_JOIN_WAIT_SEC` (default `300`, `0` disables the worker join watch) and `FF_NODE_LOG_STREAM=1` (foreground live agent-log shipping after join) may be supplied through the environment or kernel command line.

> **PID 1 reboot gotcha:** Use `systemctl reboot` on systemd images (`[ -d /run/systemd/system ]`), and `reboot -f` (with `/proc/sysrq-trigger` fallback) on minimal shell-PID-1 images (such as BusyBox/Alpine netboot images where `/sbin/init` is a shell script rather than BusyBox `init`—plain `reboot` sends `SIGTERM` to PID 1, which Linux ignores silently). [`discovery/fastfarm-ready.sh`](../discovery/fastfarm-ready.sh) (byte-identical to [`packaging/default-image/fastfarm-ready.sh`](../packaging/default-image/fastfarm-ready.sh)) implements all of this out of the box.

### 3.4 SSH Access & Operator Key Injection Contract *(Recommended)*
To support FastFarm's one-click `ssh root@<node-ip>` workflow out of the box:
- Install `openssh-server` and generate SSH host keys **at image build time** (`ssh-keygen -A`) so keys exist on first boot in the read-only squashfs.
- Configure key-only root login (`PermitRootLogin prohibit-password`, `PubkeyAuthentication yes`, `PasswordAuthentication no`).
- At boot, fetch the operator's SSH public key from `GET $FF_SERVER/boot/ssh_pubkey` (returns `200 text/plain` when configured in the Health Bar / `FF_SSH_PUBKEY`, or `404` when unset) and append it to `/root/.ssh/authorized_keys` (`0700` dir, `0600` file). `fastfarm-ready.sh` handles this automatically.

---

## 4. Declarative `image.yaml` Schema & Git Repository Layout

FastFarm can sync image definitions from one or more Git repositories (`internal/gitsync`).

### Repository Layout
Place each image in its own directory containing an `image.yaml` (and its `Containerfile` + build-context files when using a local build):

```text
my-fastfarm-images/
├── alpine-compute/
│   ├── image.yaml
│   └── Containerfile
└── gpu-cuda/
    ├── image.yaml
    └── Containerfile
```

### `image.yaml` Contract
```yaml
name: gpu-cuda-ubuntu24        # Required. Unique image name in FastFarm.
arch: x86_64                   # Required. "x86_64" or "arm64" (case-insensitive).
priority: 20                   # Optional integer (default: 0). Tie-breaker weight.
source:                        # Required. Specify EXACTLY ONE of containerfile or oci_ref:
  containerfile: ./Containerfile
  # oci_ref: ghcr.io/org/hpc-cuda:24.04
tags:                          # Optional list. Normalized to lowercase with leading "#".
  - "#nvidia"
  - "#cuda"
required_tags:                 # Optional list. Node MUST carry every listed tag to match.
  - "#nvidia"
kernel_args: "console=tty0 console=ttyS0,115200"  # Optional kernel cmdline args.
```

### Validation & Normalization Rules (`internal/gitsync/manifest.go`)
- `name`: Required, non-empty, unique across all images in FastFarm.
- `arch`: Required, must be `x86_64` or `arm64`.
- `source`: Exactly one of `source.containerfile` (path relative to `image.yaml`'s directory) or `source.oci_ref` (registry reference; bare refs default to `docker://`). Specifying neither or both fails sync validation.
- `tags` & `required_tags`: Trimmed, lowercased, auto-prefixed with `#` (`NVIDIA` → `#nvidia`), deduplicated. Any tag listed in `required_tags` is stored with `required = true` (even if not repeated in `tags`).
- Unknown YAML keys are ignored for forward compatibility.
- Git sync registers or updates recipes as `pending` without starting builds. An existing `ready` image keeps serving its current artifacts when a newer commit arrives; click **Build / Rebuild** to explicitly build the new commit. `Update available` appears only when both commit SHAs are known and differ.

---

## 5. How Custom Images Are Selected

FastFarm first evaluates the desired enabled image across its build states, then boots only ready artifacts (full algorithm in [DESIGN_SPEC.md §4](./DESIGN_SPEC.md#selection-algorithm-deterministic)):
1. **Disabled override**: `status == disabled` exits iPXE to local disk.
2. **Manual pin**: An enabled `pending`, `building`, or `ready` image selected by `pinned_image_id` wins. Pinning a `pending` image queues its on-demand build; a `building` image is awaited.
3. **Eligibility filter**: `enabled == 1`, `image.arch == node.arch`, and **every** `required_tag` on the image is present in the node's effective tags (auto-discovered hardware tags + manual operator tags). Ready images can boot immediately; a pending winner is queued and a building winner is awaited. While either is waiting, iPXE serves a build-wait script that retries the boot URL every **30 seconds**. Failed or foreign-architecture-unbuildable desired images fall back to the best ready image instead of retrying forever.
4. **Scoring**: `score = (matched_tags * 10) + priority`. Non-default images with `matched_tags == 0` are excluded.
5. **Tie-breakers**: Highest `score` → highest `matched_tags` → highest `priority` → most recently updated → fallback to `is_default` (`default`).

All manual and on-demand builds share one strictly single-worker FIFO queue. A busy queue leaves waiting images marked `queued` in the UI without discarding an existing ready image's artifacts; the next build starts only after the active build finishes.

Common auto-derived node tags you can target: `#x86_64`, `#arm64`, `#nvidia`, `#amd`, `#infiniband`, `#nvme`, `#mem-64g+`, `#mem-256g+` (plus any manual tag you add in **Node Inventory**, e.g. `#rack-1` or `#dev`).

---

## 6. Adding, Building & Verifying a Custom Image

### Via the Web UI (OCI Ref or Inline `Containerfile`)
1. Open **Images** (`/images`) and click **`+ Add Image`**.
2. Enter a unique **Name**, target **Architecture**, **Tags** (marking hardware-specific tags such as `#nvidia` as **Required** so non-matching nodes never select it), **Priority**, and **Kernel args**.
3. Provide **either** an **OCI Reference** (`ghcr.io/...`) **or** an inline **`Containerfile`** conforming to Section 3.
4. Click **Create Image**, then click **Build** (`POST /api/v1/images/{id}/build`).
5. Click **Logs** on the image row (or open `/logs` for full server/buildah errors) and wait for the build badge to turn **Ready** (Green).

### Via a Git Repository
1. Create a Git repo containing one or more `<dir>/image.yaml` (+ `Containerfile` if building locally) matching Section 4.
2. On **Images** (`/images`), under **Connected Git Repositories**, click **`+ Connect Git Repo`**, enter the URL, branch, and poll interval, then click **Sync All**.
3. FastFarm imports each manifest as `pending` without building every recipe up front. Pin/select an image (or use it in a cluster) to queue its build on demand; builds run one at a time in FIFO order. Existing ready images rebuild only when you explicitly click **Build / Rebuild**.

### Preview & Boot
1. Click **Preview Selection** on the **Images** page to verify which discovered nodes will switch to your custom image on next reboot (rows changing images are highlighted in amber).
2. Pin a test node (or let tag scoring match it) in **Node Inventory**, then click **Reboot OS** on an **Online** node to soft-reboot it in-band within ≤30 s (or power-cycle / trigger a BMC plugin reboot if the node is offline).
3. Watch **Node Status** and **Logs** (`/logs`): the node skips Discovery OS, downloads `/assets/<image_id>/{vmlinuz,initrd.img,rootfs.squashfs}`, boots into RAM, calls `/api/v1/nodes/{mac}/ready`, and turns **Green (`Online`)** with **Active Image** set to your custom image name.

---

## 7. Troubleshooting Custom Images

- **Build fails with `no vmlinuz* file found` or `no initrd*/initramfs* file found`**: Your `Containerfile` or OCI image must install a Linux kernel package that places `/boot/vmlinuz*` and a netboot initramfs under `/boot/`.
- **Build fails pulling an `oci_ref`**: Confirm the registry image is public (or accessible from the FastFarm host) and has a manifest matching the image's `arch`.
- **Node boots kernel but drops to `(initramfs)` or hangs before `switch_root`**: The initramfs in `/boot/` did not handle `rootfs=<url>` (for example, a stock distro `initramfs-tools` or `mkinitfs` image was extracted instead of a FastFarm netboot initramfs). Check `/boot` in your image and verify Section 3.1.
- **Initramfs fails with `AF_PACKET: Address family not supported by protocol`**: Stage and `modprobe af_packet` inside the initramfs before calling `udhcpc`.
- **Node boots and responds to `ping`/`ssh`, but stays `Booting` (Amber) in FastFarm**: The target OS is not calling `POST $FF_SERVER/api/v1/nodes/$FF_MAC/ready`. Verify `fastfarm-ready` is running and can reach `FF_SERVER` (see Section 3.3 and check `/logs`). Note that `systemd` does not pass kernel cmdline `FF_*` tokens into service environments, so `fastfarm-ready` on `systemd` distros (e.g. Ubuntu 24.04) must read `FF_SERVER`, `FF_MAC`, and `FF_IMAGE` from `/proc/cmdline`.
- **Ubuntu/Debian `.ko.zst` modules fail to load in `busybox-static` initramfs**: Decompress staged `.ko.zst` modules to plain `.ko` (`zstd -d`) and run `depmod -b /stage "$kv"` at build time, and guard storage `modprobe` calls with `/proc/filesystems` / `/sys/module` checks for built-in (`=y`) kernel features (see `ubuntu-24.04/Containerfile` in [svyourmom/fastfarm-images](https://github.com/svyourmom/fastfarm-images)).
- **Multiple `systemd` nodes boot with the exact same IP address**: On `systemd` distros (such as Ubuntu 24.04), truncating `/etc/machine-id` alone is not enough — `dbus` bakes `/var/lib/dbus/machine-id` at image build time, and `systemd` copies it back into `/etc/machine-id` on boot so every node sends the same `systemd-networkd` DHCPv4 DUID Client-ID. Always delete `/var/lib/dbus/machine-id` alongside `: > /etc/machine-id`, and set `[DHCPv4]` → `ClientIdentifier=mac` in `/etc/systemd/network/20-dhcp.network` so leases stay keyed by NIC MAC (matching iPXE and Discovery).

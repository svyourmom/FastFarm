# FastFarm — Web UI Layout & Interaction Specification (MVP)

> **Purpose**: This document defines the concrete page layout, component hierarchy, visual states, and API/SSE bindings for FastFarm's embedded Web UI (`web/`). It complements [GETTING_STARTED.md](./GETTING_STARTED.md) and [DESIGN_SPEC.md](./DESIGN_SPEC.md) so frontend and backend tracks can be implemented in parallel without ambiguity.

---

## 1. Design Principles & Tech Direction

- **Zero-Friction, Operations-First**: High signal-to-noise dashboard designed for homelab and HPC operators. No login screens, no onboarding modals blocking access.
- **Single Embedded Bundle**: Built into static assets under `web/dist/` and embedded into the Go binary via `//go:embed` (`web/embed.go`), served as an SPA fallback on `FF_HTTP_PORT` (`8080`).
- **Recommended Frontend Stack**: Vite + React + TypeScript + Tailwind CSS (lightweight, zero runtime server dependency, strict TypeScript types generated or mirrored from the API contract). *(Any equivalent SPA framework is acceptable as long as it outputs static assets to `web/dist/` and conforms to the layouts and bindings below.)*
- **Responsive Breakpoints**:
  - Desktop (`>= 1280px`): Persistent left sidebar + main content + right Activity Feed panel on the Dashboard.
  - Tablet (`768px–1279px`): Collapsible left sidebar; Dashboard Activity Feed stacks below the node table.
  - Mobile (`< 768px`): Top hamburger nav; tables collapse into summary cards.

---

## 2. Global Application Shell

Every view shares a persistent two-part chrome: the **System Health & Preflight Bar** across the top, and the **Left Navigation Rail**.

```text
+-----------------------------------------------------------------------------------+
| [● TFTP:69 OK] [● HTTP:8080 OK] [NIC: eth0 192.168.1.10] [Default OS: Ready]      |
| [SSH Key: Not Set — Paste Key ▾]                                 [PXE Details →]  |
+------------------+----------------------------------------------------------------+
|  FASTFARM        |                                                                |
|  v0.1            |                                                                |
|                  |                                                                |
|  ● Node Status   |                      <ACTIVE VIEW CONTENT>                     |
|  ○ Images        |                                                                |
|  ○ Inventory     |                                                                |
|  ○ PXE           |                                                                |
|  ○ Clustering    |                                                                |
|  ○ Logs          |                                                                |
|  ○ Time          |                                                                |
|                  |                                                                |
|  ──────────────  |                                                                |
|  SSE: Connected  |                                                                |
+------------------+----------------------------------------------------------------+
```

### 2.1 Top System Health & Preflight Bar
- **Data Source**: `GET /api/v1/pxe/health` (initial load + updated on SSE health events or 15s poll) and `GET /api/v1/settings`.
- **Always-visible pills**:
  - **TFTP (`UDP/69`)**: Green dot (`Listening`) | Amber dot (`Port Conflict`) | Red dot (`Stopped`).
  - **HTTP (`TCP/8080`)**: Green dot (`Reachable`).
  - **Interface / IP**: Monospace chip, e.g. `enp3s0 · 192.168.1.50`.
  - **Images Ready**: Shows Discovery OS + Default Image status (e.g., `Default OS: Ready` or animated spinner `Default OS: Preparing...`).
- **Quick SSH Key Control**:
  - If unset: compact button `+ Set Default SSH Key` that expands an inline popover (`<textarea>` for `ssh-ed25519 ...` + **Save** → `PATCH /api/v1/settings`).
  - If set: green badge `SSH Key: Configured (Edit)` showing key fingerprint/comment.
- **Quick Link**: Clicking any health pill or `PXE Details →` navigates to the **PXE** view.
- **Color Mode Toggle (`Light` / `Dark`)**: Follows the OS `prefers-color-scheme` by default and persists explicit overrides in `localStorage` (`ff-theme`) using `[data-mode="light"|"dark"]`, matching the static documentation website (`docs/website/`).

### 2.2 Left Navigation Rail
Fixed `220px` width on desktop. Items in exact order:
1. **Node Status** (`/`) — Default landing view. Badge shows count of `Online` / total nodes.
2. **Images** (`/images`) — Image Management & Git sync.
3. **Inventory** (`/inventory`) — Detailed hardware inventory & node actions.
4. **PXE** (`/pxe`) — PXE health, counters, Router DHCP Settings card, and the optional Head-Node Mode gateway panel (`FF_DHCP_ENABLED=true`, §4.4).
5. **Clustering** (`/clustering`) — Kubernetes (k3s) cluster bootstrapping: create clusters, assign control-plane/worker nodes, watch formation, download kubeconfig (Slice A, [KUBERNETES.md](./KUBERNETES.md)).
6. **Logs** (`/logs`) — Live server-log tail for lightweight troubleshooting & tuning: bounded in-memory ring buffer served via `GET /api/v1/logs`, polled auto-tail with pause/resume, source filter chips layered with substring filter, and copy/download of the visible lines.
7. **Time** (`/time`) — Cluster time source of truth, per-node clock skew telemetry, stateless NTP settings, and an opt-in (off by default) control to sync bare-metal BIOS/UEFI RTCs (DESIGN_SPEC §9.5).
- *(v2 Roadmap)*: **Log Export Setup** (on the Logs page) — export the server-log buffer as filtered downloads (NDJSON / CSV / plain text) and configure continuous shipping to an external destination (e.g. syslog or HTTP webhook endpoint).
- **Footer Indicator**: Live SSE stream status (`SSE: Live` green dot, or `Reconnecting...` amber dot with auto-backoff).

---

## 3. Shared Status Tokens & Badges

The embedded Web UI and static documentation website share the **University Workbench** design token set (`--bg-page`, `--bg-surface`, `--bg-subtle`, `--text-primary`, `--text-secondary`, `--border`, `--accent`, `--accent-soft`, `--status-online`, `--status-provisioning`, `--status-offline`, plus self-hosted `Newsreader`, `Inter`, and `JetBrains Mono` fonts bundled offline for airgapped LANs).

Used consistently across all views so operators can scan cluster state at a glance:

| State | Light / Dark Token | Label | Meaning |
| :--- | :--- | :--- | :--- |
| `discovering` | Blue (`#1D4ED8` / `#60A5FA`) | `Discovering` | Running Discovery OS hardware scan |
| `booting` | Amber (`#B45309` / `#FBBF24`) | `Booting` | Fetching kernel/initrd/squashfs or booting into RAM |
| `online` | Green (`#15803D` / `#4ADE80`) | `Online` | Called `/ready` and sending 30s heartbeats |
| `offline` | Warm Gray (`#57534E` / `#A8A29E`) | `Offline` | Missed heartbeats > 90s |
| `disabled` | Warm Gray (`#57534E` / `#A8A29E`) | `Disabled` | Exits iPXE to local disk on boot |

Build status and queue badges (Image Management):
- `pending` (Gray), `building` (Blue + spinner), `ready` (Green), `failed` (Red), plus a separate `queued` (Amber) badge while waiting behind the active FIFO build.
- Ready Git images with a newer upstream commit also show a subtle amber **Update available** chip; the action offers **Rebuild** and does not replace the working artifacts until that build completes.

---

## 4. Core Views

### 4.1 Node Status Dashboard (`/`)

**Layout**: Top summary KPI strip (4 compact stat cards: `Online`, `Booting / Discovering`, `Offline`, `Total Nodes`) above a **two-column split** (~68% Node Table on the left, ~32% Live PXE Activity Feed on the right).

```text
+--------------------------------------------------+-----------------------------+
| [Online: 4] [Booting: 1] [Offline: 1] [Total: 6] |                             |
+--------------------------------------------------+  LIVE PXE ACTIVITY FEED     |
| Filter: [Search host/MAC/tag...] [All States ▾]  |  [● Live] [Pause] [Clear]   |
+--------------------------------------------------+-----------------------------+
| NODE / MAC     STATE        IP & SSH      IMAGE  |  15:42:11 [ONLINE]          |
| ──────────────────────────────────────────────── |  node-02 (aa:bb:..:02)      |
| node-01        ● Online     192.168.1.41  default|  Ready on 192.168.1.42       |
| aa:bb:cc:01    up 2h 14m    [Copy ssh ⧉]  #x86_64|  image: gpu-ubuntu24        |
|                                           #nvidia|  ─────────────────────────  |
| ──────────────────────────────────────────────── |  15:41:48 [BOOTING]         |
| node-02        ● Booting    —             gpu-24 |  aa:bb:..:02 -> gpu-ubuntu24 |
| aa:bb:cc:02    12s ago                    #nvidia|  Fetching rootfs.squashfs   |
| ──────────────────────────────────────────────── |  ─────────────────────────  |
| (Empty state if 0 nodes: PXE quick-check card    |  15:41:02 [DISCOVERING]     |
|  linking directly to Router Option 66/67 setup)  |  Unknown MAC aa:bb:..:02    |
|                                                  |  Serving Discovery OS       |
+--------------------------------------------------+-----------------------------+
```

- **Node Table Columns**:
  1. **Node**: Hostname (or MAC fallback) + muted monospace MAC address underneath + uptime/last-seen relative timestamp.
  2. **Status**: Explicit lifecycle badge (`Discovering` / `Booting` / `Online` / `Offline` / `Disabled`).
  3. **IP & Access**: Live IPv4 address + one-click copy button copying `ssh root@<ip>` with brief `Copied!` toast (disabled when IP is empty).
  4. **Active Image**: `last_booted_image` name (with pin icon if `pinned_image_id` is set).
  5. **Tags**: Compact `#tag` pills (`#x86_64`, `#nvidia`, `#nvme`, etc.; max 4 shown + `+N` overflow).
- **Row Interaction**: Clicking a row navigates to `/inventory?node=<id>` (opening that node's hardware drawer).
- **Empty State (0 Nodes)**: Clear card stating *"Waiting for your first PXE boot"*, confirming TFTP/HTTP readiness, and providing a button to open **PXE Settings** (Option 66/67).
- **Live PXE Activity Feed (Right Pane)**:
  - Subscribes to `GET /api/v1/events` (SSE), keeping the latest 200 events in memory.
  - Displays timestamp, event type badge (`TFTP`, `DISCOVERY`, `CHECKIN`, `BOOT`, `ONLINE`, `OFFLINE`, `BUILD`, `ERROR`), MAC/node label, and human-readable detail line.
  - Controls: `Pause / Resume` scroll, `Clear` view, and level filter (`All` | `PXE/Boot` | `Errors`).

---

### 4.2 Image Management (`/images`)

**Layout**: Header action bar (`+ Add Image`, `Connect Git Repo`, `Preview Selection`) + two tabs or stacked sections (**Images Table** and **Connected Git Repositories**), plus expandable/drawer views for **Create/Edit Image**, **Build Logs**, and **Tag Selection Preview**.

```text
+------------------------------------------------------------------------------+
| Image Management         [Preview Selection] [Connect Git Repo] [+ Add Image]|
+------------------------------------------------------------------------------+
| NAME            SOURCE   ARCH    TAGS / REQUIRED        PRI  STATUS   ACTIONS|
| ──────────────────────────────────────────────────────────────────────────── |
| default-x86_64 ★ Built-in x86_64  (fallback default)       0  ● Ready  [Logs] |
| default-arm64 ★  Built-in arm64   (fallback default)       0  ● Ready  [Logs] |
| gpu-ubuntu24    Git@a1b2 x86_64  #nvidia* #cuda          20  ● Ready  [Build]|
|                                  (* = required)                       [Edit] |
| cpu-compute     UI       x86_64  #x86_64                 10  ◌ Bldg   [Logs] |
+------------------------------------------------------------------------------+
| CONNECTED GIT REPOSITORIES                                      [Sync All ↻] |
| https://github.com/org/fastfarm-images (main · a1b2c3d · synced 4m ago)      |
+------------------------------------------------------------------------------+
```

- **Image Actions**:
  - **Build / Rebuild** (`POST /api/v1/images/{id}/build`) queues through the single-worker FIFO worker. Duplicate Build is disabled while `building` or `build_queued`; a ready Git image with `update_available` shows **Update available** and offers **Rebuild**.
  - **Logs** (opens slide-over log viewer streaming/fetching `build_log`; build logs are polled while `building || build_queued`)
  - **Edit** (`PATCH /api/v1/images/{id}`): name, `oci_ref` / `Containerfile`, `#tags` chip input, `required_tags` toggle per tag, `priority` integer, `enabled` switch, `is_default` switch.
  - **Delete** (`DELETE /api/v1/images/{id}`, disabled on active default image unless another default is chosen).
- **Preview Selection Drawer/Modal** (`GET /api/v1/selection/preview`):
  - Table of all discovered nodes showing: `Node` | `Node #tags` | `Current Booted Image` | `Next Reboot Image` | `Winning Score & Reason` (e.g., `Pinned`, `Score 30 (2 tags + pri 10)`, or `Fallback default`).
  - The Next Reboot cell includes a build badge for non-ready destinations: `pending — builds on demand`, `queued`, or `building`.
  - Highlights rows where `Next Reboot Image != Current Booted Image` in amber so operators can verify impact before rebooting nodes.
- **Add / Edit Image Modal**:
  - Toggle source mode: **OCI Registry Reference** (`oci_ref`) vs **Containerfile** (inline editor / path).
  - Tag input auto-normalizes lowercase `#tag` prefixes and lets users mark individual tags as `Required`.

---

### 4.3 Node Inventory (`/inventory`)

**Layout**: Searchable/filterable full-width **Hardware Inventory Table** (Hostname/MAC, Status, Arch, CPU Summary, RAM, GPUs/Accelerators, Storage Summary, `#tags`, Pinned Image) + a right-hand **Node Inspector Drawer** (`480px–560px` wide) when any node is selected. The toolbar also provides **Export YAML** and **Import YAML** actions next to Search and Tag Filter.

```text
+-----------------------------------------------+------------------------------+
| Node Inventory   [Export YAML] [Import YAML] [Search...] [Tag Filter ▾] | NODE INSPECTOR: node-01  [✕] |
+-----------------------------------------------+------------------------------+
| NODE       ARCH   CPU         RAM    GPUS     | Status: ● Online             |
| ───────────────────────────────────────────── | IP: 192.168.1.41 [Copy ssh ⧉]|
| node-01    x86_64 32c/64t     256GB  2x H100  | MAC: aa:bb:cc:dd:ee:01       |
| node-02    x86_64 16c/32t      64GB  —        |                              |
|                                               | ── Controls ──────────────── |
|                                               | Hostname: [node-01    ][Save]|
|                                               | Pin Image: [Auto (Tags)   ▾] |
|                                               | Boot State: [Enabled ▾]      |
|                                               | OS Reboot: [Reboot OS]       |
|                                               |                              |
|                                               | ── Tags ──────────────────── |
|                                               | Auto:   [#x86_64] [#nvidia]  |
|                                               | Manual: [#rack-1 ✕] [+ Add]  |
|                                               |                              |
|                                               | ── Hardware Report ───────── |
|                                               | System: Supermicro SYS-421GE |
|                                               | CPU: AMD EPYC 9354 (32c/64t) |
|                                               | Memory: 262,144 MiB          |
|                                               | PCI/GPUs (table)             |
|                                               | NICs & Link Speeds (table)   |
|                                               | Block Devices (table)        |
|                                               |                              |
|                                               | ── Danger Zone ───────────── |
|                                               | [Delete Node (Re-discover)]  |
+-----------------------------------------------+------------------------------+
```

- **Multi-Select Bulk Action Bar**:
  - Every table row (and mobile card) includes a selection checkbox (stopping row-click propagation so clicking a node still opens the inspector drawer); the header checkbox toggles all currently filtered rows with `indeterminate` state. Selection persists across background 15 s polls.
  - When one or more nodes are selected, a sticky bar above the table displays `N selected` (plus hidden-by-filter count when filtered), **Clear**, and bulk operations across the selected nodes: **Add tag**, **Remove tag** (dropdown of removable manual tags only), **Pin image** (`Auto (Tag Scoring)` or any enabled `ready`/`pending`/`building` image), **Reboot OS** (confirms **`Reboot 1 online node (in-band)?`** / **`Reboot N online nodes (in-band)?`**, skipping non-online/already-queued nodes, plus **Cancel reboots** when any selected node is queued), and **Disable** / **Enable** PXE boot (`status: disabled` and `status: discovering` respectively).
- **Inspector Controls**:
  - **Hostname Edit** → `PATCH /api/v1/nodes/{id}`
  - **Pin Image Dropdown** (`Auto (Tag Scoring)` or any enabled `ready`, `pending`, or `building` image) → `PATCH /api/v1/nodes/{id}`. Unbuilt entries are labeled `not built — builds on demand` or `building…`; pinning a pending image shows `Pinned to <name> — on-demand build queued`.
  - **Disable / Enable PXE Boot** (`status: disabled` exits iPXE to local disk; re-enabling transitions `disabled → discovering` per `core.CanTransition`) → `PATCH /api/v1/nodes/{id}`
  - **Reboot OS (in-band)**: available only for an `online` node; other statuses disable the button with the tooltip *"In-band OS reboot requires an Online node; use a BMC/IPMI plugin or physical power cycle for offline/hung nodes."* Confirmation is titled **Reboot OS (in-band)?** and explains that the soft `fastfarm-ready` reboot runs within ≤30 s, uses no SSH/IPMI/BMC, and PXE-boots into the selected image. It calls `POST /api/v1/nodes/{id}/reboot`; the amber **OS reboot queued (≤30s)** badge offers **Cancel**, which calls `DELETE /api/v1/nodes/{id}/reboot`. This row is visually separate from **Out-of-Band / BMC** and plugin power actions.
  - **Manual Tags Editor**: Auto tags shown as read-only chips; manual tags can be added/removed (`PATCH /api/v1/nodes/{id}`).
  - **Out-of-Band / BMC Editor**: `BMC IP`, `BMC Username`, and a write-only `BMC Password` input. The section appears when a registered plugin has `needs_bmc_creds: true` **or** the node already has BMC IP, username, or stored password data; otherwise it is hidden. If plugin removal leaves existing BMC data, a muted note explains that the settings remain editable. Saving patches the node; a configured password is represented only by `has_bmc_password: true`, with an explicit **Clear** action to send `bmc_password: ""`. Omitting a new password preserves the stored secret.
  - **Conditional Plugins UI**: when `GET /api/v1/plugins` returns at least one manifest, a **Plugins** status/remove card shows liveness, last-seen time, and global actions; matching node capabilities appear in the inspector with tag filtering, offline-disabled buttons, confirmation, and dynamic parameter forms. With `{"plugins": []}`, the card, badges, and action buttons render nothing.
  - **Pending image pin**: an amber `pending: <image-name>` badge appears in the table and inspector while an imported image name has not been created or synced yet. The inspector offers **Clear** (`pending_pinned_image: ""`); selecting a concrete image also clears a stale pending pin.
  - **Pre-seeded nodes**: rows with `arch === ''` show `—` for Arch/CPU/RAM/GPUs/Storage with the tooltip *"Pre-seeded — awaits first Discovery PXE boot"*; the inspector explains that hardware collection is still pending.
  - **YAML dialogs**: **Export YAML** summarizes the nodes-only download and has an unchecked **Include BMC passwords (plaintext)** checkbox with a safety warning. **Import YAML** accepts a `.yaml`/`.yml` file or pasted text, previews create/update/unchanged counts, per-node actions, warnings, queued builds, and validation errors, then applies only a valid preview and refreshes the table.
  - **Delete Node Button**: Confirmation dialog explaining *"Deleting this node removes its record and forces Discovery OS auto-re-scan on its next PXE boot."* Calls `DELETE /api/v1/nodes/{id}`.

---

### 4.4 PXE Management (`/pxe`)

**Layout**: Two-column grid at top (**Service Health Panel** on left, **Router DHCP Settings Card** on right) + full-width **Boot Assets & Request Telemetry** section underneath.

```text
+----------------------------------------+------------------------------------+
| SERVICE HEALTH                         | ROUTER DHCP SETTINGS               |
| ────────────────────────────────────── | Configure these in your router's   |
| ● TFTP Server (UDP/69)     Listening   | DHCP server to enable PXE boot:    |
| ● HTTP Boot (TCP/8080)     Reachable   |                                    |
|   http://192.168.1.50:8080             | Option 66 (Next-Server / TFTP)     |
| ● Interface   enp3s0 (192.168.1.50)    | [ 192.168.1.50         ] [Copy ⧉]  |
|   Override via FF_BIND_INTERFACE       |                                    |
|                                        | Option 67 (Bootfile — per client   |
| (If UDP/69 conflict: Amber warning     |  arch, Option 93)                  |
|  box naming conflicting listener/err)  | UEFI x86_64 (93 = 7/9)             |
|                                        | [ ipxe-x86_64.efi    ] [Copy ⧉]    |
|                                        | UEFI arm64 (93 = 11)               |
|                                        | [ ipxe-arm64.efi     ] [Copy ⧉]    |
|                                        | Legacy BIOS x86_64 (93 = 0)        |
|                                        | [ undionly.kpxe       ] [Copy ⧉]   |
|                                        | ipxe.efi also stays staged as a    |
|                                        | host-arch alias for single-arch    |
|                                        | routers.                           |
|                                        | ▸ Mixed-Arch DHCP Snippets:        |
|                                        |   dnsmasq / ISC dhcpd [Copy ⧉]     |
|                                        |   (full guide: MIXED_ARCH_PXE.md)  |
+----------------------------------------+------------------------------------+
| BOOTLOADERS & BUILT-IN IMAGES          | LIVE REQUEST COUNTERS & ERRORS     |
| ● undionly.kpxe (BIOS)          Ready  | TFTP Requests: 14                  |
| ● ipxe-x86_64.efi (UEFI x86_64) Ready  | iPXE Scripts Served: 14            |
| ● ipxe-arm64.efi (UEFI arm64)   Ready  | Checkins / Ready Callbacks: 6 / 42 |
| ● Discovery OS   [x86_64 ●] [arm64 ●]  | Recent Errors: None                |
| ● Default Starter Image                   |                                    |
|     [x86_64 ●] [arm64 ●]                |                                    |
+----------------------------------------+------------------------------------+
```

- **Data Source**: `GET /api/v1/pxe/health` + live increments via `GET /api/v1/events`. Per-arch bootfile/readiness rows use the additive mixed-arch health fields (`option_67_uefi_x86_64`, `option_67_uefi_arm64`, `bootloaders_uefi_x86_64`, `bootloaders_uefi_arm64`, `discovery_os_by_arch`, `default_image_by_arch`) and fall back to the aggregate fields (`option_67_uefi`, `bootloaders_uefi`, `discovery_os`, `default_image`) when absent.
- **Mixed-Arch DHCP Snippets**: collapsible `<details>` block with copyable dnsmasq and ISC dhcpd Option 93 snippets rendered from the live `ip_address`; links to `docs/MIXED_ARCH_PXE.md` for the full guide (Kea, pfSense/OPNsense, UniFi).
- **v2 Placeholder Footer**: Subtle muted note indicating upcoming v2 vendor router setup guides (UniFi, pfSense/OPNsense, MikroTik, dnsmasq) and ProxyDHCP helpers.
- **Head-Node Mode panel (opt-in, `FF_DHCP_ENABLED=true`)**: When the health payload carries an enabled `dhcp` section, the page gains a **Built-In DHCP & Gateway — Head-Node Mode** card (status badge, cluster NIC + CIDR, address pool + lease time, DNS forwarder, NAT direction `<cluster-iface> → <upstream-iface>` or `Disabled (Airgapped)`, upstream management NIC/IP), an **Active DHCP Leases** table (MAC / IP / hostname / expires, count badge), and a **Laptop Access Helper** card (copyable `ssh -J` jump command + static-route values prefilled from `upstream_ip` and the cluster subnet). The Router DHCP Settings card is annotated ("Not needed — FastFarm's built-in DHCP server is active on `<iface>`") with its Option 66/67/93 values collapsed into a reference `<details>`. With the gateway off the layout is unchanged except a one-line footnote mentioning Head-Node Mode. Data: the additive `dhcp` object on `GET /api/v1/pxe/health` (frozen DTO contract: [DHCP_GATEWAY.md §6](./DHCP_GATEWAY.md#6-web-ui-integration-pxe)); mock scenario `?ff_mock=dhcp`.

---

### 4.5 Clustering (`/clustering`) — Kubernetes (k3s) Bootstrapping + GPU Operators

**Layout**: create form on top, cluster card grid, and an expandable detail panel for the selected cluster. Operator guide: [KUBERNETES.md](./KUBERNETES.md).

- **① Create cluster**: name input + image picker (enabled `ready`, `pending`, and `building` images; the `#k8s` recipe is the cluster image) → `POST /api/v1/clusters`. Pending entries are labeled as building on demand and building entries as `building…`; selecting one triggers demand through the shared FIFO queue. The join token is generated server-side — the UI only ever shows its 4-char prefix (D3).
- **Cluster cards**: name, computed status badge (D6 — `provisioning` amber / `forming` blue pulsing / `ready` green, §3-style tokens; the server computes, the UI only renders), node count, CP Kubernetes-ready indicator, workers-ready count, kubeconfig ✓ flag, and a compact **GPU badge** (`N × GPU` or `GPU ops on`) once any operator reports capacity or is enabled (Slice B). The server reports `provisioning` until the control plane is OS-online, `k8s_ready`, and has a non-empty kubeconfig; workers count only when both OS-online and `k8s_ready`. Click to open/close the detail panel.
- **② Detail — status cards**: Status, Control-plane (`k3s ready` / `waiting for k3s` when its OS is online but Kubernetes is not ready / `not online yet`), Workers joined (`ready / expected`; expected comes from loaded member data, or `—` while members are loading), Join token prefix (copyable).
- **② Detail — hardware-detection banner (Slice B, D4)**: when `#nvidia` / `#amd`-tagged members exist while the matching operator is disabled, a non-intrusive cyan banner offers a one-click **Enable**.
- **② Detail — GPU Operators (Slice B)**: NVIDIA CUDA & AMD ROCm cards, each with an enable toggle, status pill (disabled/pending/installing/ready/degraded — `AddonStatusPill`), live `N × nvidia.com/gpu` capacity badge, the agent's status message, a **driver-mode** selector (`preinstalled`/`in-tree` recommended vs `operator`/`kmm`), a collapsible `values.yaml` editor (Save/Revert), and an inline warning when enabled while GPU-tagged members boot an image lacking the vendor tag (D5). Patches go to `PUT .../addons/{addon_id}`.
- **② Detail — assign members**: direct **Add nodes** multi-select picker listing all unassigned discovered nodes (showing hostname/MAC, status, arch, `#nvidia`/`#amd`/`#k8s` badges, inline role select, inline per-node image override, and arch-mismatch warning) with **Select all**, **Select `#k8s`**, **Clear**, and **Assign selected (`N`)** → `POST .../nodes`. No manual `#k8s` pre-tagging is required: assignment pins nodes to the chosen image automatically, defaults the first non-GPU selected node to `control-plane` when the cluster has none (enforcing the single-CP rule, D4), and auto-selects the matching vendor+arch GPU `#k8s` image override for `#nvidia`/`#amd` workers (Slice B, D5). A collapsible **Enter MAC manually** form stays available for pre-seeded or unseen MACs.
- **② Detail — members table**: MAC, role badge, node status (`NodeStatusBadge` + hostname), k3s node name with a green `ready` or amber `joining` pill from live `k8s_ready` telemetry, effective **Image** (pinned override or cluster image), per-row **Reboot OS** (for Online members, with **`Reboot OS (in-band)?`** confirmation, or amber **Queued (≤30s)** + **Cancel**), and **Remove** (`DELETE .../nodes/{mac}`). An OS-online member without `k8s_node` shows `—` plus a muted `waiting for k3s` hint; offline members show only `—`.
- **③ Detail — actions**: **Download kubeconfig** (disabled until `has_kubeconfig`; raw YAML via `GET .../kubeconfig`), **Reboot pending (`M`)** (shown when Online members are not yet booted into their assigned cluster image, with **`Reboot 1 cluster node (in-band)?`** / **`Reboot M cluster nodes (in-band)?`** confirmation), **Rotate token** (confirm → `PATCH {rotate_token:true}`), **Delete cluster** (confirm → `DELETE`; members return to the unassigned pool).
- **Data**: `GET /api/v1/clusters` + `GET /api/v1/clusters/{id}/nodes` + (in detail) `GET .../addons` polled ~10 s; no cluster events in the Live Feed (`core.EventType` frozen). Node Status (`/`) shows a violet cluster badge (`cluster-id · CP`/`· worker`) on rows with a `cluster_id`.

---

### 4.6 Logs (`/logs`)

**Layout**: Full-width monospace server log console backed by `GET /api/v1/logs` (bounded in-memory ring buffer tee'd from Go's stdlib `log` output, capturing TFTP `RRQ`/`OACK`, HTTP boot/checkin/ready logs, build output, cluster/node agents, Git sync, DHCP, plugins, and API errors). The client buffer retains up to 5,000 lines.

- **Toolbar Controls**:
  - Live poll indicator (`Tailing · 2s`) with `Pause / Resume` toggle
  - Source chips: `All`, `boot`, `tftp`, `build`, `cluster`, `node`, `gitsync`, `dhcp`, `plugins`, and `api`. Matching ignores an optional leading Go timestamp; `build` also includes `builder:` and `default-image:`, and `node` includes `node[` lines.
  - Substring filter input, ANDed with the selected source chip and showing `N of M lines` count
  - `Copy` and `Download (.log)` actions for the visible filtered output
- **v2 Roadmap**: Filtered NDJSON/CSV export and continuous external log shipping (syslog / HTTP webhook).

---

### 4.7 Time (`/time`)

**Layout**: **Cluster Time Reference** UTC clock header above a two-column settings/upstream grid (**Upstream Time Sources** + **Boot-Time Settings (Stateless)**), a dynamic amber **How to resolve clock skew** card when needed, and the full-width **Node Clocks** table. Polls `GET /api/v1/time` every 15 s (with a manual **Refresh** button).

- **Cluster Time Reference**: Displays the FastFarm host's live UTC clock (`server_time`), which serves as the baseline for server-computed per-node clock skew. The sync threshold is **±2 seconds**.
- **Upstream Time Sources**: Shows each configured upstream NTP server's probe status (`synced` green with stratum / offset / RTT / last check, or `unreachable` red with error). With no upstream servers, **relay mode** explains that nodes step their in-RAM clocks from the FastFarm host over HTTP using `server_time_ms` at boot; configured NTP peers are tried first with `ntpd -n -q -p`, with HTTP relay fallback when all fail.
- **Boot-Time Settings (Stateless)** (`PATCH /api/v1/time`):
  - **Upstream NTP sources** (comma-separated hostnames/IPs; empty → relay mode).
  - **Default timezone** (IANA name applied ephemerally in RAM on boot; empty leaves node TZ untouched).
  - **Write system time to hardware RTC (opt-in)** amber checkbox (`rtc_sync`, **off by default**): runs `hwclock --systohc --utc` at boot globally or per-node via `#rtc-sync` to persist an already-synced clock; it does not sync a skewed clock by itself.
- **Skew Resolution Card**: Appears above **Node Clocks** whenever a reported node is skewed or has clock issues. It gives numbered steps to verify the FastFarm host/NTP source, optionally handle hours-off local-time RTCs with `#rtc-sync`, and apply settings with **Reboot OS** (or **Sync All → Rebuild** for older custom images).
- **Node Clocks Table**: Lists each node's `Node` (hostname + MAC), `Status`, `Skew` (`±ms`/`±s`), `Sync` (`synced` / `skewed` / `no data`), `Timezone`, `RTC` (`UTC` / `local` amber warning / `unknown`), `Notes`, and **Action**. Online skewed nodes offer **Reboot OS** with the standard **Reboot OS (in-band)?** confirmation; queued nodes show amber **Queued (≤30s)** plus **Cancel**, using the existing reboot/cancel APIs without new routes.

---

## 5. Frontend File Layout (`web/`)

```text
web/
├── embed.go                      # Go //go:embed dist/* helper for internal/api
├── package.json
├── tsconfig.json
├── vite.config.ts                # Dev proxy to :8080 for /api, /boot, /assets
├── index.html
└── src/
    ├── main.tsx
    ├── App.tsx                   # Router + Global Shell
    ├── api/
    │   ├── types.ts              # Strict API DTOs matching internal/core/dto.go
    │   ├── client.ts             # Typed fetch wrapper for /api/v1/*
    │   ├── events.ts             # EventSource (SSE) hook with auto-reconnect
    │   ├── mocks.ts              # Dev/demo mock scenarios (?ff_mock=...)
    │   └── mocks.stub.ts         # Production tree-shaken mock stub
    ├── hooks/
    │   └── useQuery.ts           # Polling + manual refresh data hook
    ├── lib/
    │   └── format.ts             # Human-readable relative time & unit formatters
    ├── components/
    │   ├── HealthBar.tsx         # Persistent top health & SSH key bar
    │   ├── Sidebar.tsx           # Left navigation rail + SSE status
    │   ├── StatusBadge.tsx       # Node & build status badges
    │   ├── TagPill.tsx           # Normalized #tag chips
    │   ├── CopyButton.tsx        # One-click copy with toast feedback
    │   ├── ConfirmDialog.tsx     # Confirmation dialog for destructive actions
    │   ├── EditImageModal.tsx    # Edit image metadata/tags/default modal
    │   ├── InventoryYamlModals.tsx # Export/import YAML dialogs and validation preview
    │   ├── PluginActions.tsx     # Conditional Plugins card, node buttons & param modal
    │   ├── GitRepos.tsx          # Connected Git repositories panel & sync trigger
    │   ├── Icons.tsx             # Inline SVG icon set
    │   ├── PreviewSelection.tsx  # Live tag-selection preview drawer
    │   ├── Toast.tsx             # Transient status notifications
    │   └── ActivityFeed.tsx      # Live PXE Activity Feed panel
    └── pages/
        ├── DashboardPage.tsx     # Node Status Dashboard + Live PXE Feed
        ├── ImagesPage.tsx        # Image table, Git repos, modals, log viewer, preview
        ├── InventoryPage.tsx     # Inventory table + Node Inspector Drawer + Plugins card
        ├── PxePage.tsx           # PXE health, counters, Router DHCP & Head-Node Mode
        ├── ClusteringPage.tsx    # Cluster create/assign/GPU operators flow (§4.5)
        ├── LogsPage.tsx          # Live server-log tail console (/logs)
        └── TimePage.tsx          # Cluster time reference, NTP/RTC settings & node skew (/time)
```

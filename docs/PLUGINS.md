# FastFarm — Plugin Architecture & Contract

> **Status**: ✅ **Merged on `main`** — normative architecture and wire contract for FastFarm's companion plugin system; execution plan at [PLANS/plugins.md](./PLANS/plugins.md). Verified in heavy CI (run `50726487191`, 7/7 jobs green); live `svyourmom/farmhand` companion smoke gate remains open.

---

## 1. Overview

FastFarm supports optional, decoupled companion containers—such as Redfish/IPMI power management, switch automation, or BlueField DPU provisioning—without changing FastFarm's standalone installation, container size, or day-1 operating workflow.

- **Zero standalone impact:** FastFarm has no built-in knowledge of external plugins. When zero plugins are registered, the Web UI, navigation, and boot workflows remain completely unchanged.
- **Independent lifecycle:** Plugins run as separate containers (on the same host or any reachable lab/OOB host) and can be updated, restarted, or removed independently of FastFarm.
- **FastFarm is authoritative; plugins are stateless executors:** Node inventory, including optional BMC IP and credentials, lives in FastFarm's SQLite database. A plugin container needs **no mounted config files, secret volumes, or local database**—it can start anywhere it can reach the target network (e.g., an IPMI/OOB VLAN), receive commands + authoritative context from FastFarm, do the work, and return the result.
- **Push-based registration & liveness:** Plugins register themselves on startup and refresh liveness via periodic heartbeats (`30s` interval / `90s` TTL — matching FastFarm's node heartbeat model).
- **No authentication (trusted lab network):** Plugins communicate over the local/trusted lab network without bearer tokens, consistent with FastFarm's homelab design posture (see §7 for credential hygiene & future hardening).
- **Complement to built-in in-band OS reboot:** FastFarm's built-in **Reboot OS** control (`POST /api/v1/nodes/{id}/reboot`) triggers a soft in-band reboot through a healthy **Online** node's `fastfarm-ready` agent without BMC or SSH credentials. Out-of-band BMC/Redfish plugins such as `svyourmom/farmhand` cover everything an in-band agent cannot: powering on cold/off machines, recovering hung or BIOS-locked hosts, setting one-time PXE boot overrides, and mounting virtual media.

---

## 2. Plugin States & UI Behavior

1. **Unregistered (Default):** FastFarm has no record of the plugin. Zero plugin UI elements appear anywhere in the Web UI.
2. **Online:** The plugin has registered and sent a heartbeat within the TTL window (`90s`).
   - Node-scoped capabilities (`scope: "node"`) appear as active action buttons in **Node Inventory** (and node row menus), filtered by each capability's optional `requires_tags`.
   - Global capabilities (`scope: "global"`) appear in a conditional **Plugins** card/drawer (rendered only when ≥1 plugin is registered).
3. **Offline:** No heartbeat has been received within the `90s` TTL window. FastFarm computes `offline` from `last_seen_at` on every registry read (there is no plugin database sweeper), retains the stored manifest in SQLite, greys out/disables its UI actions, and keeps the **Plugins** status card visible so outages are immediately obvious.
4. **Removed:** Deleting a plugin via `DELETE /api/v1/plugins/{name}` (or the **Remove** button in the Plugins status card) clears its manifest from SQLite and removes its actions from the UI until it registers again.

---

## 3. Authoritative Node BMC Fields

To keep plugins completely stateless, FastFarm stores optional out-of-band management fields directly on the `nodes` table:

| Field | Type | Editable Via | Notes |
| :--- | :--- | :--- | :--- |
| `bmc_ip` | `string` | Node Inventory UI / `PATCH /api/v1/nodes/{id}` | IPv4/hostname of the node's BMC (iDRAC, iLO, OpenBMC, Redfish). |
| `bmc_user` | `string` | Node Inventory UI / `PATCH /api/v1/nodes/{id}` | BMC username for Redfish/IPMI actions. |
| `bmc_password` | `string` | Write-only via UI / `PATCH /api/v1/nodes/{id}` | Stored in SQLite; omitted from `GET /api/v1/nodes*` responses. |

Node Inventory shows the BMC editor when a registered plugin has `needs_bmc_creds: true` **or** the node already has `bmc_ip`, `bmc_user`, or `has_bmc_password` data. A non-BMC plugin alone does not show it; after plugin removal, existing BMC data keeps the editor visible for review or clearing.

**Write-only hygiene in management APIs:**
- `GET /api/v1/nodes` and `GET /api/v1/nodes/{id}` return `bmc_ip`, `bmc_user`, and a boolean **`has_bmc_password`**—never the raw password string.
- In `PATCH /api/v1/nodes/{id}`, omitting `bmc_password` leaves the stored password unchanged; sending `""` clears it.
- FastFarm never logs `bmc_password` in `/api/v1/logs`, stdout, or SSE events.
- FastFarm only includes the `bmc` object inside `NodeContext` when forwarding requests to a plugin whose manifest sets `"needs_bmc_creds": true` (so unrelated plugins, such as switch or DPU containers, never receive IPMI passwords).

---

## 4. FastFarm Registry & Proxy Endpoints

All list responses follow FastFarm's object-envelope convention ([internal/core/dto.go](../internal/core/dto.go)).

| Method | Endpoint | Description |
| :--- | :--- | :--- |
| `POST` | `/api/v1/plugins/register` | Registers or updates a plugin manifest and refreshes its heartbeat (`200 OK`). |
| `GET` | `/api/v1/plugins` | Returns `{"plugins": [...]}` with each known plugin's manifest, `status` (`online` \| `offline`), and `last_seen_at`. |
| `DELETE` | `/api/v1/plugins/{name}` | Permanently removes a plugin manifest from SQLite (`204 No Content`). |
| `POST` | `/api/v1/plugins/{name}/actions/{capability}` | Proxies an operator-triggered capability to the target plugin. |

### Action Proxy Request & Validation (`POST /api/v1/plugins/{name}/actions/{capability}`)

The Web UI (or API caller) invokes an action with a lightweight body:

```json
{
  "node_id": "node-aabbccddeeff",
  "extra": {}
}
```

- For `scope: "node"` capabilities, `node_id` (or `mac`) is required; FastFarm loads the authoritative node record from SQLite and constructs the `NodeContext` payload (§5.2) before calling `{callback_url}/actions/{capability}`.
- For `scope: "global"` capabilities, `node_id` is omitted and FastFarm forwards `{"extra": {...}}`.
- **Preflight errors (before contacting plugin):**
  - `404 Not Found` — unknown plugin, capability, or `node_id`.
  - `409 Conflict` — plugin is currently `offline`.
  - `400 Bad Request` — plugin declared `needs_bmc_creds: true` on a node-scoped action but the target node has no `bmc_ip` configured, **or** a declared capability parameter in `params` is missing (`required: true`) or fails type/options validation.
- **Proxy timeout:** `30s` (accommodates slow iDRAC/iLO/Redfish calls). Plugin HTTP status (`200` / `4xx` / `5xx`) and JSON response body are relayed back to the caller; network/timeout errors return `502 Bad Gateway` / `504 Gateway Timeout` with `{"error": "..."}`.

---

## 5. Plugin Container Contract

To integrate with FastFarm, any companion container must adhere to the following contract.

### 5.1 Startup Registration & Heartbeat

On startup, and every **30 seconds** thereafter, the plugin sends `POST {FASTFARM_URL}/api/v1/plugins/register` with its manifest:

```json
{
  "name": "redfish",
  "version": "1.0.0",
  "callback_url": "http://127.0.0.1:8081",
  "needs_bmc_creds": true,
  "capabilities": [
    {
      "id": "power.reboot",
      "label": "Reboot (Redfish)",
      "scope": "node",
      "confirm": true,
      "danger": true,
      "requires_tags": []
    },
    {
      "id": "boot.pxe_once",
      "label": "PXE Boot Once",
      "scope": "node",
      "confirm": false,
      "danger": false,
      "requires_tags": []
    },
    {
      "id": "image.mount",
      "label": "Mount Remote Image",
      "scope": "node",
      "confirm": true,
      "danger": false,
      "requires_tags": [],
      "params": [
        {
          "name": "url",
          "label": "Image URL",
          "type": "url",
          "required": true,
          "placeholder": "http://192.168.1.50:8080/isos/ubuntu.iso"
        },
        {
          "name": "name",
          "label": "Media Name",
          "type": "string",
          "required": false,
          "placeholder": "ubuntu.iso"
        }
      ]
    }
  ],
  "hooks": [
    "node.updated",
    "cluster.assigned"
  ]
}
```

#### Manifest Fields

| Field | Type | Required | Validation / Description |
| :--- | :--- | :--- | :--- |
| `name` | `string` | Yes | Unique plugin identifier (`^[a-z0-9][a-z0-9-]*$`, max 64 chars). |
| `version` | `string` | Yes | Semantic version of the plugin (e.g., `"1.0.0"`). |
| `callback_url` | `string` | Yes | Base URL (`http://` or `https://` only, no trailing slash) where FastFarm reaches the plugin. |
| `needs_bmc_creds` | `bool` | No | Default `false`. When `true`, FastFarm attaches the node's `bmc` block (`ip`, `username`, `password`) to `NodeContext`. |
| `capabilities` | `Capability[]` | Yes | User-triggerable actions exposed by the plugin (may be `[]` for hook-only plugins). |
| `hooks` | `string[]` | No | FastFarm lifecycle events the plugin subscribes to (§5.4). |

#### Capability Descriptor Fields

| Field | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `id` | `string` | Yes | URL-safe capability identifier (`^[a-z0-9][a-z0-9._-]*$`, e.g. `power.reboot`). |
| `label` | `string` | Yes | Human-readable button label rendered in the Web UI. |
| `scope` | `string` | Yes | `"node"` (per-node action in Inventory/Dashboard) or `"global"` (cluster-wide action in Plugins card). |
| `confirm` | `bool` | No | Default `false`. When `true`, the UI prompts via `ConfirmDialog` before executing. |
| `danger` | `bool` | No | Default `false`. When `true`, styles the action button as destructive (amber/red). |
| `requires_tags` | `string[]` | No | Optional `#tag` filter (e.g. `["#bluefield"]`). Capability is only shown on nodes carrying every listed tag. |
| `params` | `CapabilityParam[]` | No | Optional user-supplied inputs rendered in a modal when triggered from the Web UI and forwarded inside `NodeContext.extra` (`extra[param.name]`). Omit or pass `[]` for zero-input actions. |

#### Capability Parameter Fields (`CapabilityParam`)

| Field | Type | Required | Validation / Description |
| :--- | :--- | :--- | :--- |
| `name` | `string` | Yes | Key placed in `extra` (`^[a-z0-9][a-z0-9_-]*$`, unique within the capability). |
| `label` | `string` | Yes | Human-readable form label rendered in the Web UI modal. |
| `type` | `string` | Yes | One of `"string"`, `"url"` (`http://` or `https://`), `"number"`, `"boolean"`, or `"select"`. |
| `required` | `bool` | No | Default `false`. When `true`, UI disables submit until non-empty and FastFarm's action proxy rejects missing/empty values with `400 Bad Request`. |
| `default` | `any` | No | Initial value pre-filled by the Web UI (type must match `type`). |
| `placeholder` | `string` | No | Optional input hint shown in text/url/number fields. |
| `options` | `string[]` | Conditional | Required (non-empty) when `type` is `"select"`; FastFarm validates submitted values belong to this list. |

**UI & proxy behavior for `params`:**
- When `params` is empty or omitted, clicking the capability runs immediately (or prompts via `ConfirmDialog` if `confirm: true`) with `extra: {}`.
- When `params` is non-empty, clicking the capability opens a single modal containing those fields (serving as the confirmation step, with destructive styling if `danger: true`) and submits `POST /api/v1/plugins/{name}/actions/{capability}` with `extra` populated by `{ [param.name]: value }` (blank optional fields are omitted).
- Plugins may still accept additional keys in `extra` from direct API callers; FastFarm validates only the parameters declared in `params` and passes any remaining `extra` keys through unchanged.

### 5.2 `NodeContext` Payload

Every node-scoped action and node lifecycle hook sent by FastFarm uses this standard JSON body:

```json
{
  "node_id": "node-aabbccddeeff",
  "mac": "aa:bb:cc:dd:ee:ff",
  "hostname": "gpu-01",
  "ip": "192.168.10.50",
  "arch": "x86_64",
  "status": "online",
  "last_booted_image": "ubuntu-24.04",
  "pinned_image": "k8s-nvidia",
  "tags": ["#x86_64", "#nvidia", "#nvme"],
  "cluster_id": "cl-prod",
  "cluster_role": "worker",
  "bmc": {
    "ip": "192.168.10.150",
    "username": "root",
    "password": "calvin"
  },
  "extra": {}
}
```

- `bmc` is **omitted** unless the target plugin registered with `"needs_bmc_creds": true` and `bmc_ip` is set on the node.
- `cluster_id`, `cluster_role`, `pinned_image`, `last_booted_image`, `hostname`, and `ip` are omitted when unset.
- **Forward compatibility:** Plugins **should ignore unknown JSON fields** when decoding `NodeContext` (avoid strict `DisallowUnknownFields`) so additive fields in future FastFarm releases never break existing plugins.

### 5.3 Action Endpoints (Required per Capability)

For every entry in `capabilities`, the plugin must expose:

`POST {callback_url}/actions/{capability_id}`

- **Request body:** `NodeContext` JSON (for `scope: "node"`) or `{"extra": {...}}` (for `scope: "global"`).
- **Success response:** `200 OK` with a JSON object, e.g. `{"status": "ok", "detail": "Node rebooted via Redfish"}`. FastFarm surfaces `detail` in a success toast in the Web UI.
- **Error response:** `4xx` or `5xx` with `{"detail": "Reason for failure"}`. FastFarm surfaces `detail` in an error toast and logs it.

### 5.4 Lifecycle Hook Endpoints (Optional)

For every event listed in `hooks`, the plugin must expose:

`POST {callback_url}/hooks/{event_name}`

Supported FastFarm lifecycle events:

| Event Name | Emitted When | Payload |
| :--- | :--- | :--- |
| `node.discovered` | A node completes Discovery OS check-in (`POST /api/v1/checkin`). | `NodeContext` |
| `node.booting` | FastFarm serves an image iPXE script (`GET /boot/{mac}.ipxe`). | `NodeContext` |
| `node.online` | A node transitions to `online` via `/ready`. | `NodeContext` |
| `node.offline` | A node misses heartbeats (>90s) and is swept `offline`. | `NodeContext` |
| `node.updated` | Operator edits hostname, manual tags, pinned image, BMC fields, or disabled status. | `NodeContext` |
| `node.deleted` | Operator deletes a node record to force fresh discovery. | `NodeContext` |
| `cluster.assigned` | A node is assigned to a Kubernetes cluster role (`control-plane` / `worker`). | `NodeContext` |
| `image.ready` | An image build finishes `ready`. | `{"image_id": "...", "name": "...", "arch": "...", "extra": {}}` |
| `image.failed` | An image build finishes `failed`. | `{"image_id": "...", "name": "...", "arch": "...", "extra": {}}` |

**Delivery semantics:**
- FastFarm dispatches hooks **asynchronously** through a bounded worker pool with a **`5s` per-request timeout** (only to `online` plugins).
- Hook failures are logged to `/logs` (never containing `bmc.password`) and **never** block or fail PXE boot, check-in, or API responses.
- Plugins should acknowledge hooks with `200 OK` quickly; if a hook triggers slow hardware work (e.g., Redfish PXE-once + power cycle), execute it asynchronously inside the plugin container.

---

## 6. Networking & Deployment Notes

Because FastFarm runs with `network_mode: host` for PXE/TFTP (default HTTP port `8080`, configurable via `FF_HTTP_PORT`), companion containers cannot be reached via Docker bridge DNS names.

- **Same host (isolated container port):** Bind the plugin port to loopback (`-p 127.0.0.1:8081:8081`), set `PLUGIN_CALLBACK_URL=http://127.0.0.1:8081`, and pass `--add-host=host.docker.internal:host-gateway` so the plugin reaches FastFarm at `http://host.docker.internal:8080`.
- **Same host (direct OOB/IPMI VLAN access):** If the FastFarm host has a dedicated IPMI/OOB interface or Head-Node VLAN that bridged containers can't route cleanly, run the plugin with `--network=host`, bind it to `127.0.0.1:8081`, and set `FASTFARM_URL=http://127.0.0.1:8080`.
- **Remote host (e.g., OOB management jump host):** Expose the plugin port on the reachable lab/OOB IP and set `FASTFARM_URL` and `PLUGIN_CALLBACK_URL` to their respective reachable IPs. Because FastFarm supplies BMC IP + credentials per request, the remote container needs zero local secret files.

### Example Standalone Plugin Launch (Same Host)

```bash
docker run -d --name fastfarm-redfish --restart unless-stopped \
  -p 127.0.0.1:8081:8081 \
  -e FASTFARM_URL=http://host.docker.internal:8080 \
  -e PLUGIN_CALLBACK_URL=http://127.0.0.1:8081 \
  --add-host=host.docker.internal:host-gateway \
  fastfarm-redfish:latest
```

---

## 7. Security Posture & Future Hardening

FastFarm targets trusted homelab, research, and isolated cluster networks where zero-friction bring-up comes first:

- **v1 posture (proof-of-work):**
  - `bmc_password` is stored in FastFarm's SQLite database alongside `clusters.join_token` and `settings.ssh_pubkey` (plaintext on `/data/db/fastfarm.db`).
  - No bearer auth between FastFarm and plugins; bind same-host plugins to `127.0.0.1` and do not expose FastFarm or plugins to untrusted networks.
  - Built-in low-friction safeguards apply from day one: `bmc_password` is write-only in the UI API, redacted from server logs/SSE, and only forwarded to plugins that explicitly declare `"needs_bmc_creds": true`.
- **Future hardening (roadmap options if needed):**
  - Optional symmetric encryption-at-rest for `nodes.bmc_password` keyed by a host env var (`FF_SECRET_KEY`).
  - Optional shared HMAC / bearer token between FastFarm and remote plugins (`FF_PLUGIN_TOKEN`).
  - Discovery OS auto-probing of the local BMC IP via IPMI/SMBIOS Type 38 during hardware scan (pre-populating `bmc_ip` automatically).

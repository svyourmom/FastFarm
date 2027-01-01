/**
 * Strict TypeScript mirror of the frozen Wave 0 wire contract:
 *   internal/core/dto.go + internal/core/types.go
 *
 * Field names and JSON shapes MUST match the Go structs field-for-field
 * (docs/UI_LAYOUT.md §5). Do not rename, add, or drop fields here without an
 * explicit contract-change PR against internal/core.
 *
 * Go `time.Time` maps to ISO-8601 strings; `*time.Time` with `omitempty`
 * maps to optional (possibly absent) strings.
 */

// ---------------------------------------------------------------------------
// Enum unions (internal/core/types.go)
// ---------------------------------------------------------------------------

/** NodeStatus — boot-lifecycle state of a node (nodes.status). */
export type NodeStatus =
  | 'discovering'
  | 'booting'
  | 'online'
  | 'offline'
  | 'disabled'
  /** v2-only (diagnostics boot); MVP must never produce it, UI may render it. */
  | 'warning';

/** BuildStatus — OCI-to-squashfs build state of an image (images.build_status). */
export type BuildStatus = 'pending' | 'building' | 'ready' | 'failed';

/** ImageSource — where an image definition came from (images.source). */
export type ImageSource = 'ui' | 'git' | 'builtin';

/** TagSource — auto-derived vs operator-added node tags (node_tags.source). */
export type TagSource = 'auto' | 'manual';

/** EventType — Live PXE Activity Feed classification (wire values lowercase). */
export type EventType =
  | 'tftp'
  | 'discovery'
  | 'checkin'
  | 'boot'
  | 'online'
  | 'offline'
  | 'build'
  | 'error';

/** ServiceState — listener readiness reported by PXEHealth (dto.go). */
export type ServiceState = 'listening' | 'conflict' | 'stopped' | 'reachable';

/** AssetReadiness — Discovery OS / Default Image staging state (dto.go). */
export type AssetReadiness = 'ready' | 'preparing' | 'missing';

/** ClusterRole — membership role in a Kubernetes cluster (nodes.cluster_role). */
export type ClusterRole = 'control-plane' | 'worker';

/** ClusterStatus — computed cluster health (D6); derived on read, never stored. */
export type ClusterStatus = 'provisioning' | 'forming' | 'ready';

/** ClusterAddonID — curated cluster add-on catalog (Slice B D2); typed, no marketplace. */
export type ClusterAddonID = 'nvidia-gpu-operator' | 'amd-gpu-operator';

/** AddonDriverMode — how a cluster's GPU kernel driver is provided (Slice B D3). */
export type AddonDriverMode = 'preinstalled' | 'operator' | 'in-tree' | 'kmm';

/** AddonStatus — reconciled state of a cluster add-on; persisted from CP telemetry (D1). */
export type AddonStatus = 'disabled' | 'pending' | 'installing' | 'ready' | 'degraded';

// ---------------------------------------------------------------------------
// Boot & discovery (node-facing) — dto.go
// ---------------------------------------------------------------------------

/** ImageAssignmentDTO — tells a node which image to boot and where to fetch it. */
export interface ImageAssignmentDTO {
  id: string;
  name: string;
  kernel_url: string;
  initrd_url: string;
  rootfs_url: string;
  /** kernel_args,omitempty */
  kernel_args?: string;
}

/** CheckinResponse — POST /api/v1/checkin reply. */
export interface CheckinResponse {
  node_id: string;
  mac: string;
  /** booting after assignment */
  status: NodeStatus;
  /** derived + manual tags */
  tags: string[];
  /** image,omitempty */
  image?: ImageAssignmentDTO;
}

/** ReadyRequest — POST /api/v1/nodes/{mac}/ready body (boot completion + 30s heartbeat). */
export interface ReadyRequest {
  ip: string;
  /** booted image name */
  image: string;
  /** uptime_sec,omitempty */
  uptime_sec?: number;
  /** k8s_node,omitempty — k3s node name (cluster nodes only; additive) */
  k8s_node?: string;
  /** k8s_ready,omitempty — true once the node has joined the cluster */
  k8s_ready?: boolean;
  /** node_time_ms,omitempty — node epoch milliseconds when the heartbeat was generated (additive, §9.8) */
  node_time_ms?: number;
  /** clock_tz,omitempty — node IANA timezone (additive, §9.8) */
  clock_tz?: string;
  /** rtc_utc,omitempty — hardware RTC kept in UTC (nil = unknown; additive, §9.8) */
  rtc_utc?: boolean;
  /** nv_unlock_status,omitempty — unlocked | partial | locked | error */
  nv_unlock_status?: string;
  /** nv_unlock_detail,omitempty — short summary of unlock verification */
  nv_unlock_detail?: string;
}

// ---------------------------------------------------------------------------
// Hardware inventory — types.go (stored verbatim as node_reports.hardware_json)
// ---------------------------------------------------------------------------

/** NICReport — one network interface found during discovery. */
export interface NICReport {
  name: string;
  /** normalized lowercase */
  mac: string;
  /** 0 when unknown or link down */
  speed_mbps: number;
  link_up: boolean;
}

/** PCIDevice — one PCI device found during discovery (raw hex IDs for tag extraction). */
export interface PCIDevice {
  /** e.g. "0x10de" */
  vendor_id: string;
  /** e.g. "0x2330" */
  device_id: string;
  /** e.g. "0x0302" (3D controller) */
  class: string;
  /** human-readable, e.g. "NVIDIA H100" */
  summary: string;
  /** subsystem,omitempty */
  subsystem?: string;
}

/** BlockDevice — one block device found during discovery. */
export interface BlockDevice {
  /** e.g. nvme0n1, sda */
  name: string;
  size_bytes: number;
  /** nvme | sata | sas | usb | unknown */
  transport: string;
  /** model,omitempty */
  model?: string;
}

/** HardwareReport — inventory collected by the Discovery OS (POST /api/v1/checkin). */
export interface HardwareReport {
  /** primary boot MAC */
  mac: string;
  /** hostname,omitempty */
  hostname?: string;
  /** system_uuid,omitempty */
  system_uuid?: string;
  /** manufacturer,omitempty (DMI/SMBIOS) */
  manufacturer?: string;
  /** product_name,omitempty (DMI/SMBIOS) */
  product_name?: string;
  /** x86_64 | arm64 */
  arch: string;
  cpu_model: string;
  cpu_cores: number;
  cpu_threads: number;
  memory_mib: number;
  nics: NICReport[];
  pci_devices: PCIDevice[];
  block_devices: BlockDevice[];
  /** node_time_ms,omitempty — node epoch milliseconds when the scan ran (0 = unknown; additive, §9.8) */
  node_time_ms?: number;
  /** clock_tz,omitempty — IANA timezone ("" = unknown; additive, §9.8) */
  clock_tz?: string;
  /** rtc_utc,omitempty — hardware RTC kept in UTC (nil = unknown; additive, §9.8) */
  rtc_utc?: boolean;
}

// ---------------------------------------------------------------------------
// Nodes (management API) — dto.go
// ---------------------------------------------------------------------------

/** NodeDTO — Web UI representation of a node. */
export interface NodeDTO {
  id: string;
  /** normalized lowercase, colon-separated */
  mac: string;
  /** hostname,omitempty */
  hostname?: string;
  status: NodeStatus;
  /** reboot_requested,omitempty — one-shot in-band OS reboot delivery flag */
  reboot_requested?: boolean;
  /** e.g. x86_64, arm64 */
  arch: string;
  /** ip_address,omitempty */
  ip_address?: string;
  /** bmc_ip,omitempty — operator-entered out-of-band management address */
  bmc_ip?: string;
  /** bmc_user,omitempty */
  bmc_user?: string;
  /** has_bmc_password — write-only password presence; never the password itself */
  has_bmc_password: boolean;
  /** system_uuid,omitempty */
  system_uuid?: string;
  /** manufacturer,omitempty — from latest report */
  manufacturer?: string;
  /** product_name,omitempty — from latest report */
  product_name?: string;
  tags: string[];
  auto_tags: string[];
  manual_tags: string[];
  /** pinned_image_id,omitempty */
  pinned_image_id?: string;
  /** pending_pinned_image,omitempty — image name awaiting creation or sync */
  pending_pinned_image?: string;
  /** pinned_image_name,omitempty */
  pinned_image_name?: string;
  /** last_booted_image_id,omitempty */
  last_booted_image_id?: string;
  /** last_booted_image_name,omitempty */
  last_booted_image_name?: string;
  /** cluster_id,omitempty — empty when not assigned to a cluster */
  cluster_id?: string;
  /** cluster_role,omitempty */
  cluster_role?: ClusterRole;
  /** k8s_node,omitempty — k3s node name (cluster nodes only) */
  k8s_node?: string;
  /** k8s_ready,omitempty — true once the node has joined the cluster */
  k8s_ready?: boolean;
  /** clock_offset_ms,omitempty — server-computed node−server clock offset in ms (nil = never reported; §9.8) */
  clock_offset_ms?: number;
  /** clock_tz,omitempty — node IANA timezone (empty = unknown; §9.8) */
  clock_tz?: string;
  /** rtc_utc,omitempty — hardware RTC kept in UTC (nil = unknown; §9.8) */
  rtc_utc?: boolean;
  /** unlocker_families,omitempty — in-scope NVIDIA unlocker families detected from hardware report */
  unlocker_families?: string[];
  /** unlocker_tx_ini,omitempty — per-node extra tx.ini lines */
  unlocker_tx_ini?: string;
  /** nv_unlock_status,omitempty — volatile per-boot verdict: unlocked | partial | locked | error */
  nv_unlock_status?: string;
  /** nv_unlock_detail,omitempty — short per-boot unlock verification summary */
  nv_unlock_detail?: string;
  /** last_seen_at,omitempty (*time.Time) */
  last_seen_at?: string;
  created_at: string;
  /**
   * hardware,omitempty — full report on GET /api/v1/nodes/{id}; nil on list
   * endpoints when the caller omits it.
   */
  hardware?: HardwareReport;
}

/** PatchNodeRequest — PATCH /api/v1/nodes/{id} body. Nil fields left unchanged. */
export interface PatchNodeRequest {
  hostname?: string;
  status?: NodeStatus;
  /** "" clears the pin (back to tag scoring) */
  pinned_image_id?: string;
  /** "" clears a pending image-name pin */
  pending_pinned_image?: string;
  manual_tags?: string[];
  bmc_ip?: string;
  bmc_user?: string;
  /** Write-only password: omitted keeps the stored value; "" clears it. */
  bmc_password?: string;
  /** Per-node extra tx.ini lines; "" clears the override. */
  unlocker_tx_ini?: string;
}

/** InventoryImportIssueDTO — one import validation error or warning. */
export interface InventoryImportIssueDTO {
  mac?: string;
  field?: string;
  message: string;
}

/** InventoryImportItemDTO — desired action for one imported node. */
export interface InventoryImportItemDTO {
  mac: string;
  action: 'create' | 'update' | 'unchanged';
  hostname?: string;
  pinned_image?: string;
  pending_pin?: boolean;
}

/** InventoryImportResultDTO — dry-run preview and applied-import summary. */
export interface InventoryImportResultDTO {
  dry_run: boolean;
  created: number;
  updated: number;
  unchanged: number;
  builds_queued: string[];
  warnings: InventoryImportIssueDTO[];
  errors: InventoryImportIssueDTO[];
  nodes: InventoryImportItemDTO[];
}

/** NodeListResponse — wraps GET /api/v1/nodes. */
export interface NodeListResponse {
  nodes: NodeDTO[];
}

// ---------------------------------------------------------------------------
// Companion plugins — dto.go, docs/PLUGINS.md
// ---------------------------------------------------------------------------

export type PluginStatus = 'online' | 'offline';
export type PluginScope = 'node' | 'global';
export type PluginParamType = 'string' | 'url' | 'number' | 'boolean' | 'select';

/** RegisterPluginRequest — startup registration and heartbeat manifest. */
export interface RegisterPluginRequest {
  name: string;
  version: string;
  callback_url: string;
  needs_bmc_creds?: boolean;
  capabilities: PluginCapabilityDTO[];
  hooks?: string[];
}

/** PluginParamDTO — one user-supplied capability parameter. */
export interface PluginParamDTO {
  name: string;
  label: string;
  type: PluginParamType;
  required?: boolean;
  default?: unknown;
  placeholder?: string;
  options?: string[];
}

/** PluginCapabilityDTO — one action exposed by a companion plugin. */
export interface PluginCapabilityDTO {
  id: string;
  label: string;
  scope: PluginScope;
  confirm?: boolean;
  danger?: boolean;
  requires_tags?: string[];
  params?: PluginParamDTO[];
}

/** PluginDTO — registry view with computed liveness. */
export interface PluginDTO {
  name: string;
  version: string;
  callback_url: string;
  needs_bmc_creds: boolean;
  status: PluginStatus;
  capabilities: PluginCapabilityDTO[];
  hooks: string[];
  last_seen_at: string;
}

/** PluginListResponse — wraps GET /api/v1/plugins. */
export interface PluginListResponse {
  plugins: PluginDTO[];
}

/** PluginActionRequest — lightweight action-proxy request body. */
export interface PluginActionRequest {
  node_id?: string;
  mac?: string;
  extra?: Record<string, unknown>;
}

/** PluginActionResponse — common fields; raw plugin JSON may contain more. */
export interface PluginActionResponse {
  status?: string;
  detail?: string;
}

// ---------------------------------------------------------------------------
// Clustering (management + node-facing) — dto.go, docs/PLANS/kubernetes-clustering.md
// ---------------------------------------------------------------------------

/** ClusterDTO — Web UI representation of a cluster. Status is computed (D6); token_prefix is the last 4 chars of the join token (D3). */
export interface ClusterDTO {
  id: string;
  name: string;
  /** computed (D6), never stored */
  status: ClusterStatus;
  /** image_id,omitempty */
  image_id?: string;
  /** image_name,omitempty */
  image_name?: string;
  /** token_prefix,omitempty — last 4 chars, for UI identification */
  token_prefix?: string;
  node_count: number;
  cp_online: boolean;
  /** online workers */
  worker_ready: number;
  has_kubeconfig: boolean;
  /** nvidia_nodes,omitempty — members tagged #nvidia (Slice B D4); omitted when zero */
  nvidia_nodes?: number;
  /** amd_nodes,omitempty — members tagged #amd (Slice B D4); omitted when zero */
  amd_nodes?: number;
  /** addons,omitempty — every catalog entry with defaults synthesized for rowless addons */
  addons?: ClusterAddonDTO[];
  created_at: string;
}

/** ClusterNodeDTO — one membership row: MAC, role, optional liveness/hardware summary. */
export interface ClusterNodeDTO {
  mac: string;
  role: ClusterRole;
  /** node,omitempty — liveness/hardware summary */
  node?: NodeDTO;
  /** image_id,omitempty — effective boot image: the member's override when set, else the cluster's (Slice B D5) */
  image_id?: string;
  /** image_name,omitempty — display name of the effective boot image */
  image_name?: string;
  /** clock_warning,omitempty — K8s clock-skew preflight (§9.2); empty when synced or never reported */
  clock_warning?: string;
}

/** CreateClusterRequest — POST /api/v1/clusters body. The join token is generated server-side (D3), never accepted from clients. */
export interface CreateClusterRequest {
  name: string;
  image_id: string;
}

/** UpdateClusterRequest — PATCH /api/v1/clusters/{id} body. Nil fields left unchanged. */
export interface UpdateClusterRequest {
  name?: string;
  image_id?: string;
  /** rotate_token — true regenerates the join token (D3) */
  rotate_token?: boolean;
}

/** ClusterNodeRequest — POST /api/v1/clusters/{id}/nodes body (D4). */
export interface ClusterNodeRequest {
  mac: string;
  role: ClusterRole;
  /** image_id,omitempty — per-node boot image override (Slice B D5); falls back to the cluster image */
  image_id?: string;
}

/** ClusterAssignmentDTO — node-facing cluster config (D2), GET /api/v1/nodes/{mac}/cluster-config. Carries the full join token — only assigned nodes fetch it, MAC-keyed. */
export interface ClusterAssignmentDTO {
  id: string;
  name: string;
  role: ClusterRole;
  token: string;
  /** cp_endpoint,omitempty — https://<cp-ip>:6443, once the CP has heartbeated */
  cp_endpoint?: string;
}

/** ClusterListResponse — wraps GET /api/v1/clusters. */
export interface ClusterListResponse {
  clusters: ClusterDTO[];
}

/** ClusterNodesResponse — wraps GET /api/v1/clusters/{id}/nodes. */
export interface ClusterNodesResponse {
  nodes: ClusterNodeDTO[];
}

/**
 * Cluster add-ons (Slice B, docs/PLANS/kubernetes-gpu-operators.md).
 * ClusterAddonDTO — one cluster add-on config: operator-managed fields plus
 * the agent-reported status (D1/D6).
 */
export interface ClusterAddonDTO {
  addon_id: ClusterAddonID;
  enabled: boolean;
  driver_mode: AddonDriverMode;
  /** chart_version,omitempty — "" selects the renderer's pinned catalog default */
  chart_version?: string;
  /** values_yaml,omitempty — optional Helm values override (≤ 32 KB, D6) */
  values_yaml?: string;
  status: AddonStatus;
  /** status_message,omitempty — agent-reported detail (e.g. degraded reasons) */
  status_message?: string;
  /** allocatable GPUs reported by the CP agent */
  gpu_capacity: number;
  updated_at: string;
}

/** UpdateClusterAddonRequest — PUT /api/v1/clusters/{id}/addons/{addon_id} body. Nil fields left unchanged. */
export interface UpdateClusterAddonRequest {
  enabled?: boolean;
  driver_mode?: AddonDriverMode;
  /** chart_version — "" selects the pinned catalog default */
  chart_version?: string;
  /** values_yaml — "" clears the override */
  values_yaml?: string;
}

/** AddonStatusReportDTO — one add-on's observed state inside an AddonStatusUpdateRequest (Go type alias of ClusterAddonStatusReport). */
export interface AddonStatusReportDTO {
  addon_id: ClusterAddonID;
  status: AddonStatus;
  /** status_message,omitempty */
  status_message?: string;
  gpu_capacity: number;
}

/** AddonStatusUpdateRequest — POST /api/v1/clusters/{id}/addons/status body posted by the CP k8s-agent (D1). */
export interface AddonStatusUpdateRequest {
  addons: AddonStatusReportDTO[];
}

// ---------------------------------------------------------------------------
// Images (management API) — dto.go
// ---------------------------------------------------------------------------

/** ImageTagDTO — one image tag on the wire. */
export interface ImageTagDTO {
  tag: string;
  required: boolean;
}

/** ImageDTO — Web UI representation of an image (server-side artifact paths excluded). */
export interface ImageDTO {
  id: string;
  /** unique */
  name: string;
  arch: string;
  source: ImageSource;
  /** git_commit,omitempty */
  git_commit?: string;
  /** built_commit,omitempty */
  built_commit?: string;
  /** update_available,omitempty */
  update_available?: boolean;
  /** build_queued,omitempty */
  build_queued?: boolean;
  /** oci_ref,omitempty */
  oci_ref?: string;
  /** containerfile_path,omitempty */
  containerfile_path?: string;
  build_status: BuildStatus;
  /** kernel_args,omitempty */
  kernel_args?: string;
  tags: ImageTagDTO[];
  /** tie-breaker weight, default 0 */
  priority: number;
  is_default: boolean;
  /** v2-reserved (warning mode) */
  is_diagnostics: boolean;
  enabled: boolean;
  updated_at: string;
}

/** CreateImageRequest — POST /api/v1/images body. Exactly one of oci_ref/containerfile. */
export interface CreateImageRequest {
  name: string;
  /** arch,omitempty — default x86_64 */
  arch?: string;
  /** oci_ref,omitempty */
  oci_ref?: string;
  /** containerfile,omitempty — inline content or repo path */
  containerfile?: string;
  /** tags,omitempty */
  tags?: ImageTagDTO[];
  /** priority,omitempty */
  priority?: number;
  /** kernel_args,omitempty */
  kernel_args?: string;
  /** is_default,omitempty */
  is_default?: boolean;
  /** enabled,omitempty — default true */
  enabled?: boolean;
}

/** UpdateImageRequest — PATCH /api/v1/images/{id} body. Nil fields unchanged; non-nil Tags replaces the set. */
export interface UpdateImageRequest {
  name?: string;
  arch?: string;
  oci_ref?: string;
  containerfile?: string;
  tags?: ImageTagDTO[];
  priority?: number;
  kernel_args?: string;
  is_default?: boolean;
  enabled?: boolean;
}

/** ImageListResponse — wraps GET /api/v1/images. */
export interface ImageListResponse {
  images: ImageDTO[];
}

/** ImageLogsDTO — backs GET /api/v1/images/{id}/logs. */
export interface ImageLogsDTO {
  image_id: string;
  build_status: BuildStatus;
  log: string;
  /** updated_at,omitempty (*time.Time) */
  updated_at?: string;
}

// ---------------------------------------------------------------------------
// Selection preview — dto.go
// ---------------------------------------------------------------------------

/** SelectionPreviewDTO — backs GET /api/v1/selection/preview. */
export interface SelectionPreviewDTO {
  generated_at: string;
  rows: PreviewRowDTO[];
}

/** PreviewRowDTO — one node's selection outcome. Changed=true → amber highlight. */
export interface PreviewRowDTO {
  node_id: string;
  mac: string;
  /** hostname,omitempty */
  hostname?: string;
  node_tags: string[];
  /** current_image,omitempty — last booted image name */
  current_image?: string;
  /** next_image,omitempty */
  next_image?: string;
  /** next_image_id,omitempty */
  next_image_id?: string;
  score: number;
  /** e.g. "Pinned", "Score 30 (2 tags + pri 10)", "Fallback default", "No eligible image" */
  reason: string;
  changed: boolean;
  /** next_image_status,omitempty */
  next_image_status?: BuildStatus;
  /** next_image_queued,omitempty */
  next_image_queued?: boolean;
}

// ---------------------------------------------------------------------------
// Git repos — dto.go / types.go
// ---------------------------------------------------------------------------

/** GitRepo — a connected Git repository of declarative image definitions. */
export interface GitRepo {
  id: string;
  url: string;
  /** default "main" */
  branch: string;
  /** default 300 */
  poll_interval_sec: number;
  /** last_commit,omitempty */
  last_commit?: string;
  /** last_synced_at,omitempty (*time.Time) */
  last_synced_at?: string;
  /** last_error,omitempty */
  last_error?: string;
  created_at: string;
}

/** GitRepoDTO is the frozen contract alias of GitRepo. */
export type GitRepoDTO = GitRepo;

/** CreateGitRepoRequest — POST /api/v1/git/repos body. */
export interface CreateGitRepoRequest {
  url: string;
  /** branch,omitempty — default "main" */
  branch?: string;
  /** poll_interval_sec,omitempty — default 300 */
  poll_interval_sec?: number;
}

/** GitRepoListResponse — wraps GET /api/v1/git/repos. */
export interface GitRepoListResponse {
  repos: GitRepoDTO[];
}

// ---------------------------------------------------------------------------
// PXE health — dto.go
// ---------------------------------------------------------------------------

/** ServiceStatus — one listener's health (TFTP or HTTP). */
export interface ServiceStatus {
  state: ServiceState;
  /** e.g. "0.0.0.0:69" / "0.0.0.0:8080" */
  addr: string;
  /** error,omitempty — conflict detail naming the holder */
  error?: string;
}

/** PXECounters — cumulative request counters shown on the PXE page. */
export interface PXECounters {
  tftp_requests: number;
  ipxe_scripts_served: number;
  checkins: number;
  ready_callbacks: number;
}

/** RecentError — one recent PXE/boot error line. */
export interface RecentError {
  time: string;
  message: string;
}

/** PXEHealth — full GET /api/v1/pxe/health payload (also powers the top health bar). */
export interface PXEHealth {
  /** detected or FF_BIND_INTERFACE override */
  interface: string;
  ip_address: string;
  tftp: ServiceStatus;
  http: ServiceStatus;
  /** undionly.kpxe: ready | missing */
  bootloaders_bios: string;
  /** ipxe.efi: ready | missing */
  bootloaders_uefi: string;
  discovery_os: AssetReadiness;
  default_image: AssetReadiness;
  counters: PXECounters;
  recent_errors: RecentError[];
  /** router next-server value (host IP) */
  option_66: string;
  /** "ipxe.efi" */
  option_67_uefi: string;
  /** "undionly.kpxe" */
  option_67_bios: string;
  /** Mixed-arch additions (dto.go PXEHealth) — all optional/omitempty. */
  /** "ipxe-x86_64.efi" (Option 93 = 7 or 9) */
  option_67_uefi_x86_64?: string;
  /** "ipxe-arm64.efi" (Option 93 = 11) */
  option_67_uefi_arm64?: string;
  /** ipxe-x86_64.efi: ready | missing */
  bootloaders_uefi_x86_64?: string;
  /** ipxe-arm64.efi: ready | missing */
  bootloaders_uefi_arm64?: string;
  /** per-arch Discovery OS readiness (x86_64 / arm64) */
  discovery_os_by_arch?: Record<string, AssetReadiness>;
  /** per-arch built-in default starter image readiness */
  default_image_by_arch?: Record<string, AssetReadiness>;
  /** Built-in DHCP/DNS/NAT gateway (Head-Node Mode) health — absent when FF_DHCP_ENABLED=false. */
  dhcp?: DHCPHealth;
}

/** DHCPHealth — built-in DHCP/DNS/NAT gateway health (dto.go DHCPHealthDTO),
 *  embedded in the PXE health payload as `dhcp` (docs/DHCP_GATEWAY.md). */
export interface DHCPHealth {
  enabled: boolean;
  /** disabled | active | error */
  status: string;
  /** guardrail/setup error detail (status=error) */
  error?: string;
  /** cluster NIC dnsmasq serves (FF_DHCP_INTERFACE) */
  interface?: string;
  /** managed cluster subnet (FF_DHCP_CIDR), e.g. "10.77.0.0/24" */
  cidr?: string;
  /** managed address pool start, e.g. "10.77.0.50" */
  range_start?: string;
  /** managed address pool end, e.g. "10.77.0.250" */
  range_end?: string;
  /** lease lifetime, e.g. "12h" */
  lease_time?: string;
  nat_enabled: boolean;
  /** disabled | active | error */
  nat_status?: string;
  /** upstream (management) NIC name */
  upstream_interface?: string;
  /** upstream (management) NIC IPv4 */
  upstream_ip?: string;
  /** DNS forwarder address handed to clients */
  dns_address?: string;
  lease_count: number;
  /** current DHCP leases (embedded, no separate endpoint) */
  leases?: DHCPLease[];
}

/** DHCPLease — one active lease parsed from the persistent dnsmasq lease file. */
export interface DHCPLease {
  /** client hardware address */
  mac: string;
  /** leased address */
  ip: string;
  /** DHCP client hostname (may be empty) */
  hostname?: string;
  /** lease expiry */
  expires_at: string;
}

// ---------------------------------------------------------------------------
// Events (SSE) — types.go Event, serialized directly (EventDTO = Event)
// ---------------------------------------------------------------------------

/** EventDTO — one Live PXE Activity Feed entry (SSE payload on GET /api/v1/events). */
export interface EventDTO {
  /** opaque unique ID (for client-side dedup) */
  id: string;
  type: EventType;
  time: string;
  /** node_id,omitempty */
  node_id?: string;
  /** mac,omitempty */
  mac?: string;
  /** image,omitempty — image name when relevant */
  image?: string;
  /** human-readable detail line */
  message: string;
}

// ---------------------------------------------------------------------------
// Settings — dto.go
// ---------------------------------------------------------------------------

/** SettingsDTO — GET /api/v1/settings payload. */
export interface SettingsDTO {
  /** "" when unset; UI shows "Not Set" */
  ssh_pubkey: string;
}

/** UpdateSettingsRequest — PATCH /api/v1/settings body. Non-nil (possibly "") replaces the stored key. */
export interface UpdateSettingsRequest {
  ssh_pubkey?: string;
}

// ---------------------------------------------------------------------------
// Time management — dto.go (docs/DESIGN_SPEC.md §9.8)
// ---------------------------------------------------------------------------

/** TimeSettingsDTO — the stateless NTP / RTC-sync configuration. */
export interface TimeSettingsDTO {
  /** upstream NTP sources; empty → FastFarm host is the relay / time source */
  ntp_servers: string[];
  /** ephemeral default timezone applied on boot ("" = untouched) */
  default_tz: string;
  /** opt-in hwclock --systohc --utc (off by default) */
  rtc_sync: boolean;
}

/** UpdateTimeSettingsRequest — PATCH /api/v1/time body. Nil fields left unchanged. */
export interface UpdateTimeSettingsRequest {
  ntp_servers?: string[];
  default_tz?: string;
  rtc_sync?: boolean;
}

/** UpstreamNTPDTO — one configured upstream NTP source plus its latest SNTP probe result. */
export interface UpstreamNTPDTO {
  server: string;
  /** false + error set = unreachable or unusable response (kiss-o-death, bad stratum) */
  synced: boolean;
  /** stratum,omitempty */
  stratum?: number;
  /** offset_ms,omitempty — server clock − FastFarm clock */
  offset_ms?: number;
  /** rtt_ms,omitempty */
  rtt_ms?: number;
  /** last_check,omitempty (*time.Time) */
  last_check?: string;
  /** error,omitempty */
  error?: string;
}

/** NodeClockDTO — one row of the Time page's per-node clock table. */
export interface NodeClockDTO {
  id: string;
  mac: string;
  /** hostname,omitempty */
  hostname?: string;
  status: NodeStatus;
  /** reboot_requested,omitempty */
  reboot_requested?: boolean;
  /** node has sent clock telemetry at least once */
  reported: boolean;
  /** offset_ms,omitempty — node − server clock offset (ms) */
  offset_ms?: number;
  /** tz,omitempty — node's IANA timezone */
  tz?: string;
  /** rtc_utc,omitempty — hardware RTC kept in UTC */
  rtc_utc?: boolean;
  /** reported && |offset| ≤ ClockSkewThresholdMS */
  synced: boolean;
  /** skew / timezone / RTC discrepancy notes */
  issues: string[];
  /** last_seen_at,omitempty (*time.Time) */
  last_seen_at?: string;
}

/** TimeDTO — GET /api/v1/time payload. */
export interface TimeDTO {
  /** FastFarm's UTC reference clock */
  server_time: string;
  /** no upstream configured: FastFarm host is the time source */
  relay: boolean;
  upstream: UpstreamNTPDTO[];
  settings: TimeSettingsDTO;
  nodes: NodeClockDTO[];
}

/** TimeConfigDTO — node-facing time config fetched by agents (GET /api/v1/nodes/{mac}/time-config). */
export interface TimeConfigDTO {
  ntp_servers: string[];
  default_tz: string;
  /** resolved per node: global setting OR a #rtc-sync tag */
  rtc_sync: boolean;
  /** server_time_ms,omitempty — FastFarm host clock for HTTP relay sync */
  server_time_ms?: number;
}

// ---------------------------------------------------------------------------
// Server logs — dto.go (docs/PLANS/logs-page.md)
// ---------------------------------------------------------------------------

/**
 * LogLine — one captured server log line (GET /api/v1/logs). Seq is the
 * monotonic insert-order counter used as the poll-tail cursor; Time is when
 * the line entered the ring (ISO-8601).
 */
export interface LogLine {
  seq: number;
  time: string;
  text: string;
}

/**
 * LogsResponse — GET /api/v1/logs payload: the requested window of lines,
 * the cursor for the next poll (pass it back as ?after=), and the number of
 * lines evicted from the ring since process start.
 */
export interface LogsResponse {
  lines: LogLine[];
  next_seq: number;
  evicted: number;
}

// ---------------------------------------------------------------------------
// NVIDIA UEFI Unlocker — dto.go (docs/PLANS/nv-uefi-unlocker.md)
// ---------------------------------------------------------------------------

/** UnlockerConfigDTO — global nv-uefi-unlocker configuration. */
export interface UnlockerConfigDTO {
  mode: string;
  countdown_sec: number;
  reconnect: string;
  quadro: boolean;
  fail_policy: string;
  tu10x_payload: string;
  extra_tx_ini: string;
}

/** UpdateUnlockerConfigRequest — PATCH /api/v1/unlocker body. */
export interface UpdateUnlockerConfigRequest {
  mode?: string;
  countdown_sec?: number;
  reconnect?: string;
  quadro?: boolean;
  fail_policy?: string;
  tu10x_payload?: string;
  extra_tx_ini?: string;
}

/** UnlockerFamilyStatusDTO — staging readiness for one GPU asset family. */
export interface UnlockerFamilyStatusDTO {
  family: string;
  ready: boolean;
  missing_files?: string[];
  total_bytes: number;
}

/** UnlockerPrepareRequest — POST /api/v1/unlocker/prepare body. */
export interface UnlockerPrepareRequest {
  families?: string[];
  utils_source?: string;
}

/** UnlockerStatusDTO — GET /api/v1/unlocker payload. */
export interface UnlockerStatusDTO {
  available: boolean;
  version: string;
  preparing: boolean;
  last_error?: string;
  boot_efi_ready: boolean;
  families: UnlockerFamilyStatusDTO[];
  config: UnlockerConfigDTO;
  eligible_nodes: number;
}

// ---------------------------------------------------------------------------
// Shared — dto.go
// ---------------------------------------------------------------------------

/** ErrorResponse — standard error envelope for all API failures. */
export interface ErrorResponse {
  error: string;
}

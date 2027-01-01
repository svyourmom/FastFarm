package core

import "time"

// This file freezes the HTTP/SSE JSON wire contract (docs/WORK_PLAN.md §4,
// Wave 0). Field names, JSON tags, and envelope shapes here are normative for
// internal/api handlers and for web/src/api/types.ts (docs/UI_LAYOUT.md §5).
//
// Envelope convention: list endpoints return objects, not bare arrays, so
// pagination can be added later without a breaking change.

// --- Boot & discovery (node-facing) ---------------------------------------

// CheckinRequest is the POST /api/v1/checkin body sent by the Discovery OS.
// It embeds HardwareReport so the posted JSON and the stored hardware_json
// share one shape (promoted fields unmarshal at the top level).
type CheckinRequest struct {
	HardwareReport
}

// ImageAssignmentDTO tells a node which image to boot and where to fetch it.
// URLs are absolute, rooted at the FastFarm HTTP server (FF_HTTP_PORT).
type ImageAssignmentDTO struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	KernelURL  string `json:"kernel_url"`
	InitrdURL  string `json:"initrd_url"`
	RootfsURL  string `json:"rootfs_url"`
	KernelArgs string `json:"kernel_args,omitempty"`
}

// CheckinResponse is the POST /api/v1/checkin reply: node registration result
// plus the assigned image metadata (docs/DESIGN_SPEC.md §3 sequence diagram).
type CheckinResponse struct {
	NodeID string              `json:"node_id"`
	MAC    string              `json:"mac"`
	Status NodeStatus          `json:"status"` // booting after assignment
	Tags   []string            `json:"tags"`   // derived + manual tags
	Image  *ImageAssignmentDTO `json:"image,omitempty"`
}

// ReadyRequest is the POST /api/v1/nodes/{mac}/ready body, sent once on boot
// completion and then as a 30s heartbeat with the node's live IPv4 address.
type ReadyRequest struct {
	IP        string `json:"ip"`
	Image     string `json:"image"` // booted image name
	UptimeSec int64  `json:"uptime_sec,omitempty"`

	// Kubernetes state reported by cluster nodes (k8s image agents only;
	// additive + omitempty so legacy agents are unaffected). K8sNode is the
	// k3s node name and K8sReady is the latest live readiness probe result;
	// false is reported while a named node is still joining or has crashed.
	K8sNode  string `json:"k8s_node,omitempty"`
	K8sReady bool   `json:"k8s_ready,omitempty"`

	// Clock telemetry (docs/DESIGN_SPEC.md §9.8; additive + omitempty so
	// pre-time-management agents keep the pre-clustering behavior).
	// NodeTimeMS is the node's epoch milliseconds when the heartbeat was
	// generated — the server computes the skew against its own UTC
	// reference clock. ClockTZ is the node's IANA timezone; RTCUtc reports
	// whether the hardware RTC is kept in UTC (nil = the agent could not
	// determine it).
	NodeTimeMS int64  `json:"node_time_ms,omitempty"`
	ClockTZ    string `json:"clock_tz,omitempty"`
	RTCUtc     *bool  `json:"rtc_utc,omitempty"`

	// NVIDIA UEFI unlocker verdict reported by nodes that ran
	// nv-unlock-verify.service (additive + omitempty; migration 009).
	NvUnlockStatus string `json:"nv_unlock_status,omitempty"`
	NvUnlockDetail string `json:"nv_unlock_detail,omitempty"`
}

// --- Nodes (management API) -------------------------------------------------

// NodeDTO is the Web UI representation of a node. Tags are split so the UI can
// render auto tags read-only and manual tags editable (docs/UI_LAYOUT.md §4.3).
// Hardware is included for the inventory table/inspector; it is nil on list
// endpoints when the caller omits it (GET /api/v1/nodes returns summaries,
// GET /api/v1/nodes/{id} returns the full report).
type NodeDTO struct {
	ID                  string     `json:"id"`
	MAC                 string     `json:"mac"`
	Hostname            string     `json:"hostname,omitempty"`
	Status              NodeStatus `json:"status"`
	RebootRequested     bool       `json:"reboot_requested,omitempty"`
	Arch                string     `json:"arch"`
	IPAddress           string     `json:"ip_address,omitempty"`
	BMCIP               string     `json:"bmc_ip,omitempty"`
	BMCUser             string     `json:"bmc_user,omitempty"`
	HasBMCPassword      bool       `json:"has_bmc_password"`
	SystemUUID          string     `json:"system_uuid,omitempty"`
	Manufacturer        string     `json:"manufacturer,omitempty"` // from latest report
	ProductName         string     `json:"product_name,omitempty"` // from latest report
	Tags                []string   `json:"tags"`
	AutoTags            []string   `json:"auto_tags"`
	ManualTags          []string   `json:"manual_tags"`
	PinnedImageID       string     `json:"pinned_image_id,omitempty"`
	PendingPinnedImage  string     `json:"pending_pinned_image,omitempty"`
	PinnedImageName     string     `json:"pinned_image_name,omitempty"`
	LastBootedImageID   string     `json:"last_booted_image_id,omitempty"`
	LastBootedImageName string     `json:"last_booted_image_name,omitempty"`

	// Cluster membership (docs/PLANS/kubernetes-clustering.md); empty when
	// the node is not assigned to a cluster.
	ClusterID   string      `json:"cluster_id,omitempty"`
	ClusterRole ClusterRole `json:"cluster_role,omitempty"`

	// K8s state reported by the node's live ready heartbeat (k8s images only):
	// K8sNode is the k3s node name and K8sReady is the latest probe result.
	// Distinguishes "OS up" from "k3s ready" in the UI.
	K8sNode  string `json:"k8s_node,omitempty"`
	K8sReady bool   `json:"k8s_ready,omitempty"`

	// Clock telemetry (docs/DESIGN_SPEC.md §9.8), nil/empty until the node
	// reports: server-computed node−server offset in milliseconds, the
	// node's IANA timezone, and whether its hardware RTC is kept in UTC.
	ClockOffsetMS *int64 `json:"clock_offset_ms,omitempty"`
	ClockTZ       string `json:"clock_tz,omitempty"`
	RTCUtc        *bool  `json:"rtc_utc,omitempty"`

	// NVIDIA UEFI unlocker metadata & live verdict (docs/PLANS/nv-uefi-unlocker.md).
	UnlockerFamilies []string `json:"unlocker_families,omitempty"`
	UnlockerTxINI    string   `json:"unlocker_tx_ini,omitempty"`
	NvUnlockStatus   string   `json:"nv_unlock_status,omitempty"`
	NvUnlockDetail   string   `json:"nv_unlock_detail,omitempty"`

	LastSeenAt *time.Time      `json:"last_seen_at,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	Hardware   *HardwareReport `json:"hardware,omitempty"`
}

// PatchNodeRequest is the PATCH /api/v1/nodes/{id} body. Nil fields are left
// unchanged. PinnedImageID "" clears the pin (back to tag scoring).
type PatchNodeRequest struct {
	Hostname           *string     `json:"hostname,omitempty"`
	Status             *NodeStatus `json:"status,omitempty"`
	PinnedImageID      *string     `json:"pinned_image_id,omitempty"`
	PendingPinnedImage *string     `json:"pending_pinned_image,omitempty"`
	ManualTags         *[]string   `json:"manual_tags,omitempty"`
	BMCIP              *string     `json:"bmc_ip,omitempty"`
	BMCUser            *string     `json:"bmc_user,omitempty"`
	BMCPassword        *string     `json:"bmc_password,omitempty"`
	UnlockerTxINI      *string     `json:"unlocker_tx_ini,omitempty"`
}

// InventoryImportIssueDTO describes one import validation error or warning.
type InventoryImportIssueDTO struct {
	MAC     string `json:"mac,omitempty"`
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

// InventoryImportItemDTO previews the desired action for one imported node.
type InventoryImportItemDTO struct {
	MAC         string `json:"mac"`
	Action      string `json:"action"` // create | update | unchanged
	Hostname    string `json:"hostname,omitempty"`
	PinnedImage string `json:"pinned_image,omitempty"`
	PendingPin  bool   `json:"pending_pin,omitempty"`
}

// InventoryImportResultDTO is the dry-run preview and applied-import summary.
type InventoryImportResultDTO struct {
	DryRun       bool                      `json:"dry_run"`
	Created      int                       `json:"created"`
	Updated      int                       `json:"updated"`
	Unchanged    int                       `json:"unchanged"`
	BuildsQueued []string                  `json:"builds_queued"`
	Warnings     []InventoryImportIssueDTO `json:"warnings"`
	Errors       []InventoryImportIssueDTO `json:"errors"`
	Nodes        []InventoryImportItemDTO  `json:"nodes"`
}

// NodeListResponse wraps GET /api/v1/nodes.
type NodeListResponse struct {
	Nodes []NodeDTO `json:"nodes"`
}

// --- Companion plugins (docs/PLUGINS.md) ---------------------------------------

// RegisterPluginRequest is a plugin's startup registration and heartbeat.
type RegisterPluginRequest struct {
	Name          string                `json:"name"`
	Version       string                `json:"version"`
	CallbackURL   string                `json:"callback_url"`
	NeedsBMCCreds bool                  `json:"needs_bmc_creds,omitempty"`
	Capabilities  []PluginCapabilityDTO `json:"capabilities"`
	Hooks         []string              `json:"hooks,omitempty"`
}

// PluginParamDTO is the wire representation of a capability parameter.
type PluginParamDTO struct {
	Name        string          `json:"name"`
	Label       string          `json:"label"`
	Type        PluginParamType `json:"type"`
	Required    bool            `json:"required,omitempty"`
	Default     any             `json:"default,omitempty"`
	Placeholder string          `json:"placeholder,omitempty"`
	Options     []string        `json:"options,omitempty"`
}

// PluginCapabilityDTO is the wire representation of a plugin action.
type PluginCapabilityDTO struct {
	ID           string           `json:"id"`
	Label        string           `json:"label"`
	Scope        PluginScope      `json:"scope"`
	Confirm      bool             `json:"confirm,omitempty"`
	Danger       bool             `json:"danger,omitempty"`
	RequiresTags []string         `json:"requires_tags,omitempty"`
	Params       []PluginParamDTO `json:"params,omitempty"`
}

// PluginDTO is the registry view returned by GET /api/v1/plugins. Status is
// computed from LastSeenAt and is never persisted as a separate field.
type PluginDTO struct {
	Name          string                `json:"name"`
	Version       string                `json:"version"`
	CallbackURL   string                `json:"callback_url"`
	NeedsBMCCreds bool                  `json:"needs_bmc_creds"`
	Status        PluginStatus          `json:"status"`
	Capabilities  []PluginCapabilityDTO `json:"capabilities"`
	Hooks         []string              `json:"hooks"`
	LastSeenAt    time.Time             `json:"last_seen_at"`
}

// PluginListResponse wraps GET /api/v1/plugins.
type PluginListResponse struct {
	Plugins []PluginDTO `json:"plugins"`
}

// PluginActionRequest is the lightweight body accepted by the action proxy.
type PluginActionRequest struct {
	NodeID string         `json:"node_id,omitempty"`
	MAC    string         `json:"mac,omitempty"`
	Extra  map[string]any `json:"extra,omitempty"`
}

// PluginActionResponse documents the common plugin response fields. The proxy
// relays the plugin's raw JSON body so additional fields remain forward
// compatible.
type PluginActionResponse struct {
	Status string `json:"status,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// --- Clustering (docs/PLANS/kubernetes-clustering.md Slice A) -------------------

// ClusterDTO is the Web UI representation of a cluster. Status is computed on
// read (D6), never stored; TokenPrefix is the last 4 chars of the join token
// for operator identification — the full token is only ever served to the
// assigned nodes' MACs via ClusterAssignmentDTO (D3).
type ClusterDTO struct {
	ID            string        `json:"id"`
	Name          string        `json:"name"`
	Status        ClusterStatus `json:"status"` // computed (D6)
	ImageID       string        `json:"image_id,omitempty"`
	ImageName     string        `json:"image_name,omitempty"`
	TokenPrefix   string        `json:"token_prefix,omitempty"` // last 4 chars, for UI identification
	NodeCount     int           `json:"node_count"`
	CPOnline      bool          `json:"cp_online"`
	WorkerReady   int           `json:"worker_ready"` // online workers
	HasKubeconfig bool          `json:"has_kubeconfig"`

	// GPU member counts (docs/PLANS/kubernetes-gpu-operators.md D4): members
	// carrying the #nvidia / #amd Discovery tags — the Clustering page's
	// one-click operator recommendation banner. Omitted when zero.
	NvidiaNodes int `json:"nvidia_nodes,omitempty"`
	AMDNodes    int `json:"amd_nodes,omitempty"`

	// Addons is the cluster's add-on view (Slice B): every catalog entry,
	// with defaults synthesized for add-ons that have no stored row yet.
	Addons []ClusterAddonDTO `json:"addons,omitempty"`

	CreatedAt time.Time `json:"created_at"`
}

// ClusterNodeDTO is one membership row: the node's MAC, its cluster role, and
// an optional liveness/hardware summary.
type ClusterNodeDTO struct {
	MAC  string      `json:"mac"`
	Role ClusterRole `json:"role"`
	Node *NodeDTO    `json:"node,omitempty"` // liveness/hardware summary

	// Effective boot image for this membership (Slice B D5): the member's
	// cluster_image_id override when set, else the cluster's image.
	ImageID   string `json:"image_id,omitempty"`
	ImageName string `json:"image_name,omitempty"`

	// ClockWarning is the K8s clock-skew preflight (docs/DESIGN_SPEC.md
	// §9.2): set when the member reports significant drift that could
	// disrupt etcd quorum or TLS certificate validation once k3s
	// bootstraps. Empty when synced or never reported.
	ClockWarning string `json:"clock_warning,omitempty"`
}

// CreateClusterRequest is the POST /api/v1/clusters body. The join token is
// generated server-side (D3), never accepted from clients.
type CreateClusterRequest struct {
	Name    string `json:"name"`
	ImageID string `json:"image_id"`
}

// UpdateClusterRequest is the PATCH /api/v1/clusters/{id} body. Nil fields
// are left unchanged; RotateToken true regenerates the join token (D3).
type UpdateClusterRequest struct {
	Name        *string `json:"name,omitempty"`
	ImageID     *string `json:"image_id,omitempty"`
	RotateToken *bool   `json:"rotate_token,omitempty"`
}

// ClusterNodeRequest is the POST /api/v1/clusters/{id}/nodes body: assign a
// node to the cluster with an explicit role (D4).
type ClusterNodeRequest struct {
	MAC  string      `json:"mac"`
	Role ClusterRole `json:"role"`

	// ImageID optionally overrides the cluster image for this member
	// (Slice B D5): a lightweight CPU control plane can manage GPU workers
	// on Ubuntu images. Empty falls back to the cluster's image; the handler
	// still enforces image existence and node.Arch == image.Arch.
	ImageID string `json:"image_id,omitempty"`
}

// ClusterAssignmentDTO is the node-facing cluster config (D2), served at
// GET /api/v1/nodes/{mac}/cluster-config. Unlike ClusterDTO it carries the
// full join token — only assigned nodes fetch it, MAC-keyed like
// /boot/ssh_pubkey.
type ClusterAssignmentDTO struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Role       ClusterRole `json:"role"`
	Token      string      `json:"token"`
	CPEndpoint string      `json:"cp_endpoint,omitempty"` // https://<cp-ip>:6443, once the CP has heartbeated
}

// ClusterListResponse wraps GET /api/v1/clusters (envelope convention).
type ClusterListResponse struct {
	Clusters []ClusterDTO `json:"clusters"`
}

// ClusterNodesResponse wraps GET /api/v1/clusters/{id}/nodes (envelope convention).
type ClusterNodesResponse struct {
	Nodes []ClusterNodeDTO `json:"nodes"`
}

// --- Cluster add-ons (docs/PLANS/kubernetes-gpu-operators.md Slice B) ------------

// ClusterAddonDTO is the wire representation of one cluster add-on config:
// operator-managed fields plus the agent-reported status (D1/D6).
type ClusterAddonDTO struct {
	AddonID       ClusterAddonID  `json:"addon_id"`
	Enabled       bool            `json:"enabled"`
	DriverMode    AddonDriverMode `json:"driver_mode"`
	ChartVersion  string          `json:"chart_version,omitempty"` // "" = pinned catalog default
	ValuesYAML    string          `json:"values_yaml,omitempty"`
	Status        AddonStatus     `json:"status"`
	StatusMessage string          `json:"status_message,omitempty"`
	GPUCapacity   int             `json:"gpu_capacity"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// UpdateClusterAddonRequest is the PUT
// /api/v1/clusters/{id}/addons/{addon_id} body. Nil fields are left unchanged
// (UpdateClusterRequest precedent); values_yaml is validated as YAML and
// bounded ≤ 32 KB before persistence (D6).
type UpdateClusterAddonRequest struct {
	Enabled      *bool            `json:"enabled,omitempty"`
	DriverMode   *AddonDriverMode `json:"driver_mode,omitempty"`
	ChartVersion *string          `json:"chart_version,omitempty"`
	ValuesYAML   *string          `json:"values_yaml,omitempty"`
}

// AddonStatusReportDTO is one add-on's observed state inside an
// AddonStatusUpdateRequest. Alias of ClusterAddonStatusReport — the wire
// contract lives on the entity (GitRepoDTO = GitRepo precedent).
type AddonStatusReportDTO = ClusterAddonStatusReport

// AddonStatusUpdateRequest is the POST /api/v1/clusters/{id}/addons/status
// body posted by the control-plane k8s-agent (D1).
type AddonStatusUpdateRequest struct {
	Addons []AddonStatusReportDTO `json:"addons"`
}

// --- Images (management API) ---------------------------------------------------

// ImageTagDTO is one image tag on the wire.
type ImageTagDTO struct {
	Tag      string `json:"tag"`
	Required bool   `json:"required"`
}

// ImageDTO is the Web UI representation of an image. Server-side artifact
// paths (kernel_path etc.) are intentionally excluded; nodes fetch assets via
// GET /assets/{image_id}/{file}.
type ImageDTO struct {
	ID                string        `json:"id"`
	Name              string        `json:"name"`
	Arch              string        `json:"arch"`
	Source            ImageSource   `json:"source"`
	GitCommit         string        `json:"git_commit,omitempty"`
	BuiltCommit       string        `json:"built_commit,omitempty"`
	UpdateAvailable   bool          `json:"update_available,omitempty"`
	BuildQueued       bool          `json:"build_queued,omitempty"`
	OCIRef            string        `json:"oci_ref,omitempty"`
	ContainerfilePath string        `json:"containerfile_path,omitempty"`
	BuildStatus       BuildStatus   `json:"build_status"`
	KernelArgs        string        `json:"kernel_args,omitempty"`
	Tags              []ImageTagDTO `json:"tags"`
	Priority          int           `json:"priority"`
	IsDefault         bool          `json:"is_default"`
	IsDiagnostics     bool          `json:"is_diagnostics"`
	Enabled           bool          `json:"enabled"`
	UpdatedAt         time.Time     `json:"updated_at"`
}

// CreateImageRequest is the POST /api/v1/images body. Exactly one of OCIRef or
// Containerfile (inline content or repo path) must be provided.
type CreateImageRequest struct {
	Name          string        `json:"name"`
	Arch          string        `json:"arch,omitempty"` // default x86_64
	OCIRef        string        `json:"oci_ref,omitempty"`
	Containerfile string        `json:"containerfile,omitempty"`
	Tags          []ImageTagDTO `json:"tags,omitempty"`
	Priority      int           `json:"priority,omitempty"`
	KernelArgs    string        `json:"kernel_args,omitempty"`
	IsDefault     bool          `json:"is_default,omitempty"`
	Enabled       *bool         `json:"enabled,omitempty"` // default true
}

// UpdateImageRequest is the PATCH /api/v1/images/{id} body. Nil fields are
// left unchanged; a non-nil Tags replaces the full tag set.
type UpdateImageRequest struct {
	Name          *string       `json:"name,omitempty"`
	Arch          *string       `json:"arch,omitempty"`
	OCIRef        *string       `json:"oci_ref,omitempty"`
	Containerfile *string       `json:"containerfile,omitempty"`
	Tags          []ImageTagDTO `json:"tags,omitempty"`
	Priority      *int          `json:"priority,omitempty"`
	KernelArgs    *string       `json:"kernel_args,omitempty"`
	IsDefault     *bool         `json:"is_default,omitempty"`
	Enabled       *bool         `json:"enabled,omitempty"`
}

// ImageListResponse wraps GET /api/v1/images.
type ImageListResponse struct {
	Images []ImageDTO `json:"images"`
}

// ImageLogsDTO backs GET /api/v1/images/{id}/logs (docs/WORK_PLAN.md §3 item 3).
// Live tailing is additionally available as SSE `build` events on
// GET /api/v1/events.
type ImageLogsDTO struct {
	ImageID     string      `json:"image_id"`
	BuildStatus BuildStatus `json:"build_status"`
	Log         string      `json:"log"`
	UpdatedAt   *time.Time  `json:"updated_at,omitempty"`
}

// --- Selection preview ---------------------------------------------------------

// SelectionPreviewDTO backs GET /api/v1/selection/preview: which image each
// discovered node would boot on its next reboot, and why (docs/UI_LAYOUT.md §4.2).
type SelectionPreviewDTO struct {
	GeneratedAt time.Time       `json:"generated_at"`
	Rows        []PreviewRowDTO `json:"rows"`
}

// PreviewRowDTO is one node's selection outcome. Changed highlights rows
// where NextImage differs from CurrentImage (amber in the UI).
type PreviewRowDTO struct {
	NodeID       string   `json:"node_id"`
	MAC          string   `json:"mac"`
	Hostname     string   `json:"hostname,omitempty"`
	NodeTags     []string `json:"node_tags"`
	CurrentImage string   `json:"current_image,omitempty"` // last booted image name
	NextImage    string   `json:"next_image,omitempty"`
	NextImageID  string   `json:"next_image_id,omitempty"`
	Score        int      `json:"score"`
	Reason       string   `json:"reason"` // e.g. "Pinned", "Score 30 (2 tags + pri 10)", "Fallback default", "No eligible image"
	Changed      bool     `json:"changed"`

	NextImageStatus BuildStatus `json:"next_image_status,omitempty"`
	NextImageQueued bool        `json:"next_image_queued,omitempty"`
}

// --- Git repos -------------------------------------------------------------------

// GitRepoDTO is the wire representation of a connected Git repository.
type GitRepoDTO = GitRepo

// CreateGitRepoRequest is the POST /api/v1/git/repos body.
type CreateGitRepoRequest struct {
	URL             string `json:"url"`
	Branch          string `json:"branch,omitempty"`            // default "main"
	PollIntervalSec int    `json:"poll_interval_sec,omitempty"` // default 300
}

// GitRepoListResponse wraps GET /api/v1/git/repos.
type GitRepoListResponse struct {
	Repos []GitRepoDTO `json:"repos"`
}

// --- PXE health ---------------------------------------------------------------------

// ServiceState enumerates listener readiness reported by PXEHealth.
type ServiceState string

const (
	StateListening ServiceState = "listening" // TFTP bound and conflict-free
	StateConflict  ServiceState = "conflict"  // port held by another service
	StateStopped   ServiceState = "stopped"
	StateReachable ServiceState = "reachable" // HTTP
)

// AssetReadiness describes Discovery OS / Default Image staging state.
type AssetReadiness string

const (
	AssetReady     AssetReadiness = "ready"
	AssetPreparing AssetReadiness = "preparing" // first-launch default image prep in progress
	AssetMissing   AssetReadiness = "missing"
)

// ServiceStatus is one listener's health (TFTP or HTTP).
type ServiceStatus struct {
	State ServiceState `json:"state"`
	Addr  string       `json:"addr"`            // e.g. "0.0.0.0:69" / "0.0.0.0:8080"
	Error string       `json:"error,omitempty"` // conflict detail naming the holder
}

// PXECounters are cumulative request counters shown on the PXE page.
type PXECounters struct {
	TFTPRequests      int64 `json:"tftp_requests"`
	IPXEScriptsServed int64 `json:"ipxe_scripts_served"`
	Checkins          int64 `json:"checkins"`
	ReadyCallbacks    int64 `json:"ready_callbacks"`
}

// RecentError is one recent PXE/boot error line.
type RecentError struct {
	Time    time.Time `json:"time"`
	Message string    `json:"message"`
}

// PXEHealth is the full GET /api/v1/pxe/health payload (also powers the top
// health bar).
type PXEHealth struct {
	Interface       string         `json:"interface"` // detected or FF_BIND_INTERFACE override
	IPAddress       string         `json:"ip_address"`
	TFTP            ServiceStatus  `json:"tftp"`
	HTTP            ServiceStatus  `json:"http"`
	BootloadersBIOS string         `json:"bootloaders_bios"` // undionly.kpxe: ready | missing
	BootloadersUEFI string         `json:"bootloaders_uefi"` // ipxe.efi: ready | missing
	DiscoveryOS     AssetReadiness `json:"discovery_os"`
	DefaultImage    AssetReadiness `json:"default_image"`
	Counters        PXECounters    `json:"counters"`
	RecentErrors    []RecentError  `json:"recent_errors"`
	Option66        string         `json:"option_66"`      // router next-server value (host IP)
	Option67UEFI    string         `json:"option_67_uefi"` // "ipxe.efi"
	Option67BIOS    string         `json:"option_67_bios"` // "undionly.kpxe"

	// Mixed-arch additions (docs/PLANS/mixed-arch-pxe.md Track 0). All
	// additive and omitempty so pre-mixed-arch clients ignore them.
	Option67UEFIX86_64    string                    `json:"option_67_uefi_x86_64,omitempty"`   // "ipxe-x86_64.efi" (Option 93 = 7 or 9)
	Option67UEFIARM64     string                    `json:"option_67_uefi_arm64,omitempty"`    // "ipxe-arm64.efi" (Option 93 = 11)
	BootloadersUEFIX86_64 string                    `json:"bootloaders_uefi_x86_64,omitempty"` // ipxe-x86_64.efi: ready | missing
	BootloadersUEFIARM64  string                    `json:"bootloaders_uefi_arm64,omitempty"`  // ipxe-arm64.efi: ready | missing
	DiscoveryOSByArch     map[string]AssetReadiness `json:"discovery_os_by_arch,omitempty"`    // x86_64 / arm64 → readiness
	DefaultImageByArch    map[string]AssetReadiness `json:"default_image_by_arch,omitempty"`   // x86_64 / arm64 → readiness

	// DHCP carries the built-in DHCP/DNS/NAT gateway (Head-Node Mode) health
	// section (docs/DHCP_GATEWAY.md). Nil when FF_DHCP_ENABLED=false — the
	// key is omitted entirely, keeping single-NIC deployments byte-identical.
	DHCP *DHCPHealthDTO `json:"dhcp,omitempty"`
}

// DHCPHealthDTO is the built-in DHCP/DNS/NAT gateway (Head-Node Mode) health
// payload (docs/DHCP_GATEWAY.md), embedded in the PXE health response under
// the `dhcp` key. Leases ride along in the same payload — there is no
// separate /api/v1/dhcp endpoint.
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

// DHCPLeaseDTO is one active DHCP lease parsed from the persistent dnsmasq
// lease file (/data/dhcp/dnsmasq.leases).
type DHCPLeaseDTO struct {
	MAC       string    `json:"mac"`
	IP        string    `json:"ip"`
	Hostname  string    `json:"hostname,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

// --- Settings ---------------------------------------------------------------------------

// SettingsDTO is the GET /api/v1/settings payload.
type SettingsDTO struct {
	SSHPubkey string `json:"ssh_pubkey"` // "" when unset; UI shows "Not Set"
}

// UpdateSettingsRequest is the PATCH /api/v1/settings body. A non-nil
// SSHPubkey (possibly "") replaces the stored key.
type UpdateSettingsRequest struct {
	SSHPubkey *string `json:"ssh_pubkey,omitempty"`
}

// --- Time management (docs/DESIGN_SPEC.md §9.8) --------------------------------------

// ClockSkewThresholdMS is the |node−server| offset above which a node counts
// as significantly skewed: it trips the Time page's skew warnings and the
// K8s clock-skew preflight (docs/DESIGN_SPEC.md §9.2). The ±2 s window avoids
// false positives from one-second-resolution BusyBox clocks and HTTP jitter.
const ClockSkewThresholdMS int64 = 2000

// TimeSettingsDTO is the Time page's stateless NTP / RTC-sync configuration.
type TimeSettingsDTO struct {
	NtpServers []string `json:"ntp_servers"` // upstream NTP sources; empty → FastFarm host is the relay
	DefaultTZ  string   `json:"default_tz"`  // ephemeral default timezone applied on boot ("" = untouched)
	RTCSync    bool     `json:"rtc_sync"`    // opt-in hwclock --systohc --utc (off by default)
}

// UpdateTimeSettingsRequest is the PATCH /api/v1/time body. Nil fields are
// left unchanged; a non-nil NtpServers (possibly empty) replaces the
// upstream list; DefaultTZ "" clears the default timezone; RTCSync is the
// global opt-in switch for hardware RTC writes.
type UpdateTimeSettingsRequest struct {
	NtpServers *[]string `json:"ntp_servers,omitempty"`
	DefaultTZ  *string   `json:"default_tz,omitempty"`
	RTCSync    *bool     `json:"rtc_sync,omitempty"`
}

// UpstreamNTPDTO is one configured upstream NTP source plus its latest SNTP
// probe result. Synced false with Error set means unreachable or an
// unusable response (kiss-o-death, bad stratum).
type UpstreamNTPDTO struct {
	Server    string     `json:"server"`
	Synced    bool       `json:"synced"`
	Stratum   int        `json:"stratum,omitempty"`
	OffsetMS  int64      `json:"offset_ms,omitempty"` // server clock − FastFarm clock
	RTTMS     int64      `json:"rtt_ms,omitempty"`
	LastCheck *time.Time `json:"last_check,omitempty"`
	Error     string     `json:"error,omitempty"`
}

// NodeClockDTO is one row of the Time page's per-node clock table.
type NodeClockDTO struct {
	ID              string     `json:"id"`
	MAC             string     `json:"mac"`
	Hostname        string     `json:"hostname,omitempty"`
	Status          NodeStatus `json:"status"`
	RebootRequested bool       `json:"reboot_requested,omitempty"`
	Reported        bool       `json:"reported"`            // node has sent clock telemetry at least once
	OffsetMS        *int64     `json:"offset_ms,omitempty"` // node − server clock offset (ms)
	TZ              string     `json:"tz,omitempty"`        // node's IANA timezone
	RTCUtc          *bool      `json:"rtc_utc,omitempty"`   // hardware RTC kept in UTC
	Synced          bool       `json:"synced"`              // reported && |offset| ≤ ClockSkewThresholdMS
	Issues          []string   `json:"issues"`              // skew / timezone / RTC discrepancy notes
	LastSeenAt      *time.Time `json:"last_seen_at,omitempty"`
}

// TimeDTO is the GET /api/v1/time payload: FastFarm's UTC reference clock,
// the upstream NTP sync status, the stateless settings, and the per-node
// clock table (docs/DESIGN_SPEC.md §9.8).
type TimeDTO struct {
	ServerTime time.Time        `json:"server_time"` // FastFarm's UTC reference clock
	Relay      bool             `json:"relay"`       // no upstream configured: FastFarm host is the time source
	Upstream   []UpstreamNTPDTO `json:"upstream"`
	Settings   TimeSettingsDTO  `json:"settings"`
	Nodes      []NodeClockDTO   `json:"nodes"`
}

// TimeConfigDTO is the node-facing time configuration fetched by agents
// (GET /api/v1/nodes/{mac}/time-config): what to apply ephemerally in RAM
// on this node's boot. RTC sync is resolved per node — the global setting
// OR a #rtc-sync tag on the node (tag scope, docs/DESIGN_SPEC.md §9.8).
type TimeConfigDTO struct {
	NtpServers   []string `json:"ntp_servers"`
	DefaultTZ    string   `json:"default_tz"`
	RTCSync      bool     `json:"rtc_sync"`
	ServerTimeMS int64    `json:"server_time_ms,omitempty"`
}

// --- Logs ----------------------------------------------------------------------------------

// LogLine is one captured server log line (GET /api/v1/logs,
// docs/PLANS/logs-page.md). Seq is the monotonic insert-order counter used
// as the poll-tail cursor; Time is when the line entered the ring.
type LogLine struct {
	Seq  uint64    `json:"seq"`
	Time time.Time `json:"time"`
	Text string    `json:"text"`
}

// LogsResponse is the GET /api/v1/logs payload: the requested window of
// lines, the cursor for the next poll (pass it back as ?after=), and the
// number of lines evicted from the ring since process start.
type LogsResponse struct {
	Lines   []LogLine `json:"lines"`
	NextSeq uint64    `json:"next_seq"`
	Evicted uint64    `json:"evicted"`
}

// --- NVIDIA UEFI Unlocker (docs/PLANS/nv-uefi-unlocker.md) -----------------------------

// UnlockerConfigDTO is the global nv-uefi-unlocker configuration persisted in
// SQLite settings.
type UnlockerConfigDTO struct {
	Mode         string `json:"mode"`          // off | tagged | all
	CountdownSec int    `json:"countdown_sec"` // 0..30
	Reconnect    string `json:"reconnect"`     // on | off
	Quadro       bool   `json:"quadro"`
	FailPolicy   string `json:"fail_policy"`   // continue | halt
	Tu10xPayload string `json:"tu10x_payload"` // all-gates | ss
	ExtraTxINI   string `json:"extra_tx_ini"`
}

// UpdateUnlockerConfigRequest is the PATCH /api/v1/unlocker body. Nil fields
// are left unchanged.
type UpdateUnlockerConfigRequest struct {
	Mode         *string `json:"mode,omitempty"`
	CountdownSec *int    `json:"countdown_sec,omitempty"`
	Reconnect    *string `json:"reconnect,omitempty"`
	Quadro       *bool   `json:"quadro,omitempty"`
	FailPolicy   *string `json:"fail_policy,omitempty"`
	Tu10xPayload *string `json:"tu10x_payload,omitempty"`
	ExtraTxINI   *string `json:"extra_tx_ini,omitempty"`
}

// UnlockerFamilyStatusDTO reports staging readiness for one GPU asset family.
type UnlockerFamilyStatusDTO struct {
	Family       string   `json:"family"` // tu10x | tu11x | ga102 | ad102
	Ready        bool     `json:"ready"`
	MissingFiles []string `json:"missing_files,omitempty"`
	TotalBytes   int64    `json:"total_bytes"`
}

// UnlockerPrepareRequest is the POST /api/v1/unlocker/prepare body.
type UnlockerPrepareRequest struct {
	Families    []string `json:"families,omitempty"`
	UtilsSource string   `json:"utils_source,omitempty"` // auto | arch | run
}

// UnlockerStatusDTO is the GET /api/v1/unlocker payload.
type UnlockerStatusDTO struct {
	Available     bool                      `json:"available"`
	Version       string                    `json:"version"`
	Preparing     bool                      `json:"preparing"`
	LastError     string                    `json:"last_error,omitempty"`
	BootEFIReady  bool                      `json:"boot_efi_ready"`
	Families      []UnlockerFamilyStatusDTO `json:"families"`
	Config        UnlockerConfigDTO         `json:"config"`
	EligibleNodes int                       `json:"eligible_nodes"`
}

// --- Shared -------------------------------------------------------------------------------

// ErrorResponse is the standard error envelope for all API failures.
type ErrorResponse struct {
	Error string `json:"error"`
}

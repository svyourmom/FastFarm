// Package core contains FastFarm's frozen domain contracts: entity types,
// lifecycle constants, port interfaces, and HTTP/SSE wire DTOs.
//
// Wave 0 contract freeze: types.go, ports.go, and dto.go in this package are
// owned by Wave 0 and must not be edited by Wave 1+ tracks without an explicit
// contract-change PR. Adapters talk only through the interfaces in ports.go
// and the wire types in dto.go, so every track can compile and unit-test in
// isolation against fakes.
//
// Normative references: docs/DESIGN_SPEC.md, docs/GETTING_STARTED.md,
// docs/UI_LAYOUT.md, docs/WORK_PLAN.md.
package core

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"
)

// NodeStatus is the boot-lifecycle state of a node (nodes.status column).
//
// MVP states (docs/WORK_PLAN.md §4, Track 1A):
//
//	discovering → booting → online ⇄ offline, plus operator-set disabled.
//
// StatusWarning is reserved for the v2 diagnostics-boot feature and must not
// be produced by MVP lifecycle logic.
type NodeStatus string

const (
	StatusDiscovering NodeStatus = "discovering"
	StatusBooting     NodeStatus = "booting"
	StatusOnline      NodeStatus = "online"
	StatusOffline     NodeStatus = "offline"
	StatusDisabled    NodeStatus = "disabled"

	// StatusWarning is v2-only (node `warning` flag → diagnostics image boot).
	// Declared here so the v2 migration is a no-op at the type level, but MVP
	// code must never assign or transition to it.
	StatusWarning NodeStatus = "warning"
)

// Valid reports whether s is a recognized node status (including v2-reserved
// warning). MVP lifecycle code should use ValidMVPStatus instead.
func (s NodeStatus) Valid() bool {
	switch s {
	case StatusDiscovering, StatusBooting, StatusOnline, StatusOffline, StatusDisabled, StatusWarning:
		return true
	}
	return false
}

// ValidMVP reports whether s is a status producible by MVP lifecycle logic.
// StatusWarning is intentionally excluded (v2).
func (s NodeStatus) ValidMVP() bool {
	switch s {
	case StatusDiscovering, StatusBooting, StatusOnline, StatusOffline, StatusDisabled:
		return true
	}
	return false
}

// BuildStatus is the OCI-to-squashfs build state of an image (images.build_status).
type BuildStatus string

const (
	BuildPending  BuildStatus = "pending"
	BuildBuilding BuildStatus = "building"
	BuildReady    BuildStatus = "ready"
	BuildFailed   BuildStatus = "failed"
)

// ImageSource distinguishes where an image definition came from (images.source).
// SourceBuiltin marks the auto-prepared `default` starter image registered in
// SQLite on startup; the Discovery OS remains a standalone runtime asset and is
// not a row in the images table.
type ImageSource string

const (
	SourceUI      ImageSource = "ui"
	SourceGit     ImageSource = "git"
	SourceBuiltin ImageSource = "builtin"
)

// TagSource distinguishes auto-derived vs operator-added node tags (node_tags.source).
type TagSource string

const (
	TagAuto   TagSource = "auto"
	TagManual TagSource = "manual"
)

// EventType classifies Live PXE Activity Feed entries. Wire values are
// lowercase; the Web UI renders them as uppercase badges (docs/UI_LAYOUT.md §4.1).
type EventType string

const (
	EventTFTP      EventType = "tftp"
	EventDiscovery EventType = "discovery"
	EventCheckin   EventType = "checkin"
	EventBoot      EventType = "boot"
	EventOnline    EventType = "online"
	EventOffline   EventType = "offline"
	EventBuild     EventType = "build"
	EventError     EventType = "error"
)

// Setting keys persisted in the settings table (key/value).
const (
	// SettingSSHPubkey holds the default SSH public key injected into nodes
	// booting the default starter image. Falls back to FF_SSH_PUBKEY env var.
	SettingSSHPubkey = "ssh_pubkey"

	// SettingTimeNtpServers holds the cluster's upstream NTP sources as a
	// comma-separated list (docs/DESIGN_SPEC.md §9.8). Empty (the default):
	// no upstream is configured and the FastFarm host acts as the local NTP
	// relay / time source for isolated LANs.
	SettingTimeNtpServers = "time_ntp_servers"
	// SettingTimeDefaultTz holds the optional default IANA timezone applied
	// ephemerally in RAM when stateless OS images boot ("" = leave the
	// node's timezone untouched — the non-destructive default; the hardware
	// RTC is never written by this setting).
	SettingTimeDefaultTz = "time_default_tz"
	// SettingTimeRtcSync holds the opt-in hardware RTC sync switch: "on"
	// enables writing synchronized UTC time back to node BIOS/UEFI RTCs
	// (hwclock --systohc --utc) during Discovery/boot. Default "off" —
	// FastFarm never touches node hardware clocks without explicit opt-in.
	// Nodes carrying the #rtc-sync tag opt in individually even while the
	// global setting is off (tag scope, see RtcSyncTag).
	SettingTimeRtcSync = "time_rtc_sync"

	// NVIDIA UEFI unlocker settings (docs/PLANS/nv-uefi-unlocker.md).
	// Disabled by default (nv_unlocker_mode = "off").
	SettingNvUnlockerMode         = "nv_unlocker_mode"
	SettingNvUnlockerCountdownSec = "nv_unlocker_countdown_sec"
	SettingNvUnlockerReconnect    = "nv_unlocker_reconnect"
	SettingNvUnlockerQuadro       = "nv_unlocker_quadro"
	SettingNvUnlockerFailPolicy   = "nv_unlocker_fail_policy"
	SettingNvUnlockerTu10xPayload = "nv_unlocker_tu10x_payload"
	SettingNvUnlockerExtraTxINI   = "nv_unlocker_extra_tx_ini"
)

// RtcSyncTag opts an individual node into hardware RTC sync while the global
// time_rtc_sync setting is off (docs/DESIGN_SPEC.md §9.8 "scoped per
// node/#tag"). Operators attach it as a manual tag on the node; the
// node-facing time-config endpoint resolves global-OR-tag per MAC.
const RtcSyncTag = "#rtc-sync"

// NvUnlockTag opts an individual node into the pre-boot nv-uefi-unlocker step
// when nv_unlocker_mode == "tagged"; NoNvUnlockTag suppresses it unconditionally
// (even when nv_unlocker_mode == "all").
const (
	NvUnlockTag   = "#nv-unlock"
	NoNvUnlockTag = "#no-nv-unlock"
)

// --- Clustering (docs/PLANS/kubernetes-clustering.md, migration 002) ----------------

// ClusterRole distinguishes the two membership roles a node can hold in a
// Kubernetes cluster (nodes.cluster_role). Slice A is a single-control-plane
// k3s cluster (plan D1/D4); HA control planes are Slice C+.
type ClusterRole string

const (
	// RoleControlPlane runs `k3s server`. Exactly one per cluster is allowed
	// (enforced by the store layer via ErrControlPlaneExists).
	RoleControlPlane ClusterRole = "control-plane"
	// RoleWorker runs `k3s agent` against the cluster's control plane.
	RoleWorker ClusterRole = "worker"
)

// Valid reports whether r is a recognized cluster role.
func (r ClusterRole) Valid() bool {
	switch r {
	case RoleControlPlane, RoleWorker:
		return true
	}
	return false
}

// ClusterStatus is the computed health state of a cluster. It is derived on
// read from member-node liveness and never stored (plan D6), so it always
// agrees with the 90s offline sweeper.
type ClusterStatus string

const (
	// ClusterProvisioning: no control-plane heartbeat yet (or no members).
	ClusterProvisioning ClusterStatus = "provisioning"
	// ClusterForming: the control plane is online but not every assigned
	// worker is online yet.
	ClusterForming ClusterStatus = "forming"
	// ClusterReady: the control plane and every assigned worker are online.
	ClusterReady ClusterStatus = "ready"
)

// Valid reports whether s is a recognized cluster status.
func (s ClusterStatus) Valid() bool {
	switch s {
	case ClusterProvisioning, ClusterForming, ClusterReady:
		return true
	}
	return false
}

// Cluster is a Kubernetes cluster definition (clusters table): a named set of
// nodes with control-plane/worker roles that PXE-boot into a shared k3s image
// (docs/PLANS/kubernetes-clustering.md). Cluster status is computed on read
// (D6) and is not a column.
type Cluster struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"` // unique
	ImageID   string    `json:"image_id"`
	Token     string    `json:"-"` // k3s join secret (32 random bytes, hex; D3) — never on the wire
	CreatedAt time.Time `json:"created_at"`
}

// ClusterMember is one node's membership in a cluster: the node row plus its
// role (nodes.cluster_role joined with the nodes row).
type ClusterMember struct {
	Node Node
	Role ClusterRole
}

// ClusterLiveness is the live liveness summary of a cluster, computed on read
// (D6) from member-node status.
type ClusterLiveness struct {
	NodeCount   int           // all assigned members
	CPOnline    bool          // the control-plane member is online
	WorkerReady int           // workers currently online
	Status      ClusterStatus // computed: provisioning → forming → ready
}

// Cluster sentinel errors. The API layer maps them to HTTP 409; the store
// layer wraps them with context via %w.
var (
	// ErrControlPlaneExists is returned when a second control-plane node is
	// assigned to a cluster that already has one (D4: MVP is
	// single-control-plane; HA is Slice C+).
	ErrControlPlaneExists = errors.New("core: cluster already has a control-plane node")

	// ErrClusterNameTaken is returned when a cluster name is already in use
	// (clusters.name is UNIQUE).
	ErrClusterNameTaken = errors.New("core: cluster name already in use")
)

// --- Kubernetes GPU add-ons (docs/PLANS/kubernetes-gpu-operators.md, migration 004) ----

// ClusterAddonID identifies a curated cluster add-on (cluster_addons.addon_id).
// Slice B ships a typed two-operator catalog (D2); a generic Helm marketplace
// is explicitly out of scope.
type ClusterAddonID string

const (
	// AddonNvidiaGPU is the NVIDIA GPU Operator (CUDA): device plugin,
	// container toolkit, and DCGM exporter via the pinned gpu-operator chart.
	AddonNvidiaGPU ClusterAddonID = "nvidia-gpu-operator"
	// AddonAMDGPU is the AMD GPU Operator (ROCm): device plugin and exporter
	// via the pinned gpu-operator chart, with cert-manager auto-rendered as a
	// prerequisite in the same manifest bundle (D2).
	AddonAMDGPU ClusterAddonID = "amd-gpu-operator"
)

// AllClusterAddonIDs lists the catalog add-on IDs in canonical order.
var AllClusterAddonIDs = []ClusterAddonID{AddonNvidiaGPU, AddonAMDGPU}

// Valid reports whether id is a recognized cluster add-on ID.
func (id ClusterAddonID) Valid() bool {
	switch id {
	case AddonNvidiaGPU, AddonAMDGPU:
		return true
	}
	return false
}

// AddonDriverMode selects how a cluster's GPU kernel driver is provided
// (cluster_addons.driver_mode, D3). Stateless PXE-booted nodes should keep
// host-provided drivers: compiling kernel modules in tmpfs on every reboot
// takes minutes and gigabytes.
type AddonDriverMode string

const (
	// DriverModePreinstalled (NVIDIA default) expects the host image to ship
	// the NVIDIA driver and container toolkit; the operator runs with
	// driver.enabled=false and toolkit.enabled=false because k3s detects the
	// baked-in runtime at startup.
	DriverModePreinstalled AddonDriverMode = "preinstalled"
	// DriverModeOperator (NVIDIA) lets the operator build and manage the
	// driver (driver.enabled=true) — for nodes with kernel headers but no
	// pre-installed driver.
	DriverModeOperator AddonDriverMode = "operator"
	// DriverModeInTree (AMD default) uses the kernel's in-tree amdgpu driver
	// plus firmware (deviceConfig driver.enable=false, no blacklist).
	DriverModeInTree AddonDriverMode = "in-tree"
	// DriverModeKMM (AMD) deploys KernelModuleManagement for out-of-tree ROCm
	// DKMS builds — for Instinct-class GPUs (driver.enable=true).
	DriverModeKMM AddonDriverMode = "kmm"
)

// ValidFor reports whether m is a driver mode the given add-on supports.
func (m AddonDriverMode) ValidFor(addon ClusterAddonID) bool {
	switch addon {
	case AddonNvidiaGPU:
		return m == DriverModePreinstalled || m == DriverModeOperator
	case AddonAMDGPU:
		return m == DriverModeInTree || m == DriverModeKMM
	}
	return false
}

// DefaultDriverMode returns the add-on's default driver mode (D3), or "" for
// an unknown add-on.
func DefaultDriverMode(addon ClusterAddonID) AddonDriverMode {
	switch addon {
	case AddonNvidiaGPU:
		return DriverModePreinstalled
	case AddonAMDGPU:
		return DriverModeInTree
	}
	return ""
}

// AddonStatus is the reconciled state of a cluster add-on
// (cluster_addons.status). Config writes re-arm it to pending/disabled; the
// control-plane agent's status reports (D1) move it through installing →
// ready/degraded. Unlike node heartbeat liveness it is persisted, because
// Helm chart reconciliation state lives inside Kubernetes, not in SQLite.
type AddonStatus string

const (
	// AddonDisabled: the add-on is not enabled on the cluster.
	AddonDisabled AddonStatus = "disabled"
	// AddonPending: enabled, but the control-plane agent has not confirmed
	// the rendered manifest yet (or a config change awaits re-sync).
	AddonPending AddonStatus = "pending"
	// AddonInstalling: the agent observes the HelmChart release installing.
	AddonInstalling AddonStatus = "installing"
	// AddonReady: the HelmChart release is deployed and healthy.
	AddonReady AddonStatus = "ready"
	// AddonDegraded: the agent observes a failing release; StatusMessage
	// carries the detail.
	AddonDegraded AddonStatus = "degraded"
)

// Valid reports whether s is a recognized add-on status.
func (s AddonStatus) Valid() bool {
	switch s {
	case AddonDisabled, AddonPending, AddonInstalling, AddonReady, AddonDegraded:
		return true
	}
	return false
}

// ClusterAddon is one cluster's configuration of a catalog add-on
// (cluster_addons table, migration 004). The config fields (Enabled,
// DriverMode, ChartVersion, ValuesYAML) are operator-managed via
// UpsertClusterAddon; the status fields are server/agent-managed
// (UpdateClusterAddonStatus, D1). An empty ChartVersion means "use the
// renderer's pinned catalog default".
type ClusterAddon struct {
	ClusterID     string          `json:"cluster_id"`
	AddonID       ClusterAddonID  `json:"addon_id"`
	Enabled       bool            `json:"enabled"`
	DriverMode    AddonDriverMode `json:"driver_mode"`
	ChartVersion  string          `json:"chart_version,omitempty"`
	ValuesYAML    string          `json:"values_yaml,omitempty"` // ≤ 32 KB, validated YAML (D6)
	Status        AddonStatus     `json:"status"`
	StatusMessage string          `json:"status_message,omitempty"`
	GPUCapacity   int             `json:"gpu_capacity"` // allocatable GPUs reported by the CP agent
	UpdatedAt     time.Time       `json:"updated_at"`
}

// ClusterAddonPatch carries optional add-on config updates (nil = leave the
// stored value unchanged). Applied by UpsertClusterAddon; a nil DriverMode on
// a first write falls back to DefaultDriverMode.
type ClusterAddonPatch struct {
	Enabled      *bool
	DriverMode   *AddonDriverMode
	ChartVersion *string // "" selects the pinned catalog default
	ValuesYAML   *string // "" clears the override
}

// ClusterAddonStatusReport is one add-on's observed state, posted by the
// cluster's control-plane agent (POST .../addons/status?mac=, D1).
// GPUCapacity is the sum of the add-on's device-plugin resource across Ready
// nodes.
type ClusterAddonStatusReport struct {
	AddonID       ClusterAddonID `json:"addon_id"`
	Status        AddonStatus    `json:"status"`
	StatusMessage string         `json:"status_message,omitempty"`
	GPUCapacity   int            `json:"gpu_capacity"`
}

// ClusterGPUCounts counts a cluster's GPU-tagged members (D4): how many carry
// the #nvidia / #amd Discovery tags. It backs the ClusterDTO recommendation
// banner and the cluster list cards' GPU badges.
type ClusterGPUCounts struct {
	Nvidia int
	AMD    int
}

// --- Architecture -----------------------------------------------------------------

// Supported architectures for node and image records (nodes.arch,
// images.arch, node_reports.arch). FastFarm builds and boots 64-bit OS
// images only; true 32-bit x86 (i386), arm32, and other architectures
// receive a diagnostic iPXE error script (ScriptArchMissing) instead of a
// wrong-arch kernel hang (docs/PLANS/mixed-arch-pxe.md D4/D5).
const (
	ArchX86_64 = "x86_64"
	ArchARM64  = "arm64"
)

// SupportedArches lists every architecture FastFarm serves, canonical order.
var SupportedArches = []string{ArchX86_64, ArchARM64}

// archAliases maps accepted buildarch / uname -m style spellings onto the
// canonical constants. Keys must be lowercase (NormalizeArch lowercases).
var archAliases = map[string]string{
	"x86":     ArchX86_64,
	"x86_64":  ArchX86_64,
	"amd64":   ArchX86_64,
	"arm64":   ArchARM64,
	"aarch64": ArchARM64,
}

// NormalizeArch maps a client-reported architecture string (iPXE
// ${buildarch}, `uname -m`, or an operator-typed value) to a canonical
// supported arch: trimmed and case-insensitive, {x86, x86_64, amd64} →
// "x86_64" and {arm64, aarch64} → "arm64". Everything else — "", "i386",
// "arm32", "armv7l", garbage — returns ("", false) so callers serve the
// ScriptArchMissing diagnostic instead of guessing a host-arch kernel.
func NormalizeArch(s string) (string, bool) {
	a, ok := archAliases[strings.ToLower(strings.TrimSpace(s))]
	return a, ok
}

// HostArch returns the normalized node architecture string matching the
// running binary ("x86_64" on amd64, "arm64" on arm64). Unrecognized GOARCH
// values pass through unchanged so diagnostics can still name them.
func HostArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return ArchX86_64
	case "arm64":
		return ArchARM64
	default:
		return runtime.GOARCH
	}
}

// Node is a managed bare-metal node (nodes table).
type Node struct {
	ID              string     `json:"id"`
	MAC             string     `json:"mac"` // normalized lowercase, colon-separated
	SystemUUID      string     `json:"system_uuid,omitempty"`
	Hostname        string     `json:"hostname,omitempty"`
	Arch            string     `json:"arch"` // e.g. x86_64, arm64
	Status          NodeStatus `json:"status"`
	RebootRequested bool       `json:"reboot_requested,omitempty"`
	IPAddress       string     `json:"ip_address,omitempty"`

	// Out-of-band management fields (migration 005, docs/PLUGINS.md). The
	// password is write-only everywhere outside the plugin context: it must
	// never be serialized in node API responses or logs.
	BMCIP       string `json:"bmc_ip,omitempty"`
	BMCUser     string `json:"bmc_user,omitempty"`
	BMCPassword string `json:"-"`

	PinnedImageID      string `json:"pinned_image_id,omitempty"`
	PendingPinnedImage string `json:"pending_pinned_image,omitempty"`
	LastBootedImageID  string `json:"last_booted_image_id,omitempty"`

	// Cluster membership (migration 002, docs/PLANS/kubernetes-clustering.md);
	// empty when the node is not assigned to a cluster.
	ClusterID   string      `json:"cluster_id,omitempty"`
	ClusterRole ClusterRole `json:"cluster_role,omitempty"`

	// ClusterImageID is the image this membership boots (migration 004,
	// docs/PLANS/kubernetes-gpu-operators.md D5): the per-node override when
	// the node was assigned with one, else the cluster's image. Empty when
	// unassigned or when neither is set. The effective image for display is
	// COALESCE(cluster_image_id, clusters.image_id).
	ClusterImageID string `json:"cluster_image_id,omitempty"`

	// K8s state reported by cluster nodes' ready heartbeats
	// (ReadyRequest.k8s_node/.k8s_ready). K8sReady is the latest live probe
	// result, not merely an OS heartbeat; both stay empty on non-k8s images.
	// Offline and reboot transitions clear this state.
	K8sNode  string `json:"k8s_node,omitempty"`
	K8sReady bool   `json:"k8s_ready,omitempty"`

	// Clock telemetry (migration 003, docs/DESIGN_SPEC.md §9.8): the
	// server-computed offset between the node's clock and FastFarm's UTC
	// reference clock (node − server, milliseconds) from the most recent
	// report, plus the node's IANA timezone and whether its hardware RTC is
	// kept in UTC. All nil/empty until the node first reports (Discovery
	// checkin or ready heartbeat).
	ClockOffsetMS *int64 `json:"clock_offset_ms,omitempty"`
	ClockTZ       string `json:"clock_tz,omitempty"`
	RTCUtc        *bool  `json:"rtc_utc,omitempty"`

	// NVIDIA UEFI unlocker per-node tx.ini override and per-boot live unlock
	// verdict telemetry (migration 009, docs/PLANS/nv-uefi-unlocker.md).
	// NvUnlockStatus is volatile per boot ("unlocked"|"partial"|"locked"|"error")
	// and cleared on PXE/Discovery re-entry and offline transitions.
	UnlockerTxINI  string `json:"unlocker_tx_ini,omitempty"`
	NvUnlockStatus string `json:"nv_unlock_status,omitempty"`
	NvUnlockDetail string `json:"nv_unlock_detail,omitempty"`

	LastSeenAt *time.Time `json:"last_seen_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// --- Companion plugins (migration 005, docs/PLUGINS.md) ---------------------

// PluginStatus is computed on read from the plugin heartbeat; it is not a
// persisted database column (docs/PLANS/plugins.md D1).
type PluginStatus string

const (
	PluginStatusOnline  PluginStatus = "online"
	PluginStatusOffline PluginStatus = "offline"
)

// PluginScope determines where a capability is rendered and which context is
// sent to the companion plugin.
type PluginScope string

const (
	PluginScopeNode   PluginScope = "node"
	PluginScopeGlobal PluginScope = "global"
)

// PluginParamType is the type of a capability parameter accepted by the
// action proxy and rendered by the Web UI.
type PluginParamType string

const (
	PluginParamString  PluginParamType = "string"
	PluginParamURL     PluginParamType = "url"
	PluginParamNumber  PluginParamType = "number"
	PluginParamBoolean PluginParamType = "boolean"
	PluginParamSelect  PluginParamType = "select"
)

// PluginParam declares one user-supplied capability parameter.
type PluginParam struct {
	Name        string          `json:"name"`
	Label       string          `json:"label"`
	Type        PluginParamType `json:"type"`
	Required    bool            `json:"required,omitempty"`
	Default     any             `json:"default,omitempty"`
	Placeholder string          `json:"placeholder,omitempty"`
	Options     []string        `json:"options,omitempty"`
}

// PluginCapability declares an action exposed by a companion plugin.
type PluginCapability struct {
	ID           string        `json:"id"`
	Label        string        `json:"label"`
	Scope        PluginScope   `json:"scope"`
	Confirm      bool          `json:"confirm,omitempty"`
	Danger       bool          `json:"danger,omitempty"`
	RequiresTags []string      `json:"requires_tags,omitempty"`
	Params       []PluginParam `json:"params,omitempty"`
}

// Plugin is the persisted manifest and heartbeat for a companion plugin.
type Plugin struct {
	Name          string             `json:"name"`
	Version       string             `json:"version"`
	CallbackURL   string             `json:"callback_url"`
	NeedsBMCCreds bool               `json:"needs_bmc_creds"`
	Capabilities  []PluginCapability `json:"capabilities"`
	Hooks         []string           `json:"hooks"`
	LastSeenAt    time.Time          `json:"last_seen_at"`
	CreatedAt     time.Time          `json:"created_at"`
	UpdatedAt     time.Time          `json:"updated_at"`
}

// PluginBMCContext is forwarded only to plugins that explicitly request BMC
// credentials and only when the target node has a BMC address configured.
type PluginBMCContext struct {
	IP       string `json:"ip"`
	Username string `json:"username"`
	Password string `json:"password"`
}

// PluginNodeContext is the authoritative node payload sent to node-scoped
// actions and node lifecycle hooks. Keep this shape limited to docs/PLUGINS.md
// §5.2 for compatibility with stateless companions.
type PluginNodeContext struct {
	NodeID          string            `json:"node_id"`
	MAC             string            `json:"mac"`
	Hostname        string            `json:"hostname,omitempty"`
	IP              string            `json:"ip,omitempty"`
	Arch            string            `json:"arch"`
	Status          NodeStatus        `json:"status"`
	LastBootedImage string            `json:"last_booted_image,omitempty"`
	PinnedImage     string            `json:"pinned_image,omitempty"`
	Tags            []string          `json:"tags"`
	ClusterID       string            `json:"cluster_id,omitempty"`
	ClusterRole     ClusterRole       `json:"cluster_role,omitempty"`
	BMC             *PluginBMCContext `json:"bmc,omitempty"`
	Extra           map[string]any    `json:"extra"`
}

// PluginImageContext is the payload for image lifecycle hooks.
type PluginImageContext struct {
	ImageID string         `json:"image_id"`
	Name    string         `json:"name"`
	Arch    string         `json:"arch"`
	Extra   map[string]any `json:"extra"`
}

// NodeTag is a single tag attached to a node (node_tags table).
type NodeTag struct {
	NodeID string    `json:"node_id"`
	Tag    string    `json:"tag"` // normalized lowercase, #-prefixed (e.g. "#nvidia")
	Source TagSource `json:"source"`
}

// NodeReport is one persisted hardware inventory snapshot (node_reports table).
// HardwareJSON stores the JSON serialization of HardwareReport.
type NodeReport struct {
	ID            int64     `json:"id"`
	NodeID        string    `json:"node_id"`
	HardwareJSON  string    `json:"hardware_json"`
	CustomMetrics string    `json:"custom_metrics_json,omitempty"` // reserved for v2 probes
	ReportedAt    time.Time `json:"reported_at"`
}

// HardwareReport is the hardware inventory collected by the Discovery OS and
// posted to POST /api/v1/checkin. It is stored verbatim as JSON in
// node_reports.hardware_json, so its JSON tags are part of the frozen contract.
// See docs/DESIGN_SPEC.md §3 (MVP Metrics Collected).
type HardwareReport struct {
	MAC          string        `json:"mac"` // primary boot MAC
	Hostname     string        `json:"hostname,omitempty"`
	SystemUUID   string        `json:"system_uuid,omitempty"`
	Manufacturer string        `json:"manufacturer,omitempty"` // DMI/SMBIOS
	ProductName  string        `json:"product_name,omitempty"` // DMI/SMBIOS
	Arch         string        `json:"arch"`                   // x86_64 | arm64
	CPUModel     string        `json:"cpu_model"`
	CPUCores     int           `json:"cpu_cores"`
	CPUThreads   int           `json:"cpu_threads"`
	MemoryMiB    int64         `json:"memory_mib"`
	NICs         []NICReport   `json:"nics"`
	PCIDevices   []PCIDevice   `json:"pci_devices"`
	BlockDevices []BlockDevice `json:"block_devices"`

	// Clock telemetry reported during Discovery (docs/DESIGN_SPEC.md §9.8,
	// additive + omitempty so pre-time-management Discovery ISOs are
	// unaffected): NodeTimeMS is the node's epoch milliseconds when the
	// scan ran (0 = unknown — BusyBox date without %3N support still reports
	// whole seconds), ClockTZ the IANA timezone ("" = unknown), RTCUtc
	// whether the hardware RTC is kept in UTC (nil = unknown). The server
	// computes the skew against its own clock; the report is also stored
	// verbatim in node_reports.hardware_json.
	NodeTimeMS int64  `json:"node_time_ms,omitempty"`
	ClockTZ    string `json:"clock_tz,omitempty"`
	RTCUtc     *bool  `json:"rtc_utc,omitempty"`
}

// NICReport describes one network interface found during discovery.
type NICReport struct {
	Name      string `json:"name"`       // e.g. eth0, enp3s0
	MAC       string `json:"mac"`        // normalized lowercase
	SpeedMbps int    `json:"speed_mbps"` // 0 when unknown or link down
	LinkUp    bool   `json:"link_up"`
}

// PCIDevice describes one PCI device found during discovery. VendorID and
// DeviceID are the raw hex IDs used for tag extraction (0x10de → #nvidia,
// 0x1002 → #amd, class 0x0207 / Mellanox HCA → #infiniband).
type PCIDevice struct {
	VendorID  string `json:"vendor_id"` // e.g. "0x10de"
	DeviceID  string `json:"device_id"` // e.g. "0x2330"
	Class     string `json:"class"`     // e.g. "0x0302" (3D controller)
	Summary   string `json:"summary"`   // human-readable, e.g. "NVIDIA H100"
	Subsystem string `json:"subsystem,omitempty"`
}

// BlockDevice describes one block device found during discovery.
type BlockDevice struct {
	Name      string `json:"name"` // e.g. nvme0n1, sda
	SizeBytes int64  `json:"size_bytes"`
	Transport string `json:"transport"` // nvme | sata | sas | usb | unknown
	Model     string `json:"model,omitempty"`
}

// Image is a bootable netboot image (images table). Tags are loaded via the
// image_tags join and carried in the Tags field by store repository methods.
type Image struct {
	ID                string      `json:"id"`
	Name              string      `json:"name"` // unique
	Arch              string      `json:"arch"`
	OCIRef            string      `json:"oci_ref,omitempty"`
	ContainerfilePath string      `json:"containerfile_path,omitempty"`
	OCIDigest         string      `json:"oci_digest,omitempty"`
	BuildStatus       BuildStatus `json:"build_status"`
	BuildLog          string      `json:"build_log,omitempty"`
	KernelPath        string      `json:"kernel_path,omitempty"` // /data/images/<id>/vmlinuz
	InitrdPath        string      `json:"initrd_path,omitempty"` // /data/images/<id>/initrd.img
	RootfsPath        string      `json:"rootfs_path,omitempty"` // /data/images/<id>/rootfs.squashfs
	KernelArgs        string      `json:"kernel_args,omitempty"`
	Priority          int         `json:"priority"` // tie-breaker weight, default 0
	IsDefault         bool        `json:"is_default"`
	IsDiagnostics     bool        `json:"is_diagnostics"` // v2-reserved (warning mode)
	Enabled           bool        `json:"enabled"`
	Source            ImageSource `json:"source"`
	GitRepoURL        string      `json:"git_repo_url,omitempty"`
	GitPath           string      `json:"git_path,omitempty"`
	GitCommit         string      `json:"git_commit,omitempty"`
	BuiltCommit       string      `json:"built_commit,omitempty"`
	UpdatedAt         time.Time   `json:"updated_at"`

	// Tags is populated by store methods that join image_tags; it is not a column.
	Tags []ImageTag `json:"tags,omitempty"`
}

// ImageTag is one tag attached to an image (image_tags table). Required tags
// gate eligibility: a node must carry every required tag to select the image.
type ImageTag struct {
	ImageID  string `json:"image_id"`
	Tag      string `json:"tag"`
	Required bool   `json:"required"`
}

// GitRepo is a connected Git repository of declarative image definitions
// (git_repos table), backing docs/WORK_PLAN.md §3 item 2.
type GitRepo struct {
	ID              string     `json:"id"`
	URL             string     `json:"url"`
	Branch          string     `json:"branch"` // default "main"
	PollIntervalSec int        `json:"poll_interval_sec"`
	LastCommit      string     `json:"last_commit,omitempty"`
	LastSyncedAt    *time.Time `json:"last_synced_at,omitempty"`
	LastError       string     `json:"last_error,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
}

// Event is one Live PXE Activity Feed entry. It is published on the internal
// event bus and serialized directly to SSE clients. JSON tags are part of
// the frozen wire contract.
type Event struct {
	ID      string    `json:"id"` // opaque unique ID (for client-side dedup)
	Type    EventType `json:"type"`
	Time    time.Time `json:"time"`
	NodeID  string    `json:"node_id,omitempty"`
	MAC     string    `json:"mac,omitempty"`
	Image   string    `json:"image,omitempty"` // image name when relevant
	Message string    `json:"message"`         // human-readable detail line
}

// NewEventID returns a random opaque hex ID for an Event (crypto/rand; falls
// back to a nanosecond timestamp only if the RNG is unavailable). IDs only
// need to be unique for client-side dedup, so the fallback path is fine.
func NewEventID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("evt-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(raw[:])
}

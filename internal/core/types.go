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
)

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

// Node is a managed bare-metal node (nodes table).
type Node struct {
	ID                string     `json:"id"`
	MAC               string     `json:"mac"` // normalized lowercase, colon-separated
	SystemUUID        string     `json:"system_uuid,omitempty"`
	Hostname          string     `json:"hostname,omitempty"`
	Arch              string     `json:"arch"` // e.g. x86_64, arm64
	Status            NodeStatus `json:"status"`
	IPAddress         string     `json:"ip_address,omitempty"`
	PinnedImageID     string     `json:"pinned_image_id,omitempty"`
	LastBootedImageID string     `json:"last_booted_image_id,omitempty"`
	LastSeenAt        *time.Time `json:"last_seen_at,omitempty"`
	CreatedAt         time.Time  `json:"created_at"`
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
// event bus and serialized directly to SSE clients (EventDTO in dto.go is an
// alias of this type). JSON tags are part of the frozen wire contract.
type Event struct {
	ID      string    `json:"id"` // opaque unique ID (for client-side dedup)
	Type    EventType `json:"type"`
	Time    time.Time `json:"time"`
	NodeID  string    `json:"node_id,omitempty"`
	MAC     string    `json:"mac,omitempty"`
	Image   string    `json:"image,omitempty"` // image name when relevant
	Message string    `json:"message"`         // human-readable detail line
}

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
}

// --- Nodes (management API) -------------------------------------------------

// NodeDTO is the Web UI representation of a node. Tags are split so the UI can
// render auto tags read-only and manual tags editable (docs/UI_LAYOUT.md §4.3).
// Hardware is included for the inventory table/inspector; it is nil on list
// endpoints when the caller omits it (GET /api/v1/nodes returns summaries,
// GET /api/v1/nodes/{id} returns the full report).
type NodeDTO struct {
	ID                  string          `json:"id"`
	MAC                 string          `json:"mac"`
	Hostname            string          `json:"hostname,omitempty"`
	Status              NodeStatus      `json:"status"`
	Arch                string          `json:"arch"`
	IPAddress           string          `json:"ip_address,omitempty"`
	SystemUUID          string          `json:"system_uuid,omitempty"`
	Manufacturer        string          `json:"manufacturer,omitempty"` // from latest report
	ProductName         string          `json:"product_name,omitempty"` // from latest report
	Tags                []string        `json:"tags"`
	AutoTags            []string        `json:"auto_tags"`
	ManualTags          []string        `json:"manual_tags"`
	PinnedImageID       string          `json:"pinned_image_id,omitempty"`
	PinnedImageName     string          `json:"pinned_image_name,omitempty"`
	LastBootedImageID   string          `json:"last_booted_image_id,omitempty"`
	LastBootedImageName string          `json:"last_booted_image_name,omitempty"`
	LastSeenAt          *time.Time      `json:"last_seen_at,omitempty"`
	CreatedAt           time.Time       `json:"created_at"`
	Hardware            *HardwareReport `json:"hardware,omitempty"`
}

// PatchNodeRequest is the PATCH /api/v1/nodes/{id} body. Nil fields are left
// unchanged. PinnedImageID "" clears the pin (back to tag scoring).
type PatchNodeRequest struct {
	Hostname      *string     `json:"hostname,omitempty"`
	Status        *NodeStatus `json:"status,omitempty"`
	PinnedImageID *string     `json:"pinned_image_id,omitempty"`
	ManualTags    *[]string   `json:"manual_tags,omitempty"`
}

// NodeListResponse wraps GET /api/v1/nodes.
type NodeListResponse struct {
	Nodes []NodeDTO `json:"nodes"`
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
// health bar). PXEHealthDTO is an alias of this type.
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
}

// PXEHealthDTO is the frozen contract name for the health payload.
type PXEHealthDTO = PXEHealth

// --- Events (SSE) ---------------------------------------------------------------------

// EventDTO is the frozen contract name for SSE payloads; core.Event is
// serialized directly (see types.go).
type EventDTO = Event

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

// --- Shared -------------------------------------------------------------------------------

// ErrorResponse is the standard error envelope for all API failures.
type ErrorResponse struct {
	Error string `json:"error"`
}

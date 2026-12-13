package core

import (
	"context"
	"time"
)

// This file freezes the port interfaces of the Modular Monolith (Ports &
// Adapters) architecture so Wave 1+ tracks compile and unit-test independently
// against fakes. See docs/WORK_PLAN.md §1 and §4.

// Store is the persistence port backed by SQLite (WAL) in internal/store.
// Implementations must be safe for concurrent use. Node-facing flows
// (checkin, ready, heartbeat) and management flows share this port.
//
// Grouping follows the schema in internal/store/migrations/001_init.sql.
type Store interface {
	// --- Nodes ---------------------------------------------------------

	// UpsertDiscoveredNode registers an unknown MAC seen PXE-booting into the
	// Discovery OS (state → discovering) or refreshes last_seen_at for a known
	// one. It never downgrades status (online/offline nodes keep their state).
	UpsertDiscoveredNode(ctx context.Context, mac, systemUUID, arch string) (*Node, error)

	GetNodeByMAC(ctx context.Context, mac string) (*Node, error)
	GetNodeByID(ctx context.Context, id string) (*Node, error)
	ListNodes(ctx context.Context) ([]Node, error)

	// UpdateNode applies the non-nil fields of patch to the node and returns
	// the updated row. Used by PATCH /api/v1/nodes/{id} (hostname, status,
	// pinned image) and lifecycle transitions.
	UpdateNode(ctx context.Context, id string, patch NodePatch) (*Node, error)

	// DeleteNode removes the node record (cascading reports/tags) so the next
	// PXE boot treats the MAC as unknown and re-runs Discovery OS.
	DeleteNode(ctx context.Context, id string) error

	// MarkHeartbeat records a POST /api/v1/nodes/{mac}/ready (first callback or
	// 30s heartbeat): sets status → online, ip_address, last_seen_at.
	MarkHeartbeat(ctx context.Context, mac, ipAddress string) (*Node, error)

	// MarkOfflineBefore transitions online/booting nodes whose last_seen_at is
	// older than cutoff to offline (the 90s sweeper). Returns affected count.
	MarkOfflineBefore(ctx context.Context, cutoff time.Time) (int, error)

	// --- Hardware reports & tags ----------------------------------------

	// SaveHardwareReport persists a HardwareReport snapshot for the node.
	SaveHardwareReport(ctx context.Context, nodeID string, report HardwareReport) error

	// LatestHardwareReport returns the most recent report for the node, or
	// (nil, nil) when none exists.
	LatestHardwareReport(ctx context.Context, nodeID string) (*HardwareReport, error)

	// ReplaceAutoTags swaps the auto-sourced tags of a node to exactly tags,
	// preserving manual tags. Called after checkin tag extraction.
	ReplaceAutoTags(ctx context.Context, nodeID string, tags []string) error

	// SetManualTags swaps the manual-sourced tags of a node to exactly tags.
	SetManualTags(ctx context.Context, nodeID string, tags []string) error

	// ListNodeTags returns all tags (auto + manual) for the node.
	ListNodeTags(ctx context.Context, nodeID string) ([]NodeTag, error)

	// --- Images ----------------------------------------------------------

	CreateImage(ctx context.Context, img Image) (*Image, error)
	GetImageByID(ctx context.Context, id string) (*Image, error)
	GetImageByName(ctx context.Context, name string) (*Image, error)
	ListImages(ctx context.Context) ([]Image, error)

	// UpdateImage applies the non-nil fields of patch, replaces the image's tag
	// set when patch.Tags is non-nil, and returns the updated row (with Tags).
	UpdateImage(ctx context.Context, id string, patch ImagePatch) (*Image, error)

	// DeleteImage removes the image row and cascades image_tags. Nodes that
	// pinned or last booted it have those references cleared (SET NULL).
	DeleteImage(ctx context.Context, id string) error

	// UpdateImageBuild records build lifecycle changes (status, log tail,
	// digest, artifact paths). Empty-string fields are left unchanged unless
	// the corresponding pointer in patch is set.
	UpdateImageBuild(ctx context.Context, id string, patch ImageBuildPatch) (*Image, error)

	// ListReadyImages returns enabled images with build_status = ready, tags
	// populated. Backs the selection engine and /api/v1/selection/preview.
	ListReadyImages(ctx context.Context) ([]Image, error)

	// --- Git repos ---------------------------------------------------------

	CreateGitRepo(ctx context.Context, repo GitRepo) (*GitRepo, error)
	GetGitRepoByID(ctx context.Context, id string) (*GitRepo, error)
	ListGitRepos(ctx context.Context) ([]GitRepo, error)
	UpdateGitRepo(ctx context.Context, id string, patch GitRepoPatch) (*GitRepo, error)
	DeleteGitRepo(ctx context.Context, id string) error

	// --- Settings -----------------------------------------------------------

	// GetSetting returns the value for key, or ("", nil) when unset.
	GetSetting(ctx context.Context, key string) (string, error)

	// SetSetting inserts or updates a key/value setting (e.g. ssh_pubkey).
	SetSetting(ctx context.Context, key, value string) error
}

// NodePatch carries optional node field updates (nil = leave unchanged).
type NodePatch struct {
	Hostname      *string
	Status        *NodeStatus
	IPAddress     *string
	PinnedImageID *string // "" clears the pin
	LastBootedID  *string
}

// ImagePatch carries optional image field updates (nil = leave unchanged).
type ImagePatch struct {
	Name              *string
	Arch              *string
	OCIRef            *string
	ContainerfilePath *string
	KernelArgs        *string
	Priority          *int
	IsDefault         *bool
	IsDiagnostics     *bool
	Enabled           *bool

	// GitCommit/GitPath track where a git-sourced definition lives and which
	// commit it was synced from; gitsync writes both on every update so the
	// row never lags behind the repo.
	GitCommit *string
	GitPath   *string

	// Tags, when non-nil, replaces the full image tag set.
	Tags []ImageTag
}

// ImageBuildPatch carries build pipeline updates. String pointers distinguish
// "set to empty" (explicit clear) from "leave unchanged".
type ImageBuildPatch struct {
	Status     *BuildStatus
	BuildLog   *string // full log text (capped by store)
	OCIDigest  *string
	KernelPath *string
	InitrdPath *string
	RootfsPath *string
}

// GitRepoPatch carries optional git repo field updates (nil = leave unchanged).
type GitRepoPatch struct {
	Branch          *string
	PollIntervalSec *int
	LastCommit      *string
	LastSyncedAt    *time.Time
	LastError       *string
}

// EventBus is the in-process pub/sub port feeding the Live PXE Activity Feed
// (SSE) and any future internal consumers. Implementations (internal/events)
// must maintain a bounded ring buffer of the last 200 events so new subscribers
// receive a short replay snapshot before live events.
type EventBus interface {
	// Publish delivers ev to all current subscribers without blocking.
	Publish(ev Event)

	// Subscribe returns a subscriber that first receives the ring-buffer
	// snapshot, then live events. Callers must Close when done.
	Subscribe() Subscriber
}

// Subscriber is one EventBus consumer (typically one SSE connection).
type Subscriber interface {
	// Events yields events until the subscriber is closed. The channel is
	// closed by Close.
	Events() <-chan Event

	// Close is idempotent and unblocks the publisher.
	Close() error
}

// ImageBuilder is the OCI-to-netboot build port (internal/builder).
type ImageBuilder interface {
	// Build acquires the image rootfs (oci_ref pull or Containerfile build),
	// extracts kernel/initrd, packs rootfs.squashfs (zstd), and atomically
	// swaps it into /data/images/<id>/. Progress lines are streamed via onLog.
	// Implementations update build status/logs through Store.
	Build(ctx context.Context, img Image, onLog func(line string)) error

	// EnsureDefault idempotently prepares the built-in `default` starter image
	// into /data/images/default/ on first launch and returns its record.
	EnsureDefault(ctx context.Context) (*Image, error)
}

// PXEHealthProvider is the diagnostics port (internal/pxe) backing
// GET /api/v1/pxe/health and the Web UI health bar.
type PXEHealthProvider interface {
	Health(ctx context.Context) (*PXEHealth, error)
}

// LogRing is the bounded in-memory log buffer port (internal/logring)
// backing GET /api/v1/logs and the Web UI Logs page (docs/PLANS/logs-page.md).
type LogRing interface {
	// After returns the poll-tail log window: after == 0 yields the newest
	// limit lines; after > 0 yields lines with Seq > after (oldest first,
	// capped at the oldest limit so successive polls continue without gaps).
	// It also returns the Seq of the last returned line (the cursor to pass
	// as after on the next poll) and the total number of lines the ring has
	// evicted since process start. limit <= 0 yields an empty window.
	After(after uint64, limit int) (lines []LogLine, nextSeq uint64, evicted uint64)
}

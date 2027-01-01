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

	// ApplyInventoryImport atomically upserts validated node configuration by
	// MAC and replaces manual tags. It returns the resulting rows in input order.
	ApplyInventoryImport(ctx context.Context, entries []InventoryNodeUpsert) ([]Node, error)

	// ResolvePendingPinsForImage binds matching pending pins to imageID and
	// returns the number of nodes resolved.
	ResolvePendingPinsForImage(ctx context.Context, imageName, imageID string) (int, error)

	// UpdateNode applies the non-nil fields of patch to the node and returns
	// the updated row. Used by PATCH /api/v1/nodes/{id} (hostname, status,
	// pinned image) and lifecycle transitions.
	UpdateNode(ctx context.Context, id string, patch NodePatch) (*Node, error)

	// ConsumeNodeReboot atomically clears a pending one-shot reboot request and
	// reports whether this call delivered it. Only one caller observes true.
	ConsumeNodeReboot(ctx context.Context, id string) (bool, error)

	// DeleteNode removes the node record (cascading reports/tags) so the next
	// PXE boot treats the MAC as unknown and re-runs Discovery OS.
	DeleteNode(ctx context.Context, id string) error

	// MarkHeartbeat records a POST /api/v1/nodes/{mac}/ready (first callback or
	// 30s heartbeat): sets status → online, ip_address, last_seen_at.
	MarkHeartbeat(ctx context.Context, mac, ipAddress string) (*Node, error)

	// MarkOfflineBefore transitions online/booting nodes whose last_seen_at is
	// older than cutoff to offline (the 90s sweeper), clearing stale k8s state.
	// Returns affected count.
	MarkOfflineBefore(ctx context.Context, cutoff time.Time) (int, error)

	// --- Companion plugins (migration 005, docs/PLUGINS.md) ----------------

	// UpsertPlugin inserts or refreshes a plugin manifest and its heartbeat.
	UpsertPlugin(ctx context.Context, p Plugin) (*Plugin, error)

	// GetPluginByName returns a plugin manifest, or sql.ErrNoRows when unknown.
	GetPluginByName(ctx context.Context, name string) (*Plugin, error)

	// ListPlugins returns all plugin manifests ordered by name.
	ListPlugins(ctx context.Context) ([]Plugin, error)

	// DeletePlugin removes a plugin manifest, or returns sql.ErrNoRows when
	// the plugin does not exist.
	DeletePlugin(ctx context.Context, name string) error

	// --- Clustering (migration 002, docs/PLANS/kubernetes-clustering.md) --

	// CreateCluster inserts a new cluster row. The join token is generated
	// server-side (32 random bytes, hex; D3) — any token on the input
	// cluster is ignored. An empty ID is replaced with a generated one. A
	// duplicate Name fails with ErrClusterNameTaken.
	CreateCluster(ctx context.Context, cluster Cluster) (*Cluster, error)

	GetClusterByID(ctx context.Context, id string) (*Cluster, error)
	ListClusters(ctx context.Context) ([]Cluster, error)

	// UpdateCluster applies the non-nil fields of patch to the cluster and
	// returns the updated row. A nil patch field leaves the column unchanged;
	// ImageID set to "" clears the reference (SQL NULL); RotateToken
	// regenerates the join token (D3). Returns sql.ErrNoRows when the
	// cluster does not exist; renaming onto a taken name fails with
	// ErrClusterNameTaken.
	UpdateCluster(ctx context.Context, id string, patch ClusterPatch) (*Cluster, error)

	// DeleteCluster removes the cluster and unassigns all its members (their
	// cluster columns and k8s state are cleared, and their pin is cleared
	// when it matches the member's cluster image or the cluster's image).
	// Add-on rows cascade-delete with the cluster (migration 004).
	DeleteCluster(ctx context.Context, id string) error

	// AssignClusterNode assigns the node with the given MAC to the cluster
	// with an explicit role (D4). Enforces a single control-plane per
	// cluster (ErrControlPlaneExists) and pins the node to the effective
	// image: imageID when set (per-node override, Slice B D5), else the
	// cluster's image. The resolved image is also recorded in
	// nodes.cluster_image_id so unassign can roll the pin back. Returns
	// sql.ErrNoRows when the cluster or node is unknown, and an error for an
	// invalid role.
	AssignClusterNode(ctx context.Context, clusterID, mac string, role ClusterRole, imageID string) (*Node, error)

	// UnassignClusterNode removes a node's membership: cluster_id,
	// cluster_role, cluster_image_id, k8s_node and k8s_ready are cleared,
	// and the pin is cleared when it matches the member's cluster image or
	// the cluster's image. Returns sql.ErrNoRows when the cluster is unknown
	// or the node is not a member of it.
	UnassignClusterNode(ctx context.Context, clusterID, mac string) error

	// ClusterMembers returns the cluster's member nodes with their roles.
	// Returns sql.ErrNoRows when the cluster is unknown.
	ClusterMembers(ctx context.Context, clusterID string) ([]ClusterMember, error)

	// ClusterLiveness computes the live liveness summary (D6) from member OS
	// heartbeats, k8s_ready, and kubeconfig presence: provisioning when there
	// are no members or the control-plane is not k8s-ready with kubeconfig;
	// ready when that control-plane is ready and every worker is k8s-ready;
	// forming otherwise.
	ClusterLiveness(ctx context.Context, clusterID string) (ClusterLiveness, error)

	// AllClusterLiveness computes the liveness summary for every cluster in
	// one pass (batching the list view; same D6 rules as ClusterLiveness).
	// Every cluster appears in the map — clusters without members carry the
	// zero-member summary (provisioning).
	AllClusterLiveness(ctx context.Context) (map[string]ClusterLiveness, error)

	// SaveClusterKubeconfig stores the kubeconfig blob uploaded by a
	// control-plane node (D7), replacing any previous upload. Blobs larger
	// than 256 KB are rejected. Returns sql.ErrNoRows when the cluster is
	// unknown.
	SaveClusterKubeconfig(ctx context.Context, clusterID string, kubeconfig []byte) error

	// GetClusterKubeconfig returns the stored kubeconfig blob, or
	// (nil, nil) when none has been uploaded yet. Returns sql.ErrNoRows
	// when the cluster is unknown.
	GetClusterKubeconfig(ctx context.Context, clusterID string) ([]byte, error)

	// HasClusterKubeconfig reports whether the cluster has a non-empty
	// kubeconfig blob without transferring the blob itself. Returns
	// sql.ErrNoRows when the cluster is unknown (same contract as
	// GetClusterKubeconfig).
	HasClusterKubeconfig(ctx context.Context, clusterID string) (bool, error)

	// ClusterKubeconfigFlags reports, for every cluster, whether it has a
	// non-empty kubeconfig blob — one query for the whole list view. Every
	// cluster appears in the map (false when unset or empty).
	ClusterKubeconfigFlags(ctx context.Context) (map[string]bool, error)

	// --- Cluster add-ons (migration 004, docs/PLANS/kubernetes-gpu-operators.md) ---

	// ListClusterAddons returns the cluster's persisted add-on rows ordered
	// by addon_id. Addons without a row yet are absent — the API synthesizes
	// catalog defaults for them. Returns sql.ErrNoRows when the cluster is
	// unknown.
	ListClusterAddons(ctx context.Context, clusterID string) ([]ClusterAddon, error)

	// AllClusterAddons returns every persisted add-on row across all clusters
	// in one pass (batching the list view). Clusters without add-on rows may
	// be absent from the map.
	AllClusterAddons(ctx context.Context) (map[string][]ClusterAddon, error)

	// UpsertClusterAddon inserts or updates the cluster's config for the
	// given addon and returns the stored row. Nil patch fields leave the
	// stored config unchanged (defaults apply on a first write: the add-on's
	// DefaultDriverMode). Any write that changes the config re-arms status:
	// pending when the addon ends up enabled (the CP agent re-reports within
	// one sync interval), disabled otherwise — clearing status message and
	// GPU capacity so stale telemetry never survives a config change. An
	// identical re-write is a no-op that preserves status. Returns
	// sql.ErrNoRows when the cluster is unknown.
	UpsertClusterAddon(ctx context.Context, clusterID string, addonID ClusterAddonID, patch ClusterAddonPatch) (*ClusterAddon, error)

	// UpdateClusterAddonStatus records the observed state reported by the
	// cluster's control-plane agent (D1). Only enabled addons have rows that
	// accept updates; reports for disabled or unknown addons (or clusters)
	// yield sql.ErrNoRows. Negative GPU capacities are clamped to zero.
	UpdateClusterAddonStatus(ctx context.Context, clusterID string, report ClusterAddonStatusReport) error

	// AllClusterGPUCounts counts, for every cluster, the members tagged
	// #nvidia / #amd (D4 recommendation banner and list-card GPU badges) —
	// one query for the whole list view. Clusters without GPU-tagged members
	// may be absent from the map (absent means zero).
	AllClusterGPUCounts(ctx context.Context) (map[string]ClusterGPUCounts, error)

	// MarkK8sState records the k8s_node/k8s_ready fields reported by a
	// cluster node's ready heartbeat (ReadyRequest). An empty k8sNode
	// clears the field. An unknown MAC yields sql.ErrNoRows.
	MarkK8sState(ctx context.Context, mac, k8sNode string, k8sReady bool) error

	// MarkNvUnlockState records the volatile per-boot nv-uefi-unlocker verdict
	// reported by a node's ready heartbeat (migration 009). Empty strings clear
	// the fields. An unknown MAC yields sql.ErrNoRows.
	MarkNvUnlockState(ctx context.Context, mac, status, detail string) error

	// MarkClockState records the clock telemetry a node reported via its
	// Discovery checkin or ready heartbeat (docs/DESIGN_SPEC.md §9.8): the
	// server-computed node−server clock offset in milliseconds (nil when the
	// agent sent no usable timestamp), the node's IANA timezone ("" when
	// unknown), and whether its hardware RTC is kept in UTC (nil = the
	// agent could not determine it). All three columns are written on every
	// call (nil/"" → NULL/empty); callers skip nodes that report nothing.
	// An unknown MAC yields sql.ErrNoRows.
	MarkClockState(ctx context.Context, mac string, offsetMS *int64, tz string, rtcUTC *bool) error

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

	// ListAllNodeTags returns every tag row (auto + manual), ordered by
	// node_id then tag — one query for the whole node list; callers group
	// rows by NodeTag.NodeID.
	ListAllNodeTags(ctx context.Context) ([]NodeTag, error)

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

	// ClaimImageBuild atomically flips an image to building, but only when it
	// is not already building: it reports (img, true, nil) for the claim that
	// wins, (nil, false, nil) when a concurrent claim already holds it, and
	// sql.ErrNoRows when the image is gone. The conditional UPDATE closes the
	// check-then-claim race between concurrent build requests, which an
	// unconditional status write cannot.
	ClaimImageBuild(ctx context.Context, id string) (*Image, bool, error)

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
	Hostname           *string
	Status             *NodeStatus
	RebootRequested    *bool
	IPAddress          *string
	BMCIP              *string
	BMCUser            *string
	BMCPassword        *string // nil keeps the stored password; "" clears it
	PinnedImageID      *string // "" clears the pin
	PendingPinnedImage *string // "" clears a pending pin
	LastBootedID       *string
	UnlockerTxINI      *string // "" clears per-node tx.ini override
}

// InventoryNodeUpsert is one validated portable-inventory node entry. The API
// resolves PinnedImageID by image name before calling the store; an unknown
// image is represented by PendingPinnedImage instead.
type InventoryNodeUpsert struct {
	MAC                string
	Hostname           string
	ManualTags         []string
	PinnedImageID      string
	PendingPinnedImage string
	Disabled           bool
	BMCIP              string
	BMCUser            string
	BMCPassword        string
	UpdateBMCPassword  bool // false preserves the stored password, including for blank input
}

// ClusterPatch carries optional cluster field updates (nil = leave
// unchanged).
type ClusterPatch struct {
	Name    *string
	ImageID *string // "" clears the image reference

	// RotateToken regenerates the join token server-side (D3).
	RotateToken bool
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
	Status      *BuildStatus
	BuildLog    *string // full log text (capped by store)
	OCIDigest   *string
	KernelPath  *string
	InitrdPath  *string
	RootfsPath  *string
	BuiltCommit *string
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

// DHCPHealthProvider is the built-in DHCP/DNS/NAT gateway (Head-Node Mode,
// internal/dhcp) diagnostics port. Its Health() result is embedded into the
// PXE health payload as the `dhcp` key when FF_DHCP_ENABLED=true (there is
// no separate /api/v1/dhcp endpoint). Implementations must be safe for
// concurrent use and never block on subprocess I/O.
type DHCPHealthProvider interface {
	Health() *DHCPHealthDTO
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

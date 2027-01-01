package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/svyourmom/fastfarm/internal/core"
)

// nodeColumns is the explicit column list for every nodes SELECT (order
// matters for scanNode).
const nodeColumns = `id, mac, system_uuid, hostname, arch, status, reboot_requested, ip_address,
	bmc_ip, bmc_user, bmc_password,
	pinned_image_id, pending_pinned_image, last_booted_image_id, cluster_id, cluster_role, cluster_image_id, k8s_node, k8s_ready,
	clock_offset_ms, clock_tz, rtc_utc,
	unlocker_tx_ini, nv_unlock_status, nv_unlock_detail,
	last_seen_at, created_at`

// UpsertDiscoveredNode registers an unknown MAC seen PXE-booting into the
// Discovery OS (status → discovering) or refreshes last_seen_at for a known
// one. It never downgrades (or otherwise changes) the status of an existing
// node: online/offline/booting/disabled nodes keep their state. MACs are
// normalized to lowercase colon-separated form before matching.
func (s *Store) UpsertDiscoveredNode(ctx context.Context, mac, systemUUID, arch string) (*core.Node, error) {
	nmac, err := normalizeMAC(mac)
	if err != nil {
		return nil, err
	}
	id, err := newID()
	if err != nil {
		return nil, err
	}
	now := nowString()
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO nodes (id, mac, system_uuid, arch, status, last_seen_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(mac) DO UPDATE SET
			last_seen_at = excluded.last_seen_at,
			arch = CASE WHEN nodes.arch = '' THEN excluded.arch ELSE nodes.arch END,
			system_uuid = COALESCE(NULLIF(nodes.system_uuid, ''), excluded.system_uuid)`,
		id, nmac, nullString(systemUUID), arch, string(core.StatusDiscovering), now, now)
	if err != nil {
		return nil, fmt.Errorf("store: upsert discovered node %s: %w", nmac, err)
	}
	return s.GetNodeByMAC(ctx, nmac)
}

// GetNodeByMAC returns the node with the given MAC (normalized on input), or
// sql.ErrNoRows when unknown.
func (s *Store) GetNodeByMAC(ctx context.Context, mac string) (*core.Node, error) {
	nmac, err := normalizeMAC(mac)
	if err != nil {
		return nil, err
	}
	return s.getNode(ctx, `mac = ?`, nmac)
}

// GetNodeByID returns the node with the given id, or sql.ErrNoRows when
// unknown.
func (s *Store) GetNodeByID(ctx context.Context, id string) (*core.Node, error) {
	return s.getNode(ctx, `id = ?`, id)
}

func (s *Store) getNode(ctx context.Context, where string, args ...any) (*core.Node, error) {
	q := `SELECT ` + nodeColumns + ` FROM nodes WHERE ` + where
	row := s.db.QueryRowContext(ctx, q, args...)
	n, err := scanNode(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, err
	}
	return n, nil
}

// ListNodes returns all nodes ordered by created_at (id breaks ties).
func (s *Store) ListNodes(ctx context.Context) ([]core.Node, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+nodeColumns+` FROM nodes ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("store: list nodes: %w", err)
	}
	defer rows.Close()
	nodes := make([]core.Node, 0)
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, *n)
	}
	return nodes, rows.Err()
}

// UpdateNode applies the non-nil fields of patch to the node and returns the
// updated row. A nil patch field leaves the column unchanged; PinnedImageID
// and LastBootedID set to "" clear the reference (SQL NULL). BMC fields set to
// "" clear their stored value. Returns sql.ErrNoRows when the node does not
// exist.
func (s *Store) UpdateNode(ctx context.Context, id string, patch core.NodePatch) (*core.Node, error) {
	var sets []string
	var args []any
	add := func(col string, v any) {
		sets = append(sets, col+" = ?")
		args = append(args, v)
	}
	if patch.Hostname != nil {
		add("hostname", nullString(*patch.Hostname))
	}
	if patch.Status != nil {
		add("status", string(*patch.Status))
	}
	if patch.RebootRequested != nil {
		add("reboot_requested", boolInt(*patch.RebootRequested))
	} else if patch.Status != nil && *patch.Status != core.StatusOnline {
		// Leaving the online state makes an in-band request stale. An explicit
		// RebootRequested patch still takes precedence over this implicit clear.
		add("reboot_requested", 0)
	}
	if patch.Status != nil && *patch.Status != core.StatusOnline {
		// Kubernetes and volatile UEFI unlocker telemetry belong to the online
		// boot. Never carry stale values into PXE, Discovery, offline, or disabled.
		sets = append(sets, "k8s_node = NULL", "k8s_ready = 0", "nv_unlock_status = ''", "nv_unlock_detail = ''")
	}
	if patch.IPAddress != nil {
		add("ip_address", nullString(*patch.IPAddress))
	}
	if patch.BMCIP != nil {
		add("bmc_ip", *patch.BMCIP)
	}
	if patch.BMCUser != nil {
		add("bmc_user", *patch.BMCUser)
	}
	if patch.BMCPassword != nil {
		add("bmc_password", *patch.BMCPassword)
	}
	if patch.PinnedImageID != nil {
		add("pinned_image_id", nullString(*patch.PinnedImageID))
		if patch.PendingPinnedImage == nil {
			// A concrete pin replaces the pending name representation. An
			// explicitly supplied pending value still takes precedence, matching
			// the node PATCH API's patch-precedence contract.
			add("pending_pinned_image", "")
		}
	}
	if patch.PendingPinnedImage != nil {
		add("pending_pinned_image", *patch.PendingPinnedImage)
	}
	if patch.LastBootedID != nil {
		add("last_booted_image_id", nullString(*patch.LastBootedID))
	}
	if patch.UnlockerTxINI != nil {
		add("unlocker_tx_ini", *patch.UnlockerTxINI)
	}
	if len(sets) > 0 {
		q := `UPDATE nodes SET ` + strings.Join(sets, ", ") + ` WHERE id = ?`
		args = append(args, id)
		res, err := s.db.ExecContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("store: update node %s: %w", id, err)
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 {
			return nil, sql.ErrNoRows
		}
	}
	return s.GetNodeByID(ctx, id)
}

// ConsumeNodeReboot atomically clears a pending reboot request. It returns true
// only for the caller that changes reboot_requested from 1 to 0, so concurrent
// heartbeats cannot deliver the same request more than once.
func (s *Store) ConsumeNodeReboot(ctx context.Context, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE nodes SET reboot_requested = 0
		WHERE id = ? AND reboot_requested = 1`, id)
	if err != nil {
		return false, fmt.Errorf("store: consume reboot request for node %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// DeleteNode removes the node record; node_reports and node_tags rows
// cascade (FK ON DELETE CASCADE) so the next PXE boot treats the MAC as
// unknown and re-runs Discovery OS. Cluster membership lives on the node
// row itself (nodes.cluster_*), so it dies with the node and the cluster's
// computed liveness simply drops the member. Returns sql.ErrNoRows when the
// node does not exist.
func (s *Store) DeleteNode(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM nodes WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete node %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// MarkHeartbeat records a POST /api/v1/nodes/{mac}/ready (first callback or
// 30s heartbeat): status → online, ip_address and last_seen_at are updated.
// It creates nothing — an unknown MAC yields sql.ErrNoRows.
func (s *Store) MarkHeartbeat(ctx context.Context, mac, ipAddress string) (*core.Node, error) {
	nmac, err := normalizeMAC(mac)
	if err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE nodes SET status = ?, ip_address = ?, last_seen_at = ?
		WHERE mac = ?`,
		string(core.StatusOnline), nullString(ipAddress), nowString(), nmac)
	if err != nil {
		return nil, fmt.Errorf("store: heartbeat %s: %w", nmac, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, sql.ErrNoRows
	}
	return s.GetNodeByMAC(ctx, nmac)
}

// MarkOfflineBefore transitions online/booting nodes whose last_seen_at is
// strictly older than cutoff to offline (the 90s sweeper) and returns the
// number of nodes affected. Nodes in any other state, and nodes with no
// last_seen_at, are untouched.
func (s *Store) MarkOfflineBefore(ctx context.Context, cutoff time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE nodes SET status = ?, reboot_requested = 0, k8s_node = NULL, k8s_ready = 0,
			nv_unlock_status = '', nv_unlock_detail = ''
		WHERE status IN (?, ?)
		  AND last_seen_at IS NOT NULL
		  AND last_seen_at < ?`,
		string(core.StatusOffline),
		string(core.StatusOnline), string(core.StatusBooting),
		formatTime(cutoff))
	if err != nil {
		return 0, fmt.Errorf("store: mark offline before %s: %w", formatTime(cutoff), err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(n), nil
}

// MarkNvUnlockState records the volatile per-boot nv-uefi-unlocker verdict
// reported by a node's ready heartbeat (migration 009). Empty strings clear
// the stored verdict. An unknown MAC yields sql.ErrNoRows.
func (s *Store) MarkNvUnlockState(ctx context.Context, mac, status, detail string) error {
	nmac, err := normalizeMAC(mac)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE nodes SET nv_unlock_status = ?, nv_unlock_detail = ?
		WHERE mac = ?`,
		status, detail, nmac)
	if err != nil {
		return fmt.Errorf("store: mark nv unlock state %s: %w", nmac, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// scanNode scans one nodes row (see nodeColumns) into a core.Node.
func scanNode(row rowScanner) (*core.Node, error) {
	var (
		n                                        core.Node
		systemUUID, hostname, ipAddress          sql.NullString
		pinned, pendingPin, lastBooted, lastSeen sql.NullString
		clusterID, clusterRole                   sql.NullString
		clusterImageID                           sql.NullString
		k8sNode                                  sql.NullString
		k8sReady, rebootRequested                int64
		clockOffset                              sql.NullInt64
		clockTZ                                  sql.NullString
		rtcUTC                                   sql.NullBool
		status, createdAt                        string
	)
	if err := row.Scan(&n.ID, &n.MAC, &systemUUID, &hostname, &n.Arch, &status, &rebootRequested,
		&ipAddress, &n.BMCIP, &n.BMCUser, &n.BMCPassword, &pinned, &pendingPin, &lastBooted,
		&clusterID, &clusterRole, &clusterImageID, &k8sNode, &k8sReady,
		&clockOffset, &clockTZ, &rtcUTC,
		&n.UnlockerTxINI, &n.NvUnlockStatus, &n.NvUnlockDetail,
		&lastSeen, &createdAt); err != nil {
		return nil, err
	}
	n.Status = core.NodeStatus(status)
	n.RebootRequested = rebootRequested != 0
	n.SystemUUID = systemUUID.String
	n.Hostname = hostname.String
	n.IPAddress = ipAddress.String
	n.PinnedImageID = pinned.String
	n.PendingPinnedImage = pendingPin.String
	n.LastBootedImageID = lastBooted.String
	n.ClusterID = clusterID.String
	n.ClusterRole = core.ClusterRole(clusterRole.String)
	n.ClusterImageID = clusterImageID.String
	n.K8sNode = k8sNode.String
	n.K8sReady = k8sReady != 0
	if clockOffset.Valid {
		off := clockOffset.Int64
		n.ClockOffsetMS = &off
	}
	n.ClockTZ = clockTZ.String
	if rtcUTC.Valid {
		utc := rtcUTC.Bool
		n.RTCUtc = &utc
	}
	if lastSeen.Valid {
		t, err := parseTime(lastSeen.String)
		if err != nil {
			return nil, err
		}
		n.LastSeenAt = &t
	}
	created, err := parseTime(createdAt)
	if err != nil {
		return nil, err
	}
	n.CreatedAt = created
	return &n, nil
}

// --- Hardware reports & tags ---------------------------------------------

// SaveHardwareReport persists a HardwareReport snapshot for the node
// (JSON-marshaled into node_reports.hardware_json). Returns sql.ErrNoRows
// when the node does not exist.
func (s *Store) SaveHardwareReport(ctx context.Context, nodeID string, report core.HardwareReport) error {
	if err := s.requireNode(ctx, nodeID); err != nil {
		return err
	}
	data, err := json.Marshal(report)
	if err != nil {
		return fmt.Errorf("store: marshal hardware report for node %s: %w", nodeID, err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO node_reports (node_id, hardware_json, reported_at) VALUES (?, ?, ?)`,
		nodeID, string(data), nowString())
	if err != nil {
		return fmt.Errorf("store: save hardware report for node %s: %w", nodeID, err)
	}
	return nil
}

// LatestHardwareReport returns the most recent report for the node (newest by
// reported_at, insert order breaks ties), or (nil, nil) when none exists.
func (s *Store) LatestHardwareReport(ctx context.Context, nodeID string) (*core.HardwareReport, error) {
	var hardwareJSON string
	err := s.db.QueryRowContext(ctx, `
		SELECT hardware_json FROM node_reports
		WHERE node_id = ?
		ORDER BY reported_at DESC, id DESC
		LIMIT 1`, nodeID).Scan(&hardwareJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: latest hardware report for node %s: %w", nodeID, err)
	}
	var report core.HardwareReport
	if err := json.Unmarshal([]byte(hardwareJSON), &report); err != nil {
		return nil, fmt.Errorf("store: unmarshal hardware report for node %s: %w", nodeID, err)
	}
	return &report, nil
}

// ReplaceAutoTags swaps the auto-sourced tags of a node to exactly tags,
// preserving manual tags. Empty and duplicate tag strings are skipped.
func (s *Store) ReplaceAutoTags(ctx context.Context, nodeID string, tags []string) error {
	return s.replaceNodeTags(ctx, nodeID, core.TagAuto, tags)
}

// SetManualTags swaps the manual-sourced tags of a node to exactly tags,
// preserving auto tags. Empty and duplicate tag strings are skipped.
func (s *Store) SetManualTags(ctx context.Context, nodeID string, tags []string) error {
	return s.replaceNodeTags(ctx, nodeID, core.TagManual, tags)
}

func (s *Store) replaceNodeTags(ctx context.Context, nodeID string, source core.TagSource, tags []string) error {
	if err := s.requireNode(ctx, nodeID); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: replace %s tags for node %s: %w", source, nodeID, err)
	}
	defer tx.Rollback() // no-op after Commit
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM node_tags WHERE node_id = ? AND source = ?`, nodeID, string(source)); err != nil {
		return fmt.Errorf("store: replace %s tags for node %s: %w", source, nodeID, err)
	}
	seen := make(map[string]bool, len(tags))
	for _, tag := range tags {
		if tag == "" || seen[tag] {
			continue
		}
		seen[tag] = true
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO node_tags (node_id, tag, source) VALUES (?, ?, ?)`,
			nodeID, tag, string(source)); err != nil {
			return fmt.Errorf("store: replace %s tags for node %s: %w", source, nodeID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: replace %s tags for node %s: %w", source, nodeID, err)
	}
	return nil
}

// ListNodeTags returns all tags (auto + manual) for the node ordered by tag.
func (s *Store) ListNodeTags(ctx context.Context, nodeID string) ([]core.NodeTag, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT tag, source FROM node_tags WHERE node_id = ? ORDER BY tag`, nodeID)
	if err != nil {
		return nil, fmt.Errorf("store: list node tags for %s: %w", nodeID, err)
	}
	defer rows.Close()
	tags := make([]core.NodeTag, 0)
	for rows.Next() {
		var tag, source string
		if err := rows.Scan(&tag, &source); err != nil {
			return nil, err
		}
		tags = append(tags, core.NodeTag{NodeID: nodeID, Tag: tag, Source: core.TagSource(source)})
	}
	return tags, rows.Err()
}

// ListAllNodeTags returns every node_tags row (auto + manual) ordered by
// node_id, tag. It backs the batched node list rendering: one query instead
// of one per node; callers group rows by NodeTag.NodeID. Per-node ordering
// matches ListNodeTags (by tag).
func (s *Store) ListAllNodeTags(ctx context.Context) ([]core.NodeTag, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT node_id, tag, source FROM node_tags ORDER BY node_id, tag`)
	if err != nil {
		return nil, fmt.Errorf("store: list all node tags: %w", err)
	}
	defer rows.Close()
	tags := make([]core.NodeTag, 0)
	for rows.Next() {
		var nodeID, tag, source string
		if err := rows.Scan(&nodeID, &tag, &source); err != nil {
			return nil, err
		}
		tags = append(tags, core.NodeTag{NodeID: nodeID, Tag: tag, Source: core.TagSource(source)})
	}
	return tags, rows.Err()
}

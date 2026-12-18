package store

// Cluster add-on persistence (migration 004, docs/PLANS/kubernetes-gpu-operators.md
// Slice B). Config is operator-managed via UpsertClusterAddon; status is
// server/agent-managed via UpdateClusterAddonStatus (D1: Helm reconciliation
// state lives inside Kubernetes, so it is persisted here rather than derived
// from heartbeats).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/svyourmom/fastfarm/internal/core"
)

// maxAddonValuesBytes bounds the Helm values override (D6): big enough for
// realistic operator tuning, small enough that the manifest bundle rendered
// by the CP agent stays sane.
const maxAddonValuesBytes = 32 * 1024

const addonColumns = `cluster_id, addon_id, enabled, driver_mode, chart_version,
	values_yaml, status, status_message, gpu_capacity, updated_at`

func scanClusterAddon(row interface{ Scan(...any) error }) (core.ClusterAddon, error) {
	var (
		a         core.ClusterAddon
		enabled   int64
		status    string
		updatedAt string
	)
	if err := row.Scan(&a.ClusterID, &a.AddonID, &enabled, &a.DriverMode,
		&a.ChartVersion, &a.ValuesYAML, &status, &a.StatusMessage,
		&a.GPUCapacity, &updatedAt); err != nil {
		return core.ClusterAddon{}, err
	}
	a.Enabled = enabled != 0
	a.Status = core.AddonStatus(status)
	t, err := parseTime(updatedAt)
	if err != nil {
		return core.ClusterAddon{}, err
	}
	a.UpdatedAt = t
	return a, nil
}

// ListClusterAddons returns the cluster's persisted add-on rows ordered by
// addon_id. Addons without a row yet are absent — the API synthesizes
// catalog defaults for them. Returns sql.ErrNoRows when the cluster is
// unknown.
func (s *Store) ListClusterAddons(ctx context.Context, clusterID string) ([]core.ClusterAddon, error) {
	if err := s.requireCluster(ctx, clusterID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+addonColumns+` FROM cluster_addons
		WHERE cluster_id = ? ORDER BY addon_id`, clusterID)
	if err != nil {
		return nil, fmt.Errorf("store: list addons for cluster %s: %w", clusterID, err)
	}
	defer rows.Close()
	out := []core.ClusterAddon{}
	for rows.Next() {
		a, err := scanClusterAddon(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list addons for cluster %s: %w", clusterID, err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AllClusterAddons returns every persisted add-on row across all clusters in
// one pass (batching the cluster list view). Clusters without add-on rows may
// be absent from the map.
func (s *Store) AllClusterAddons(ctx context.Context) (map[string][]core.ClusterAddon, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+addonColumns+` FROM cluster_addons ORDER BY cluster_id, addon_id`)
	if err != nil {
		return nil, fmt.Errorf("store: list all addons: %w", err)
	}
	defer rows.Close()
	out := map[string][]core.ClusterAddon{}
	for rows.Next() {
		a, err := scanClusterAddon(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list all addons: %w", err)
		}
		out[a.ClusterID] = append(out[a.ClusterID], a)
	}
	return out, rows.Err()
}

// UpsertClusterAddon inserts or updates the cluster's config for the given
// addon and returns the stored row. Nil patch fields leave the stored config
// unchanged (defaults apply on a first write: the add-on's
// core.DefaultDriverMode). Any write that changes the config re-arms status:
// pending when the addon ends up enabled (the CP agent re-reports within one
// sync interval), disabled otherwise — clearing status message and GPU
// capacity so stale telemetry never survives a config change. An identical
// re-write is a no-op that preserves status. Returns sql.ErrNoRows when the
// cluster is unknown, and an error when the addon ID, driver mode, or values
// YAML is invalid.
func (s *Store) UpsertClusterAddon(ctx context.Context, clusterID string, addonID core.ClusterAddonID, patch core.ClusterAddonPatch) (*core.ClusterAddon, error) {
	if !addonID.Valid() {
		return nil, fmt.Errorf("store: upsert addon for cluster %s: unknown addon ID %q", clusterID, addonID)
	}
	if err := s.requireCluster(ctx, clusterID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, fmt.Errorf("store: upsert addon for cluster %s: %w", clusterID, err)
	}

	// Merge the patch onto the stored row (or the catalog defaults on a
	// first write).
	var existing *core.ClusterAddon
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+addonColumns+` FROM cluster_addons
		WHERE cluster_id = ? AND addon_id = ?`, clusterID, string(addonID))
	if err != nil {
		return nil, fmt.Errorf("store: upsert addon for cluster %s: %w", clusterID, err)
	}
	hasRow := rows.Next()
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: upsert addon for cluster %s: %w", clusterID, err)
	}
	if hasRow {
		a, err := scanClusterAddon(rows)
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("store: upsert addon for cluster %s: %w", clusterID, err)
		}
		existing = &a
	} else {
		rows.Close()
	}

	merged := core.ClusterAddon{ClusterID: clusterID, AddonID: addonID}
	if existing != nil {
		merged.Enabled = existing.Enabled
		merged.DriverMode = existing.DriverMode
		merged.ChartVersion = existing.ChartVersion
		merged.ValuesYAML = existing.ValuesYAML
	} else {
		merged.DriverMode = core.DefaultDriverMode(addonID)
	}
	if patch.Enabled != nil {
		merged.Enabled = *patch.Enabled
	}
	if patch.DriverMode != nil {
		merged.DriverMode = *patch.DriverMode
	}
	if patch.ChartVersion != nil {
		merged.ChartVersion = *patch.ChartVersion
	}
	if patch.ValuesYAML != nil {
		if strings.TrimSpace(*patch.ValuesYAML) == "" {
			merged.ValuesYAML = ""
		} else {
			merged.ValuesYAML = *patch.ValuesYAML
		}
	}

	// Validate the merged config (D3/D6). The API layer pre-checks for clean
	// 400s; the store re-validates so every writer is covered (the
	// maxKubeconfigBytes precedent).
	if !merged.DriverMode.ValidFor(addonID) {
		return nil, fmt.Errorf("store: upsert addon %s for cluster %s: driver mode %q is not valid for this addon",
			addonID, clusterID, merged.DriverMode)
	}
	if len(merged.ValuesYAML) > maxAddonValuesBytes {
		return nil, fmt.Errorf("store: upsert addon %s for cluster %s: values_yaml exceeds %d bytes",
			addonID, clusterID, maxAddonValuesBytes)
	}
	if merged.ValuesYAML != "" {
		var doc map[string]any
		if err := yaml.Unmarshal([]byte(merged.ValuesYAML), &doc); err != nil {
			return nil, fmt.Errorf("store: upsert addon %s for cluster %s: values_yaml is not a YAML mapping: %w",
				addonID, clusterID, err)
		}
		if doc == nil {
			return nil, fmt.Errorf("store: upsert addon %s for cluster %s: values_yaml is empty or not a mapping",
				addonID, clusterID)
		}
	}

	now := nowString()
	if existing != nil && existing.Enabled == merged.Enabled &&
		existing.DriverMode == merged.DriverMode &&
		existing.ChartVersion == merged.ChartVersion &&
		existing.ValuesYAML == merged.ValuesYAML {
		// Identical config: no write, status preserved (idempotent PUTs).
		a := *existing
		return &a, nil
	}

	// A real config change re-arms the status (D1): pending when enabled,
	// disabled otherwise; clear stale telemetry.
	status := core.AddonDisabled
	if merged.Enabled {
		status = core.AddonPending
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO cluster_addons (`+addonColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (cluster_id, addon_id) DO UPDATE SET
			enabled = excluded.enabled,
			driver_mode = excluded.driver_mode,
			chart_version = excluded.chart_version,
			values_yaml = excluded.values_yaml,
			status = excluded.status,
			status_message = '',
			gpu_capacity = 0,
			updated_at = excluded.updated_at`,
		clusterID, string(addonID), boolInt(merged.Enabled), string(merged.DriverMode),
		merged.ChartVersion, merged.ValuesYAML, string(status), "", 0, now)
	if err != nil {
		return nil, fmt.Errorf("store: upsert addon %s for cluster %s: %w", addonID, clusterID, err)
	}

	// Re-read so the returned row reflects exactly what is stored
	// (updated_at normalization included).
	row := s.db.QueryRowContext(ctx, `
		SELECT `+addonColumns+` FROM cluster_addons
		WHERE cluster_id = ? AND addon_id = ?`, clusterID, string(addonID))
	a, err := scanClusterAddon(row)
	if err != nil {
		return nil, fmt.Errorf("store: upsert addon %s for cluster %s: re-read: %w", addonID, clusterID, err)
	}
	return &a, nil
}

// UpdateClusterAddonStatus records the observed state reported by the
// cluster's control-plane agent (D1). Only enabled addons have rows that
// accept updates; reports for disabled or unknown addons (or clusters) yield
// sql.ErrNoRows so stale CP telemetry can never resurrect a disabled addon.
// Negative GPU capacities are clamped to zero.
func (s *Store) UpdateClusterAddonStatus(ctx context.Context, clusterID string, report core.ClusterAddonStatusReport) error {
	if !report.AddonID.Valid() {
		return fmt.Errorf("store: update addon status for cluster %s: unknown addon ID %q", clusterID, report.AddonID)
	}
	if !report.Status.Valid() {
		return fmt.Errorf("store: update addon status for cluster %s addon %s: invalid status %q",
			clusterID, report.AddonID, report.Status)
	}
	capacity := report.GPUCapacity
	if capacity < 0 {
		capacity = 0
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE cluster_addons SET
			status = ?, status_message = ?, gpu_capacity = ?, updated_at = ?
		WHERE cluster_id = ? AND addon_id = ? AND enabled = 1`,
		string(report.Status), report.StatusMessage, capacity, nowString(),
		clusterID, string(report.AddonID))
	if err != nil {
		return fmt.Errorf("store: update addon status for cluster %s addon %s: %w",
			clusterID, report.AddonID, err)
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

// AllClusterGPUCounts counts, for every cluster, the members tagged
// #nvidia / #amd (D4 recommendation banner and list-card GPU badges) — one
// query for the whole list view. Clusters without GPU-tagged members may be
// absent from the map (absent means zero).
func (s *Store) AllClusterGPUCounts(ctx context.Context) (map[string]core.ClusterGPUCounts, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT n.cluster_id, t.tag, COUNT(*)
		FROM node_tags t
		JOIN nodes n ON n.id = t.node_id
		WHERE n.cluster_id IS NOT NULL AND t.tag IN (?, ?)
		GROUP BY n.cluster_id, t.tag`,
		core.TagNVIDIA, core.TagAMD)
	if err != nil {
		return nil, fmt.Errorf("store: cluster gpu counts: %w", err)
	}
	defer rows.Close()
	out := map[string]core.ClusterGPUCounts{}
	for rows.Next() {
		var clusterID, tag string
		var n int
		if err := rows.Scan(&clusterID, &tag, &n); err != nil {
			return nil, fmt.Errorf("store: cluster gpu counts: %w", err)
		}
		counts := out[clusterID]
		switch tag {
		case core.TagNVIDIA:
			counts.Nvidia = n
		case core.TagAMD:
			counts.AMD = n
		}
		out[clusterID] = counts
	}
	return out, rows.Err()
}

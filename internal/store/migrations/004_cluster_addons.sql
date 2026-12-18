-- 004_cluster_addons.sql — Kubernetes GPU operators Slice B (contract freeze).
--
-- Source of truth: docs/PLANS/kubernetes-gpu-operators.md (Rev 1), Track 0.
-- This file is Track 0-owned; Tracks A–E extend only Go code.
--
-- Design decisions honored here:
--   * D2: a typed, curated two-operator catalog (nvidia-gpu-operator,
--     amd-gpu-operator) — no generic Helm marketplace. Rows are created on
--     first config write (no seeding migration): the API synthesizes catalog
--     entries with defaults for addons that have no row yet.
--   * D3: driver_mode is validated against the addon in Go
--     (core.AddonDriverMode.ValidFor), matching 002's comment-style enum
--     convention.
--   * D5: nodes.cluster_image_id records the image a membership boots when
--     it differs from clusters.image_id (e.g. an Alpine CPU control plane
--     managing Ubuntu GPU workers); unassign rolls the pin back when it
--     matches either column.
--   * D6: values_yaml is bounded ≤ 32 KB and validated as YAML in Go before
--     saving (same enforcement point as the kubeconfig blob limit).
--   * D6: status is persisted from CP telemetry (unlike node heartbeat
--     liveness) because Helm chart reconciliation state lives inside
--     Kubernetes, not in SQLite.

CREATE TABLE IF NOT EXISTS cluster_addons (
    cluster_id TEXT NOT NULL REFERENCES clusters(id) ON DELETE CASCADE,
    addon_id TEXT NOT NULL, -- nvidia-gpu-operator | amd-gpu-operator (validated in Go)
    enabled BOOLEAN NOT NULL DEFAULT 0,
    driver_mode TEXT NOT NULL DEFAULT '', -- per-addon modes validated in Go (D3)
    chart_version TEXT NOT NULL DEFAULT '', -- "" = renderer's pinned catalog default
    values_yaml TEXT NOT NULL DEFAULT '', -- optional Helm values override (≤ 32 KB, D6)
    status TEXT NOT NULL DEFAULT 'disabled', -- disabled | pending | installing | ready | degraded
    status_message TEXT NOT NULL DEFAULT '', -- agent-reported detail (e.g. degraded reasons)
    gpu_capacity INTEGER NOT NULL DEFAULT 0, -- allocatable GPUs reported by the CP agent
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (cluster_id, addon_id)
);

-- Per-node image override (D5). NULL falls back to the cluster image; the
-- FK keeps dangling references from surviving image deletions.
ALTER TABLE nodes ADD COLUMN cluster_image_id TEXT REFERENCES images(id) ON DELETE SET NULL;

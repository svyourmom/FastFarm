-- 002_clusters.sql — Kubernetes clustering Slice A (contract freeze).
--
-- Source of truth: docs/PLANS/kubernetes-clustering.md (Rev 1), Track 0.
-- This file is Track 0-owned; Tracks A–E extend only Go code.
--
-- Design decisions honored here:
--   * D3: the join token is stored PLAINTEXT for the MVP (same trust model as
--     the ssh_pubkey setting; the plan's "token_hash" sketch is superseded by
--     D3 + the risk table). The full token is only served to assigned nodes'
--     MACs via ClusterAssignmentDTO; the UI sees TokenPrefix only.
--   * D4: single-control-plane MVP — enforced in the store layer
--     (ErrControlPlaneExists), not by a CHECK constraint.
--   * D5: node→image binding reuses nodes.pinned_image_id (001); no new
--     binding column.
--   * D6: cluster status is computed on read from node liveness — never a
--     column.
--   * D7: the CP agent uploads its kubeconfig as a BLOB (≤ 256 KB enforced in
--     Go); the UI downloads it via the API.

CREATE TABLE IF NOT EXISTS clusters (
    id TEXT PRIMARY KEY,
    name TEXT UNIQUE NOT NULL,
    image_id TEXT REFERENCES images(id) ON DELETE SET NULL,
    token TEXT NOT NULL, -- k3s join secret: 32 random bytes, hex (D3, plaintext for MVP)
    kubeconfig BLOB, -- uploaded by the CP agent (D7); bounded ≤ 256 KB in Go
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- Additive nullable membership columns (D4). NULL cluster_id = unassigned.
-- cluster_role mirrors core.ClusterRole ('control-plane' | 'worker'); the
-- store validates it, matching 001's comment-style enum convention.
ALTER TABLE nodes ADD COLUMN cluster_id TEXT REFERENCES clusters(id) ON DELETE SET NULL;
ALTER TABLE nodes ADD COLUMN cluster_role TEXT; -- control-plane | worker (NULL when unassigned)

-- K8s state reported by cluster nodes' ready heartbeats
-- (ReadyRequest.k8s_node/.k8s_ready; P1 heartbeat-contract defect row).
-- Empty/false on non-k8s images and pre-clustering agents.
ALTER TABLE nodes ADD COLUMN k8s_node TEXT;
ALTER TABLE nodes ADD COLUMN k8s_ready BOOLEAN NOT NULL DEFAULT 0;

CREATE INDEX IF NOT EXISTS idx_nodes_cluster ON nodes(cluster_id);
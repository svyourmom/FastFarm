-- 001_init.sql — FastFarm initial schema (Wave 0 contract freeze).
--
-- Sources of truth:
--   * docs/DESIGN_SPEC.md §6 (Data Model)
--   * docs/WORK_PLAN.md §3 (contract additions: settings, git_repos tables)
--
-- Runtime pragmas (applied by internal/store on open, not here):
--   PRAGMA journal_mode = WAL;
--   PRAGMA foreign_keys = ON;
--   PRAGMA busy_timeout = <ms>;
--
-- The migration runner in internal/store (Wave 1, Track 1B) applies this file
-- verbatim inside a transaction and records it in a schema_migrations table.

CREATE TABLE IF NOT EXISTS nodes (
    id TEXT PRIMARY KEY,
    mac TEXT UNIQUE NOT NULL,
    system_uuid TEXT,
    hostname TEXT,
    arch TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'discovering', -- discovering | booting | online | offline | disabled (warning reserved for v2)
    ip_address TEXT,
    pinned_image_id TEXT REFERENCES images(id) ON DELETE SET NULL,
    last_booted_image_id TEXT REFERENCES images(id) ON DELETE SET NULL,
    last_seen_at DATETIME,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_nodes_status ON nodes(status);
CREATE INDEX IF NOT EXISTS idx_nodes_last_seen ON nodes(last_seen_at);

CREATE TABLE IF NOT EXISTS node_reports (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    hardware_json TEXT NOT NULL,
    custom_metrics_json TEXT, -- Reserved for v2 custom metrics
    reported_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_node_reports_node ON node_reports(node_id, reported_at DESC);

CREATE TABLE IF NOT EXISTS node_tags (
    node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    tag TEXT NOT NULL,
    source TEXT NOT NULL DEFAULT 'auto', -- auto | manual
    PRIMARY KEY (node_id, tag)
);

CREATE TABLE IF NOT EXISTS images (
    id TEXT PRIMARY KEY,
    name TEXT UNIQUE NOT NULL,
    arch TEXT NOT NULL DEFAULT 'x86_64',
    oci_ref TEXT,
    containerfile_path TEXT,
    oci_digest TEXT,
    build_status TEXT NOT NULL DEFAULT 'pending', -- pending | building | ready | failed
    build_log TEXT,
    kernel_path TEXT,
    initrd_path TEXT,
    rootfs_path TEXT,
    kernel_args TEXT,
    priority INTEGER NOT NULL DEFAULT 0,
    is_default BOOLEAN NOT NULL DEFAULT 0,
    is_diagnostics BOOLEAN NOT NULL DEFAULT 0, -- Reserved for v2 warning mode
    enabled BOOLEAN NOT NULL DEFAULT 1,
    source TEXT NOT NULL DEFAULT 'ui', -- ui | git | builtin
    git_repo_url TEXT,
    git_path TEXT,
    git_commit TEXT,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS image_tags (
    image_id TEXT NOT NULL REFERENCES images(id) ON DELETE CASCADE,
    tag TEXT NOT NULL,
    required BOOLEAN NOT NULL DEFAULT 0,
    PRIMARY KEY (image_id, tag)
);

-- docs/WORK_PLAN.md §3 item 1: runtime key/value settings (e.g. ssh_pubkey
-- pasted in the Web UI, falling back to FF_SSH_PUBKEY).
CREATE TABLE IF NOT EXISTS settings (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

-- docs/WORK_PLAN.md §3 item 2: persisted Git image-definition repositories
-- backing GET/POST /api/v1/git/repos and POST /api/v1/git/sync.
CREATE TABLE IF NOT EXISTS git_repos (
    id TEXT PRIMARY KEY,
    url TEXT UNIQUE NOT NULL,
    branch TEXT NOT NULL DEFAULT 'main',
    poll_interval_sec INTEGER NOT NULL DEFAULT 300,
    last_commit TEXT,
    last_synced_at DATETIME,
    last_error TEXT,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

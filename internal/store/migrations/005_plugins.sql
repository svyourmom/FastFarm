-- 005_plugins.sql — Companion plugin registry + authoritative node BMC fields
-- (docs/PLUGINS.md, docs/PLANS/plugins.md Track 0).

CREATE TABLE IF NOT EXISTS plugins (
    name TEXT PRIMARY KEY,
    version TEXT NOT NULL,
    callback_url TEXT NOT NULL,
    needs_bmc_creds BOOLEAN NOT NULL DEFAULT 0,
    capabilities_json TEXT NOT NULL DEFAULT '[]',
    hooks_json TEXT NOT NULL DEFAULT '[]',
    last_seen_at DATETIME NOT NULL,
    created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
    updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);

ALTER TABLE nodes ADD COLUMN bmc_ip TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN bmc_user TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN bmc_password TEXT NOT NULL DEFAULT '';

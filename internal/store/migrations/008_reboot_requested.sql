-- 008_reboot_requested.sql — One-shot in-band heartbeat reboot request flag
-- (docs/PLANS/in-band-reboot-and-ready-sync.md Track 0).

ALTER TABLE nodes ADD COLUMN reboot_requested BOOLEAN NOT NULL DEFAULT 0;

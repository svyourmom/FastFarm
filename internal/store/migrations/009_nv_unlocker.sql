-- 009_nv_unlocker.sql — Per-node optional nv-uefi-unlocker tx.ini overrides
-- and per-boot live unlock verdict telemetry (docs/PLANS/nv-uefi-unlocker.md).
-- Global unlocker config lives in the existing key/value settings table.

ALTER TABLE nodes ADD COLUMN unlocker_tx_ini TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN nv_unlock_status TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN nv_unlock_detail TEXT NOT NULL DEFAULT '';

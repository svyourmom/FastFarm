-- 003_time.sql — Time Management & cluster clock sync (contract freeze).
--
-- Source of truth: docs/DESIGN_SPEC.md §9.8. Additive nullable columns only
-- (002 convention): every node keeps its pre-time-management behavior until
-- its first Discovery checkin / ready heartbeat carries clock telemetry.
--
-- Non-destructive by default: FastFarm never writes a node's hardware clock
-- or timezone; the columns below are pure telemetry captured from the agent
-- reports (ReadyRequest / HardwareReport clock fields), and the opt-in RTC
-- sync switch lives in the settings table (time_rtc_sync), not here.

-- Server-computed skew: node clock minus FastFarm's UTC reference clock, in
-- milliseconds, from the most recent report carrying node_time_ms. NULL =
-- the node has never reported a timestamp (pre-time-management agent, or an
-- agent whose clock was unreadable).
ALTER TABLE nodes ADD COLUMN clock_offset_ms INTEGER;

-- IANA timezone the node's OS reports (e.g. "UTC", "Europe/Berlin"). NULL =
-- unknown. Compared against the time_default_tz setting for the timezone
-- discrepancy detection on the Time page.
ALTER TABLE nodes ADD COLUMN clock_tz TEXT;

-- Whether the node's hardware RTC is kept in UTC (1) or local time (0);
-- NULL = the agent could not determine it (e.g. BusyBox Discovery OS).
-- rtc_utc = 0 while the OS runs UTC is the classic clock-jumps-on-reboot
-- mismatch the Time page flags.
ALTER TABLE nodes ADD COLUMN rtc_utc BOOLEAN;

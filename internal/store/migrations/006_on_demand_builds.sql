-- 006_on_demand_builds.sql — Track the git commit that produced the current
-- built artifacts so lazy Git sync never auto-rebuilds already-ready images
-- (docs/PLANS/on-demand-builds.md Track 0).

ALTER TABLE images ADD COLUMN built_commit TEXT;

-- Backfill existing ready Git-sourced images so upgrading servers do not
-- display spurious "update available" badges.
UPDATE images
SET built_commit = git_commit
WHERE build_status = 'ready'
  AND git_commit IS NOT NULL
  AND git_commit <> '';

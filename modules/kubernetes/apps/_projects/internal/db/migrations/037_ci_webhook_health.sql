-- Webhook-health detection and main-CI freshness (INFRA-137).
--
-- github_webhook_scans keeps the last hook-health observation the runner
-- reported (the repository hook's event list is decoded by the runner, never
-- its config/secret) plus the one-note-per-episode marker:
--   hook_missing_events: required GitHub webhook events push/check_run/
--     check_suite that were absent on the last scan (empty when healthy or
--     not observed yet). The server recomputes it from the observed names,
--     so only those whitelisted names are stored.
--   hook_health_notified: true once the unhealthy project note has been
--     posted, reset when the hook is seen healthy again so a later outage
--     posts once more instead of every 5-minute scan.
--
-- ci_status.webhook_missing_events mirrors that observation on the base
-- branch row so the reducer preserves the hook-health text in
-- unknown_reason across push/check events and reconciler ticks (an empty
-- list means the reducer's normal no-push reason or clear applies). The
-- migration does not backfill any ci_status state from the event log
-- (operator decision 2026-12-18): state still starts unknown until the first
-- main push after deploy.
--
-- 037: 036 is the newest migration on main when this was written; 014-019
-- and 025 stay reserved by INFRA-37.

ALTER TABLE github_webhook_scans
  ADD COLUMN IF NOT EXISTS hook_missing_events TEXT[] NOT NULL DEFAULT '{}',
  ADD COLUMN IF NOT EXISTS hook_health_notified BOOLEAN NOT NULL DEFAULT false;

ALTER TABLE ci_status
  ADD COLUMN IF NOT EXISTS webhook_missing_events TEXT[] NOT NULL DEFAULT '{}';

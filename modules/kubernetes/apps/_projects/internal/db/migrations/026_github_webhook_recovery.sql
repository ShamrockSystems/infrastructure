-- Failed GitHub webhook delivery recovery (INFRA-93-A): the herdr runner
-- discovers webhook deliveries GitHub saw fail while Projects was unreachable
-- and asks the server which ones to redeliver. The server has no GitHub
-- credential and never reads the webhook secret; it owns the retry policy,
-- backoff, attempt caps and the redelivery marker that the webhook handler
-- will use to mark redelivered events data.reconciled=true (INFRA-93-B).
--
-- github_webhook_scans caches the discovered repository hook id and URL per
-- project and the watermark of the last complete successful scan. watermark
-- is the scan's cutoff (never regressed); the runner is sent
-- watermark - overlap as not_before, or a 24h lookback on the first scan, so
-- a delivery near the scan boundary is not missed.
--
-- github_webhook_deliveries is keyed by (project_id, guid), where guid is
-- GitHub's delivery GUID (equal to X-GitHub-Delivery and constant across
-- redelivery attempts). first_seen_at is the delivery's delivered_at time,
-- used to find the oldest unresolved failure for not_before and for the
-- 30-day retention expiry; last_seen_at is the last scan that observed it.
-- attempts counts scheduled redelivery attempts (returning an action
-- increments it atomically with redelivery_requested_at, last_attempt_at and
-- next_attempt_at). Rate-limit outcomes refund the attempt and defer
-- next_attempt_at. Terminal rows have recovered_at or abandoned_at set and
-- never return actions; they are pruned once older than 30 days (GitHub's
-- webhook delivery retention) by store.PruneWebhookDeliveries / scan
-- processing.
--
-- 026: 020-025 are reserved by INFRA-37 (023-025 land later), so this is the
-- next free number after 022.

CREATE TABLE IF NOT EXISTS github_webhook_scans (
  project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
  hook_id BIGINT NOT NULL DEFAULT 0,
  hook_url TEXT NOT NULL DEFAULT '',
  watermark TIMESTAMPTZ,
  last_scan_at TIMESTAMPTZ,
  last_scan_error TEXT NOT NULL DEFAULT '',
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS github_webhook_deliveries (
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  guid TEXT NOT NULL CHECK (guid <> ''),
  delivery_id BIGINT NOT NULL DEFAULT 0,
  event TEXT NOT NULL DEFAULT '',
  action TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT '',
  status_code INT NOT NULL DEFAULT 0,
  first_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  attempts INT NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  next_attempt_at TIMESTAMPTZ,
  redelivery_requested_at TIMESTAMPTZ,
  last_attempt_at TIMESTAMPTZ,
  last_attempt_http INT NOT NULL DEFAULT 0,
  last_attempt_error TEXT NOT NULL DEFAULT '',
  recovered_at TIMESTAMPTZ,
  abandoned_at TIMESTAMPTZ,
  abandon_reason TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (project_id, guid)
);

-- Due rows per project, oldest failed first (by first_seen_at), for the
-- action cap and atomic attempt reservation.
CREATE INDEX IF NOT EXISTS idx_github_webhook_deliveries_due
  ON github_webhook_deliveries (project_id, next_attempt_at, first_seen_at)
  WHERE recovered_at IS NULL AND abandoned_at IS NULL;

-- Supports pruning recovered/abandoned rows after GitHub's 30-day delivery
-- retention.
CREATE INDEX IF NOT EXISTS idx_github_webhook_deliveries_terminal
  ON github_webhook_deliveries (COALESCE(recovered_at, abandoned_at))
  WHERE recovered_at IS NOT NULL OR abandoned_at IS NOT NULL;

-- Run lifecycle: an explicit report-back contract (finish_run), the runner's
-- heartbeat, and the watchdog's bookkeeping. 'abandoned' is a run whose agent
-- stopped without reporting and that the runner closed on its behalf.
ALTER TABLE agent_runs DROP CONSTRAINT IF EXISTS agent_runs_status_check;
ALTER TABLE agent_runs ADD CONSTRAINT agent_runs_status_check
  CHECK (status IN ('queued', 'booting', 'working', 'idle', 'blocked', 'finished', 'lost', 'failed', 'abandoned'));

ALTER TABLE agent_runs
  ADD COLUMN IF NOT EXISTS outcome TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS outcome_summary TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS reported_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS runner_seen_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS last_mcp_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS nudge_count INT NOT NULL DEFAULT 0;

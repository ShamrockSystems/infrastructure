-- Run activity snapshots (INFRA-23): the runner's view of what a run's agent
-- is doing now, as JSON (model.RunActivity, v1), plus when the server last
-- stored one. Lists read a small projection from the snapshot; recent[]
-- lives inside the snapshot, so there is no events table in v1.
ALTER TABLE agent_runs
  ADD COLUMN IF NOT EXISTS activity JSONB,
  ADD COLUMN IF NOT EXISTS activity_at TIMESTAMPTZ;

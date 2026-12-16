-- Runs dispatched by another run (an orchestrator pass) point at it, so a
-- pass's dispatches can be counted and capped, and traced.
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS parent_run_id TEXT REFERENCES agent_runs(id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS idx_agent_runs_parent ON agent_runs (parent_run_id) WHERE parent_run_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_agent_runs_ticket ON agent_runs (ticket_id, created_at) WHERE ticket_id IS NOT NULL;

-- Quota probes from the herdr runner (internal/usage), one row per
-- provider, read by model selection (internal/catalog).
CREATE TABLE IF NOT EXISTS provider_usage (
  provider TEXT PRIMARY KEY,
  report JSONB NOT NULL,
  fetched_at TIMESTAMPTZ NOT NULL
);

-- Why a run got its model (the selection's note).
ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS model_note TEXT NOT NULL DEFAULT '';

-- An empty orchestrator_backend now means the catalog's orchestrator
-- (policy.orchestrator). Every project so far carried the old default,
-- qwen:high, by default rather than by choice.
ALTER TABLE projects ALTER COLUMN orchestrator_backend SET DEFAULT '';
UPDATE projects SET orchestrator_backend = '' WHERE orchestrator_backend = 'qwen:high';

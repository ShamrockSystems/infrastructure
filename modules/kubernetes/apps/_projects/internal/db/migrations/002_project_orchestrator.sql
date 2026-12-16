ALTER TABLE projects
  ADD COLUMN IF NOT EXISTS orchestrator_backend TEXT NOT NULL DEFAULT 'qwen:high',
  ADD COLUMN IF NOT EXISTS orchestrator_prompt TEXT NOT NULL DEFAULT '';

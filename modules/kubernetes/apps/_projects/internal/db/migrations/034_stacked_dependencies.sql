-- Opt-in stacked dependency metadata on ticket_dependencies and run base
-- snapshots on agent_runs (INFRA-148, sub-ticket 1 of INFRA-143).
--
-- Hard depends_on edges stay blocking by default (stacked = false). Only an
-- explicit opt-in via store.SetDependencyStacked marks a dependency stacked,
-- gated behind PROJECTS_STACKED_DISPATCH (default off).
--
-- Linearity is enforced in Postgres via partial unique indexes: at most one
-- outgoing stacked edge per ticket_id and at most one incoming stacked edge
-- per blocker_id (no forks, no fan-in). Non-stacked hard depends_on edges
-- are unaffected by these indexes and continue to block normally.
--
-- agent_runs.{base_branch,stack_blocker_key,stack_blocker_pr_url} snapshot
-- the exact base branch and blocker PR a stacked run was dispatched against.
-- Empty base_branch falls back to projects.base_branch via COALESCE in
-- runColumns, preserving existing behavior for every non-stacked run.
--
-- 034: 014-019 and 025 are reserved by INFRA-37; 020-033 are taken (026 has
-- two files by design); no open PR adds a migration (checked 2026-12-18
-- against origin/main eab9be4 and open PR #250).

ALTER TABLE ticket_dependencies
  ADD COLUMN IF NOT EXISTS stacked BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS stack_base_pr_url TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS stack_base_ref TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS stack_link_status TEXT NOT NULL DEFAULT ''
    CHECK (stack_link_status IN ('', 'pending', 'linked', 'failed')),
  ADD COLUMN IF NOT EXISTS stack_link_error TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS stack_link_attempts INT NOT NULL DEFAULT 0
    CHECK (stack_link_attempts >= 0),
  ADD COLUMN IF NOT EXISTS stack_created_by TEXT REFERENCES principals(id) ON DELETE SET NULL,
  ADD COLUMN IF NOT EXISTS stack_created_at TIMESTAMPTZ;

CREATE UNIQUE INDEX IF NOT EXISTS idx_ticket_dependencies_stacked_ticket
  ON ticket_dependencies (ticket_id) WHERE stacked;

CREATE UNIQUE INDEX IF NOT EXISTS idx_ticket_dependencies_stacked_blocker
  ON ticket_dependencies (blocker_id) WHERE stacked;

ALTER TABLE agent_runs
  ADD COLUMN IF NOT EXISTS base_branch TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS stack_blocker_key TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS stack_blocker_pr_url TEXT NOT NULL DEFAULT '';

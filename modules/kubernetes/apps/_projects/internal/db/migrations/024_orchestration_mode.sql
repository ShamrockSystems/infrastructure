-- Reactive orchestration passes (INFRA-37-G): projects.orchestration_mode,
-- recurring trigger subscriptions, the per-project coalescing queue and the
-- agenda a pass carries.
--
-- projects.orchestration_mode selects how orchestrator passes start:
-- 'scheduled' (default) keeps today's cron and Orchestrate button;
-- 'reactive' additionally installs the per-project trigger subscriptions
-- (ticket.created in triage, run.finished/run.abandoned, operator messages
-- on a needs-info/blocked ticket or the board channel, a review verdict,
-- github.pull_request.closed, and capacity.changed when budget returns).
-- Trigger events are coalesced per project: 2 min quiet, 10 min at most,
-- one pass at a time, events during a pass held for the next one; the
-- reactor also enforces at most 6 passes per hour and defers for capacity.
-- 'resident' is INFRA-37-H.
--
-- event_subscriptions.recurring lets a trigger subscription stay open across
-- matches (the matcher records each event_deliveries row and advances its
-- after_seq) while ordinary run waits keep their one-shot open -> fired or
-- expired behaviour.
--
-- orchestration_pending holds one coalescing window per project: the first
-- and last trigger event, the due time (min(last + quiet, first + max)) and
-- the agenda entries (normalized event summaries only, never raw message or
-- webhook text). A pass deletes the row when it is queued, so events that
-- arrive while a pass runs start the next window. deferred_capacity marks a
-- due agenda held back because no model tier has budget, so a
-- capacity.changed event that gains a tier can wake it.
--
-- agent_runs.agenda stores the rendered agenda shown on the run and used to
-- fill {{agenda}} in the orchestrator prompt.
--
-- 024 is part of INFRA-37's reserved range 020-025 (025 is later).

ALTER TABLE projects
  ADD COLUMN IF NOT EXISTS orchestration_mode TEXT NOT NULL DEFAULT 'scheduled'
    CHECK (orchestration_mode IN ('scheduled', 'reactive'));

ALTER TABLE agent_runs
  ADD COLUMN IF NOT EXISTS agenda TEXT NOT NULL DEFAULT '';

ALTER TABLE event_subscriptions
  ADD COLUMN IF NOT EXISTS recurring BOOLEAN NOT NULL DEFAULT false;

CREATE TABLE IF NOT EXISTS orchestration_pending (
  project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
  first_event_at TIMESTAMPTZ NOT NULL,
  last_event_at TIMESTAMPTZ NOT NULL,
  due_at TIMESTAMPTZ NOT NULL,
  events JSONB NOT NULL DEFAULT '[]'::jsonb,
  event_count INT NOT NULL DEFAULT 0,
  deferred_capacity BOOLEAN NOT NULL DEFAULT false,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_orchestration_pending_due
  ON orchestration_pending (due_at);

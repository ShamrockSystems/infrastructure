-- Timers (INFRA-37-F): a standalone `timer.fired` event source that waits and
-- (later) orchestration triggers subscribe to.
--
-- A timer is either one-shot (`once`: an absolute `at`, or a relative `after`
-- resolved to next_fire_at when it is created) or recurring (`cron`: the same
-- five-field cron, timezone and nth_weekday as `schedules`, evaluated by
-- internal/scheduler/cron.go). The scheduler fires due timers every 5 s: one
-- transaction per firing locks the row (FOR UPDATE SKIP LOCKED), emits
-- timer.fired with dedupe_key `timer:<id>:<next_fire_at unix>` and advances
-- next_fire_at (cron) or marks the timer done (once), so a firing is never
-- emitted twice even across a crash or a second replica.
--
-- Missed cron firings (the server was down) are not replayed one by one: the
-- overdue firing fires once and the next one is computed from now, the same
-- catch-up rule `schedules` use.
--
-- Timers are project-scoped (the subscriptions matcher only matches
-- project-scoped events). run_id/ticket_id are optional owners: a
-- wait_for_event sleep creates a one-shot timer owned by its run.
--
-- Existing `schedules` are unchanged and do not live here; each schedule
-- firing additionally emits timer.fired {schedule_id} so a schedule can later
-- become a trigger whose source is a timer.
--
-- 023 is part of INFRA-37's reserved range 020-025.

CREATE TABLE IF NOT EXISTS timers (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  kind TEXT NOT NULL CHECK (kind IN ('once', 'cron')),
  cron_expr TEXT NOT NULL DEFAULT '',
  nth_weekday JSONB,
  timezone TEXT NOT NULL DEFAULT 'UTC',
  next_fire_at TIMESTAMPTZ,
  last_fired_at TIMESTAMPTZ,
  fire_count INT NOT NULL DEFAULT 0,
  status TEXT NOT NULL DEFAULT 'active'
    CHECK (status IN ('active', 'done', 'cancelled')),
  run_id TEXT,
  ticket_id TEXT REFERENCES tickets(id) ON DELETE SET NULL,
  note TEXT NOT NULL DEFAULT '',
  created_by TEXT REFERENCES principals(id) ON DELETE SET NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK ((kind = 'cron') = (cron_expr <> '')),
  CHECK (status <> 'active' OR next_fire_at IS NOT NULL)
);

CREATE INDEX IF NOT EXISTS idx_timers_due
  ON timers (next_fire_at)
  WHERE status = 'active';
CREATE INDEX IF NOT EXISTS idx_timers_project
  ON timers (project_id, created_at);
CREATE INDEX IF NOT EXISTS idx_timers_run
  ON timers (run_id)
  WHERE run_id IS NOT NULL;

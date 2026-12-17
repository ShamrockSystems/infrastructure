-- Event log (INFRA-37-A): one append-only log of ticket, run and message
-- changes (and later GitHub, timer and capacity events), readable by agents
-- through MCP list_events and by the UI through GET /api/v1/events.
--
-- Events are written in the same transaction as the change they record (an
-- outbox), so a rollback drops the event too and there is no dual-write gap.
-- seq is the global cursor; emitters take an advisory transaction lock in
-- internal/events.Emit so rows commit in seq order. data holds typed,
-- normalized JSON only: never raw webhook bodies or message text.
--
-- 020 is part of INFRA-37's reserved range 020-025 (021 subscriptions, 022
-- waiting runs, 023 timers, 024 orchestration mode, 025 later). event_cursors
-- is the at-least-once cursor for consumers (the matcher, INFRA-37-B).
--
-- Retention: events are pruned daily by the scheduler after
-- PROJECTS_EVENT_RETENTION (default 30 days); responses that an open
-- subscription still references will be exempt once subscriptions exist.

CREATE TABLE IF NOT EXISTS events (
  seq BIGSERIAL PRIMARY KEY,
  id TEXT NOT NULL UNIQUE DEFAULT encode(gen_random_bytes(12), 'hex'),
  type TEXT NOT NULL CHECK (type <> ''),
  source TEXT NOT NULL CHECK (source <> ''),
  project_id TEXT,
  ticket_id TEXT,
  run_id TEXT,
  subject TEXT NOT NULL DEFAULT '',
  actor_principal_id TEXT,
  trust_tier TEXT NOT NULL DEFAULT ''
    CHECK (trust_tier IN ('', 'operator', 'internal', 'foreign')),
  caused_by_run_id TEXT,
  data JSONB NOT NULL DEFAULT '{}'::jsonb,
  schema_version INT NOT NULL DEFAULT 1,
  dedupe_key TEXT UNIQUE,
  occurred_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The three reads: a project's log, a ticket's log, and a type-filtered feed
-- (each in seq order). The last is also the cursor scan.
CREATE INDEX IF NOT EXISTS idx_events_project_seq ON events (project_id, seq);
CREATE INDEX IF NOT EXISTS idx_events_ticket_seq ON events (ticket_id, seq);
CREATE INDEX IF NOT EXISTS idx_events_type_seq ON events (type, seq);
CREATE INDEX IF NOT EXISTS idx_events_occurred_at ON events (occurred_at);

CREATE TABLE IF NOT EXISTS event_cursors (
  consumer TEXT PRIMARY KEY CHECK (consumer <> ''),
  last_seq BIGINT NOT NULL DEFAULT 0 CHECK (last_seq >= 0),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

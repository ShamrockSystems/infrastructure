-- Event subscriptions and deliveries (INFRA-37-B): durable subscriptions
-- matched against the event log (020) by the in-process matcher.
--
-- A subscription is one-shot: `open` until it matches an event (status
-- `fired`, fired_seq set), its deadline passes (status `expired`, after a
-- wait.timeout event is emitted), or it is cancelled. The structured filter
-- (type globs, ticket, subject, source, minimum trust) is the required
-- prefilter; the optional CEL `where` expression runs over the event envelope
-- including data, is compiled at creation (errors go back to the caller), and
-- is cost-limited per evaluation.
--
-- event_deliveries records each (subscription_id, event_seq) the matcher has
-- acted on. The matcher writes the delivery row, invokes the Action and
-- advances event_cursors in the same transaction, so a retry after a crash
-- or a cursor reset skips the action instead of doing it twice (at-least-once
-- with idempotent delivery). Deliveries outlive event retention, so
-- event_seq deliberately has no foreign key to events(seq); they live as
-- long as their subscription.
--
-- 021 is part of INFRA-37's reserved range 020-025 (022 waiting runs, 023
-- timers, 024 orchestration mode, 025 later).

CREATE TABLE IF NOT EXISTS event_subscriptions (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  owner_kind TEXT NOT NULL CHECK (owner_kind IN ('run', 'trigger')),
  run_id TEXT,
  ticket_id TEXT REFERENCES tickets(id) ON DELETE SET NULL,
  filter JSONB NOT NULL DEFAULT '{}'::jsonb,
  where_expr TEXT NOT NULL DEFAULT '',
  after_seq BIGINT NOT NULL DEFAULT 0 CHECK (after_seq >= 0),
  created_by TEXT REFERENCES principals(id) ON DELETE SET NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  expires_at TIMESTAMPTZ NOT NULL,
  status TEXT NOT NULL DEFAULT 'open'
    CHECK (status IN ('open', 'fired', 'cancelled', 'expired')),
  fired_seq BIGINT,
  match_count INT NOT NULL DEFAULT 0,
  note TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_event_subscriptions_open
  ON event_subscriptions (project_id, expires_at)
  WHERE status = 'open';
CREATE INDEX IF NOT EXISTS idx_event_subscriptions_run
  ON event_subscriptions (run_id)
  WHERE run_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_event_subscriptions_ticket
  ON event_subscriptions (ticket_id)
  WHERE ticket_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS event_deliveries (
  subscription_id TEXT NOT NULL REFERENCES event_subscriptions(id) ON DELETE CASCADE,
  event_seq BIGINT NOT NULL,
  delivered_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (subscription_id, event_seq)
);

CREATE INDEX IF NOT EXISTS idx_event_deliveries_event_seq
  ON event_deliveries (event_seq);

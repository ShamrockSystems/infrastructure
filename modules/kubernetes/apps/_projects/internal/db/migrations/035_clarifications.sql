-- Clarifications (INFRA-61): request_clarification's structured questions,
-- options and the operator's answers for the interactive ask-and-wait flow.
--
-- A clarification belongs to a ticket and optionally to the run that asked;
-- while its run is parked, subscription_id is the run's open wait for the
-- operator's answer. The answer is also recorded as an ordinary operator
-- message in the ticket thread (message_id/answer_message_id), so the
-- existing answered-ticket and operator-message paths keep working.
--
-- questions and answers hold typed JSON only (ids, question text, option
-- strings, answer strings) so the web UI and Discord modal can render the
-- flow without parsing free-form thread text. Status is open until answered,
-- or cancelled/expired when the wait is cancelled/times out or the asking run
-- ends. Completing an answer only collects the operator's response; it never
-- approves, merges, enqueues or arms anything.
--
-- 035 follows 034_stacked_dependencies.sql; 014-019 and 025 remain reserved
-- by INFRA-37.

CREATE TABLE IF NOT EXISTS clarifications (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  ticket_id TEXT NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
  run_id TEXT REFERENCES agent_runs(id) ON DELETE SET NULL,
  subscription_id TEXT REFERENCES event_subscriptions(id) ON DELETE SET NULL,
  message_id TEXT REFERENCES channel_messages(id) ON DELETE SET NULL,
  status TEXT NOT NULL DEFAULT 'open'
    CHECK (status IN ('open', 'answered', 'cancelled', 'expired')),
  questions JSONB NOT NULL DEFAULT '[]'::jsonb,
  answers JSONB NOT NULL DEFAULT '[]'::jsonb,
  answer_md TEXT NOT NULL DEFAULT '',
  answer_message_id TEXT REFERENCES channel_messages(id) ON DELETE SET NULL,
  answer_source TEXT NOT NULL DEFAULT '',
  created_by TEXT REFERENCES principals(id) ON DELETE SET NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  answered_at TIMESTAMPTZ,
  answered_by TEXT REFERENCES principals(id) ON DELETE SET NULL,
  answered_by_display TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_clarifications_ticket
  ON clarifications (ticket_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_clarifications_run
  ON clarifications (run_id)
  WHERE run_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_clarifications_open
  ON clarifications (ticket_id)
  WHERE status = 'open';

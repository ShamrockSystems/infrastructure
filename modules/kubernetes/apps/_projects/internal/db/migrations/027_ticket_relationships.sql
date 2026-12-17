-- Ticket relationships (INFRA-96-A): first-class parent/subtask links and
-- hard-blocking dependencies. A subtask is an ordinary ticket with its own
-- key, status, labels, PR, runs and thread; the only extra fact is its parent.
--
-- tickets.parent_id is the ticket's single parent (NULL for a top-level
-- ticket). ON DELETE SET NULL detaches subtasks if a parent is ever deleted.
-- Arbitrary depth is allowed; the store rejects self-parenting and cycles.
-- The partial index serves direct-subtask lookups while leaving top-level
-- tickets out of the index.
--
-- ticket_dependencies is directional: ticket_id depends on blocker_id. Both
-- ends must be in the same project; the store rejects self-edges and cycles.
-- The primary key makes an edge unique (adding it again is idempotent) and
-- serves lookups by ticket; idx_ticket_dependencies_blocker serves "what does
-- this ticket block?". Only done and wontfix satisfy a dependency; every
-- other status (including an in-flight blocker) blocks. Blocking is computed
-- from the blocker's current status, so reopening a blocker re-blocks its
-- dependents without rewriting edges. ON DELETE CASCADE keeps the table clean
-- if a ticket is ever deleted, and created_by records who added the edge
-- (NULL when unknown/system).
--
-- 027 is the next free number: 020-025 are INFRA-37's reserved range and 026
-- is taken (INFRA-97 / INFRA-93).

ALTER TABLE tickets
  ADD COLUMN IF NOT EXISTS parent_id TEXT REFERENCES tickets(id) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS idx_tickets_parent
  ON tickets (parent_id) WHERE parent_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS ticket_dependencies (
  ticket_id TEXT NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
  blocker_id TEXT NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
  created_by TEXT REFERENCES principals(id) ON DELETE SET NULL,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (ticket_id, blocker_id),
  CHECK (ticket_id <> blocker_id)
);

CREATE INDEX IF NOT EXISTS idx_ticket_dependencies_blocker
  ON ticket_dependencies (blocker_id);

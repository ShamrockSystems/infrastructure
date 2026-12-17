-- Run purpose (INFRA-74, part B of INFRA-70): what a run is for, beside the
-- role it assumes. '' is the default (implementation, review, orchestration:
-- the role says which); 'conflict_fix' is a worker queued by
-- dispatch_conflict_fix to rebase a ticket's conflicting PR onto its base.
--
-- A column rather than a new virtual role: a resolver needs exactly a
-- worker's capabilities (commit, push its branch, finish_run), and a role
-- would need its own RBAC seed for no gain. The lifecycle (INFRA-70-D) and
-- the brief (INFRA-70-C) read it to tell a resolver from the ticket's own
-- work: a failed fix must not mark the ticket's work as failed.
--
-- The CHECK lists every value, so a new purpose is a deliberate migration.
-- 012: 011 is pull_requests (INFRA-73); 020-025 are reserved by INFRA-37.

ALTER TABLE agent_runs ADD COLUMN IF NOT EXISTS purpose TEXT NOT NULL DEFAULT ''
  CHECK (purpose IN ('', 'conflict_fix'));

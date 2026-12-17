-- Pull request mergeability (INFRA-73, part A of INFRA-70): what the herdr
-- runner's probe last saw of each ticket's open PR, so Projects knows which
-- PRs conflict with their base branch and in which files.
--
-- The runner probes because it has `gh` (as shamrock-agents) and the
-- project's bare clone; the server has no GitHub credential. Every 10 min it
-- runs one `gh pr list --json ...,mergeable` per repository and, for each
-- CONFLICTING PR, `git merge-tree --write-tree --name-only` for the files.
--
-- One row per PR, keyed by its canonical URL and mapped to the ticket whose
-- pr_url names it (PRs without a ticket are never stored). mergeable is
-- GitHub's MERGEABLE, CONFLICTING or UNKNOWN; UNKNOWN (GitHub still
-- computing) never overwrites a known state, it only creates a row the first
-- time. checked_at is the last *determinate* check (NULL until one), so a
-- consumer can tell a fresh answer from a kept one. conflict_since is when
-- the current run of CONFLICTING began.
--
-- attempts, last_attempt_{head,base,run_id} and manual_reason belong to the
-- conflict-fix dispatcher (INFRA-70-B/D); the probe never writes them.
--
-- 011: 010 is special_roles (INFRA-44); 020-025 are reserved by INFRA-37.

CREATE TABLE IF NOT EXISTS pull_requests (
  pr_url TEXT PRIMARY KEY CHECK (pr_url <> ''),
  ticket_id TEXT NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
  number INT NOT NULL CHECK (number > 0),
  head_ref TEXT NOT NULL DEFAULT '',
  head_sha TEXT NOT NULL DEFAULT '',
  base_ref TEXT NOT NULL DEFAULT '',
  base_sha TEXT NOT NULL DEFAULT '',
  cross_repo BOOLEAN NOT NULL DEFAULT false,
  author TEXT NOT NULL DEFAULT '',
  draft BOOLEAN NOT NULL DEFAULT false,
  mergeable TEXT NOT NULL DEFAULT 'UNKNOWN'
    CHECK (mergeable IN ('MERGEABLE', 'CONFLICTING', 'UNKNOWN')),
  conflict_files TEXT[] NOT NULL DEFAULT '{}',
  conflict_since TIMESTAMPTZ,
  checked_at TIMESTAMPTZ,
  attempts INT NOT NULL DEFAULT 0 CHECK (attempts >= 0),
  last_attempt_head TEXT NOT NULL DEFAULT '',
  last_attempt_base TEXT NOT NULL DEFAULT '',
  last_attempt_run_id TEXT,
  manual_reason TEXT NOT NULL DEFAULT '',
  created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_pull_requests_ticket ON pull_requests (ticket_id);
CREATE INDEX IF NOT EXISTS idx_pull_requests_conflicting
  ON pull_requests (mergeable) WHERE mergeable = 'CONFLICTING';

-- Main-branch CI state derived from GitHub webhook events (INFRA-134,
-- INFRA-71-B). internal/ci owns every row here; the webhook handler applies
-- the reducer in the same transaction as the github.* event insert, and a
-- 60s row-locked ticker confirms failures and applies the stuck rules.
--
-- No events-table change: push/check data stays in events.data (CheckData,
-- PushData), and only typed fields (names, conclusions, times, details_url)
-- are copied here. Check output text/summary/title never reaches these
-- tables.
--
-- ci_status: one row per project + base branch. state is the canonical
-- state the ci.main.changed event reports; fingerprints is the emitted
-- fingerprint set (confirmed open failures plus the stuck phase), kept here
-- so a change is detected under the row lock. A row starts `unknown` with
-- unknown_reason until the first push to the base branch after deploy (no
-- backfill from the event log, operator decision 2026-12-18).
--
-- ci_heads: the commits seen pushed to the base branch, so a check event
-- whose suite names a merge-queue branch (the queue commit becomes main's
-- head by fast-forward) or no branch at all can still be tied to main, and
-- so late events for an older head update last_finished/last_green history
-- without moving the current state.
--
-- ci_check_runs: the latest state of each Shamrock CI check run (source
-- 'run') and check suite (source 'suite') per head. Rows for merge-queue
-- candidate commits are recorded before the push that makes them main's
-- head, since the queue build finishes before the fast-forward. Rows for
-- heads that are neither current, last green nor last finished are pruned
-- after PROJECTS_CI_HISTORY_RETENTION (default 7 days).
--
-- ci_failures: one row per failure episode of a fingerprint. first_seen_at
-- starts the confirmation grace; confirmed_at is set by the reducer/ticker
-- once it still stands after PROJECTS_CI_FAILURE_CONFIRM; cleared_at when a
-- later finished phase no longer shows it. At most one open row per
-- fingerprint; cleared rows are pruned after the history retention.
--
-- 032: 031 is taken by INFRA-131 (031_pr_github_labels.sql, in flight when
-- this was written); 014-019 and 025 stay reserved by INFRA-37.
CREATE TABLE IF NOT EXISTS ci_status (
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  branch TEXT NOT NULL CHECK (branch <> ''),
  repo TEXT NOT NULL DEFAULT '',
  head_sha TEXT NOT NULL DEFAULT '',
  head_at TIMESTAMPTZ,
  state TEXT NOT NULL DEFAULT 'unknown'
    CHECK (state IN ('running', 'green', 'failing', 'effects_failing', 'stuck', 'unknown')),
  why TEXT NOT NULL DEFAULT '',
  unknown_reason TEXT NOT NULL DEFAULT '',
  stuck_phase TEXT NOT NULL DEFAULT ''
    CHECK (stuck_phase IN ('', 'no_checks', 'build', 'effects')),
  red_since TIMESTAMPTZ,
  stuck_since TIMESTAMPTZ,
  first_bad_sha TEXT NOT NULL DEFAULT '',
  culprit_pr INT NOT NULL DEFAULT 0,
  culprit_ticket TEXT NOT NULL DEFAULT '',
  last_green_sha TEXT NOT NULL DEFAULT '',
  last_green_at TIMESTAMPTZ,
  last_finished_sha TEXT NOT NULL DEFAULT '',
  fingerprints TEXT[] NOT NULL DEFAULT '{}',
  last_event_seq BIGINT NOT NULL DEFAULT 0,
  changed_at TIMESTAMPTZ,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (project_id, branch)
);

CREATE TABLE IF NOT EXISTS ci_heads (
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  branch TEXT NOT NULL,
  head_sha TEXT NOT NULL CHECK (head_sha <> ''),
  head_at TIMESTAMPTZ NOT NULL,
  event_seq BIGINT NOT NULL DEFAULT 0,
  reconciled BOOLEAN NOT NULL DEFAULT false,
  PRIMARY KEY (project_id, branch, head_sha)
);

CREATE TABLE IF NOT EXISTS ci_check_runs (
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  branch TEXT NOT NULL,
  head_sha TEXT NOT NULL CHECK (head_sha <> ''),
  app_id BIGINT NOT NULL,
  source TEXT NOT NULL CHECK (source IN ('run', 'suite')),
  name TEXT NOT NULL,
  kind TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT '',
  conclusion TEXT NOT NULL DEFAULT '',
  started_at TIMESTAMPTZ,
  completed_at TIMESTAMPTZ,
  details_url TEXT NOT NULL DEFAULT '',
  event_seq BIGINT NOT NULL DEFAULT 0,
  observed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (project_id, branch, head_sha, app_id, source, name)
);

CREATE INDEX IF NOT EXISTS idx_ci_check_runs_updated
  ON ci_check_runs (project_id, branch, updated_at);

CREATE TABLE IF NOT EXISTS ci_failures (
  id TEXT PRIMARY KEY DEFAULT encode(gen_random_bytes(12), 'hex'),
  project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
  branch TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  kind TEXT NOT NULL CHECK (kind IN ('eval', 'build', 'effect', 'suite')),
  name TEXT NOT NULL,
  conclusion TEXT NOT NULL DEFAULT '',
  head_sha TEXT NOT NULL DEFAULT '',
  first_bad_sha TEXT NOT NULL DEFAULT '',
  details_url TEXT NOT NULL DEFAULT '',
  first_seen_at TIMESTAMPTZ NOT NULL,
  confirmed_at TIMESTAMPTZ,
  cleared_at TIMESTAMPTZ,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_ci_failures_open
  ON ci_failures (project_id, branch, fingerprint)
  WHERE cleared_at IS NULL;

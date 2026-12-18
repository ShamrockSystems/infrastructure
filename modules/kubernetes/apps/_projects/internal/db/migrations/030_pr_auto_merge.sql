-- Auto-merge arming for reviewed agent PRs (INFRA-126, part C of INFRA-122).
--
-- The Projects runner enables merge-queue auto-merge (merge commit) on a
-- ticket's PR once the agent reviewer approved, pinned to the reviewed head:
-- only after GitHub says the merge queue is enabled and the PR has no
-- autoMergeRequest yet. The server never talks to GitHub; the runner reports
-- the arm back here, and the probe reports back an ejection.
--
-- armed_head_sha is the last head that was armed (or seen armed) for the PR;
-- armed_at is when the runner recorded it. queue_state is '' normally and
-- 'ejected' when the probe saw that armed head with no autoMergeRequest, the
-- backstop for a missed dequeue webhook. It is scoped to the head: a new head
-- clears it, and the arm-target query refuses an ejected head.
--
-- The backstop labels the ticket queue-failed and posts the ticket thread
-- message once per ejected head, so a repeated 10-min probe is idempotent.
--
-- 030: 014-019 and 025 are reserved by INFRA-37; 020-024 and 026-029 are
-- taken (026 has two files by design, two independent changes on the same
-- reserved number), and INFRA-124 added no migration.
ALTER TABLE pull_requests
  ADD COLUMN IF NOT EXISTS armed_head_sha TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS armed_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS queue_state TEXT NOT NULL DEFAULT ''
    CHECK (queue_state IN ('', 'ejected'));

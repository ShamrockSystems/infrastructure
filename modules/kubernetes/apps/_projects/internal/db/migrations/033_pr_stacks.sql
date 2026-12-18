-- Native GitHub stacked-PR membership on the stored open-PR row (INFRA-142,
-- part B of INFRA-140). Read-only awareness: Projects records which stack a
-- ticket's PR belongs to so the brief, get_board, get_ticket and the UI API
-- can show stack groups and positions, the merge-queue handlers can name the
-- other layers of a stack, and the conflict-fix and arming guardrails can
-- refuse every stacked PR (including the bottom layer, whose base is the
-- project's base branch). Dispatch, review, conflict fixes and arming are
-- otherwise unchanged.
--
-- stack_number is GitHub's per-repository stack number (the PR `stack.number`
-- in REST and webhooks, PullRequestStack.number in GraphQL); 0 means the PR
-- is not in a stack, so every existing row keeps its meaning. The number,
-- not an id, is the group key: REST/webhooks give a numeric id and GraphQL a
-- node id for the same stack, and a project has one repository.
-- stack_position is the PR's 1-based layer (1 = bottom), stack_size the
-- number of PRs in the stack (merged layers stay in a stack, so size can
-- exceed the open layers), stack_base_ref the trunk the stack targets
-- (normally main) and stack_base_sha the base commit of its lowest open
-- layer when known (GitHub's REST stack.base.sha is often null).
--
-- The runner's PR probe writes these from one GraphQL read per repository
-- (pullRequests { stack, stackEntry }); signed pull_request webhooks that
-- carry `pull_request.stack` refresh them in between. base_ref/base_sha
-- (migration 011) stay the PR's direct base: a lower layer's head branch for
-- an upper layer.
--
-- 033: 014-019 and 025 are reserved by INFRA-37; 020-032 are taken (026 has
-- two files by design); no other open PR or worktree adds a migration
-- (checked 2026-12-18 against origin/main eb01c08 and open PR #245).
ALTER TABLE pull_requests
  ADD COLUMN IF NOT EXISTS stack_number INT NOT NULL DEFAULT 0 CHECK (stack_number >= 0),
  ADD COLUMN IF NOT EXISTS stack_position INT NOT NULL DEFAULT 0 CHECK (stack_position >= 0),
  ADD COLUMN IF NOT EXISTS stack_size INT NOT NULL DEFAULT 0 CHECK (stack_size >= 0),
  ADD COLUMN IF NOT EXISTS stack_base_ref TEXT NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS stack_base_sha TEXT NOT NULL DEFAULT '';

CREATE INDEX IF NOT EXISTS idx_pull_requests_stack
  ON pull_requests (stack_number) WHERE stack_number > 0;

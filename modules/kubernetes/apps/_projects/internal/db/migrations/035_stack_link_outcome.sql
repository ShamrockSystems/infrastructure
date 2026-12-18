-- Outcome details of runner stack linking (INFRA-151, sub-ticket 4 of
-- INFRA-143). The runner links a stacked dependency's blocker and dependent
-- PRs with `gh stack link` (or the REST stacks API fallback) and reports the
-- outcome to POST /v1/runner/stacks/linked. stack_link_status/error/attempts
-- already live on ticket_dependencies (034); these columns record which stack
-- number and method succeeded so the link is auditable after the runner's
-- report and before the next PR probe refreshes pull_requests.stack_*.
--
-- 035: 014-019 and 025 are reserved by INFRA-37; 020-034 are taken (026 has
-- two files by design); no open PR adds a migration (checked 2026-12-18
-- against origin/main 5c9861a and open PR #253).

ALTER TABLE ticket_dependencies
  ADD COLUMN IF NOT EXISTS stack_link_number INT NOT NULL DEFAULT 0
    CHECK (stack_link_number >= 0),
  ADD COLUMN IF NOT EXISTS stack_link_method TEXT NOT NULL DEFAULT ''
    CHECK (stack_link_method IN ('', 'gh-stack', 'rest'));

-- Server-side event rules (INFRA-62, sub-ticket L of INFRA-37): server-side
-- rules implemented as recurring event subscriptions whose Action needs no
-- model. A project opts in per rule in projects.event_rules; the orchestration
-- reconciler creates one rule subscription per enabled rule and cancels it
-- when the rule is disabled or the project archived.
--
-- Rule subscriptions are owner_kind = 'rule' (the matcher action dispatches
-- them without an orchestrator pass) and stay observable and cancellable in
-- the subscriptions table beside run waits and orchestration triggers. The
-- first rule, review_on_in_review, queues a reviewer run when a ticket with a
-- PR enters in_review; it only queues a review run and never approves, merges,
-- enqueues or arms anything.
--
-- 036: 035 is claimed by three open PRs (INFRA-61/PR #257, INFRA-151/PR #255,
-- INFRA-60/PR #253) as of 2026-12-18; 014-019 and 025 stay reserved by
-- INFRA-37.

ALTER TABLE projects
  ADD COLUMN IF NOT EXISTS event_rules TEXT[] NOT NULL DEFAULT '{}';

ALTER TABLE event_subscriptions DROP CONSTRAINT IF EXISTS event_subscriptions_owner_kind_check;
ALTER TABLE event_subscriptions ADD CONSTRAINT event_subscriptions_owner_kind_check
  CHECK (owner_kind IN ('run', 'trigger', 'rule'));

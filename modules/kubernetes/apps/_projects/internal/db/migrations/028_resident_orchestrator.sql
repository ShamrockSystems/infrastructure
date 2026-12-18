-- Resident orchestrator (INFRA-37-H): projects.orchestration_mode gains
-- 'resident', and agent_runs tracks the long-lived resident session.
--
-- 'resident' keeps one long-lived orchestrator run per project. It installs
-- the same trigger subscriptions as reactive mode (so events still fall back
-- to reactive passes if the resident run dies), and the run waits on the
-- orchestration filter with wait_for_event between passes. The server
-- rotates the run after 12 hours or 20 wakes: it finishes the old run and
-- queues a fresh resident run with the events since the last wake as its
-- agenda.
--
-- agent_runs.resident marks a resident orchestrator run. wake_count counts
-- the wake/agenda batches delivered to it (the 20-wake cap). resident_seq is
-- the event cursor of the last wake: the next wait and wake gather every
-- matching orchestration event after it, so events that arrived while the
-- run was working are carried into the next agenda instead of being lost.
--
-- 028 follows 027_ticket_relationships.sql on main (020-025 were INFRA-37's
-- reserved range, 025 reserved for INFRA-37-I/J; 026 and 027 are already
-- taken).

ALTER TABLE projects DROP CONSTRAINT IF EXISTS projects_orchestration_mode_check;
ALTER TABLE projects ADD CONSTRAINT projects_orchestration_mode_check
  CHECK (orchestration_mode IN ('scheduled', 'reactive', 'resident'));

ALTER TABLE agent_runs
  ADD COLUMN IF NOT EXISTS resident BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN IF NOT EXISTS wake_count INT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS resident_seq BIGINT NOT NULL DEFAULT 0;

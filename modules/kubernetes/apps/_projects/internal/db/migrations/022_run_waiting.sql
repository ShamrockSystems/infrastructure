-- Parked runs and the wait_for_event tool (INFRA-37-C): a launched run with
-- an open event subscription parks as `waiting` when it goes idle, freeing
-- its model lane while keeping its process and ticket lease; a matched
-- subscription writes a wake steering row and moves it to `waking` until the
-- runner claims a lane and wakes it (`working`).
--
-- waited_seconds accumulates completed wait time and wait_started_at is the
-- current wait's start, so max runtime excludes time spent parked. Warm
-- parking keeps one process per waiting run (at most 6).
--
-- steering_queue gains kind (`message` for operator/Discord steering, `wake`
-- for an event wake) and compact (reserved for INFRA-37-D's compaction on
-- wake; false until then).
--
-- 022 is part of INFRA-37's reserved range 020-025.

ALTER TABLE agent_runs DROP CONSTRAINT IF EXISTS agent_runs_status_check;
ALTER TABLE agent_runs ADD CONSTRAINT agent_runs_status_check
  CHECK (status IN ('queued', 'booting', 'working', 'idle', 'blocked', 'waiting', 'waking', 'finished', 'lost', 'failed', 'abandoned'));

ALTER TABLE agent_runs
  ADD COLUMN IF NOT EXISTS waited_seconds BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS wait_started_at TIMESTAMPTZ;

ALTER TABLE steering_queue
  ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'message'
    CHECK (kind IN ('message', 'wake')),
  ADD COLUMN IF NOT EXISTS compact BOOLEAN NOT NULL DEFAULT false;

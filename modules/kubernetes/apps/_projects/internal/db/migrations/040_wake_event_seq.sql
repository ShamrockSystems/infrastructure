-- One wake per run and event.
--
-- A run with several open waits matching one event (a ticket wait and a
-- types wait, say) got one wake row per wait, and the runner delivered each
-- as a full model turn: run.woken outnumbered run.waiting 137 to 130 in the
-- survey, at 115-190k context tokens a turn. Wake rows now record the event
-- that caused them and a second wake for the same (run, event) is dropped.
ALTER TABLE steering_queue ADD COLUMN IF NOT EXISTS event_seq BIGINT;

CREATE UNIQUE INDEX IF NOT EXISTS steering_queue_wake_event_once
  ON steering_queue (run_id, event_seq)
  WHERE kind = 'wake' AND event_seq IS NOT NULL;

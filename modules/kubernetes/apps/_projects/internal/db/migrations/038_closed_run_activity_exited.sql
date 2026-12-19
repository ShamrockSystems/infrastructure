-- Closed runs' activity snapshots say "exited" (2026-12-19).
--
-- The runner stops posting activity when a run ends, so every closed run's
-- last snapshot kept the state it had then, almost always "working" (250
-- of 250 closed runs checked). Closing a run now sets the snapshot's state
-- to "exited" (store.closeRunInTx); this brings the runs closed before that
-- in line. current is left alone: it is the last thing the run was doing.
UPDATE agent_runs
SET activity = jsonb_set(activity, '{state}', '"exited"')
WHERE activity IS NOT NULL
  AND status NOT IN ('queued', 'booting', 'working', 'idle', 'blocked', 'waiting', 'waking')
  AND COALESCE(activity->>'state', '') <> 'exited';

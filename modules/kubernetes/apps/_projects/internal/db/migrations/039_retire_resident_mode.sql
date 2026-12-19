-- Resident orchestration mode is removed (2026-12-19).
--
-- No project used it: one long-lived orchestrator run parked between event
-- batches (INFRA-37-H, migration 028). A project still set to resident gets
-- reactive passes, the mode its triggers already fell back to. The
-- agent_runs resident, wake_count and resident_seq columns are no longer
-- read or written; they are dropped later with the other deleted features'
-- columns, so this stays revertible.
--
-- Pending steering for runs that already ended can never be delivered; the
-- server now fails it when a run closes, and this does the same for the
-- runs closed before.
UPDATE projects SET orchestration_mode = 'reactive' WHERE orchestration_mode = 'resident';

ALTER TABLE projects DROP CONSTRAINT IF EXISTS projects_orchestration_mode_check;
ALTER TABLE projects ADD CONSTRAINT projects_orchestration_mode_check
  CHECK (orchestration_mode IN ('scheduled', 'reactive'));

UPDATE steering_queue q SET status = 'failed', error = 'run ended before delivery'
FROM agent_runs r
WHERE q.run_id = r.id AND q.status = 'pending'
  AND r.status NOT IN ('queued', 'booting', 'working', 'idle', 'blocked', 'waiting', 'waking');

-- Cold parking for long waits (INFRA-37-J / INFRA-60): a warm-parked run
-- (waiting on an event or waking for a lane) that has waited longer than the
-- runner's cold-park interval, or that is above the warm cap, is compacted
-- with pi-vcc, its pi process is exited, and its hc terminal is removed while
-- its worktree and pi session stay on disk. The run keeps its waiting/waking
-- status, lane exemption and wait bookkeeping; cold_parked_at marks that it
-- has no live terminal, and cold_compacted records whether pi-vcc compacted
-- its session before exit so the first wake after a runner or herdr restart
-- neither repeats compaction nor loses the vcc_recall hint.
--
-- On wake the runner sees cold_parked_at on the claimed or adopted run,
-- relaunches `pi --session <run id>` in the kept worktree and delivers the
-- pending wake. A runner restart therefore adopts waiting/waking runs that
-- are cold even though no hc terminal exists (and converts a warm waiting run
-- whose terminal disappeared to cold with cold_compacted = false). Runs that
-- end clear both columns.
--
-- 035 follows 034_stacked_dependencies.sql on main (020-025 were INFRA-37's
-- reserved range, 025 reserved for INFRA-37-I/J; 026-034 are already taken).

ALTER TABLE agent_runs
  ADD COLUMN IF NOT EXISTS cold_parked_at TIMESTAMPTZ,
  ADD COLUMN IF NOT EXISTS cold_compacted BOOLEAN NOT NULL DEFAULT false;

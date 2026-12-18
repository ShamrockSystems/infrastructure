package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/metrics"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/store"
)

const advisoryLockID int64 = 7482910451

// lockConn is the one pooled connection the tick holds the advisory lock on:
// a PostgreSQL session lock belongs to its connection, so releasing the
// connection between acquire and unlock can leave the lock held by a pooled
// session (and unlock runs on another session, silently doing nothing).
type lockConn interface {
	tryLock(ctx context.Context, key int64) (bool, error)
	unlock(ctx context.Context, key int64) error
	Release()
}

type pgxLockConn struct{ conn *pgxpool.Conn }

func (c pgxLockConn) tryLock(ctx context.Context, key int64) (bool, error) {
	var acquired bool
	err := c.conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&acquired)
	return acquired, err
}

func (c pgxLockConn) unlock(ctx context.Context, key int64) error {
	var released bool
	if err := c.conn.QueryRow(ctx, `SELECT pg_advisory_unlock($1)`, key).Scan(&released); err != nil {
		return err
	}
	if !released {
		return fmt.Errorf("advisory lock %d was not held by this connection", key)
	}
	return nil
}

func (c pgxLockConn) Release() { c.conn.Release() }

// schedulerStore is what the scheduler reads and writes. It is an interface
// so the ordering of a trigger's writes is testable without a database.
type schedulerStore interface {
	ListSchedules(ctx context.Context, projectSlug string) ([]model.Schedule, error)
	UpdateScheduleTimes(ctx context.Context, id string, lastRun *time.Time, nextRun *time.Time) error
	CreateRun(ctx context.Context, r model.AgentRun) (model.AgentRun, error)
	HasActiveRunForSchedule(ctx context.Context, scheduleID string) (bool, error)
	ListRuns(ctx context.Context, projectSlug string, activeOnly bool, limit int) ([]model.AgentRun, error)
	GetProjectBySlug(ctx context.Context, slug string) (model.Project, error)
	PruneEvents(ctx context.Context, olderThan time.Time) (int64, error)
	FireDueTimers(ctx context.Context, now time.Time, next store.TimerNext) (int, error)
	EmitScheduleFired(ctx context.Context, sc model.Schedule, scheduledAt, now time.Time) (bool, error)
}

type Scheduler struct {
	store    schedulerStore
	dispatch *dispatch.Dispatcher
	acquire  func(context.Context) (lockConn, error)
	now      func() time.Time
	metrics  *metrics.Metrics

	// MaxDispatchesPerPass fills {{max_dispatches}} in orchestrator prompts.
	MaxDispatchesPerPass int
	// MaxConflictFixesPerPass fills {{max_conflict_fixes}} in orchestrator prompts.
	MaxConflictFixesPerPass int
	// EventRetention is the event log retention for the daily prune; zero
	// reads PROJECTS_EVENT_RETENTION (default 30 days).
	EventRetention time.Duration
}

// SetMetrics attaches Prometheus metrics to the scheduler.
func (s *Scheduler) SetMetrics(m *metrics.Metrics) { s.metrics = m }

func New(st *store.Store, dp *dispatch.Dispatcher) *Scheduler {
	s := &Scheduler{dispatch: dp, now: time.Now}
	if st != nil {
		s.store = st
		s.acquire = func(ctx context.Context) (lockConn, error) {
			conn, err := st.Pool().Acquire(ctx)
			if err != nil {
				return nil, err
			}
			return pgxLockConn{conn: conn}, nil
		}
	}
	return s
}

func (s *Scheduler) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Scheduler) Start(ctx context.Context) {
	retention := s.EventRetention
	if retention <= 0 {
		retention = config.EventRetentionFromEnv()
	}
	prune := time.NewTicker(24 * time.Hour)
	defer prune.Stop()
	s.pruneEvents(ctx, retention)

	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	timers := time.NewTicker(TimerTick)
	defer timers.Stop()

	s.tick(ctx)
	s.fireTimers(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick(ctx)
		case <-timers.C:
			s.fireTimers(ctx)
		case <-prune.C:
			s.pruneEvents(ctx, retention)
		}
	}
}

// pruneEvents deletes events past retention, once a day. Events an open
// subscription still references are kept by store.PruneEvents.
func (s *Scheduler) pruneEvents(ctx context.Context, retention time.Duration) {
	cutoff := time.Now().Add(-retention)
	n, err := s.store.PruneEvents(ctx, cutoff)
	if err != nil {
		slog.Warn("scheduler: prune events failed", "err", err)
		return
	}
	if n > 0 {
		slog.Info("scheduler: pruned events", "count", n, "before", cutoff, "retention", retention.String())
	}
}

func (s *Scheduler) tick(ctx context.Context) {
	if s.acquire == nil {
		slog.Warn("scheduler: no database pool for advisory lock")
		return
	}
	conn, err := s.acquire(ctx)
	if err != nil {
		slog.Warn("scheduler: acquire connection for advisory lock failed", "err", err)
		s.metrics.RecordSchedulerTick("error")
		return
	}
	defer conn.Release()

	acquired, err := conn.tryLock(ctx, advisoryLockID)
	if err != nil {
		slog.Warn("scheduler: advisory lock error", "err", err)
		s.metrics.RecordSchedulerTick("error")
		return
	}
	if !acquired {
		s.metrics.RecordSchedulerTick("skipped_locked")
		return
	}
	defer func() {
		// Unlock even if ctx was cancelled by shutdown; the connection is
		// still pinned to this goroutine until the defer above releases it.
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := conn.unlock(unlockCtx, advisoryLockID); err != nil {
			slog.Warn("scheduler: advisory unlock failed", "err", err)
		}
	}()

	schedules, err := s.store.ListSchedules(ctx, "")
	if err != nil {
		slog.Warn("scheduler: list schedules failed", "err", err)
		s.metrics.RecordSchedulerTick("error")
		return
	}
	s.metrics.RecordSchedulerTick("ok")
	now := s.currentTime().UTC()
	for _, sc := range schedules {
		if !sc.Enabled {
			continue
		}
		if sc.NextRunAt == nil {
			next, err := NextAfter(sc.CronExpr, sc.NthWeekday, sc.Timezone, now)
			if err != nil {
				slog.Warn("scheduler: bad cron", "schedule", sc.Name, "err", err)
				continue
			}
			if err := s.store.UpdateScheduleTimes(ctx, sc.ID, nil, &next); err != nil {
				slog.Warn("scheduler: update next run failed", "schedule", sc.Name, "err", err)
			}
			continue
		}
		if sc.NextRunAt.After(now) {
			continue
		}
		// The firing is also a timer event (INFRA-37-F), whether or not it
		// queues a run. Deduped per (schedule, next_run_at): a firing whose
		// trigger fails and is retried next tick stays one event. A failure
		// here never stops the schedule from triggering as before.
		if _, err := s.store.EmitScheduleFired(ctx, sc, *sc.NextRunAt, now); err != nil {
			slog.Warn("scheduler: emit timer.fired for schedule failed", "schedule", sc.Name, "err", err)
		}
		if _, err := s.Trigger(ctx, sc, nil); err != nil {
			slog.Warn("scheduler: trigger failed", "schedule", sc.Name, "err", err)
		}
	}
}

func (s *Scheduler) Trigger(ctx context.Context, sc model.Schedule, requestedBy *string) (model.AgentRun, error) {
	now := s.currentTime().UTC()
	next, err := NextAfter(sc.CronExpr, sc.NthWeekday, sc.Timezone, now)
	if err != nil {
		return model.AgentRun{}, err
	}
	stampTimes := func() error {
		if err := s.store.UpdateScheduleTimes(ctx, sc.ID, &now, &next); err != nil {
			return fmt.Errorf("update schedule times: %w", err)
		}
		return nil
	}

	if sc.OverlapPolicy == "forbid" {
		active, err := s.store.HasActiveRunForSchedule(ctx, sc.ID)
		if err != nil {
			return model.AgentRun{}, err
		}
		if active {
			slog.Info("scheduler: skipping overlapping run", "schedule", sc.Name)
			return model.AgentRun{}, stampTimes()
		}
	}

	// An orchestrator schedule runs a pass like the button does: one at a
	// time per project, and the project's prompt (or the default) when the
	// schedule has none, with its placeholders filled.
	prompt := sc.PromptTemplate
	if sc.AssumedRole == "orchestrator" {
		active, err := s.store.ListRuns(ctx, sc.ProjectSlug, true, 50)
		if err != nil {
			return model.AgentRun{}, err
		}
		for _, r := range active {
			if r.AssumedRole == "orchestrator" {
				slog.Info("scheduler: an orchestrator pass is already running", "schedule", sc.Name, "run_id", r.ID)
				return model.AgentRun{}, stampTimes()
			}
		}
		if strings.TrimSpace(prompt) == "" {
			if proj, err := s.store.GetProjectBySlug(ctx, sc.ProjectSlug); err == nil {
				prompt = proj.OrchestratorPrompt
			}
		}
		if strings.TrimSpace(prompt) == "" {
			prompt = orchestration.DefaultOrchestratorPrompt
		}
		prompt = orchestration.RenderOrchestratorPrompt(prompt, sc.ProjectSlug, s.MaxDispatchesPerPass, s.MaxConflictFixesPerPass)
	}

	// A schedule's backend may be "auto" or a model id: resolve it now, so
	// the run gets whatever has budget at the time it fires. With nothing
	// at the tier, this firing is skipped.
	choice, err := s.dispatch.Resolve(ctx, catalog.Request{Backend: sc.Backend, Role: sc.AssumedRole})
	if err != nil {
		if stampErr := stampTimes(); stampErr != nil {
			return model.AgentRun{}, errors.Join(err, stampErr)
		}
		return model.AgentRun{}, err
	}

	// Create the run before advancing the schedule: a crash between the two
	// writes then leaves the due firing with its queued run (and the next
	// tick sees the active run), rather than stamping the schedule past a
	// firing whose run was never created.
	run, err := s.store.CreateRun(ctx, model.AgentRun{
		ProjectID:              sc.ProjectID,
		ScheduleID:             &sc.ID,
		RequestedByPrincipalID: requestedBy,
		AssumedRole:            sc.AssumedRole,
		Backend:                choice.Backend,
		Prompt:                 prompt,
		Status:                 model.RunQueued,
		ModelNote:              choice.Note,
	})
	if err != nil {
		return model.AgentRun{}, err
	}
	if err := stampTimes(); err != nil {
		return run, err
	}
	slog.Info("scheduler: queued run", "schedule", sc.Name, "run_id", run.ID, "backend", run.Backend)
	return run, nil
}

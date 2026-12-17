package scheduler

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/store"
)

const advisoryLockID int64 = 7482910451

type Scheduler struct {
	store    *store.Store
	dispatch *dispatch.Dispatcher

	// MaxDispatchesPerPass fills {{max_dispatches}} in orchestrator prompts.
	MaxDispatchesPerPass int
	// EventRetention is the event log retention for the daily prune; zero
	// reads PROJECTS_EVENT_RETENTION (default 30 days).
	EventRetention time.Duration
}

func New(st *store.Store, dp *dispatch.Dispatcher) *Scheduler {
	return &Scheduler{store: st, dispatch: dp}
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

	s.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick(ctx)
		case <-prune.C:
			s.pruneEvents(ctx, retention)
		}
	}
}

// pruneEvents deletes events past retention, once a day. Later, events an
// open subscription still references (INFRA-37-B) are exempted.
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
	var acquired bool
	if err := s.store.Pool().QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, advisoryLockID).Scan(&acquired); err != nil {
		slog.Warn("scheduler: advisory lock error", "err", err)
		return
	}
	if !acquired {
		return
	}
	defer func() {
		_, _ = s.store.Pool().Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, advisoryLockID)
	}()

	schedules, err := s.store.ListSchedules(ctx, "")
	if err != nil {
		slog.Warn("scheduler: list schedules failed", "err", err)
		return
	}
	now := time.Now().UTC()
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
			_ = s.store.UpdateScheduleTimes(ctx, sc.ID, nil, &next)
			continue
		}
		if sc.NextRunAt.After(now) {
			continue
		}
		if _, err := s.Trigger(ctx, sc, nil); err != nil {
			slog.Warn("scheduler: trigger failed", "schedule", sc.Name, "err", err)
		}
	}
}

func (s *Scheduler) Trigger(ctx context.Context, sc model.Schedule, requestedBy *string) (model.AgentRun, error) {
	now := time.Now().UTC()
	next, err := NextAfter(sc.CronExpr, sc.NthWeekday, sc.Timezone, now)
	if err == nil {
		_ = s.store.UpdateScheduleTimes(ctx, sc.ID, &now, &next)
	}

	if sc.OverlapPolicy == "forbid" {
		active, err := s.store.HasActiveRunForSchedule(ctx, sc.ID)
		if err != nil {
			return model.AgentRun{}, err
		}
		if active {
			slog.Info("scheduler: skipping overlapping run", "schedule", sc.Name)
			return model.AgentRun{}, nil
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
				return model.AgentRun{}, nil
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
		prompt = orchestration.RenderOrchestratorPrompt(prompt, sc.ProjectSlug, s.MaxDispatchesPerPass)
	}

	// A schedule's backend may be "auto" or a model id: resolve it now, so
	// the run gets whatever has budget at the time it fires. With nothing
	// at the tier, this firing is skipped.
	choice, err := s.dispatch.Resolve(ctx, catalog.Request{Backend: sc.Backend, Role: sc.AssumedRole})
	if err != nil {
		return model.AgentRun{}, err
	}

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
	slog.Info("scheduler: queued run", "schedule", sc.Name, "run_id", run.ID, "backend", run.Backend)
	return run, nil
}

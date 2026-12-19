package orchestration

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

// PassResolver is the dispatcher slice the reactor needs (internal/dispatch
// implements it): resolve a model for an orchestrator pass and report which
// tiers have budget, for capacity-aware deferral.
type PassResolver interface {
	Resolve(ctx context.Context, req catalog.Request) (catalog.Choice, error)
	TiersWithBudget(ctx context.Context) ([]int, error)
}

// Reactor turns coalesced pending agendas into orchestrator passes
// (INFRA-37-G).
// It runs beside the scheduler: the existing schedules keep queuing passes as
// before (the reactive safety sweep), while this loop starts extra passes
// from trigger events, one at a time per project, at most 6 per hour, and
// only when a model tier has budget.
type Reactor struct {
	Store    *store.Store
	Dispatch PassResolver
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
	// MaxPassesPerHour caps passes started in the sliding hour (default 6).
	MaxPassesPerHour int
	// MaxDispatchesPerPass and MaxConflictFixesPerPass fill the orchestrator
	// prompt placeholders for reactive passes.
	MaxDispatchesPerPass    int
	MaxConflictFixesPerPass int
	// TickInterval is how often the reactor looks for due agendas (default
	// ReactorTickInterval). The matcher's NOTIFY path wakes the matcher, not
	// this loop; 5 seconds keeps passes prompt without polling hard.
	TickInterval time.Duration
}

func NewReactor(st *store.Store, dp PassResolver) *Reactor {
	return &Reactor{
		Store:                   st,
		Dispatch:                dp,
		Now:                     time.Now,
		MaxPassesPerHour:        MaxPassesPerHour,
		TickInterval:            ReactorTickInterval,
		MaxDispatchesPerPass:    6,
		MaxConflictFixesPerPass: 2,
	}
}

func (r *Reactor) currentTime() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// Run reconciles trigger subscriptions once and then processes due agendas
// on a ticker until ctx is cancelled.
func (r *Reactor) Run(ctx context.Context) {
	if r.Store == nil {
		slog.Warn("orchestration: reactor started without a store")
		return
	}
	if err := SyncAllProjectTriggers(ctx, r.Store, r.currentTime()); err != nil && ctx.Err() == nil {
		slog.Warn("orchestration: syncing trigger subscriptions failed", "err", err)
	}
	if err := SyncAllProjectRules(ctx, r.Store, r.currentTime()); err != nil && ctx.Err() == nil {
		slog.Warn("orchestration: syncing rule subscriptions failed", "err", err)
	}
	interval := r.TickInterval
	if interval <= 0 {
		interval = ReactorTickInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	if _, err := r.ProcessOnce(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("orchestration: reactive pass tick failed", "err", err)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := r.ProcessOnce(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("orchestration: reactive pass tick failed", "err", err)
			}
		}
	}
}

// ProcessOnce queues every due reactive agenda that can run now, returning
// how many orchestrator runs it queued.
func (r *Reactor) ProcessOnce(ctx context.Context) (int, error) {
	if r.Store == nil {
		return 0, errors.New("orchestration: nil store")
	}
	now := r.currentTime()
	maxPasses := r.MaxPassesPerHour
	if maxPasses <= 0 {
		maxPasses = MaxPassesPerHour
	}
	queued := 0
	pendings, err := r.Store.ListDueOrchestrationPending(ctx, now)
	if err != nil {
		return queued, err
	}
	for _, pending := range pendings {
		if pending.Project.OrchestrationMode != model.OrchestrationModeReactive {
			continue
		}
		ok, err := r.capacityAvailable(ctx)
		if err != nil {
			slog.Warn("orchestration: reading capacity failed", "project", pending.Project.Slug, "err", err)
			continue
		}
		if !ok {
			if pending.DeferredCapacity {
				continue
			}
			if err := r.Store.SetOrchestrationDeferred(ctx, pending.ProjectID, true); err != nil {
				slog.Warn("orchestration: marking agenda capacity-deferred failed", "project", pending.Project.Slug, "err", err)
			} else {
				slog.Info("orchestration: pass deferred for capacity", "project", pending.Project.Slug)
			}
			continue
		}
		choice, err := r.resolve(ctx, pending.Project)
		if err != nil {
			if errors.Is(err, catalog.ErrNoCapacity) {
				if !pending.DeferredCapacity {
					_ = r.Store.SetOrchestrationDeferred(ctx, pending.ProjectID, true)
				}
				slog.Info("orchestration: pass deferred for capacity", "project", pending.Project.Slug, "why", err)
				continue
			}
			slog.Warn("orchestration: resolving orchestrator model failed", "project", pending.Project.Slug, "err", err)
			continue
		}

		at := r.currentTime()
		run, err := r.Store.QueueOrchestrationPass(ctx, pending.ProjectID, at, at.Add(-time.Hour), maxPasses, func(p store.OrchestrationPending) (model.AgentRun, error) {
			agendaText := RenderAgenda(p.Events)
			prompt := strings.TrimSpace(p.Project.OrchestratorPrompt)
			if prompt == "" {
				prompt = DefaultOrchestratorPrompt
			}
			prompt = RenderOrchestratorPrompt(prompt, p.Project.Slug, r.MaxDispatchesPerPass, r.MaxConflictFixesPerPass, agendaText)
			return model.AgentRun{
				ProjectID:   p.ProjectID,
				AssumedRole: "orchestrator",
				Backend:     choice.Backend,
				ModelNote:   choice.Note,
				Prompt:      prompt,
				Agenda:      agendaText,
				Status:      model.RunQueued,
			}, nil
		})
		switch {
		case errors.Is(err, store.ErrOrchestrationActive),
			errors.Is(err, store.ErrOrchestrationRateLimited),
			errors.Is(err, store.ErrOrchestrationNotDue),
			errors.Is(err, store.ErrOrchestrationScheduled),
			errors.Is(err, store.ErrNotFound):
			continue
		case err != nil:
			return queued, err
		}
		queued++
		slog.Info("orchestration: queued reactive pass",
			"project", pending.Project.Slug, "run_id", run.ID, "model", choice.ModelID,
			"events", pending.EventCount, "agenda_len", len(run.Agenda))
	}

	return queued, nil
}

func (r *Reactor) capacityAvailable(ctx context.Context) (bool, error) {
	if r.Dispatch == nil {
		return true, nil
	}
	tiers, err := r.Dispatch.TiersWithBudget(ctx)
	if err != nil {
		return false, err
	}
	return len(tiers) > 0, nil
}

func (r *Reactor) resolve(ctx context.Context, proj model.Project) (catalog.Choice, error) {
	if r.Dispatch == nil {
		backend := strings.TrimSpace(proj.OrchestratorBackend)
		if backend == "" {
			backend = "auto"
		}
		return catalog.Choice{Backend: backend, Note: "no catalog configured"}, nil
	}
	return r.Dispatch.Resolve(ctx, catalog.Request{Backend: proj.OrchestratorBackend, Role: "orchestrator"})
}

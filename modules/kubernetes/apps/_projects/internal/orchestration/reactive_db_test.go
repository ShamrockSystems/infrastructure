package orchestration

// Reactive orchestration passes (INFRA-37-G) against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set. It builds its own throwaway database
// when it may (CREATE DATABASE), like the other *_db_test.go suites.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

type reactiveResolver struct {
	available bool
}

func (r *reactiveResolver) TiersWithBudget(context.Context) ([]int, error) {
	if !r.available {
		return []int{}, nil
	}
	return []int{1, 2, 3, 4}, nil
}

func (r *reactiveResolver) Resolve(context.Context, catalog.Request) (catalog.Choice, error) {
	return catalog.Choice{Backend: "test:orchestrator", ModelID: "test-orch", Tier: 2, Note: "test resolver"}, nil
}

type reactiveHarness struct {
	t        *testing.T
	ctx      context.Context
	pool     *pgxpool.Pool
	st       *store.Store
	matcher  *subscriptions.Matcher
	action   *TriggerAction
	reactor  *Reactor
	resolver *reactiveResolver
	now      time.Time
}

func newReactiveHarness(t *testing.T, ctx context.Context, pool *pgxpool.Pool) *reactiveHarness {
	t.Helper()
	st := store.New(pool)
	h := &reactiveHarness{
		t: t, ctx: ctx, pool: pool, st: st,
		resolver: &reactiveResolver{available: true},
		now:      time.Now().UTC().Truncate(time.Microsecond),
	}
	h.action = &TriggerAction{
		Store: st,
		Wake:  subscriptions.WakeAction{},
		Now:   func() time.Time { return h.now },
	}
	h.matcher = subscriptions.NewMatcher(pool, h.action)
	h.reactor = NewReactor(st, h.resolver)
	h.reactor.Now = func() time.Time { return h.now }
	return h
}

func (h *reactiveHarness) advance(d time.Duration) { h.now = h.now.Add(d) }

func (h *reactiveHarness) process() {
	h.t.Helper()
	if _, err := h.matcher.ProcessPending(h.ctx); err != nil {
		h.t.Fatalf("ProcessPending: %v", err)
	}
}

func (h *reactiveHarness) reactorOnce() int {
	h.t.Helper()
	n, err := h.reactor.ProcessOnce(h.ctx)
	if err != nil {
		h.t.Fatalf("ProcessOnce: %v", err)
	}
	return n
}

func (h *reactiveHarness) newReactiveProject(slug, prefix string) model.Project {
	h.t.Helper()
	proj, err := h.st.CreateProject(h.ctx, slug, prefix, "Reactive "+slug, "", nil, "", "")
	if err != nil {
		h.t.Fatal(err)
	}
	if proj.OrchestrationMode != model.OrchestrationModeScheduled {
		h.t.Fatalf("new project mode = %q, want scheduled default", proj.OrchestrationMode)
	}
	mode := model.OrchestrationModeReactive
	proj, err = h.st.UpdateProject(h.ctx, proj.Slug, store.UpdateProjectParams{OrchestrationMode: &mode})
	if err != nil {
		h.t.Fatal(err)
	}
	if err := SyncProjectTriggers(h.ctx, h.st, proj, h.now); err != nil {
		h.t.Fatal(err)
	}
	h.process() // drain setup events now that triggers start at the current tail
	return proj
}

func (h *reactiveHarness) triggerSubs(proj model.Project) []subscriptions.Subscription {
	h.t.Helper()
	subs, err := h.st.ListSubscriptions(h.ctx, store.ListSubscriptionsFilter{
		Project: proj.Slug, Status: subscriptions.StatusOpen, Limit: store.MaxSubscriptionLimit,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	var out []subscriptions.Subscription
	for _, s := range subs {
		if s.OwnerKind == subscriptions.OwnerTrigger && strings.HasPrefix(s.Note, TriggerNotePrefix) {
			out = append(out, s)
		}
	}
	return out
}

func (h *reactiveHarness) pending(projectID string) (count int, due time.Time, deferred bool, ok bool) {
	h.t.Helper()
	err := h.pool.QueryRow(h.ctx, `
		SELECT event_count, due_at, deferred_capacity FROM orchestration_pending WHERE project_id = $1
	`, projectID).Scan(&count, &due, &deferred)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, time.Time{}, false, false
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return count, due, deferred, true
}

func (h *reactiveHarness) orchestratorRuns(proj model.Project) []model.AgentRun {
	h.t.Helper()
	runs, err := h.st.ListRuns(h.ctx, proj.Slug, false, 200)
	if err != nil {
		h.t.Fatal(err)
	}
	var out []model.AgentRun
	for _, r := range runs {
		if r.AssumedRole == "orchestrator" {
			out = append(out, r)
		}
	}
	return out
}

func (h *reactiveHarness) emit(ev events.Event) {
	h.t.Helper()
	tx, err := h.pool.Begin(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := events.Emit(h.ctx, tx, ev); err != nil {
		_ = tx.Rollback(h.ctx)
		h.t.Fatal(err)
	}
	if err := tx.Commit(h.ctx); err != nil {
		h.t.Fatal(err)
	}
}

func TestReactiveOrchestrationAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownReactiveDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{}); err != nil {
		t.Fatal(err)
	}
	h := newReactiveHarness(t, ctx, pool)

	// ── trigger set, burst coalescing, and events held during a pass ──
	t.Run("burst coalesces and events during a pass are held", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj := h.newReactiveProject("orch-burst", "OB")
		if subs := h.triggerSubs(proj); len(subs) != len(TriggerSpecs(proj.Slug)) {
			t.Fatalf("trigger subscriptions = %d, want %d", len(subs), len(TriggerSpecs(proj.Slug)))
		} else {
			for _, s := range subs {
				if !s.Recurring {
					t.Fatalf("trigger %q is not recurring", s.Note)
				}
			}
		}

		var keys []string
		for i := 0; i < 3; i++ {
			tk, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
				ProjectID: proj.ID, Title: fmt.Sprintf("Burst %d", i), Status: model.StatusTriage, SourceTrust: model.TrustInternal,
			})
			if err != nil {
				t.Fatal(err)
			}
			keys = append(keys, tk.Key)
		}
		h.process()
		if count, due, _, ok := h.pending(proj.ID); !ok || count != 3 || !due.Equal(h.now.Add(CoalesceQuiet)) {
			t.Fatalf("after burst: pending count=%d due=%v ok=%v, want 3 due %v", count, due, ok, h.now.Add(CoalesceQuiet))
		}
		h.advance(time.Minute)
		tk4, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: "Burst 4", Status: model.StatusTriage, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, tk4.Key)
		h.process()
		if count, due, _, ok := h.pending(proj.ID); !ok || count != 4 || !due.Equal(h.now.Add(CoalesceQuiet)) {
			t.Fatalf("after fourth event: pending count=%d due=%v ok=%v, want 4 due %v", count, due, ok, h.now.Add(CoalesceQuiet))
		}
		h.advance(time.Minute) // 2 min after first, but quiet pushed due to 3 min
		if n := h.reactorOnce(); n != 0 {
			t.Fatalf("queued %d passes before quiet elapsed", n)
		}
		h.advance(time.Minute) // now due
		if n := h.reactorOnce(); n != 1 {
			t.Fatalf("queued %d passes at due time, want 1", n)
		}
		runs := h.orchestratorRuns(proj)
		if len(runs) != 1 {
			t.Fatalf("orchestrator runs = %d, want 1", len(runs))
		}
		first := runs[0]
		if first.Status != model.RunQueued || first.Backend != "test:orchestrator" {
			t.Fatalf("first pass = %+v", first)
		}
		for _, key := range keys {
			if !strings.Contains(first.Agenda, key) {
				t.Fatalf("agenda lacks %s:\n%s", key, first.Agenda)
			}
		}
		if !strings.Contains(first.Prompt, "## 0. Agenda") || !strings.Contains(first.Prompt, first.Agenda) {
			t.Fatalf("prompt does not carry the agenda:\n%s", first.Prompt)
		}
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("pending agenda not cleared when the pass was queued")
		}

		// An event during the active pass is held for the next one.
		held, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: "Held", Status: model.StatusTriage, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		h.process()
		h.advance(3 * time.Minute)
		if n := h.reactorOnce(); n != 0 {
			t.Fatalf("queued %d passes while one is active", n)
		}
		// Finishing the orchestrator pass is its own event and the loop guard
		// must not add it to the pending agenda.
		orchCaller := auth.WithCaller(ctx, auth.Caller{
			Principal:  model.Principal{ID: "", TrustTier: model.TrustInternal},
			SessionRef: model.RunSessionRef(first.ID),
		})
		if _, err := h.st.CloseRun(orchCaller, first.ID, model.RunFinished, model.OutcomeDone, "pass done", ""); err != nil {
			t.Fatal(err)
		}
		h.process()
		if count, _, _, ok := h.pending(proj.ID); !ok || count != 1 {
			t.Fatalf("pending after orchestrator finish: count=%d ok=%v, want the held event only", count, ok)
		}
		if n := h.reactorOnce(); n != 1 {
			t.Fatalf("queued %d follow-up passes after the first ended, want 1", n)
		}
		runs = h.orchestratorRuns(proj)
		if len(runs) != 2 {
			t.Fatalf("orchestrator runs = %d, want 2", len(runs))
		}
		second := runs[0]
		if !strings.Contains(second.Agenda, held.Key) || strings.Contains(second.Agenda, keys[0]) {
			t.Fatalf("second agenda should hold only the event from the first pass:\n%s", second.Agenda)
		}
	})

	// ── loop guard: own transition/creation/finish queues none; child finish does ──
	t.Run("loop guard skips orchestrator echoes and child finish queues", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj := h.newReactiveProject("orch-loop", "OL")
		orch, err := h.st.CreateRun(ctx, model.AgentRun{
			ProjectID: proj.ID, AssumedRole: "orchestrator", Backend: "test:orchestrator",
			Prompt: "pass", Status: model.RunWorking,
		})
		if err != nil {
			t.Fatal(err)
		}
		orchCtx := auth.WithCaller(ctx, auth.Caller{
			Principal:  model.Principal{TrustTier: model.TrustInternal},
			SessionRef: model.RunSessionRef(orch.ID),
		})
		tk, err := h.st.CreateTicket(orchCtx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: "Orchestrator created", Status: model.StatusTriage,
			SourceTrust: model.TrustInternal, CreatedBy: nil,
		})
		if err != nil {
			t.Fatal(err)
		}
		h.process()
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("orchestrator's own ticket.created queued a pass")
		}
		if _, err := h.st.TransitionTicket(orchCtx, tk.ID, model.StatusTriage, model.StatusReady, "", nil, "orchestrator"); err != nil {
			t.Fatal(err)
		}
		h.process()
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("orchestrator's own transition queued a pass")
		}
		if _, err := h.st.CloseRun(orchCtx, orch.ID, model.RunFinished, model.OutcomeDone, "pass done", ""); err != nil {
			t.Fatal(err)
		}
		h.process()
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("orchestrator's own finish queued a pass")
		}

		child, err := h.st.CreateRun(ctx, model.AgentRun{
			ProjectID: proj.ID, TicketID: &tk.ID, ParentRunID: &orch.ID, AssumedRole: "worker",
			Backend: "test:worker", Prompt: "work", Status: model.RunWorking,
		})
		if err != nil {
			t.Fatal(err)
		}
		childCtx := auth.WithCaller(ctx, auth.Caller{
			Principal:  model.Principal{TrustTier: model.TrustInternal},
			SessionRef: model.RunSessionRef(child.ID),
		})
		if _, err := h.st.CloseRun(childCtx, child.ID, model.RunFinished, model.OutcomePROpened, "done", "https://github.com/o/r/pull/1"); err != nil {
			t.Fatal(err)
		}
		h.process()
		if count, _, _, ok := h.pending(proj.ID); !ok || count != 1 {
			t.Fatalf("child finish pending: count=%d ok=%v, want 1", count, ok)
		}
		h.advance(CoalesceQuiet)
		if n := h.reactorOnce(); n != 1 {
			t.Fatalf("queued %d passes for child finish, want 1", n)
		}
		pass := h.orchestratorRuns(proj)[0]
		if !strings.Contains(pass.Agenda, events.TypeRunFinished) || !strings.Contains(pass.Agenda, tk.Key) {
			t.Fatalf("agenda lacks child finish:\n%s", pass.Agenda)
		}
	})

	// ── continuous events cap the coalescing window at 10 minutes ──
	t.Run("max coalescing window", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj := h.newReactiveProject("orch-maxwin", "OM")
		first := h.now
		create := func(i int) {
			t.Helper()
			if _, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
				ProjectID: proj.ID, Title: fmt.Sprintf("Continuous %d", i), Status: model.StatusTriage, SourceTrust: model.TrustInternal,
			}); err != nil {
				t.Fatal(err)
			}
			h.process()
		}
		create(0)
		if _, due, _, ok := h.pending(proj.ID); !ok || !due.Equal(first.Add(CoalesceQuiet)) {
			t.Fatalf("first event due=%v ok=%v, want %v", due, ok, first.Add(CoalesceQuiet))
		}
		h.advance(4 * time.Minute)
		create(1)
		if _, due, _, ok := h.pending(proj.ID); !ok || !due.Equal(first.Add(6*time.Minute)) {
			t.Fatalf("second event due=%v ok=%v, want quiet at %v", due, ok, first.Add(6*time.Minute))
		}
		h.advance(4 * time.Minute)
		create(2)
		if _, due, _, ok := h.pending(proj.ID); !ok || !due.Equal(first.Add(CoalesceMaxWindow)) {
			t.Fatalf("third event due=%v ok=%v, want capped at %v", due, ok, first.Add(CoalesceMaxWindow))
		}
		h.advance(2 * time.Minute)
		if n := h.reactorOnce(); n != 1 {
			t.Fatalf("queued %d passes at the 10-minute cap, want 1", n)
		}
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("capped window was not cleared after queueing")
		}
	})

	// ── rate limit: at most 6 passes per sliding hour ──
	t.Run("rate limit", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj := h.newReactiveProject("orch-rate", "OR")
		for i := 0; i < MaxPassesPerHour; i++ {
			if _, err := h.st.CreateRun(ctx, model.AgentRun{
				ProjectID: proj.ID, AssumedRole: "orchestrator", Backend: "test:orchestrator",
				Prompt: "earlier", Status: model.RunFinished,
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: "Over limit", Status: model.StatusTriage, SourceTrust: model.TrustInternal,
		}); err != nil {
			t.Fatal(err)
		}
		h.process()
		h.advance(CoalesceQuiet)
		if n := h.reactorOnce(); n != 0 {
			t.Fatalf("rate limited project queued %d passes", n)
		}
		if got := len(h.orchestratorRuns(proj)); got != MaxPassesPerHour {
			t.Fatalf("orchestrator runs = %d, want still %d", got, MaxPassesPerHour)
		}
		if _, _, _, ok := h.pending(proj.ID); !ok {
			t.Fatal("rate-limited agenda was dropped")
		}
		h.advance(time.Hour)
		if n := h.reactorOnce(); n != 1 {
			t.Fatalf("queued %d passes after the hour slid, want 1", n)
		}
		if got := len(h.orchestratorRuns(proj)); got != MaxPassesPerHour+1 {
			t.Fatalf("orchestrator runs = %d, want %d", got, MaxPassesPerHour+1)
		}
	})

	// ── capacity-aware deferral and the capacity.changed wake ──
	t.Run("capacity deferral", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj := h.newReactiveProject("orch-cap", "OC")
		h.resolver.available = false
		if _, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: "Needs budget", Status: model.StatusTriage, SourceTrust: model.TrustInternal,
		}); err != nil {
			t.Fatal(err)
		}
		h.process()
		h.advance(CoalesceQuiet)
		if n := h.reactorOnce(); n != 0 {
			t.Fatalf("queued %d passes with no budget", n)
		}
		if count, _, deferred, ok := h.pending(proj.ID); !ok || count != 1 || !deferred {
			t.Fatalf("capacity-deferred pending: count=%d deferred=%v ok=%v, want 1 true true", count, deferred, ok)
		}
		h.resolver.available = true
		h.emit(events.Event{
			Type: events.TypeCapacityChanged, Source: events.SourceProjects,
			ProjectID: proj.ID, Subject: "capacity", TrustTier: model.TrustInternal,
			Data: events.CapacityChangedData{TiersAvailable: []int{1, 2, 4}, Previous: []int{1}},
		})
		h.process()
		if count, _, _, ok := h.pending(proj.ID); !ok || count != 2 {
			t.Fatalf("capacity gain pending: count=%d ok=%v, want 2", count, ok)
		}
		h.advance(CoalesceQuiet)
		if n := h.reactorOnce(); n != 1 {
			t.Fatalf("queued %d passes after capacity returned, want 1", n)
		}
		pass := h.orchestratorRuns(proj)[0]
		if !strings.Contains(pass.Agenda, events.TypeTicketCreated) || !strings.Contains(pass.Agenda, events.TypeCapacityChanged) {
			t.Fatalf("agenda lacks ticket or capacity event:\n%s", pass.Agenda)
		}
	})

	// ── trigger details: operator messages, review/PR events, no-op capacity ──
	t.Run("trigger eligibility", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj := h.newReactiveProject("orch-trig", "OT")
		tk, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: "Normal ticket", Status: model.StatusReady, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		h.process()
		appendMsg := func(msg model.ChannelMessage) {
			t.Helper()
			if _, err := h.st.AppendMessage(ctx, msg); err != nil {
				t.Fatal(err)
			}
			h.process()
		}
		appendMsg(model.ChannelMessage{
			OwnerType: model.OwnerTicket, OwnerID: tk.ID, Source: "mcp",
			AuthorDisplay: "Operator", TrustTier: model.TrustOperator, Content: "hello",
		})
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("operator message on a ready ticket queued a pass")
		}
		if _, err := h.st.TransitionTicket(ctx, tk.ID, model.StatusReady, model.StatusBlocked, "", nil, "operator"); err != nil {
			t.Fatal(err)
		}
		appendMsg(model.ChannelMessage{
			OwnerType: model.OwnerTicket, OwnerID: tk.ID, Source: "mcp",
			AuthorDisplay: "Operator", TrustTier: model.TrustOperator, Content: "answer",
		})
		if count, _, _, ok := h.pending(proj.ID); !ok || count != 1 {
			t.Fatalf("operator message on blocked ticket: count=%d ok=%v, want 1", count, ok)
		}
		if err := h.st.DeleteOrchestrationPending(ctx, proj.ID); err != nil {
			t.Fatal(err)
		}
		appendMsg(model.ChannelMessage{
			OwnerType: model.OwnerProject, OwnerID: proj.ID, Source: "mcp",
			AuthorDisplay: "Operator", TrustTier: model.TrustOperator, Content: "board message",
		})
		if count, _, _, ok := h.pending(proj.ID); !ok || count != 1 {
			t.Fatalf("operator board message: count=%d ok=%v, want 1", count, ok)
		}
		if err := h.st.DeleteOrchestrationPending(ctx, proj.ID); err != nil {
			t.Fatal(err)
		}
		// capacity.changed is a no-op unless the agenda was capacity-deferred.
		h.emit(events.Event{
			Type: events.TypeCapacityChanged, Source: events.SourceProjects,
			ProjectID: proj.ID, Subject: "capacity", TrustTier: model.TrustInternal,
			Data: events.CapacityChangedData{TiersAvailable: []int{1, 2, 4}, Previous: []int{1}},
		})
		h.process()
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("capacity gain without a deferred agenda queued a pass")
		}
		// A GitHub review verdict and a closed PR both queue a pass.
		for _, ev := range []events.Event{
			{
				Type: events.TypeGithubPullRequestReviewSubmitted, Source: events.SourceGitHub,
				ProjectID: proj.ID, Subject: "ShamrockSystems/infrastructure#1",
				TrustTier: model.TrustInternal, Data: events.PullRequestReviewData{State: "approved"},
			},
			{
				Type: events.TypeGithubPullRequestClosed, Source: events.SourceGitHub,
				ProjectID: proj.ID, Subject: "ShamrockSystems/infrastructure#1",
				TrustTier: model.TrustInternal, Data: events.PullRequestData{Number: 1, Merged: true},
			},
		} {
			h.emit(ev)
			h.process()
			if count, _, _, ok := h.pending(proj.ID); !ok || count != 1 {
				t.Fatalf("%s pending: count=%d ok=%v, want 1", ev.Type, count, ok)
			}
			if err := h.st.DeleteOrchestrationPending(ctx, proj.ID); err != nil {
				t.Fatal(err)
			}
		}
	})

	// ── scheduled mode installs no triggers and queues no event passes ──
	t.Run("scheduled mode", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj, err := h.st.CreateProject(ctx, "orch-sched", "OS", "Scheduled", "", nil, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := SyncProjectTriggers(ctx, h.st, proj, h.now); err != nil {
			t.Fatal(err)
		}
		if subs := h.triggerSubs(proj); len(subs) != 0 {
			t.Fatalf("scheduled project has %d trigger subscriptions", len(subs))
		}
		if _, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: "No triggers", Status: model.StatusTriage, SourceTrust: model.TrustInternal,
		}); err != nil {
			t.Fatal(err)
		}
		h.process()
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("scheduled project queued an agenda from an event")
		}
		mode := model.OrchestrationModeReactive
		if _, err := h.st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{OrchestrationMode: &mode}); err != nil {
			t.Fatal(err)
		}
		proj, err = h.st.GetProjectBySlug(ctx, proj.Slug)
		if err != nil {
			t.Fatal(err)
		}
		if err := SyncProjectTriggers(ctx, h.st, proj, h.now); err != nil {
			t.Fatal(err)
		}
		if subs := h.triggerSubs(proj); len(subs) != len(TriggerSpecs(proj.Slug)) {
			t.Fatalf("reactive triggers = %d, want %d", len(subs), len(TriggerSpecs(proj.Slug)))
		}
		h.process()
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("enabling reactive replayed an event from before the triggers existed")
		}
		// Switching back to scheduled cancels them and clears the agenda.
		if _, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: "Queued then scheduled", Status: model.StatusTriage, SourceTrust: model.TrustInternal,
		}); err != nil {
			t.Fatal(err)
		}
		h.process()
		if _, _, _, ok := h.pending(proj.ID); !ok {
			t.Fatal("no pending agenda after switching to reactive")
		}
		mode = model.OrchestrationModeScheduled
		if _, err := h.st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{OrchestrationMode: &mode}); err != nil {
			t.Fatal(err)
		}
		proj, err = h.st.GetProjectBySlug(ctx, proj.Slug)
		if err != nil {
			t.Fatal(err)
		}
		if err := SyncProjectTriggers(ctx, h.st, proj, h.now); err != nil {
			t.Fatal(err)
		}
		if subs := h.triggerSubs(proj); len(subs) != 0 {
			t.Fatalf("switching to scheduled left %d trigger subscriptions", len(subs))
		}
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("switching to scheduled left a pending agenda")
		}
	})
}

func ownReactiveDatabase(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	shared, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("projects_test_reactive_%d", time.Now().UnixNano())
	if _, err := shared.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Logf("sharing the test database (CREATE DATABASE: %v)", err)
		t.Cleanup(shared.Close)
		return shared
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = shared.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name)
		shared.Close()
	})
	return pool
}

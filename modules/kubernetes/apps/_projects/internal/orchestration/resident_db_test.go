package orchestration_test

// Resident orchestrator (INFRA-37-H) against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set: one resident run per project, wait on
// the orchestration filter, batched agenda wakes, 12h/20-wake rotation,
// board-channel steering and fallback to reactive passes when the run dies.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/mcp"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

type residentResolver struct{ available bool }

func (r *residentResolver) TiersWithBudget(context.Context) ([]int, error) {
	if !r.available {
		return []int{}, nil
	}
	return []int{1, 2, 3, 4}, nil
}

func (r *residentResolver) Resolve(context.Context, catalog.Request) (catalog.Choice, error) {
	return catalog.Choice{Backend: "test:orchestrator", ModelID: "test-orch", Tier: 2, Note: "test resolver"}, nil
}

type residentHarness struct {
	t        *testing.T
	ctx      context.Context
	pool     *pgxpool.Pool
	st       *store.Store
	matcher  *subscriptions.Matcher
	action   *orchestration.TriggerAction
	reactor  *orchestration.Reactor
	resolver *residentResolver
	mc       *residentMCP
	now      time.Time
}

func newResidentHarness(t *testing.T, ctx context.Context, pool *pgxpool.Pool) *residentHarness {
	t.Helper()
	st := store.New(pool)
	h := &residentHarness{
		t: t, ctx: ctx, pool: pool, st: st,
		resolver: &residentResolver{available: true},
		now:      time.Now().UTC().Truncate(time.Microsecond),
	}
	h.action = orchestration.NewTriggerAction(st, subscriptions.WakeAction{}, func() time.Time { return h.now })
	h.matcher = subscriptions.NewMatcher(pool, h.action)
	h.reactor = orchestration.NewReactor(st, h.resolver)
	h.reactor.Now = func() time.Time { return h.now }
	h.mc = newResidentMCP(t, st)
	return h
}

func (h *residentHarness) advance(d time.Duration) { h.now = h.now.Add(d) }

func (h *residentHarness) process() {
	h.t.Helper()
	if _, err := h.matcher.ProcessPending(h.ctx); err != nil {
		h.t.Fatalf("ProcessPending: %v", err)
	}
}

func (h *residentHarness) reactorOnce() int {
	h.t.Helper()
	n, err := h.reactor.ProcessOnce(h.ctx)
	if err != nil {
		h.t.Fatalf("ProcessOnce: %v", err)
	}
	return n
}

func (h *residentHarness) newResidentProject(slug, prefix string) model.Project {
	h.t.Helper()
	proj, err := h.st.CreateProject(h.ctx, slug, prefix, "Resident "+slug, "", nil, "", "")
	if err != nil {
		h.t.Fatal(err)
	}
	mode := model.OrchestrationModeResident
	proj, err = h.st.UpdateProject(h.ctx, proj.Slug, store.UpdateProjectParams{OrchestrationMode: &mode})
	if err != nil {
		h.t.Fatal(err)
	}
	if err := orchestration.SyncProjectTriggers(h.ctx, h.st, proj, h.now); err != nil {
		h.t.Fatal(err)
	}
	h.process() // drain setup events now that triggers start at the current tail
	return proj
}

func (h *residentHarness) orchestratorRuns(proj model.Project) []model.AgentRun {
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

func (h *residentHarness) triggerSubs(proj model.Project) []subscriptions.Subscription {
	h.t.Helper()
	subs, err := h.st.ListSubscriptions(h.ctx, store.ListSubscriptionsFilter{
		Project: proj.Slug, Status: subscriptions.StatusOpen, Limit: store.MaxSubscriptionLimit,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	var out []subscriptions.Subscription
	for _, s := range subs {
		if s.OwnerKind == subscriptions.OwnerTrigger && strings.HasPrefix(s.Note, orchestration.TriggerNotePrefix) {
			out = append(out, s)
		}
	}
	return out
}

func (h *residentHarness) pending(projectID string) (count int, due time.Time, deferred bool, ok bool) {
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

func (h *residentHarness) startResidentRun(proj model.Project) model.AgentRun {
	h.t.Helper()
	if n := h.reactorOnce(); n != 1 {
		h.t.Fatalf("reactor queued %d runs for new resident project, want 1", n)
	}
	runs := h.orchestratorRuns(proj)
	if len(runs) != 1 {
		h.t.Fatalf("orchestrator runs = %d, want 1", len(runs))
	}
	run := runs[0]
	if err := h.st.UpdateRunStatus(h.ctx, run.ID, model.RunWorking, "hc", "proj-res", 1, ""); err != nil {
		h.t.Fatal(err)
	}
	run, err := h.st.GetRun(h.ctx, run.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	return run
}

type residentMCP struct {
	t   *testing.T
	srv *mcp.Server
}

func newResidentMCP(t *testing.T, st *store.Store) *residentMCP {
	t.Helper()
	srv := mcp.NewServer(st, nil, lifecycle.New(st, nil), nil, "https://project.example")
	srv.MaxDispatchesPerPass = 6
	srv.MaxConflictFixesPerPass = 2
	return &residentMCP{t: t, srv: srv}
}

func (m *residentMCP) call(caller auth.Caller, name string, args map[string]any) (bool, string, map[string]any) {
	m.t.Helper()
	rawArgs, _ := json.Marshal(args)
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, rawArgs)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	m.srv.HTTPHandler().ServeHTTP(rec, req.WithContext(auth.WithCaller(req.Context(), caller)))
	if rec.Code != http.StatusOK {
		m.t.Fatalf("MCP %s HTTP %d: %s", name, rec.Code, rec.Body.String())
	}
	var rpc struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpc); err != nil {
		m.t.Fatalf("MCP response: %v (%s)", err, rec.Body.String())
	}
	text := ""
	if len(rpc.Result.Content) > 0 {
		text = rpc.Result.Content[0].Text
	}
	var out map[string]any
	if !rpc.Result.IsError {
		_ = json.Unmarshal([]byte(text), &out)
	}
	return rpc.Result.IsError, text, out
}

func residentCaller(run model.AgentRun) auth.Caller {
	return auth.Caller{
		Principal:    model.Principal{ID: "", TrustTier: model.TrustInternal},
		Role:         model.VirtualRole{Name: "orchestrator"},
		ProjectScope: []string{run.ProjectSlug},
		SessionRef:   model.RunSessionRef(run.ID),
	}
}

func TestResidentOrchestrationAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownResidentDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{}); err != nil {
		t.Fatal(err)
	}
	h := newResidentHarness(t, ctx, pool)

	// ── mode resident keeps one orchestrator run, with the Wait prompt ──
	t.Run("one resident run with Wait prompt and orchestration wait", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj := h.newResidentProject("res-one", "RS1")
		run := h.startResidentRun(proj)
		if !run.Resident || run.AssumedRole != "orchestrator" {
			t.Fatalf("resident run = %+v", run)
		}
		if !strings.Contains(run.Prompt, "## 4. Wait") || !strings.Contains(run.Prompt, "do NOT call finish_run") ||
			!strings.Contains(run.Prompt, "wait_for_event") || !strings.Contains(run.Prompt, "orchestration filter") {
			t.Fatalf("resident prompt lacks Wait section:\n%s", run.Prompt)
		}
		// A second tick does not queue a second resident run.
		if n := h.reactorOnce(); n != 0 {
			t.Fatalf("second reactor tick queued %d runs", n)
		}
		if runs := h.orchestratorRuns(proj); len(runs) != 1 {
			t.Fatalf("orchestrator runs = %d, want 1", len(runs))
		}
		// Triggers are installed for the fallback path.
		if subs := h.triggerSubs(proj); len(subs) != len(orchestration.TriggerSpecs(proj.Slug)) {
			t.Fatalf("resident trigger subscriptions = %d, want %d", len(subs), len(orchestration.TriggerSpecs(proj.Slug)))
		}

		// The run waits with wait_for_event on the orchestration filter.
		isErr, text, parked := h.mc.call(residentCaller(run), "wait_for_event", map[string]any{
			"types":   []string{"github.push"}, // ignored: resident uses the orchestration filter
			"timeout": "2h",
		})
		if isErr || parked["parked"] != true {
			t.Fatalf("resident wait_for_event: err=%v %s", isErr, text)
		}
		subID, _ := parked["subscription_id"].(string)
		if subID == "" {
			t.Fatalf("no subscription id: %s", text)
		}
		sub, err := h.st.GetSubscription(ctx, subID)
		if err != nil {
			t.Fatal(err)
		}
		if sub.OwnerKind != subscriptions.OwnerRun || sub.RunID != run.ID || sub.Note != subscriptions.ResidentWaitNote ||
			sub.WhereExpr != orchestration.OrchestrationWhere || sub.Filter.Project != proj.Slug || sub.Recurring {
			t.Fatalf("resident wait subscription = %+v", sub)
		}
		if len(sub.Filter.Types) != len(orchestration.OrchestrationFilter(proj.Slug).Types) {
			t.Fatalf("resident wait types = %v", sub.Filter.Types)
		}
		if err := h.st.UpdateRunStatus(ctx, run.ID, model.RunIdle, "", "", 0, ""); err != nil {
			t.Fatal(err)
		}
		got, _ := h.st.GetRun(ctx, run.ID)
		if got.Status != model.RunWaiting || got.WaitingOn != subscriptions.ResidentWaitNote {
			t.Fatalf("resident run after idle+wait = %+v", got)
		}

		// An event while the resident run is alive wakes it and does not
		// queue a reactive pending agenda (the triggers skip while resident).
		tk, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: "While resident", Status: model.StatusTriage, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		h.process()
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("event while resident run is active queued a reactive agenda")
		}
		got, _ = h.st.GetRun(ctx, run.ID)
		if got.Status != model.RunWaking || !strings.Contains(got.Agenda, tk.Key) {
			t.Fatalf("resident run after event = status %s agenda %s", got.Status, got.Agenda)
		}

		// Events that arrive while the run works (no wait open) are returned
		// immediately as the next agenda batch when it waits again.
		if err := h.st.UpdateRunStatus(ctx, run.ID, model.RunWorking, "", "", 0, ""); err != nil {
			t.Fatal(err)
		}
		tk2, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: "During work", Status: model.StatusTriage, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		h.process()
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("event during work queued a reactive agenda")
		}
		isErr, text, immediate := h.mc.call(residentCaller(run), "wait_for_event", map[string]any{"timeout": "2h"})
		if isErr || immediate["matched"] != true || immediate["parked"] != false {
			t.Fatalf("immediate resident agenda: err=%v %s", isErr, text)
		}
		if agenda, _ := immediate["agenda"].(string); !strings.Contains(agenda, tk2.Key) || !strings.Contains(agenda, events.TypeTicketCreated) {
			t.Fatalf("immediate agenda lacks ticket event: %s", text)
		}
	})

	// ── a burst since the last wake becomes one batched agenda wake ──
	t.Run("wake carries every event since last wake as agenda", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj := h.newResidentProject("res-batch", "RSB")
		run := h.startResidentRun(proj)
		isErr, text, parked := h.mc.call(residentCaller(run), "wait_for_event", map[string]any{"timeout": "2h"})
		if isErr || parked["parked"] != true {
			t.Fatalf("park: err=%v %s", isErr, text)
		}
		if err := h.st.UpdateRunStatus(ctx, run.ID, model.RunIdle, "", "", 0, ""); err != nil {
			t.Fatal(err)
		}
		if got, _ := h.st.GetRun(ctx, run.ID); got.Status != model.RunWaiting {
			t.Fatalf("run not waiting: %s", got.Status)
		}

		t1, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: "Triage me", Status: model.StatusTriage, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		ready, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: "Already ready", Status: model.StatusReady, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		child, err := h.st.CreateRun(ctx, model.AgentRun{
			ProjectID: proj.ID, TicketID: &ready.ID, AssumedRole: "worker",
			Backend: "test:worker", Prompt: "work", Status: model.RunWorking,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.st.CloseRun(ctx, child.ID, model.RunFinished, model.OutcomeDone, "child done", ""); err != nil {
			t.Fatal(err)
		}
		if _, err := h.st.AppendMessage(ctx, model.ChannelMessage{
			OwnerType: model.OwnerProject, OwnerID: proj.ID, Source: "discord",
			AuthorDisplay: "Operator", TrustTier: model.TrustOperator, Content: "check the board",
		}); err != nil {
			t.Fatal(err)
		}
		// An orchestrator's own echo is filtered by the loop guard.
		echo, err := h.st.CreateTicket(auth.WithCaller(ctx, auth.Caller{
			Principal:  model.Principal{TrustTier: model.TrustInternal},
			SessionRef: model.RunSessionRef(run.ID),
		}), store.CreateTicketParams{
			ProjectID: proj.ID, Title: "Echo", Status: model.StatusTriage, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		h.process()

		got, err := h.st.GetRun(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != model.RunWaking || got.WakeCount != 1 {
			t.Fatalf("run after burst wake: status=%s wakes=%d", got.Status, got.WakeCount)
		}
		if !strings.Contains(got.Agenda, t1.Key) || !strings.Contains(got.Agenda, ready.Key) ||
			!strings.Contains(got.Agenda, events.TypeRunFinished) || !strings.Contains(got.Agenda, events.TypeMessagePosted) {
			t.Fatalf("batched agenda lacks events:\n%s", got.Agenda)
		}
		if strings.Contains(got.Agenda, echo.Key) {
			t.Fatalf("agenda included orchestrator echo:\n%s", got.Agenda)
		}
		steering, err := h.st.ListRunSteering(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(steering) != 1 || steering[0].Kind != model.SteeringKindWake ||
			!strings.Contains(steering[0].Message, "Resident orchestrator wake 1 of 20") ||
			!strings.Contains(steering[0].Message, t1.Key) ||
			!strings.Contains(steering[0].Message, events.TypeRunFinished) ||
			!strings.Contains(steering[0].Message, events.TypeMessagePosted) {
			t.Fatalf("resident wake steering = %+v", steering)
		}
		if strings.Contains(steering[0].Message, "Triage me") || strings.Contains(steering[0].Message, "check the board") {
			t.Fatalf("resident wake leaked free text:\n%s", steering[0].Message)
		}
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("resident wake left a reactive pending agenda")
		}
	})

	// ── board-channel steering lands in a waiting resident run ──
	t.Run("board-channel steering lands in the resident run", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj := h.newResidentProject("res-steer", "RSS")
		run := h.startResidentRun(proj)
		isErr, text, parked := h.mc.call(residentCaller(run), "wait_for_event", map[string]any{"timeout": "2h"})
		if isErr || parked["parked"] != true {
			t.Fatalf("park: err=%v %s", isErr, text)
		}
		if err := h.st.UpdateRunStatus(ctx, run.ID, model.RunIdle, "", "", 0, ""); err != nil {
			t.Fatal(err)
		}
		// What the Discord bot does for an operator board-channel message:
		// EnqueueSteering on the active no-ticket orchestrator run.
		sm, err := h.st.EnqueueSteering(ctx, run.ID, "op-discord", model.SteerQueue, "check the board")
		if err != nil {
			t.Fatal(err)
		}
		if sm.Kind != model.SteeringKindWake || sm.Message != "check the board" {
			t.Fatalf("board steering row = %+v", sm)
		}
		got, _ := h.st.GetRun(ctx, run.ID)
		if got.Status != model.RunWaking {
			t.Fatalf("steered resident run status = %s, want waking", got.Status)
		}

		// A board-channel operator message.posted event also wakes a parked
		// resident run with the message as part of its agenda.
		proj2 := h.newResidentProject("res-steer2", "RSS2")
		run2 := h.startResidentRun(proj2)
		if isErr, text, parked := h.mc.call(residentCaller(run2), "wait_for_event", map[string]any{"timeout": "2h"}); isErr || parked["parked"] != true {
			t.Fatalf("park2: err=%v %s", isErr, text)
		}
		if err := h.st.UpdateRunStatus(ctx, run2.ID, model.RunIdle, "", "", 0, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := h.st.AppendMessage(ctx, model.ChannelMessage{
			OwnerType: model.OwnerProject, OwnerID: proj2.ID, Source: "discord",
			AuthorDisplay: "Operator", TrustTier: model.TrustOperator, Content: "steer by event",
		}); err != nil {
			t.Fatal(err)
		}
		h.process()
		got2, _ := h.st.GetRun(ctx, run2.ID)
		if got2.Status != model.RunWaking || !strings.Contains(got2.Agenda, events.TypeMessagePosted) ||
			!strings.Contains(got2.Agenda, "owner=project") {
			t.Fatalf("board message event did not land: status=%s agenda=%s", got2.Status, got2.Agenda)
		}
	})

	// ── a wait timeout wakes the resident run and counts as a wake ──
	t.Run("wait timeout wakes resident", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj := h.newResidentProject("res-timeout", "RST")
		run := h.startResidentRun(proj)
		isErr, text, parked := h.mc.call(residentCaller(run), "wait_for_event", map[string]any{"timeout": "2h"})
		if isErr || parked["parked"] != true {
			t.Fatalf("park: err=%v %s", isErr, text)
		}
		if err := h.st.UpdateRunStatus(ctx, run.ID, model.RunIdle, "", "", 0, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE event_subscriptions SET expires_at = now() - interval '1 second' WHERE owner_kind = 'run' AND run_id = $1 AND status = 'open'`, run.ID); err != nil {
			t.Fatal(err)
		}
		h.process()
		got, _ := h.st.GetRun(ctx, run.ID)
		if got.Status != model.RunWaking || got.WakeCount != 1 {
			t.Fatalf("run after wait timeout: status=%s wakes=%d", got.Status, got.WakeCount)
		}
		steering, err := h.st.ListRunSteering(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(steering) != 1 || steering[0].Kind != model.SteeringKindWake || !strings.Contains(steering[0].Message, "wait timed out") {
			t.Fatalf("timeout wake = %+v", steering)
		}
	})

	// ── 12h lifetime rotation queues a fresh resident run with pending agenda ──
	t.Run("12h rotation finishes old run and queues new one", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj := h.newResidentProject("res-12h", "RS12")
		run := h.startResidentRun(proj)
		isErr, text, parked := h.mc.call(residentCaller(run), "wait_for_event", map[string]any{"timeout": "2h"})
		if isErr || parked["parked"] != true {
			t.Fatalf("park: err=%v %s", isErr, text)
		}
		if err := h.st.UpdateRunStatus(ctx, run.ID, model.RunIdle, "", "", 0, ""); err != nil {
			t.Fatal(err)
		}
		// An event since the last wake belongs in the replacement's agenda.
		tk, err := h.st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: "Pending for new run", Status: model.StatusTriage, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET started_at = $2, created_at = $2 WHERE id = $1`, run.ID, h.now.Add(-orchestration.ResidentMaxLifetime-time.Minute)); err != nil {
			t.Fatal(err)
		}
		if n := h.reactorOnce(); n != 1 {
			t.Fatalf("reactor rotated %d runs, want 1", n)
		}
		old, _ := h.st.GetRun(ctx, run.ID)
		if old.Status != model.RunFinished || old.Outcome != model.OutcomeDone || !strings.Contains(old.OutcomeSummary, "after 12h") {
			t.Fatalf("old resident run = status %s outcome %s summary %q", old.Status, old.Outcome, old.OutcomeSummary)
		}
		runs := h.orchestratorRuns(proj)
		if len(runs) != 2 {
			t.Fatalf("orchestrator runs = %d, want 2", len(runs))
		}
		newRun := runs[0]
		if newRun.ID == run.ID || !newRun.Resident || newRun.Status != model.RunQueued || newRun.WakeCount != 0 {
			t.Fatalf("new resident run = %+v", newRun)
		}
		if !strings.Contains(newRun.Agenda, tk.Key) || !strings.Contains(newRun.Prompt, "## 4. Wait") {
			t.Fatalf("new resident run lacks carried agenda or Wait section: agenda=%s prompt=%s", newRun.Agenda, newRun.Prompt)
		}
		h.process()
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("rotation left a reactive pending agenda")
		}
	})

	// ── 20-wake rotation on the next wait queues a fresh resident run ──
	t.Run("20 wakes rotation on wait_for_event", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj := h.newResidentProject("res-20w", "RS20")
		run := h.startResidentRun(proj)
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET wake_count = $2 WHERE id = $1`, run.ID, orchestration.ResidentMaxWakes); err != nil {
			t.Fatal(err)
		}
		run, _ = h.st.GetRun(ctx, run.ID)
		isErr, text, rotated := h.mc.call(residentCaller(run), "wait_for_event", map[string]any{"timeout": "2h"})
		if isErr || rotated["rotated"] != true || rotated["parked"] != false {
			t.Fatalf("20-wake rotation: err=%v %s", isErr, text)
		}
		old, _ := h.st.GetRun(ctx, run.ID)
		if old.Status != model.RunFinished || !strings.Contains(old.OutcomeSummary, "after 20 wakes") {
			t.Fatalf("old run after 20 wakes = status %s summary %q", old.Status, old.OutcomeSummary)
		}
		runs := h.orchestratorRuns(proj)
		if len(runs) != 2 || !runs[0].Resident || runs[0].Status != model.RunQueued || runs[0].WakeCount != 0 {
			t.Fatalf("replacement after 20 wakes: %+v", runs)
		}
	})

	// ── resident run death falls back to reactive passes, then heals ──
	t.Run("fallback to reactive passes when resident run dies", func(t *testing.T) {
		h.t = t
		h.now = time.Now().UTC().Truncate(time.Microsecond)
		proj := h.newResidentProject("res-fallback", "RSF")
		run := h.startResidentRun(proj)
		// A resident run that finishes itself (finish_run carries its run id
		// as caused_by_run_id) must still trigger the fallback, unlike an
		// ordinary orchestrator pass's own finish.
		runCtx := auth.WithCaller(ctx, auth.Caller{
			Principal:  model.Principal{TrustTier: model.TrustInternal},
			SessionRef: model.RunSessionRef(run.ID),
		})
		if _, err := h.st.CloseRun(runCtx, run.ID, model.RunFinished, model.OutcomeDone, "stopping early", ""); err != nil {
			t.Fatal(err)
		}
		h.process()
		if count, _, _, ok := h.pending(proj.ID); !ok || count != 1 {
			t.Fatalf("after resident death pending: count=%d ok=%v, want 1", count, ok)
		}
		h.advance(orchestration.CoalesceQuiet)
		if n := h.reactorOnce(); n != 1 {
			t.Fatalf("fallback queued %d runs, want 1", n)
		}
		runs := h.orchestratorRuns(proj)
		if len(runs) != 2 {
			t.Fatalf("orchestrator runs after fallback = %d, want 2", len(runs))
		}
		fallback := runs[0]
		if fallback.Resident || strings.Contains(fallback.Prompt, "## 4. Wait") {
			t.Fatalf("fallback pass should be a one-shot reactive pass: %+v", fallback)
		}
		if !strings.Contains(fallback.Agenda, events.TypeRunFinished) {
			t.Fatalf("fallback agenda lacks the death event:\n%s", fallback.Agenda)
		}
		if _, _, _, ok := h.pending(proj.ID); ok {
			t.Fatal("fallback pass did not clear pending agenda")
		}
		// Once the fallback pass ends, a fresh resident run is started.
		fallbackCtx := auth.WithCaller(ctx, auth.Caller{
			Principal:  model.Principal{TrustTier: model.TrustInternal},
			SessionRef: model.RunSessionRef(fallback.ID),
		})
		if _, err := h.st.CloseRun(fallbackCtx, fallback.ID, model.RunFinished, model.OutcomeDone, "fallback done", ""); err != nil {
			t.Fatal(err)
		}
		h.process()
		if n := h.reactorOnce(); n != 1 {
			t.Fatalf("after fallback finished reactor queued %d runs, want 1", n)
		}
		runs = h.orchestratorRuns(proj)
		if len(runs) != 3 || !runs[0].Resident {
			t.Fatalf("fresh resident run not queued: %+v", runs)
		}
	})
}

func ownResidentDatabase(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	shared, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("projects_test_resident_%d", time.Now().UnixNano())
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

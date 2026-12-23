package subscriptions_test

// Parked runs and wait_for_event (INFRA-37-C) against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set: idle + open wait -> waiting, event ->
// wake steering row + waking, claim serves wakes before queued runs, timeout
// wake, finish cancels subscriptions, lease renewal, lane counts, and the MCP
// wait limits.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/testdb"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/mcp"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

func TestWaitingRunsAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/test", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	lc := lifecycle.New(st, nil)

	principal, err := st.CreatePrincipal(ctx, model.Principal{
		Kind:        model.PrincipalWorkload,
		Issuer:      "https://id.example/realms/test",
		Subject:     "workload:wait-test",
		Azp:         "wait-test",
		DisplayName: "Wait Test Agent",
		TrustTier:   model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, "wait-test", "WAIT", "Wait test", "", &principal.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	newTicket := func(title string) model.Ticket {
		t.Helper()
		tk, err := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: proj.ID, Title: title, Status: model.StatusReady, SourceTrust: model.TrustInternal})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	newRun := func(tk model.Ticket, role, backend string) model.AgentRun {
		t.Helper()
		r, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &tk.ID, AssumedRole: role, Backend: backend, Prompt: "x", Status: model.RunWorking})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	emit := func(ev events.Event) events.Event {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		emitted, err := events.Emit(ctx, tx, ev)
		if err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return emitted
	}
	mcpSrv := mcp.NewServer(st, nil, lc, nil, "https://project.example")
	callTool := func(caller auth.Caller, name string, args map[string]any) (bool, string, map[string]any) {
		t.Helper()
		rawArgs, _ := json.Marshal(args)
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, rawArgs)
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		mcpSrv.HTTPHandler().ServeHTTP(rec, req.WithContext(auth.WithCaller(req.Context(), caller)))
		if rec.Code != http.StatusOK {
			t.Fatalf("MCP %s HTTP %d: %s", name, rec.Code, rec.Body.String())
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
			t.Fatalf("MCP response: %v (%s)", err, rec.Body.String())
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

	matcher := subscriptions.NewMatcher(pool, subscriptions.WakeAction{})
	// Drain events emitted by setup writes so the cursor is current.
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}

	// ── idle + open wait -> waiting; lease renewed; lane freed ──
	t1 := newTicket("waits on CI")
	r1 := newRun(t1, "worker", "qwen:high")
	lease, err := st.ClaimLease(ctx, t1.ID, nil, principal.ID, "Wait Test (worker) "+model.RunSessionRef(r1.ID), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	caller1 := auth.Caller{
		Principal: principal, Role: model.VirtualRole{Name: "worker"},
		ProjectScope: []string{proj.Slug}, SessionRef: model.RunSessionRef(r1.ID),
	}
	isErr, text, parked := callTool(caller1, "wait_for_event", map[string]any{
		"types": []string{"github.check_suite.completed"}, "ticket": t1.Key,
		"timeout": "2h", "note": "CI on my PR", "after_seq": 1,
	})
	if isErr || parked["parked"] != true {
		t.Fatalf("wait_for_event park: err=%v %s", isErr, text)
	}
	subID, _ := parked["subscription_id"].(string)
	if subID == "" {
		t.Fatalf("no subscription id: %s", text)
	}
	sub, err := st.GetSubscription(ctx, subID)
	if err != nil || sub.Status != subscriptions.StatusOpen || sub.OwnerKind != subscriptions.OwnerRun || sub.RunID != r1.ID {
		t.Fatalf("wait subscription: %+v %v", sub, err)
	}

	// Idle with an open wait parks the run.
	if err := st.UpdateRunStatus(ctx, r1.ID, model.RunIdle, "t1", "proj-wait1", 1, ""); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetRun(ctx, r1.ID)
	if err != nil || got.Status != model.RunWaiting || got.WaitStartedAt == nil || got.WaitingOn != "CI on my PR" || got.WaitUntil == nil {
		t.Fatalf("run after idle+wait: %+v %v", got, err)
	}
	lease2, err := st.GetActiveLease(ctx, t1.ID)
	if err != nil {
		t.Fatalf("lease disappeared while waiting: %v", err)
	}
	if !lease2.ExpiresAt.After(lease.ExpiresAt) {
		t.Fatalf("lease not extended while waiting: %v -> %v", lease.ExpiresAt, lease2.ExpiresAt)
	}
	// The ticket's projection carries the wait too.
	kt, _ := st.GetTicketByKey(ctx, t1.Key)
	if kt.WaitingOn != "CI on my PR" || kt.WaitUntil == nil {
		t.Fatalf("ticket wait projection: %+v", kt)
	}

	// Lane accounting leaves the waiting run out.
	backends, err := st.LaunchedRunBackends(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(backends) != 0 {
		t.Fatalf("waiting run holds a lane: %v", backends)
	}
	// Another working run on a different backend does count.
	tLane := newTicket("working lane")
	rLane := newRun(tLane, "worker", "pi:claude-bridge/claude-opus-5-5:high")
	backends, _ = st.LaunchedRunBackends(ctx)
	if len(backends) != 1 || backends[0] != rLane.Backend {
		t.Fatalf("lane backends with waiting + working: %v", backends)
	}
	if _, err := st.CloseRun(ctx, rLane.ID, model.RunFinished, model.OutcomeDone, "done", ""); err != nil {
		t.Fatal(err)
	}

	// A second wait of the same run that the same event also matches.
	isErr, text, parked2 := callTool(caller1, "wait_for_event", map[string]any{
		"types": []string{"github.check_suite.*"}, "timeout": "2h", "after_seq": 1,
	})
	if isErr || parked2["parked"] != true {
		t.Fatalf("second wait: err=%v %s", isErr, text)
	}
	subID2, _ := parked2["subscription_id"].(string)
	// Backdate the wait so waited_seconds can be checked after the wake.
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET wait_started_at = now() - interval '15 seconds' WHERE id = $1`, r1.ID); err != nil {
		t.Fatal(err)
	}
	ev1 := emit(events.Event{
		Type: events.TypeGithubCheckSuiteCompleted, Source: events.SourceGitHub,
		ProjectID: proj.ID, TicketID: t1.ID, Subject: t1.Key,
		TrustTier: model.TrustInternal,
		Data:      events.CheckData{Name: "ci", Conclusion: "failure", HeadSHA: "abc123"},
	})
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	sub, _ = st.GetSubscription(ctx, subID)
	if sub.Status != subscriptions.StatusFired || sub.FiredSeq == nil || *sub.FiredSeq != ev1.Seq {
		t.Fatalf("subscription after match: %+v", sub)
	}
	got, _ = st.GetRun(ctx, r1.ID)
	if got.Status != model.RunWaking || got.WaitStartedAt != nil || got.WaitedSeconds < 15 {
		t.Fatalf("run after match: status=%s wait_started=%v waited=%d", got.Status, got.WaitStartedAt, got.WaitedSeconds)
	}
	// Both waits fired, but the run is woken once for the one event.
	if sub2, _ := st.GetSubscription(ctx, subID2); sub2.Status != subscriptions.StatusFired {
		t.Fatalf("second wait after match: %+v", sub2)
	}
	steering, err := st.ListRunSteering(ctx, r1.ID)
	if err != nil || len(steering) != 1 {
		t.Fatalf("wake steering rows (one per event): %+v %v", steering, err)
	}
	var woken int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE type = $1 AND run_id = $2`, events.TypeRunWoken, r1.ID).Scan(&woken); err != nil || woken != 1 {
		t.Fatalf("run.woken events: %d %v", woken, err)
	}
	wake := steering[0]
	if wake.Kind != model.SteeringKindWake || wake.Status != "pending" || !strings.Contains(wake.Message, "github.check_suite.completed") ||
		!strings.Contains(wake.Message, t1.Key) || !strings.Contains(wake.Message, "conclusion=failure") ||
		!strings.Contains(wake.Message, fmt.Sprintf("event seq %d", ev1.Seq)) {
		t.Fatalf("wake steering row: %+v", wake)
	}

	// ── wake order: the waking run is claimed before a queued run ──
	tq := newTicket("queued work")
	rq, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &tq.ID, AssumedRole: "worker", Backend: "qwen:high", Prompt: "queued"})
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := st.ClaimNextQueuedRun(ctx, func(string) bool { return true })
	if err != nil || claimed.ID != r1.ID || claimed.Status != model.RunWorking {
		t.Fatalf("claim did not serve wake first: %+v %v", claimed, err)
	}
	next, err := st.ClaimNextQueuedRun(ctx, func(string) bool { return true })
	if err != nil || next.ID != rq.ID {
		t.Fatalf("queued run after wake: %+v %v", next, err)
	}

	// ── timeout wake ──
	t2 := newTicket("times out")
	r2 := newRun(t2, "worker", "qwen:high")
	sub2, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: proj.ID, OwnerKind: subscriptions.OwnerRun, RunID: r2.ID,
		Filter:    subscriptions.Filter{Types: []string{"github.pull_request.closed"}},
		CreatedBy: principal.ID, ExpiresAt: time.Now().Add(time.Hour), Note: "PR closed",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRunStatus(ctx, r2.ID, model.RunIdle, "t2", "proj-wait2", 1, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetRun(ctx, r2.ID); got.Status != model.RunWaiting {
		t.Fatalf("timeout run not waiting: %s", got.Status)
	}
	if _, err := pool.Exec(ctx, `UPDATE event_subscriptions SET expires_at = now() - interval '1 second' WHERE id = $1`, sub2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	sub2, _ = st.GetSubscription(ctx, sub2.ID)
	if sub2.Status != subscriptions.StatusExpired {
		t.Fatalf("timed-out subscription: %+v", sub2)
	}
	got2, _ := st.GetRun(ctx, r2.ID)
	if got2.Status != model.RunWaking {
		t.Fatalf("timeout did not wake the run: %s", got2.Status)
	}
	st2, _ := st.ListRunSteering(ctx, r2.ID)
	if len(st2) != 1 || st2[0].Kind != model.SteeringKindWake || !strings.Contains(st2[0].Message, "timed out") {
		t.Fatalf("timeout wake row: %+v", st2)
	}

	// ── finish cancels the run's open subscriptions ──
	t3 := newTicket("finishes while waiting")
	r3 := newRun(t3, "worker", "qwen:high")
	var subs3 []subscriptions.Subscription
	for _, typ := range []string{"test.one", "test.two"} {
		sub, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
			ProjectID: proj.ID, OwnerKind: subscriptions.OwnerRun, RunID: r3.ID,
			Filter: subscriptions.Filter{Types: []string{typ}}, CreatedBy: principal.ID,
			ExpiresAt: time.Now().Add(time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
		subs3 = append(subs3, sub)
	}
	if err := st.UpdateRunStatus(ctx, r3.ID, model.RunIdle, "", "", 0, ""); err != nil {
		t.Fatal(err)
	}
	actor := lifecycle.Actor{PrincipalID: &principal.ID, Role: "worker", Display: "Wait Test", Trust: model.TrustInternal}
	if _, _, err := lc.Finish(ctx, r3, actor, model.OutcomeDone, "finished", "", ""); err != nil {
		t.Fatal(err)
	}
	for _, s := range subs3 {
		after, err := st.GetSubscription(ctx, s.ID)
		if err != nil || after.Status != subscriptions.StatusCancelled {
			t.Fatalf("subscription after run end: %+v %v", after, err)
		}
	}

	// ── MCP: existing match returns at once, limits, cancel_wait ──
	t4 := newTicket("existing match")
	r4 := newRun(t4, "worker", "qwen:high")
	caller4 := auth.Caller{
		Principal: principal, Role: model.VirtualRole{Name: "worker"},
		ProjectScope: []string{proj.Slug}, SessionRef: model.RunSessionRef(r4.ID),
	}
	evMatch := emit(events.Event{
		Type: events.TypeGithubPullRequestOpened, Source: events.SourceGitHub,
		ProjectID: proj.ID, TicketID: t4.ID, Subject: t4.Key,
		TrustTier: model.TrustInternal, Data: events.PullRequestData{Number: 7, Branch: "agent/wait-7"},
	})
	// Without a cursor only events from now on match: the one already in
	// the log is history, so the wait parks instead of returning it.
	isErr, text, fresh := callTool(caller4, "wait_for_event", map[string]any{
		"types": []string{"github.pull_request.*"}, "ticket": t4.Key, "timeout": "1h",
	})
	if isErr || fresh["parked"] != true {
		t.Fatalf("no-cursor wait returned an old event: err=%v %s", isErr, text)
	}
	if isErr, text, _ := callTool(caller4, "cancel_wait", map[string]any{"id": fresh["subscription_id"]}); isErr {
		t.Fatalf("cancel no-cursor wait: %s", text)
	}
	isErr, text, matched := callTool(caller4, "wait_for_event", map[string]any{
		"types": []string{"github.pull_request.*"}, "ticket": t4.Key, "timeout": "1h",
		"after_seq": evMatch.Seq - 1,
	})
	if isErr || matched["parked"] != false || matched["matched"] != true {
		t.Fatalf("existing match wait: err=%v %s", isErr, text)
	}
	evMap, _ := matched["event"].(map[string]any)
	if evMap == nil || int64(evMap["seq"].(float64)) != evMatch.Seq {
		t.Fatalf("matched event seq: %v, want %d (%s)", matched["event"], evMatch.Seq, text)
	}
	if id, _ := matched["subscription_id"].(string); id == "" {
		t.Fatalf("no subscription id for existing match: %s", text)
	} else if sub, _ := st.GetSubscription(ctx, id); sub.Status != subscriptions.StatusFired {
		t.Fatalf("existing-match subscription not closed: %+v", sub)
	}

	// Limits: >24h refused for a worker; default timeout is 2h.
	if isErr, text, _ := callTool(caller4, "wait_for_event", map[string]any{
		"types": []string{"test.too.long"}, "timeout": "25h",
	}); !isErr || !strings.Contains(text, "limit") {
		t.Fatalf("25h worker wait accepted: err=%v %s", isErr, text)
	}
	if isErr, text, _ := callTool(caller4, "wait_for_event", map[string]any{
		"types": []string{"test.bad"}, "timeout": "soon",
	}); !isErr {
		t.Fatalf("invalid timeout accepted: %s", text)
	}
	// At most 3 open waits per run.
	var waitIDs []string
	for i := 0; i < model.MaxOpenWaitsPerRun; i++ {
		isErr, text, parked := callTool(caller4, "wait_for_event", map[string]any{
			"types": []string{fmt.Sprintf("test.wait.%d", i)},
		})
		if isErr || parked["parked"] != true {
			t.Fatalf("open wait %d: err=%v %s", i, isErr, text)
		}
		id, _ := parked["subscription_id"].(string)
		waitIDs = append(waitIDs, id)
		if i == 0 {
			until, _ := parked["wait_until"].(string)
			tm, err := time.Parse(time.RFC3339Nano, until)
			if err != nil && until == "" {
				t.Fatalf("no wait_until: %s", text)
			}
			if err == nil {
				if d := time.Until(tm); d < time.Hour || d > 3*time.Hour {
					t.Fatalf("default timeout wait_until = %v (want ~2h)", tm)
				}
			}
		}
	}
	if isErr, text, _ := callTool(caller4, "wait_for_event", map[string]any{
		"types": []string{"test.wait.extra"},
	}); !isErr || !strings.Contains(text, "open waits") {
		t.Fatalf("fourth open wait accepted: err=%v %s", isErr, text)
	}
	// cancel_wait by id, then all remaining.
	if isErr, text, out := callTool(caller4, "cancel_wait", map[string]any{"id": waitIDs[0]}); isErr || out["count"].(float64) != 1 {
		t.Fatalf("cancel_wait id: err=%v %s", isErr, text)
	}
	if sub, _ := st.GetSubscription(ctx, waitIDs[0]); sub.Status != subscriptions.StatusCancelled {
		t.Fatalf("cancelled wait status: %+v", sub)
	}
	if isErr, text, out := callTool(caller4, "cancel_wait", map[string]any{}); isErr || out["count"].(float64) != float64(model.MaxOpenWaitsPerRun-1) {
		t.Fatalf("cancel_wait all: err=%v %s", isErr, text)
	}
	// Orchestrator may wait 7d but not 8d.
	t5 := newTicket("orchestrator waits")
	r5 := newRun(t5, "orchestrator", "qwen:high")
	caller5 := auth.Caller{
		Principal: principal, Role: model.VirtualRole{Name: "orchestrator"},
		ProjectScope: []string{proj.Slug}, SessionRef: model.RunSessionRef(r5.ID),
	}
	if isErr, text, _ := callTool(caller5, "wait_for_event", map[string]any{
		"types": []string{"test.orch"}, "timeout": "8d",
	}); !isErr || !strings.Contains(text, "limit") {
		t.Fatalf("8d orchestrator wait accepted: err=%v %s", isErr, text)
	}
	if isErr, text, parked := callTool(caller5, "wait_for_event", map[string]any{
		"types": []string{"test.orch"}, "timeout": "7d",
	}); isErr || parked["parked"] != true {
		t.Fatalf("7d orchestrator wait: err=%v %s", isErr, text)
	}

	// Above the warm cap, wait_for_event no longer refuses: the runner
	// cold-parks excess parked runs instead (INFRA-37-J).
	for i := 0; i < model.MaxWarmParkedRuns; i++ {
		tw := newTicket(fmt.Sprintf("warm parked %d", i))
		rw := newRun(tw, "worker", "qwen:high")
		if _, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
			ProjectID: proj.ID, OwnerKind: subscriptions.OwnerRun, RunID: rw.ID,
			Filter: subscriptions.Filter{Types: []string{"test.warm"}}, CreatedBy: principal.ID,
			ExpiresAt: time.Now().Add(time.Hour), Note: "warm",
		}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateRunStatus(ctx, rw.ID, model.RunIdle, "tw", "proj-warm", 1, ""); err != nil {
			t.Fatal(err)
		}
		if got, _ := st.GetRun(ctx, rw.ID); got.Status != model.RunWaiting {
			t.Fatalf("warm run %d not waiting: %s", i, got.Status)
		}
	}
	tCap := newTicket("waiting above warm cap")
	rCap := newRun(tCap, "worker", "qwen:high")
	callerCap := auth.Caller{
		Principal: principal, Role: model.VirtualRole{Name: "worker"},
		ProjectScope: []string{proj.Slug}, SessionRef: model.RunSessionRef(rCap.ID),
	}
	if isErr, text, parked := callTool(callerCap, "wait_for_event", map[string]any{
		"types": []string{"test.cap"}, "timeout": "1h",
	}); isErr || parked["parked"] != true {
		t.Fatalf("wait above warm cap refused: err=%v %s", isErr, text)
	}
}

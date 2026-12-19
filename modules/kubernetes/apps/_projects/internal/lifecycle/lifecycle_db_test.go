package lifecycle_test

// Runs against a real PostgreSQL when PROJECTS_TEST_DATABASE_URL is set
// (an empty, throwaway database: it migrates it and writes to it).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/testdb"

	"shamrock.systems/projects/internal/api"
	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/discord"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/mcp"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/runner"
	"shamrock.systems/projects/internal/store"
)

func TestRunLifecycleAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	lc := lifecycle.New(st, nil)

	var herdrID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE azp = 'herdr'`).Scan(&herdrID); err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, "lc-test", "LCT", "LC test", "", nil, "qwen:high", "")
	if err != nil {
		t.Fatal(err)
	}
	newTicket := func(title string) model.Ticket {
		tk, err := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: proj.ID, Title: title, Status: model.StatusReady, SourceTrust: model.TrustInternal})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	newRun := func(tk model.Ticket, backend string) model.AgentRun {
		r, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &tk.ID, AssumedRole: "worker", Backend: backend, Prompt: "x"})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	allow := func(prefixes ...string) func(string) bool {
		return func(b string) bool { return runner.BackendAllowed(b, prefixes) }
	}

	// Claim respects lanes: a strata-only claim must not take a P4000 run.
	t1 := newTicket("worker that reports")
	p4 := newRun(t1, "qwen4:low")
	if _, err := st.ClaimNextQueuedRun(ctx, allow("qwen", "local")); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("strata claim took %v", err)
	}
	claimed, err := st.ClaimNextQueuedRun(ctx, allow("qwen4"))
	if err != nil || claimed.ID != p4.ID || claimed.Status != model.RunBooting {
		t.Fatalf("p4000 claim: %+v %v", claimed, err)
	}
	backends, _ := st.LaunchedRunBackends(ctx)
	if len(backends) != 1 {
		t.Fatalf("launched backends: %v", backends)
	}

	// Heartbeat lists launched runs and stamps the ones the runner names.
	hb, err := st.RunnerHeartbeat(ctx, []string{p4.ID})
	if err != nil || len(hb) != 1 || hb[0].RunnerSeenAt == nil {
		t.Fatalf("heartbeat: %+v %v", hb, err)
	}
	if _, err := st.ClaimLease(ctx, t1.ID, nil, herdrID, "herdr VM (worker) "+model.RunSessionRef(p4.ID), 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTicket(ctx, t1.ID, model.StatusReady, model.StatusInProgress, "", &herdrID, "worker"); err != nil {
		t.Fatal(err)
	}

	// finish_run: closes the run, moves the ticket, releases the lease.
	pr := "https://github.com/ShamrockSystems/infrastructure/pull/999"
	actor := lifecycle.Actor{PrincipalID: &herdrID, Role: "worker", Display: "herdr", Trust: model.TrustInternal}
	if _, _, err := lc.Finish(ctx, claimed, actor, model.OutcomePROpened, "", pr, ""); err == nil {
		t.Fatal("empty summary accepted")
	}
	if _, _, err := lc.Finish(ctx, claimed, actor, model.OutcomePROpened, "did it", "", ""); err == nil {
		t.Fatal("pr_opened without pr_url accepted")
	}
	done, note, err := lc.Finish(ctx, claimed, actor, model.OutcomePROpened, "did it", pr, "")
	if err != nil || done.Status != model.RunFinished || done.Outcome != model.OutcomePROpened || note == "" {
		t.Fatalf("finish: %+v %q %v", done, note, err)
	}
	tk, _ := st.GetTicketByKey(ctx, t1.Key)
	if tk.Status != model.StatusInReview || tk.PRURL != pr {
		t.Fatalf("ticket after finish: %s %q", tk.Status, tk.PRURL)
	}
	if _, err := st.GetActiveLease(ctx, t1.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("lease not released: %v", err)
	}
	// A second closer (the watchdog racing finish_run) is refused.
	if _, err := lc.Abandon(ctx, done, model.RunAbandoned, "late", "", nil); !errors.Is(err, lifecycle.ErrAlreadyClosed) {
		t.Fatalf("second close: %v", err)
	}
	msgs, _ := st.ListMessages(ctx, model.OwnerTicket, t1.ID, 10)
	if len(msgs) != 1 {
		t.Fatalf("finish message count: %d", len(msgs))
	}

	// The worktree sweep found the PR merged: the ticket closes, once.
	if ok, err := lc.MarkMerged(ctx, t1.Key, "https://github.com/ShamrockSystems/infrastructure/pull/1"); err != nil || ok {
		t.Fatalf("another PR's merge closed the ticket: %v %v", ok, err)
	}
	if ok, err := lc.MarkMerged(ctx, t1.Key, pr); err != nil || !ok {
		t.Fatalf("merge: %v %v", ok, err)
	}
	if tk, _ := st.GetTicketByKey(ctx, t1.Key); tk.Status != model.StatusDone || tk.ClosedAt == nil {
		t.Fatalf("ticket after merge: %s", tk.Status)
	}
	if ok, _ := lc.MarkMerged(ctx, t1.Key, pr); ok {
		t.Fatal("merged twice")
	}

	// Projects carry their repository, and runs carry their project's.
	repo := "https://github.com/ShamrockSystems/infrastructure.git"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repo}); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetRun(ctx, claimed.ID); got.RepoURL != repo || got.BaseBranch != "main" {
		t.Fatalf("run repo: %q %q", got.RepoURL, got.BaseBranch)
	}

	// The watchdog closing an unreported run: blocked + needs-triage.
	t2 := newTicket("worker that goes quiet")
	r2 := newRun(t2, "go:deepseek-v4.1-flash:high")
	r2, err = st.ClaimNextQueuedRun(ctx, allow("go:"))
	if err != nil {
		t.Fatal(err)
	}
	_ = st.SetRunNudges(ctx, r2.ID, 2)
	r2, _ = st.GetRun(ctx, r2.ID)
	ab, err := lc.Abandon(ctx, r2, model.RunAbandoned, "it went idle", "last line of output", nil)
	if err != nil || ab.Status != model.RunAbandoned || ab.Outcome != model.OutcomeUnreported || ab.LastError != "it went idle" {
		t.Fatalf("abandon: %+v %v", ab, err)
	}
	tk2, _ := st.GetTicketByKey(ctx, t2.Key)
	if tk2.Status != model.StatusBlocked || len(tk2.Labels) != 1 || tk2.Labels[0] != "needs-triage" {
		t.Fatalf("ticket after abandon: %s %v", tk2.Status, tk2.Labels)
	}

	// Stale sweep: a launched run the runner never reported on.
	t3 := newTicket("runner went away")
	newRun(t3, "qwen:high")
	r3, err := st.ClaimNextQueuedRun(ctx, allow("qwen"))
	if err != nil {
		t.Fatal(err)
	}
	if stale, _ := st.ListStaleRuns(ctx, time.Now().Add(-time.Minute)); len(stale) != 0 {
		t.Fatalf("fresh run listed stale: %v", stale)
	}
	stale, err := st.ListStaleRuns(ctx, time.Now().Add(time.Minute))
	if err != nil || len(stale) != 1 || stale[0].ID != r3.ID {
		t.Fatalf("stale: %+v %v", stale, err)
	}
	// An ended run keeps its status against a late runner update.
	if err := st.UpdateRunStatus(ctx, ab.ID, model.RunIdle, "", "", 3, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetRun(ctx, ab.ID); got.Status != model.RunAbandoned {
		t.Fatalf("late runner update revived an ended run: %s", got.Status)
	}

	// Model selection reads quota probes and active runs from the database.
	cat, err := catalog.Parse([]byte(`{
	  "models": [
	    {"id": "opus", "tier": 4, "backend": "pi:claude-bridge/claude-opus-5-5:high", "quota": "claude", "max_concurrent": 1},
	    {"id": "deepseek", "tier": 2, "backend": "go:deepseek-v4.1-flash:high", "quota": "opencode-go", "max_concurrent": 3}
	  ],
	  "policy": {"orchestrator": "deepseek", "reserve_5h_pct": 80, "pace_slack_pct": 10}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	dp := dispatch.New(st, cat)
	reset := time.Now().Add(2 * time.Hour)
	if err := st.SaveUsage(ctx, []catalog.ProviderUsage{{Provider: "claude", FetchedAt: time.Now(), Windows: []catalog.Window{{Name: "5h", UsedPct: 90, ResetsAt: &reset}}}}); err != nil {
		t.Fatal(err)
	}
	ch, err := dp.Resolve(ctx, catalog.Request{Role: "worker"})
	if err != nil || ch.ModelID != "deepseek" {
		t.Fatalf("claude past its reserve: %+v %v", ch, err)
	}
	if err := st.SaveUsage(ctx, []catalog.ProviderUsage{{Provider: "claude", FetchedAt: time.Now(), Windows: []catalog.Window{{Name: "5h", UsedPct: 10, ResetsAt: &reset}}}}); err != nil {
		t.Fatal(err)
	}
	ch, err = dp.Resolve(ctx, catalog.Request{Role: "worker"})
	if err != nil || ch.ModelID != "opus" {
		t.Fatalf("claude with budget: %+v %v", ch, err)
	}
	// One opus run queued fills its concurrency of 1.
	t4 := newTicket("strong work")
	if _, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &t4.ID, AssumedRole: "worker", Backend: ch.Backend, Prompt: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := dp.Resolve(ctx, catalog.Request{Role: "worker", TierMin: 4}); !errors.Is(err, catalog.ErrNoCapacity) {
		t.Fatalf("opus at its limit: %v", err)
	}
	rep, err := dp.Capacity(ctx)
	if err != nil || len(rep.Models) != 2 || rep.Queued != 1 || len(rep.Providers) != 1 || rep.Unknown[0] != "opencode-go" {
		t.Fatalf("capacity: %+v %v", rep, err)
	}
	if ch, _ := dp.Resolve(ctx, catalog.Request{Role: "orchestrator"}); ch.ModelID != "deepseek" {
		t.Fatalf("orchestrator default: %+v", ch)
	}

	// ── Orchestration: the brief, clarification, reviews and verdicts ──
	brief := func() orchestration.Brief {
		b, err := orchestration.BuildBrief(ctx, st, proj.Slug, time.Hour, 0, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	keys := func(items []orchestration.Item) []string {
		var ks []string
		for _, it := range items {
			ks = append(ks, it.Key)
		}
		return ks
	}
	tri, _ := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: proj.ID, Title: "vague idea", Status: model.StatusTriage, SourceTrust: model.TrustInternal})
	if b := brief(); !containsKey(keys(b.Triage), tri.Key) {
		t.Fatalf("triage ticket missing: %+v", b.Triage)
	}
	// Questions asked: held back until the operator answers.
	if _, err := st.UpdateTicket(ctx, tri.ID, store.UpdateTicketParams{Labels: []string{"needs-info"}, HasLabels: true}, &herdrID, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendMessage(ctx, model.ChannelMessage{OwnerType: model.OwnerTicket, OwnerID: tri.ID, Source: "mcp", AuthorDisplay: "orch", TrustTier: model.TrustInternal, Content: "1. which host?"}); err != nil {
		t.Fatal(err)
	}
	if b := brief(); !containsKey(keys(b.AwaitingOperator), tri.Key) || containsKey(keys(b.Triage), tri.Key) {
		t.Fatalf("unanswered: %+v", b)
	}
	time.Sleep(10 * time.Millisecond)
	if _, err := st.AppendMessage(ctx, model.ChannelMessage{OwnerType: model.OwnerTicket, OwnerID: tri.ID, Source: "discord", AuthorDisplay: "operator", TrustTier: model.TrustOperator, Content: "greennet"}); err != nil {
		t.Fatal(err)
	}
	if b := brief(); !containsKey(keys(b.Answered), tri.Key) {
		t.Fatalf("answered: %+v", b.Answered)
	}

	// A PR in review past the threshold, never reviewed, is stale.
	rv := newTicket("needs review")
	rpr := "https://github.com/ShamrockSystems/infrastructure/pull/555"
	if _, err := st.TransitionTicket(ctx, rv.ID, model.StatusReady, model.StatusInReview, rpr, &herdrID, "worker"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE ticket_events SET created_at = now() - interval '2 hours' WHERE ticket_id = $1`, rv.ID); err != nil {
		t.Fatal(err)
	}
	if b := brief(); !containsKey(keys(b.StaleReviews), rv.Key) {
		t.Fatalf("stale review missing: %+v", b.StaleReviews)
	}
	revRun, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &rv.ID, AssumedRole: "reviewer", Backend: "pi:claude-bridge/claude-opus-5-5:high", Prompt: "review"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetRun(ctx, revRun.ID); got.TicketPRURL != rpr {
		t.Fatalf("review run lacks the ticket's PR: %q", got.TicketPRURL)
	}
	if b := brief(); containsKey(keys(b.StaleReviews), rv.Key) {
		t.Fatal("a ticket with an active review run listed as stale")
	}
	// The reviewer asks for changes: the ticket goes back to ready, labelled.
	revRun.TicketKey = rv.Key
	revRun, _ = st.GetRun(ctx, revRun.ID)
	ractor := lifecycle.Actor{PrincipalID: &herdrID, Role: "reviewer", Display: "herdr", Trust: model.TrustInternal}
	if _, _, err := lc.Finish(ctx, revRun, ractor, model.OutcomeDone, "looks fine", "", ""); err == nil {
		t.Fatal("review finished without a verdict")
	}
	if _, _, err := lc.Finish(ctx, revRun, ractor, model.OutcomeDone, "1. fix the header", "", model.VerdictChangesRequested); err != nil {
		t.Fatal(err)
	}
	rvT, _ := st.GetTicketByKey(ctx, rv.Key)
	if rvT.Status != model.StatusReady || !containsKey(rvT.Labels, "changes-requested") {
		t.Fatalf("after changes requested: %s %v", rvT.Status, rvT.Labels)
	}
	if b := brief(); !containsKey(keys(b.ChangesRequested), rv.Key) || containsKey(keys(b.Ready), rv.Key) {
		t.Fatalf("changes requested not sorted: %+v", b)
	}
	// The fix-up worker delivers: back in review, the review label gone.
	fix, _ := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &rv.ID, AssumedRole: "worker", Backend: "go:deepseek-v4.1-flash:high", Prompt: "fix", ParentRunID: &revRun.ID})
	fix, _ = st.GetRun(ctx, fix.ID)
	if _, _, err := lc.Finish(ctx, fix, actor, model.OutcomePROpened, "fixed", rpr, ""); err != nil {
		t.Fatal(err)
	}
	rvT, _ = st.GetTicketByKey(ctx, rv.Key)
	if rvT.Status != model.StatusInReview || containsKey(rvT.Labels, "changes-requested") {
		t.Fatalf("after fix-up: %s %v", rvT.Status, rvT.Labels)
	}
	if n, _ := st.CountChildRuns(ctx, revRun.ID); n != 1 {
		t.Fatalf("child runs: %d", n)
	}
	// Abandoned work is listed for the orchestrator to look at.
	if b := brief(); !containsKey(keys(b.Unreported), t2.Key) {
		t.Fatalf("unreported missing: %+v", b.Unreported)
	}

	// ── What the web UI relies on ──
	// Updates record what changed.
	ep, err := st.CreateEpic(ctx, proj.ID, "ui", "UI", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	hi, title := "high", "renamed"
	if _, err := st.UpdateTicket(ctx, rv.ID, store.UpdateTicketParams{Priority: &hi, Title: &title, EpicID: &ep.ID}, &herdrID, "operator"); err != nil {
		t.Fatal(err)
	}
	evs, _ := st.ListTicketEvents(ctx, rv.ID)
	last := evs[len(evs)-1] // oldest first
	var payload struct {
		Changes map[string]any `json:"changes"`
	}
	_ = json.Unmarshal(last.Payload, &payload)
	changes := payload.Changes
	if last.Kind != "updated" || changes["priority"] == nil || changes["title"] == nil || changes["epic_id"] == nil || changes["labels"] != nil {
		t.Fatalf("update event changes: %s %s", last.Kind, last.Payload)
	}
	// Run filters: by ticket and by parent.
	if rs, _ := st.ListRunsFiltered(ctx, store.RunFilter{TicketKey: rv.Key}); len(rs) != 2 {
		t.Fatalf("runs for %s: %d", rv.Key, len(rs))
	}
	if rs, _ := st.ListRunsFiltered(ctx, store.RunFilter{ParentID: revRun.ID}); len(rs) != 1 || rs[0].ID != fix.ID {
		t.Fatalf("children of the review: %+v", rs)
	}
	// A queued run is cancelled outright; a claimed one isn't.
	q, _ := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, AssumedRole: "worker", Backend: "qwen:high", Prompt: "x"})
	if got, err := st.CancelQueuedRun(ctx, q.ID, "cancelled"); err != nil || got.Status != model.RunAbandoned {
		t.Fatalf("cancel queued: %+v %v", got, err)
	}
	if _, err := st.CancelQueuedRun(ctx, q.ID, "again"); err != store.ErrConflict {
		t.Fatalf("cancel twice: %v", err)
	}
	// Steering is listed per run.
	if _, err := st.EnqueueSteering(ctx, fix.ID, "", model.SteerQueue, "also fix the docs"); err != nil {
		t.Fatal(err)
	}
	if ms, err := st.ListRunSteering(ctx, fix.ID); err != nil || len(ms) != 1 || ms[0].Message != "also fix the docs" {
		t.Fatalf("steering: %+v %v", ms, err)
	}
	// ── Run activity snapshots (INFRA-23) ──
	tAct := newTicket("worker with activity")
	rAct := newRun(tAct, "qwen:high")
	rAct, err = st.ClaimNextQueuedRun(ctx, allow("qwen"))
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	since := at.Add(-2 * time.Minute)
	act := model.RunActivity{
		V:          model.RunActivityVersion,
		ObservedAt: at,
		Source: model.ActivitySource{
			CLI:        "pi",
			Version:    "1.6.0",
			SessionID:  "sess-1",
			Confidence: model.ConfidenceTranscript,
		},
		State:      model.ActivityWorking,
		StateSince: &since,
		StatusMsg:  "INFRA-23",
		Turn:       7,
		Model:      "claude-opus-5-5",
		Thinking:   "high",
		Current:    model.ActivityCurrent{Kind: model.CurrentTool, Tool: "bash", Summary: "go test ./...", StartedAt: &at},
		Counters:   model.ActivityCounters{ToolCalls: 12, ToolErrors: 1, AssistantMessages: 5, InputTokens: 1000, OutputTokens: 200, CacheReadTokens: 50, ContextPct: 31.5, CostUSD: 0.02},
		Recent: []model.ActivityRecent{
			{At: at, Kind: model.RecentTool, Tool: "edit", Summary: "runner.go", OK: true, MS: 41},
			{At: at, Kind: model.RecentError, Tool: "bash", Summary: "go test", OK: false, MS: 1200},
		},
		LastText: "Pushed the branch.",
	}
	// Storing and reading back the full snapshot.
	stored, err := st.UpdateRunActivity(ctx, rAct.ID, act)
	if err != nil || !stored {
		t.Fatalf("store activity: stored=%v err=%v", stored, err)
	}
	gotAct, err := st.GetRun(ctx, rAct.ID)
	if err != nil || gotAct.Activity == nil {
		t.Fatalf("read activity: %+v err=%v", gotAct.Activity, err)
	}
	ga := gotAct.Activity
	if ga.V != act.V || !ga.ObservedAt.Equal(at) || ga.State != act.State || ga.StatusMsg != act.StatusMsg ||
		ga.Current.Summary != "go test ./..." || ga.Counters.ToolCalls != 12 || ga.Counters.ContextPct != 31.5 ||
		len(ga.Recent) != 2 || ga.LastText != act.LastText ||
		ga.Source.Confidence != model.ConfidenceTranscript {
		t.Fatalf("activity round trip mismatch: %+v", ga)
	}
	if gotAct.ActivityAt == nil || time.Since(*gotAct.ActivityAt) > time.Minute {
		t.Fatalf("activity_at not stamped: %v", gotAct.ActivityAt)
	}
	// The list query returns only the projection, never the full snapshot.
	list, err := st.ListRunsFiltered(ctx, store.RunFilter{TicketKey: tAct.Key})
	if err != nil || len(list) != 1 {
		t.Fatalf("list activity run: %+v err=%v", list, err)
	}
	lr := list[0]
	if lr.Activity != nil || lr.ActivityLine != "go test ./..." || lr.ActivityAt == nil {
		t.Fatalf("list activity projection: %+v", lr)
	}
	// Oversized snapshots are refused, and leave the stored one alone.
	oversize := act
	oversize.LastText = strings.Repeat("x", model.MaxRunActivityBytes+1024)
	if stored, err := st.UpdateRunActivity(ctx, rAct.ID, oversize); stored || !errors.Is(err, store.ErrActivityTooLarge) {
		t.Fatalf("oversize activity: stored=%v err=%v", stored, err)
	}
	if got, _ := st.GetRun(ctx, rAct.ID); got.Activity == nil || got.Activity.LastText != act.LastText {
		t.Fatalf("oversize activity overwrote the stored snapshot: %+v", got.Activity)
	}
	// A snapshot for an ended run is ignored and keeps what it had, and
	// steering still pending when it ended is failed, not left pending.
	if _, err := st.EnqueueSteering(ctx, rAct.ID, "", model.SteerQueue, "never delivered"); err != nil {
		t.Fatal(err)
	}
	if _, err := lc.Abandon(ctx, rAct, model.RunAbandoned, "went idle", "", &act); err != nil {
		t.Fatal(err)
	}
	if ms, err := st.ListRunSteering(ctx, rAct.ID); err != nil || len(ms) != 1 ||
		ms[0].Status != "failed" || ms[0].Error != "run ended before delivery" {
		t.Fatalf("steering after close: %+v %v", ms, err)
	}
	late := act
	late.Current.Summary = "late snapshot"
	if stored, err := st.UpdateRunActivity(ctx, rAct.ID, late); err != nil || stored {
		t.Fatalf("activity on ended run: stored=%v err=%v", stored, err)
	}
	// Closing the run marked its snapshot exited (the runner posts no
	// final one) and kept the last current activity.
	if got, _ := st.GetRun(ctx, rAct.ID); got.Activity == nil || got.Activity.Current.Summary != "go test ./..." ||
		got.Activity.State != model.ActivityExited {
		t.Fatalf("ended run activity: %+v", got.Activity)
	}
	if stored, err := st.UpdateRunActivity(ctx, "missing-run", act); err != nil || stored {
		t.Fatalf("activity on missing run: stored=%v err=%v", stored, err)
	}

	// Bindings can be removed.
	bs, _ := st.ListRoleBindings(ctx)
	if len(bs) == 0 {
		t.Fatal("no bindings seeded")
	}
	if _, err := st.DeleteRoleBinding(ctx, bs[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteRoleBinding(ctx, bs[0].ID); err != store.ErrNotFound {
		t.Fatalf("delete twice: %v", err)
	}
}

// TestMarkMergedWithoutWorktreeAgainstPostgres closes an in_review ticket
// directly from MarkMerged, with no run or worktree involved: the signed (or
// recovered) github.pull_request.closed event is enough to move it to done
// and post the system note once.
func TestMarkMergedWithoutWorktreeAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	lc := lifecycle.New(st, nil)
	suffix := fmt.Sprintf("%06d", time.Now().UnixNano()%1_000_000)
	proj, err := st.CreateProject(ctx, "lc-merge-"+suffix, "M"+suffix, "MarkMerged without worktree", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "merged without a run or worktree", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	const pr = "https://github.com/ShamrockSystems/infrastructure/pull/777"
	tk, err = st.TransitionTicket(ctx, tk.ID, model.StatusReady, model.StatusInReview, pr, nil, "system")
	if err != nil {
		t.Fatal(err)
	}
	if tk.ActiveRunCount != 0 {
		t.Fatalf("test setup has active runs: %+v", tk)
	}
	if ok, err := lc.MarkMerged(ctx, tk.Key, pr); err != nil || !ok {
		t.Fatalf("MarkMerged = %v, %v; want true, nil", ok, err)
	}
	closed, err := st.GetTicketByKey(ctx, tk.Key)
	if err != nil {
		t.Fatal(err)
	}
	if closed.Status != model.StatusDone || closed.ClosedAt == nil {
		t.Fatalf("ticket after MarkMerged = %s (closed %v), want done", closed.Status, closed.ClosedAt != nil)
	}
	msgs, err := st.ListMessages(ctx, model.OwnerTicket, tk.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 || !strings.Contains(msgs[0].Content, "**PR merged:** "+pr) {
		t.Fatalf("merge note = %+v, want one system note", msgs)
	}
	// A second MarkMerged (a replayed delivery) is a no-op on the done ticket.
	if ok, err := lc.MarkMerged(ctx, tk.Key, pr); err != nil || ok {
		t.Fatalf("second MarkMerged = %v, %v; want false, nil", ok, err)
	}
	if msgs, err := st.ListMessages(ctx, model.OwnerTicket, tk.ID, 10); err != nil || len(msgs) != 1 {
		t.Fatalf("notes after second MarkMerged = %d err=%v, want 1", len(msgs), err)
	}
}

// TestSweepRequeuesOrphanedClaims covers the lost-claim case: a booting run
// with no hc terminal, never seen by the runner, still unclaimed after two
// minutes goes back to queued (not blocked); tracked or fresh claims stay.
func TestSweepRequeuesOrphanedClaims(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	lc := lifecycle.New(st, nil)
	proj, err := st.CreateProject(ctx, "lc-sweep-test", "LCS", "Lifecycle sweep test", "", nil, "qwen:high", "")
	if err != nil {
		t.Fatal(err)
	}
	allow := func(b string) bool { return runner.BackendAllowed(b, []string{"qwen"}) }
	newClaimed := func(backend string) model.AgentRun {
		r, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, AssumedRole: "worker", Backend: backend, Prompt: "x"})
		if err != nil {
			t.Fatal(err)
		}
		r, err = st.ClaimNextQueuedRun(ctx, allow)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	backdate := func(id string) {
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET started_at = now() - interval '3 minutes' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}

	orphan := newClaimed("qwen:high")
	backdate(orphan.ID)
	tracked := newClaimed("qwen:high")
	backdate(tracked.ID)
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET hc_addr = 't1', hc_name = 'proj-tracked' WHERE id = $1`, tracked.ID); err != nil {
		t.Fatal(err)
	}
	seen := newClaimed("qwen:high")
	backdate(seen.ID)
	if _, err := st.RunnerHeartbeat(ctx, []string{seen.ID}); err != nil {
		t.Fatal(err)
	}
	fresh := newClaimed("qwen:high")

	lc.SweepOnce(ctx)

	got, err := st.GetRun(ctx, orphan.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.RunQueued || got.StartedAt != nil || got.HCAddr != "" || got.HCName != "" || got.RunnerSeenAt != nil {
		t.Fatalf("orphaned claim not requeued: status=%s started=%v hc=%q/%q seen=%v", got.Status, got.StartedAt, got.HCAddr, got.HCName, got.RunnerSeenAt)
	}
	for _, id := range []string{tracked.ID, seen.ID, fresh.ID} {
		got, err := st.GetRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != model.RunBooting {
			t.Fatalf("run %s should stay booting, got %s", id, got.Status)
		}
	}
	// Requeued means takeable again, not blocked waiting for triage.
	again, err := st.ClaimNextQueuedRun(ctx, allow)
	if err != nil || again.ID != orphan.ID || again.Status != model.RunBooting {
		t.Fatalf("requeued claim not reclaimable: %+v %v", again, err)
	}
}

// TestCloseAtomicAndRetryIdempotentAgainstPostgres covers INFRA-66 against a
// real PostgreSQL: a close whose ticket effects fail commits nothing and a
// retry applies close + ticket effects + message atomically; a retried
// finish_run with the same outcome/summary succeeds idempotently while a
// different report or a watchdog-closed run reports the actual final state;
// and a retried runner abandon returns the final closed status, not the
// pre-close active status.
func TestCloseAtomicAndRetryIdempotentAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	const issuer = "https://id.example/realms/x"
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: issuer, OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	lc := lifecycle.New(st, nil)

	var herdrID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE azp = 'herdr'`).Scan(&herdrID); err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, "lc-atomic", "LCA", "LC atomic test", "", nil, "qwen4:high", "")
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
	// claimRun creates a run and claims it through the queue on the qwen4
	// lane (no other test leaves a queued qwen4 run behind).
	claimRun := func(tk model.Ticket, role string) model.AgentRun {
		t.Helper()
		r, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &tk.ID, AssumedRole: role, Backend: "qwen4:atomic", Prompt: "x"})
		if err != nil {
			t.Fatal(err)
		}
		claimed, err := st.ClaimNextQueuedRun(ctx, func(b string) bool { return runner.BackendAllowed(b, []string{"qwen4"}) })
		if err != nil {
			t.Fatal(err)
		}
		if claimed.ID != r.ID {
			t.Fatalf("claimed run %s, want %s", claimed.ID, r.ID)
		}
		return claimed
	}
	actor := lifecycle.Actor{PrincipalID: &herdrID, Role: "worker", Display: "herdr VM", Trust: model.TrustInternal}
	eventCount := func(ticketID string) int {
		t.Helper()
		evs, err := st.ListTicketEvents(ctx, ticketID)
		if err != nil {
			t.Fatal(err)
		}
		return len(evs)
	}
	messageCount := func(ticketID string) int {
		t.Helper()
		msgs, err := st.ListMessages(ctx, model.OwnerTicket, ticketID, 50)
		if err != nil {
			t.Fatal(err)
		}
		return len(msgs)
	}

	// ── An interrupted close rolls back whole; the retry applies it once. ──
	t1 := newTicket("close interrupted before ticket effects")
	r1 := claimRun(t1, "worker")
	if _, err := st.ClaimLease(ctx, t1.ID, nil, herdrID, "herdr VM (worker) "+model.RunSessionRef(r1.ID), 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTicket(ctx, t1.ID, model.StatusReady, model.StatusInProgress, "", &herdrID, "worker"); err != nil {
		t.Fatal(err)
	}
	eventsBefore := eventCount(t1.ID)
	crash := errors.New("injected crash after a partial ticket effect")
	_, err = st.CloseRunWithEffects(ctx, r1.ID, model.RunFinished, model.OutcomePROpened, "did it", "", func(ctx context.Context, tx *store.Tx, closed model.AgentRun) error {
		// Simulate a close whose effects start writing and then the server is
		// killed: the rollback must take the run update and the partial
		// ticket/label write with it.
		if _, err := tx.UpdateTicket(ctx, t1.ID, store.UpdateTicketParams{Labels: []string{"partial"}, HasLabels: true}, &herdrID, "worker"); err != nil {
			return err
		}
		return crash
	})
	if err == nil || !strings.Contains(err.Error(), crash.Error()) {
		t.Fatalf("interrupted close: %v", err)
	}
	if got, _ := st.GetRun(ctx, r1.ID); !got.Status.IsActive() || got.Outcome != "" || got.OutcomeSummary != "" {
		t.Fatalf("rollback left a closed run: %+v", got)
	}
	if got, _ := st.GetTicketByKey(ctx, t1.Key); got.Status != model.StatusInProgress || len(got.Labels) != 0 {
		t.Fatalf("rollback left partial ticket effects: %s %v", got.Status, got.Labels)
	}
	if _, err := st.GetActiveLease(ctx, t1.ID); err != nil {
		t.Fatalf("rollback released the lease: %v", err)
	}
	if got := eventCount(t1.ID); got != eventsBefore {
		t.Fatalf("rollback left ticket events: %d, want %d", got, eventsBefore)
	}
	if got := messageCount(t1.ID); got != 0 {
		t.Fatalf("rollback posted messages: %d", got)
	}
	// The retry commits the close and every ticket effect together, then posts.
	pr1 := "https://github.com/ShamrockSystems/infrastructure/pull/661"
	r1, _ = st.GetRun(ctx, r1.ID)
	done, note, err := lc.Finish(ctx, r1, actor, model.OutcomePROpened, "did it", pr1, "")
	if err != nil || done.Status != model.RunFinished || done.Outcome != model.OutcomePROpened || note == "" {
		t.Fatalf("retry finish: %+v %q %v", done, note, err)
	}
	if got, _ := st.GetTicketByKey(ctx, t1.Key); got.Status != model.StatusInReview || got.PRURL != pr1 || len(got.Labels) != 0 {
		t.Fatalf("ticket after retry finish: %s %q %v", got.Status, got.PRURL, got.Labels)
	}
	if _, err := st.GetActiveLease(ctx, t1.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("retry did not release the lease: %v", err)
	}
	if got := eventCount(t1.ID); got != eventsBefore+1 {
		t.Fatalf("retry ticket events: %d, want %d", got, eventsBefore+1)
	}
	if got := messageCount(t1.ID); got != 1 {
		t.Fatalf("retry messages: %d, want 1", got)
	}

	// ── Double finish_run over MCP: same report is idempotent, different ──
	// report or watchdog close reports the actual final status/outcome.
	t2 := newTicket("finish_run retried")
	r2 := claimRun(t2, "worker")
	if _, err := st.ClaimLease(ctx, t2.ID, nil, herdrID, "herdr VM (worker) "+model.RunSessionRef(r2.ID), 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTicket(ctx, t2.ID, model.StatusReady, model.StatusInProgress, "", &herdrID, "worker"); err != nil {
		t.Fatal(err)
	}
	mcpSrv := mcp.NewServer(st, nil, lc, nil, "https://project.shamrock.systems")
	callFinish := func(runID, outcome, summary, prURL string) (bool, string) {
		t.Helper()
		handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			caller := auth.Caller{
				Principal:    model.Principal{ID: herdrID, DisplayName: "herdr VM", TrustTier: model.TrustInternal},
				Role:         model.VirtualRole{Name: "worker"},
				ProjectScope: []string{proj.Slug},
				SessionRef:   model.RunSessionRef(runID),
			}
			mcpSrv.HTTPHandler().ServeHTTP(w, req.WithContext(auth.WithCaller(req.Context(), caller)))
		})
		args, _ := json.Marshal(map[string]string{"outcome": outcome, "summary": summary, "pr_url": prURL})
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"finish_run","arguments":` + string(args) + `}}`
		return callMCPTool(t, handler, body)
	}
	pr2 := "https://github.com/ShamrockSystems/infrastructure/pull/662"
	isErr, text := callFinish(r2.ID, "pr_opened", "opened the PR", pr2)
	if isErr || !strings.Contains(text, `"status": "finished"`) || !strings.Contains(text, `"outcome": "pr_opened"`) {
		t.Fatalf("first finish_run: err=%v %s", isErr, text)
	}
	t2Events, t2Msgs := eventCount(t2.ID), messageCount(t2.ID)
	t2Before, _ := st.GetTicketByKey(ctx, t2.Key)
	// Same outcome and summary: idempotent success, no duplicate effects.
	isErr, text = callFinish(r2.ID, "pr_opened", "opened the PR", pr2)
	if isErr || !strings.Contains(text, `"idempotent": true`) || !strings.Contains(text, `"status": "finished"`) || !strings.Contains(text, `"outcome": "pr_opened"`) {
		t.Fatalf("idempotent finish_run: err=%v %s", isErr, text)
	}
	if got := eventCount(t2.ID); got != t2Events {
		t.Fatalf("idempotent finish_run added events: %d, want %d", got, t2Events)
	}
	if got := messageCount(t2.ID); got != t2Msgs {
		t.Fatalf("idempotent finish_run posted messages: %d, want %d", got, t2Msgs)
	}
	if got, _ := st.GetTicketByKey(ctx, t2.Key); got.Status != t2Before.Status || got.PRURL != t2Before.PRURL || len(got.Labels) != len(t2Before.Labels) {
		t.Fatalf("idempotent finish_run changed the ticket: %+v, want %+v", got, t2Before)
	}
	// A different report is refused and names the actual final state.
	isErr, text = callFinish(r2.ID, "failed", "something else", "")
	if !isErr || !strings.Contains(text, "status finished") || !strings.Contains(text, "outcome pr_opened") {
		t.Fatalf("different finish_run report: err=%v %s", isErr, text)
	}
	// A run closed by the watchdog reports its actual final status/outcome.
	t3 := newTicket("finished after watchdog close")
	r3 := claimRun(t3, "worker")
	if _, err := lc.Abandon(ctx, r3, model.RunAbandoned, "it went idle", "", nil); err != nil {
		t.Fatal(err)
	}
	isErr, text = callFinish(r3.ID, "done", "late report", "")
	if !isErr || !strings.Contains(text, "status abandoned") || !strings.Contains(text, "outcome unreported") {
		t.Fatalf("finish_run after watchdog: err=%v %s", isErr, text)
	}

	// ── Abandon retry returns the final closed run/status, not the stale pre-close one. ──
	t4 := newTicket("abandon retried")
	r4 := claimRun(t4, "worker")
	if _, err := st.ClaimLease(ctx, t4.ID, nil, herdrID, "herdr VM (worker) "+model.RunSessionRef(r4.ID), 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTicket(ctx, t4.ID, model.StatusReady, model.StatusInProgress, "", &herdrID, "worker"); err != nil {
		t.Fatal(err)
	}
	apiSrv := api.NewInternalServer(st, testWorkloadVerifier{issuer, "workload:herdr", "herdr"}, nil, mcpSrv, lc, nil)
	apiHandler := apiSrv.Handler()
	postAbandon := func(runID string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/runner/runs/"+runID+"/abandon",
			strings.NewReader(`{"status":"abandoned","reason":"it went idle","transcript_tail":""}`))
		req.Header.Set("Authorization", "Bearer test")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		apiHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("abandon HTTP %d: %s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("abandon response: %v (%s)", err, rec.Body.String())
		}
		return out
	}
	first := postAbandon(r4.ID)
	if first["status"] != string(model.RunAbandoned) || first["outcome"] != string(model.OutcomeUnreported) {
		t.Fatalf("first abandon response: %v", first)
	}
	retry := postAbandon(r4.ID)
	if retry["status"] != "ended" || retry["run_status"] != string(model.RunAbandoned) || retry["outcome"] != string(model.OutcomeUnreported) {
		t.Fatalf("abandon retry response (stale status?): %v", retry)
	}
	if final, ok := retry["run"].(map[string]any); !ok || final["status"] != string(model.RunAbandoned) {
		t.Fatalf("abandon retry lacks the final closed run: %v", retry)
	}
	if got, _ := st.GetTicketByKey(ctx, t4.Key); got.Status != model.StatusBlocked || !containsKey(got.Labels, "needs-triage") {
		t.Fatalf("ticket after abandon retry: %s %v", got.Status, got.Labels)
	}
	if _, err := st.GetActiveLease(ctx, t4.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("abandon retry left the lease: %v", err)
	}
	// Abandon retrying after finish_run also reports the final finished state.
	t5 := newTicket("abandon after finish")
	r5 := claimRun(t5, "worker")
	if _, _, err := lc.Finish(ctx, r5, actor, model.OutcomeDone, "done already", "", ""); err != nil {
		t.Fatal(err)
	}
	retry = postAbandon(r5.ID)
	if retry["status"] != "ended" || retry["run_status"] != string(model.RunFinished) || retry["outcome"] != string(model.OutcomeDone) {
		t.Fatalf("abandon after finish response: %v", retry)
	}
	// done without a PR went back to triage for the orchestrator, labelled,
	// not into review where nothing would ever look at it.
	if got, _ := st.GetTicketByKey(ctx, t5.Key); got.Status != model.StatusTriage || !containsKey(got.Labels, lifecycle.LabelAgentDone) {
		t.Fatalf("done without a PR: %s %v", got.Status, got.Labels)
	}
	// With a PR, done still goes to review.
	t6 := newTicket("done with a PR")
	r6 := claimRun(t6, "worker")
	if _, _, err := lc.Finish(ctx, r6, actor, model.OutcomeDone, "opened it", "https://github.com/o/r/pull/66", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetTicketByKey(ctx, t6.Key); got.Status != model.StatusInReview || containsKey(got.Labels, lifecycle.LabelAgentDone) {
		t.Fatalf("done with a PR: %s %v", got.Status, got.Labels)
	}
}

// TestConflictFixLifecycleAndDeltaReviewAgainstPostgres covers INFRA-70-D:
// a conflict-fix run never leaves in_review; failures go manual (label, PR
// reason, one page per ticket/PR); success drops the approval and makes the
// PR a delta stale_review at once; and a fix-up worker on an in_review ticket
// does the same.
func TestConflictFixLifecycleAndDeltaReviewAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	dc := &recordingChannels{st: st}
	lc := lifecycle.New(st, dc)
	var herdrID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE azp = 'herdr'`).Scan(&herdrID); err != nil {
		t.Fatal(err)
	}
	suffix := fmt.Sprintf("%06d", time.Now().UnixNano()%1_000_000)
	slug := "lc-cfd-" + suffix
	proj, err := st.CreateProject(ctx, slug, "C"+suffix, "Conflict fix lifecycle", "", nil, "qwen4:high", "")
	if err != nil {
		t.Fatal(err)
	}
	actor := lifecycle.Actor{PrincipalID: &herdrID, Role: "worker", Display: "herdr VM", Trust: model.TrustInternal}
	mkTicket := func(title string, labels ...string) model.Ticket {
		t.Helper()
		tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: title, Status: model.StatusInReview, Labels: labels, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		pr := fmt.Sprintf("https://github.com/ShamrockSystems/infrastructure/pull/%d", tk.Number)
		tk, err = st.UpdateTicket(ctx, tk.ID, store.UpdateTicketParams{PRURL: &pr}, nil, "test")
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	cfRun := func(tk model.Ticket) model.AgentRun {
		t.Helper()
		r, err := st.CreateRun(ctx, model.AgentRun{
			ProjectID: proj.ID, TicketID: &tk.ID, AssumedRole: "worker",
			Purpose: model.PurposeConflictFix, Backend: "conflictfix-test:cfd", Prompt: "resolve conflicts",
		})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// lastPost is the newest thread post, and whether the operator was
	// paged for it: the thread post itself never pings, a board channel
	// line after it does.
	lastPost := func() (string, bool) {
		t.Helper()
		for i := len(dc.posts) - 1; i >= 0; i-- {
			if dc.posts[i].OwnerType != model.OwnerTicket {
				continue
			}
			if dc.pings[i] {
				t.Fatalf("thread post pinged: %q", dc.texts[i])
			}
			paged := false
			for j := i + 1; j < len(dc.posts); j++ {
				if dc.posts[j].OwnerType == model.OwnerProject && dc.pings[j] {
					paged = true
				}
			}
			return dc.texts[i], paged
		}
		t.Fatal("no thread post recorded")
		return "", false
	}
	truePings := func(from int) int {
		n := 0
		for _, p := range dc.pings[from:] {
			if p {
				n++
			}
		}
		return n
	}

	// Success: stays in_review, drops review-approved/changes-requested, no ping.
	t1 := mkTicket("conflict fix succeeds", "review-approved", "changes-requested")
	r1 := cfRun(t1)
	if _, _, err := lc.Finish(ctx, r1, actor, model.OutcomePROpened, "rebased onto origin/main; resolved AGENTS.md", t1.PRURL, ""); err != nil {
		t.Fatal(err)
	}
	g1, _ := st.GetTicketByKey(ctx, t1.Key)
	if g1.Status != model.StatusInReview || containsKey(g1.Labels, "review-approved") || containsKey(g1.Labels, "changes-requested") {
		t.Fatalf("success ticket: %s %v", g1.Status, g1.Labels)
	}
	if msg, ping := lastPost(); !strings.Contains(msg, "resolved AGENTS.md") || ping {
		t.Fatalf("success post/ping: ping=%v msg=%q", ping, msg)
	}

	// Failure (failed, then blocked on a second run): stays in_review, labels
	// merge-conflict-manual only, records the reason, and pages once per PR.
	t2 := mkTicket("conflict fix fails", "review-approved")
	obs := model.PRObservation{
		TicketKey: t2.Key, URL: t2.PRURL, Number: t2.Number,
		HeadRef: "agent/" + strings.ToLower(t2.Key), HeadSHA: "head1",
		BaseRef: "main", BaseSHA: "base1", Author: "app/shamrock-agents",
		Mergeable: model.MergeableConflicting, ConflictFiles: []string{"AGENTS.md"},
	}
	if res, err := st.RecordPullRequests(ctx, model.PRReport{Project: proj.Slug, PRs: []model.PRObservation{obs}}); err != nil || res.Recorded != 1 {
		t.Fatalf("probe t2: %+v %v", res, err)
	}
	pingBase := len(dc.posts)
	r2 := cfRun(t2)
	if _, _, err := lc.Finish(ctx, r2, actor, model.OutcomeFailed, "both sides changed the same logic", "", ""); err != nil {
		t.Fatal(err)
	}
	g2, _ := st.GetTicketByKey(ctx, t2.Key)
	if g2.Status != model.StatusInReview || !containsKey(g2.Labels, model.LabelMergeConflictManual) ||
		containsKey(g2.Labels, "agent-failed") || containsKey(g2.Labels, "agent-blocked") || containsKey(g2.Labels, "needs-triage") {
		t.Fatalf("failed ticket: %s %v", g2.Status, g2.Labels)
	}
	if msg, ping := lastPost(); !strings.Contains(msg, "both sides changed the same logic") || !ping {
		t.Fatalf("failed post/ping: ping=%v msg=%q", ping, msg)
	}
	if pr, err := st.GetPullRequestForTicket(ctx, t2.ID); err != nil || pr.ManualReason != "both sides changed the same logic" {
		t.Fatalf("manual reason: %+v %v", pr, err)
	}
	// A second failure on the same ticket/PR does not page again.
	r2b := cfRun(t2)
	if _, _, err := lc.Finish(ctx, r2b, actor, model.OutcomeBlocked, "blocked on another PR", "", ""); err != nil {
		t.Fatal(err)
	}
	g2b, _ := st.GetTicketByKey(ctx, t2.Key)
	if g2b.Status != model.StatusInReview || containsKey(g2b.Labels, "agent-blocked") || !containsKey(g2b.Labels, model.LabelMergeConflictManual) {
		t.Fatalf("blocked ticket: %s %v", g2b.Status, g2b.Labels)
	}
	if msg, ping := lastPost(); !strings.Contains(msg, "blocked on another PR") || ping {
		t.Fatalf("second failure post/ping: ping=%v msg=%q", ping, msg)
	}
	if n := truePings(pingBase); n != 1 {
		t.Fatalf("operator paged %d times for one ticket/PR, want 1", n)
	}

	// Unreported (watchdog abandon): also manual, no needs-triage, one page.
	t3 := mkTicket("conflict fix goes quiet")
	r3 := cfRun(t3)
	if _, err := lc.Abandon(ctx, r3, model.RunAbandoned, "it went idle", "", nil); err != nil {
		t.Fatal(err)
	}
	g3, _ := st.GetTicketByKey(ctx, t3.Key)
	if g3.Status != model.StatusInReview || !containsKey(g3.Labels, model.LabelMergeConflictManual) || containsKey(g3.Labels, "needs-triage") {
		t.Fatalf("unreported ticket: %s %v", g3.Status, g3.Labels)
	}
	if msg, ping := lastPost(); !strings.Contains(msg, "it went idle") || !ping {
		t.Fatalf("unreported post/ping: ping=%v msg=%q", ping, msg)
	}

	// needs_info stays as today: needs-info label, no manual label.
	t4 := mkTicket("conflict fix asks")
	r4 := cfRun(t4)
	if _, _, err := lc.Finish(ctx, r4, actor, model.OutcomeNeedsInfo, "which side should win?", "", ""); err != nil {
		t.Fatal(err)
	}
	g4, _ := st.GetTicketByKey(ctx, t4.Key)
	if g4.Status != model.StatusInReview || !containsKey(g4.Labels, "needs-info") || containsKey(g4.Labels, model.LabelMergeConflictManual) {
		t.Fatalf("needs-info ticket: %s %v", g4.Status, g4.Labels)
	}

	// A successful conflict fix after an older review is a delta stale review
	// at once, with the previous review and reviewed head available.
	t6 := mkTicket("rebased PR needs delta review", "review-approved")
	rv, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &t6.ID, AssumedRole: "reviewer",
		Backend: "pi:claude", Prompt: "review", ReviewHeadSHA: "oldreviewedhead",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE agent_runs SET status='finished', outcome='done', outcome_summary='verdict approve: looks good',
		  finished_at=now()-interval '2 hours', reported_at=now()-interval '2 hours', created_at=now()-interval '2 hours'
		WHERE id=$1`, rv.ID); err != nil {
		t.Fatal(err)
	}
	rf := cfRun(t6)
	if _, _, err := lc.Finish(ctx, rf, actor, model.OutcomePROpened, "rebased onto origin/main", t6.PRURL, ""); err != nil {
		t.Fatal(err)
	}
	g6, _ := st.GetTicketByKey(ctx, t6.Key)
	if g6.Status != model.StatusInReview || containsKey(g6.Labels, "review-approved") {
		t.Fatalf("delta ticket: %s %v", g6.Status, g6.Labels)
	}
	b, err := orchestration.BuildBrief(ctx, st, proj.Slug, 24*time.Hour, orchestration.DefaultConflictSettleAfter, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var deltaItem *orchestration.Item
	for i := range b.StaleReviews {
		if b.StaleReviews[i].Key == t6.Key {
			deltaItem = &b.StaleReviews[i]
		}
	}
	if deltaItem == nil || !strings.Contains(deltaItem.Why, "rebased since its last review") {
		t.Fatalf("conflict fix not a delta stale review: %+v", b.StaleReviews)
	}
	delta, ok, err := orchestration.DeltaReviewFor(ctx, st, g6, nil)
	if err != nil || !ok || delta.PreviousReview != "verdict approve: looks good" || delta.ReviewedHead != "oldreviewedhead" {
		t.Fatalf("delta context: %+v ok=%v err=%v", delta, ok, err)
	}
	prompt := orchestration.ReviewPrompt(g6, fmt.Sprint(t6.Number), delta)
	for _, want := range []string{"verdict approve: looks good", "git range-diff oldreviewedhead...HEAD", "delta re-review"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("delta prompt lacks %q:\n%s", want, prompt)
		}
	}

	// A fix-up worker that reports pr_opened on an in_review ticket is also a
	// delta stale review with no 24h wait (today's gap).
	t7 := mkTicket("fix-up on in review")
	rv7, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &t7.ID, AssumedRole: "reviewer",
		Backend: "pi:claude", Prompt: "review",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE agent_runs SET status='finished', outcome='done', outcome_summary='verdict changes_requested: fix it',
		  finished_at=now()-interval '2 hours', reported_at=now()-interval '2 hours', created_at=now()-interval '2 hours'
		WHERE id=$1`, rv7.ID); err != nil {
		t.Fatal(err)
	}
	rw, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &t7.ID, AssumedRole: "worker",
		Backend: "conflictfix-test:cfd", Prompt: "fix review",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := lc.Finish(ctx, rw, actor, model.OutcomePROpened, "addressed the review", t7.PRURL, ""); err != nil {
		t.Fatal(err)
	}
	b, err = orchestration.BuildBrief(ctx, st, proj.Slug, 24*time.Hour, orchestration.DefaultConflictSettleAfter, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range b.StaleReviews {
		if it.Key == t7.Key {
			found = strings.Contains(it.Why, "rebased since its last review")
		}
	}
	if !found {
		t.Fatalf("fix-up worker not a delta stale review: %+v", b.StaleReviews)
	}
}

type testWorkloadVerifier struct{ issuer, subject, azp string }

func (v testWorkloadVerifier) VerifyWorkload(context.Context, string) (string, string, string, error) {
	return v.issuer, v.subject, v.azp, nil
}

type mcpRPCResponse struct {
	Result struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"result"`
	Error any `json:"error"`
}

func callMCPTool(t *testing.T, h http.Handler, body string) (bool, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("mcp HTTP %d: %s", rec.Code, rec.Body.String())
	}
	var rpc mcpRPCResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &rpc); err != nil {
		t.Fatalf("mcp response: %v (%s)", err, rec.Body.String())
	}
	text := ""
	if len(rpc.Result.Content) > 0 {
		text = rpc.Result.Content[0].Text
	}
	return rpc.Result.IsError, text
}

func containsKey(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// recordingChannels is a discord.ChannelManager that records every post it
// is asked to mirror to Discord (and stores it, as the bot does).
type recordingChannels struct {
	st    *store.Store
	posts []discord.PostTarget
	texts []string
	pings []bool
}

func (r *recordingChannels) Enabled() bool { return true }
func (r *recordingChannels) EnsureBoardChannel(context.Context, model.Project) (model.ChannelBinding, error) {
	return model.ChannelBinding{}, nil
}
func (r *recordingChannels) EnsureTicketThread(context.Context, model.Ticket) (model.ChannelBinding, error) {
	return model.ChannelBinding{}, nil
}
func (r *recordingChannels) Post(ctx context.Context, target discord.PostTarget, actorID *string, assumedRole, sessionID, authorDisplay string, trust model.TrustTier, content string, ping bool, _ *discord.MessageEmbed) (model.ChannelMessage, error) {
	r.posts = append(r.posts, target)
	r.texts = append(r.texts, content)
	r.pings = append(r.pings, ping)
	var sid *string
	if sessionID != "" {
		sid = &sessionID
	}
	return r.st.AppendMessage(ctx, model.ChannelMessage{
		OwnerType: target.OwnerType, OwnerID: target.OwnerID, Source: "mcp",
		ActorPrincipalID: actorID, AssumedRole: assumedRole, SessionID: sid,
		AuthorDisplay: authorDisplay, TrustTier: trust, Content: content,
	})
}

// TestOrchestratorPassNotifiesOnceAgainstPostgres covers INFRA-90: an
// orchestrator pass (a run without a ticket) that reports through finish_run
// gets exactly one Discord message with its summary, in the project channel,
// recorded on the board; its other post_message calls during the pass still
// go out, and a retried finish_run adds nothing.
func TestOrchestratorPassNotifiesOnceAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	dc := &recordingChannels{st: st}
	lc := lifecycle.New(st, dc)
	mcpSrv := mcp.NewServer(st, dc, lc, nil, "https://project.shamrock.systems")

	var herdrID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE azp = 'herdr'`).Scan(&herdrID); err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, "lc-orch", "LCO", "LC orchestrator test", "", nil, "qwen4:high", "")
	if err != nil {
		t.Fatal(err)
	}
	prompt := orchestration.RenderOrchestratorPrompt(orchestration.DefaultOrchestratorPrompt, proj.Slug, 3, 2)
	if _, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, AssumedRole: "orchestrator", Backend: "qwen4:orch", Prompt: prompt}); err != nil {
		t.Fatal(err)
	}
	run, err := st.ClaimNextQueuedRun(ctx, func(b string) bool { return runner.BackendAllowed(b, []string{"qwen4"}) })
	if err != nil || run.AssumedRole != "orchestrator" || run.TicketKey != "" {
		t.Fatalf("claim orchestrator run: %+v %v", run, err)
	}
	call := func(tool string, args map[string]string) (bool, string) {
		t.Helper()
		handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			caller := auth.Caller{
				Principal:    model.Principal{ID: herdrID, DisplayName: "herdr VM", TrustTier: model.TrustInternal},
				Role:         model.VirtualRole{Name: "orchestrator", Capabilities: []string{model.CapDiscordPost}},
				ProjectScope: []string{proj.Slug},
				SessionRef:   model.RunSessionRef(run.ID),
			}
			mcpSrv.HTTPHandler().ServeHTTP(w, req.WithContext(auth.WithCaller(req.Context(), caller)))
		})
		b, _ := json.Marshal(args)
		return callMCPTool(t, handler, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+string(b)+`}}`)
	}

	// A mid-pass post_message (a prune candidate) still goes to the project.
	prune := "Prune candidate: LCO-1 — old idea, superseded; operator to decide."
	if isErr, text := call("post_message", map[string]string{"target_type": "project", "target_id": proj.Slug, "content": prune}); isErr {
		t.Fatalf("post_message: %s", text)
	}
	// The pass ends with finish_run alone, as the default prompt now says.
	summary := "Triaged: none. Dispatched: none. Deferred: none. Needs the operator: LCO-1 prune."
	if isErr, text := call("finish_run", map[string]string{"outcome": "done", "summary": summary}); isErr || !strings.Contains(text, `"status": "finished"`) {
		t.Fatalf("finish_run: err=%v %s", isErr, text)
	}
	// A retry whose first response was lost is acknowledged without a post.
	if isErr, text := call("finish_run", map[string]string{"outcome": "done", "summary": summary}); isErr || !strings.Contains(text, `"idempotent": true`) {
		t.Fatalf("retried finish_run: err=%v %s", isErr, text)
	}

	withSummary := 0
	for i, target := range dc.posts {
		if target.OwnerType != model.OwnerProject || target.OwnerID != proj.ID {
			t.Fatalf("post %d went to %+v, want the project channel", i, target)
		}
		if strings.Contains(dc.texts[i], summary) {
			withSummary++
		}
	}
	if len(dc.posts) != 2 || dc.texts[0] != prune || withSummary != 1 || !strings.Contains(dc.texts[1], "Run finished: done") {
		t.Fatalf("Discord posts for the pass (want the prune note, then one finish summary): %q", dc.texts)
	}
	// The board records the same two messages, the summary once.
	msgs, err := st.ListMessages(ctx, model.OwnerProject, proj.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	recorded := 0
	for _, m := range msgs {
		if strings.Contains(m.Content, summary) {
			recorded++
		}
	}
	if len(msgs) != 2 || recorded != 1 {
		t.Fatalf("project channel history: %d messages, summary recorded %d times", len(msgs), recorded)
	}
	if got, _ := st.GetRun(ctx, run.ID); got.Status != model.RunFinished || got.OutcomeSummary != summary {
		t.Fatalf("run after finish: %s %q", got.Status, got.OutcomeSummary)
	}
}

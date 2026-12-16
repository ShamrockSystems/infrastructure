package lifecycle_test

// Runs against a real PostgreSQL when PROJECTS_TEST_DATABASE_URL is set
// (an empty, throwaway database: it migrates it and writes to it).

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/runner"
	"shamrock.systems/projects/internal/store"
)

func TestRunLifecycleAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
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
	proj, err := st.CreateProject(ctx, "lc-test", "LCT", "LC test", "", false, nil, "qwen:high", "")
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
	if _, _, err := lc.Finish(ctx, claimed, actor, model.OutcomePROpened, "", pr); err == nil {
		t.Fatal("empty summary accepted")
	}
	if _, _, err := lc.Finish(ctx, claimed, actor, model.OutcomePROpened, "did it", ""); err == nil {
		t.Fatal("pr_opened without pr_url accepted")
	}
	done, note, err := lc.Finish(ctx, claimed, actor, model.OutcomePROpened, "did it", pr)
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
	if _, err := lc.Abandon(ctx, done, model.RunAbandoned, "late", ""); !errors.Is(err, lifecycle.ErrAlreadyClosed) {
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
	ab, err := lc.Abandon(ctx, r2, model.RunAbandoned, "it went idle", "last line of output")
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
}

package subscriptions_test

// Cold parking (INFRA-37-J / INFRA-60) against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set: migration 034 columns, marking a waiting
// run cold clears its hc fields while keeping status/wait/lease, an already
// compacted run stays compacted, waiting runs survive the stale sweep, and a
// resume status report with an hc_addr clears the cold marker.

import (
	"context"
	"os"
	"testing"
	"time"

	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

func TestColdParkingAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/test", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	principal, err := st.CreatePrincipal(ctx, model.Principal{
		Kind: model.PrincipalWorkload, Issuer: "https://id.example/realms/test",
		Subject: "workload:cold-test", Azp: "cold-test", DisplayName: "Cold Test", TrustTier: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, "cold-test", "COLD", "Cold test", "", &principal.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "cold wait", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &tk.ID, AssumedRole: "worker",
		Backend: "pi:claude-bridge/claude-opus-5-5:medium", Prompt: "x", Status: model.RunWorking,
		HCAddr: "t1", HCName: "proj-cold",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: proj.ID, OwnerKind: subscriptions.OwnerRun, RunID: run.ID,
		Filter:    subscriptions.Filter{Types: []string{"github.check_suite.completed"}},
		CreatedBy: principal.ID, ExpiresAt: time.Now().Add(time.Hour), Note: "CI",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRunStatus(ctx, run.ID, model.RunIdle, "t1", "proj-cold", 1, ""); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetRun(ctx, run.ID)
	if err != nil || got.Status != model.RunWaiting || got.ColdParkedAt != nil {
		t.Fatalf("before cold park: %+v %v", got, err)
	}

	status, err := st.MarkRunColdParked(ctx, run.ID, true)
	if err != nil || status != model.RunWaiting {
		t.Fatalf("MarkRunColdParked: status=%s err=%v", status, err)
	}
	got, err = st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.RunWaiting || got.ColdParkedAt == nil || !got.ColdCompacted ||
		got.HCAddr != "" || got.HCName != "" || got.WaitStartedAt == nil || got.WaitingOn != "CI" {
		t.Fatalf("after cold park: %+v", got)
	}
	// A retry with compacted=false must not erase that compaction happened.
	if _, err := st.MarkRunColdParked(ctx, run.ID, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetRun(ctx, run.ID); !got.ColdCompacted || got.ColdParkedAt == nil {
		t.Fatalf("cold retry lost compacted marker: %+v", got)
	}
	// Waiting/waking runs survive the stale sweep even when long past cutoff.
	stale, err := st.ListStaleRuns(ctx, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range stale {
		if r.ID == run.ID {
			t.Fatalf("waiting cold run listed stale: %+v", r)
		}
	}
	// Resuming with a new hc terminal clears the cold marker.
	if _, err := st.ApplyRunnerStatus(ctx, run.ID, model.RunWorking, "t9", "proj-cold", 2, ""); err != nil {
		t.Fatal(err)
	}
	got, err = st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.RunWorking || got.HCAddr != "t9" || got.ColdParkedAt != nil || got.ColdCompacted {
		t.Fatalf("after resume status: %+v", got)
	}
}

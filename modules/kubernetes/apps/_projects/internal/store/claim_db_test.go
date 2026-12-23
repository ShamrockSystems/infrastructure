package store_test

import (
	"strings"
	"testing"

	"shamrock.systems/projects/internal/model"
)

// Runs of a lane with no room must not hide the runs of another lane
// queued behind them: the claim considers every queued run, oldest first.
func TestClaimSkipsAFullLaneAgainstPostgres(t *testing.T) {
	ctx, st, _ := newTicketLinksStore(t)
	proj := mkTestProject(t, ctx, st, "claim", "CLM")
	mk := func(backend string) model.AgentRun {
		t.Helper()
		r, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, AssumedRole: "worker", Backend: backend, Prompt: "x", Status: model.RunQueued})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for i := 0; i < 25; i++ {
		mk("strata:qwen")
	}
	first := mk("go:deepseek")
	second := mk("go:deepseek")
	cloudOnly := func(backend string) bool { return strings.HasPrefix(backend, "go:") }

	got, err := st.ClaimNextQueuedRun(ctx, cloudOnly)
	if err != nil || got.ID != first.ID || got.Status != model.RunBooting {
		t.Fatalf("claim = %s %s %v, want %s booting", got.ID, got.Status, err, first.ID)
	}
	if got, err = st.ClaimNextQueuedRun(ctx, cloudOnly); err != nil || got.ID != second.ID {
		t.Fatalf("second claim = %s %v, want %s", got.ID, err, second.ID)
	}
	if _, err := st.ClaimNextQueuedRun(ctx, cloudOnly); err == nil {
		t.Fatal("claimed a run no lane allows")
	}
}

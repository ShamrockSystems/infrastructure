package mcp

// get_ticket's active-run visibility (INFRA-30) end to end against a real
// PostgreSQL when PROJECTS_TEST_DATABASE_URL is set: the ticket response
// carries a runs list whose entries have the same RunItem shape as the
// orchestration brief's in_flight entries, with the INFRA-23 activity
// projection present (empty/0 before the first snapshot) and no prompt or
// full activity snapshot.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/store"
)

func TestGetTicketActiveRunsAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownConflictFixTestDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	var opID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE subject = 'op'`).Scan(&opID); err != nil {
		t.Fatal(err)
	}

	slug := fmt.Sprintf("tr%d", time.Now().UnixNano()%1_000_000)
	proj, err := st.CreateProject(ctx, slug, "TR"+slug, "Ticket runs", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "active run visibility", Status: model.StatusInProgress,
		Priority: "medium", SourceTrust: model.TrustInternal, CreatedBy: &opID, AssumedRole: "worker",
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &ticket.ID, AssumedRole: "worker", Backend: "qwen4:high",
		Prompt: "secret prompt", Status: model.RunWorking,
	})
	if err != nil {
		t.Fatal(err)
	}
	// An ended run is not part of the ticket's active runs.
	if _, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &ticket.ID, AssumedRole: "worker", Backend: "qwen4:high",
		Status: model.RunFinished, Outcome: model.OutcomePROpened,
	}); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(st, nil, nil, nil, "https://project.example")
	caller := auth.Caller{
		Principal:    model.Principal{ID: opID, DisplayName: "operator", TrustTier: model.TrustInternal},
		Role:         model.VirtualRole{Name: "worker"},
		ProjectScope: []string{proj.Slug},
	}
	type getTicketResp struct {
		Runs []map[string]any `json:"runs"`
	}
	getRuns := func() []map[string]any {
		t.Helper()
		text, isErr := callTool(t, srv, caller, "get_ticket", map[string]string{"key": ticket.Key})
		if isErr {
			t.Fatalf("get_ticket refused: %s", text)
		}
		var resp getTicketResp
		if err := json.Unmarshal([]byte(text), &resp); err != nil {
			t.Fatalf("decode get_ticket: %v (%s)", err, text)
		}
		return resp.Runs
	}

	// Before the observer posts a snapshot, the active run reports an empty
	// activity_line and children_active 0 (not an error, not omitted).
	runs := getRuns()
	if len(runs) != 1 || runs[0]["run_id"] != run.ID {
		t.Fatalf("active runs before activity = %v", runs)
	}
	if runs[0]["activity_line"] != "" || runs[0]["children_active"] != float64(0) {
		t.Fatalf("inactive activity projection = %v", runs[0])
	}
	if _, ok := runs[0]["activity_at"]; ok {
		t.Fatalf("activity_at present before a snapshot: %v", runs[0])
	}
	for _, k := range []string{"prompt", "activity", "last_text"} {
		if _, ok := runs[0][k]; ok {
			t.Fatalf("run entry leaked %q: %v", k, runs[0])
		}
	}

	// After a snapshot, the projection surfaces the summary and active
	// helpers, and activity_at is set.
	at := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	since := at.Add(-2 * time.Minute)
	act := model.RunActivity{
		V: model.RunActivityVersion, ObservedAt: at,
		Source: model.ActivitySource{CLI: "pi", Version: "1.6.0", Confidence: model.ConfidenceTranscript},
		State:  model.ActivityWorking, StateSince: &since, Turn: 3,
		Current:  model.ActivityCurrent{Kind: model.CurrentTool, Tool: "bash", Summary: "go test ./...", StartedAt: &at},
		Children: []model.ActivityChild{{Kind: model.ChildHC, ID: "c1", State: "working"}, {Kind: model.ChildSubagent, ID: "c2", State: "finished"}},
		LastText: "secret last text",
	}
	if stored, err := st.UpdateRunActivity(ctx, run.ID, act); err != nil || !stored {
		t.Fatalf("store activity: stored=%v err=%v", stored, err)
	}
	runs = getRuns()
	if len(runs) != 1 || runs[0]["activity_line"] != "go test ./..." || runs[0]["children_active"] != float64(1) {
		t.Fatalf("active runs after activity = %v", runs)
	}
	if _, ok := runs[0]["activity_at"]; !ok {
		t.Fatalf("activity_at missing after a snapshot: %v", runs[0])
	}
	// The shape matches the orchestration brief's in_flight entry.
	raw, err := json.Marshal(runs[0])
	if err != nil {
		t.Fatal(err)
	}
	var item orchestration.RunItem
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatalf("entry does not decode as orchestration.RunItem: %v (%s)", err, raw)
	}
	if item.RunID != run.ID || item.Ticket != ticket.Key || item.Role != "worker" || item.Backend != "qwen4:high" {
		t.Fatalf("brief-shaped run entry = %+v", item)
	}
}

package mcp

// get_ticket's active-run projection (INFRA-30) unit tests: the same RunItem
// shape as get_orchestration_brief's in_flight entries, carrying the INFRA-23
// activity_line / children_active / activity_at projection, with empty/zero
// defaults for a run that has not posted activity yet.

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

type stubTicketRuns struct {
	filter store.RunFilter
	runs   []model.AgentRun
	err    error
}

func (s *stubTicketRuns) ListRunsFiltered(_ context.Context, f store.RunFilter) ([]model.AgentRun, error) {
	s.filter = f
	return s.runs, s.err
}

func TestTicketActiveRunsActivityProjection(t *testing.T) {
	now := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	started := now.Add(-9 * time.Minute)
	actAt := now.Add(-20 * time.Second)
	stub := &stubTicketRuns{runs: []model.AgentRun{
		{
			ID: "run-live", TicketKey: "INFRA-30", AssumedRole: "worker", Backend: "qwen4:high",
			Status: model.RunWorking, CreatedAt: started, StartedAt: &started,
			ActivityLine: "go test ./...", ChildrenActive: 2, ActivityAt: &actAt,
			// The full activity snapshot and prompt are not part of the entry.
			Activity: &model.RunActivity{LastText: "secret file contents"},
			Prompt:   "secret prompt",
		},
		{
			ID: "run-old", TicketKey: "INFRA-30", AssumedRole: "reviewer", Backend: "qwen4:high",
			Status: model.RunBlocked, CreatedAt: started,
		},
	}}
	ticket := model.Ticket{ID: "t-30", ProjectSlug: "infrastructure", Key: "INFRA-30"}
	items, err := ticketActiveRuns(context.Background(), stub, ticket, now)
	if err != nil {
		t.Fatal(err)
	}
	wantFilter := store.RunFilter{Project: "infrastructure", TicketKey: "INFRA-30", ActiveOnly: true, Limit: 50}
	if stub.filter != wantFilter {
		t.Fatalf("filter = %+v, want %+v", stub.filter, wantFilter)
	}
	if len(items) != 2 {
		t.Fatalf("items = %+v", items)
	}
	live, old := items[0], items[1]
	if live.RunID != "run-live" || live.ActivityLine != "go test ./..." || live.ChildrenActive != 2 ||
		live.ActivityAt == nil || !live.ActivityAt.Equal(actAt) || live.Minutes != 9 {
		t.Fatalf("live run = %+v", live)
	}
	if old.ActivityLine != "" || old.ChildrenActive != 0 || old.ActivityAt != nil {
		t.Fatalf("old run = %+v", old)
	}

	// The JSON entry keeps activity_line and children_active present even
	// when empty/zero, omits activity_at without a snapshot, and carries
	// nothing from the full activity or the prompt.
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	var parsed []map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	for _, entry := range parsed {
		for _, k := range []string{"activity_line", "children_active"} {
			if _, ok := entry[k]; !ok {
				t.Fatalf("run entry lacks %q: %s", k, raw)
			}
		}
		for _, k := range []string{"activity", "prompt", "last_text"} {
			if _, ok := entry[k]; ok {
				t.Fatalf("run entry leaked %q: %s", k, raw)
			}
		}
	}
	if parsed[0]["activity_line"] != "go test ./..." || parsed[0]["children_active"] != float64(2) {
		t.Fatalf("live JSON = %v", parsed[0])
	}
	if _, ok := parsed[0]["activity_at"]; !ok {
		t.Fatalf("live JSON lacks activity_at: %s", raw)
	}
	if parsed[1]["activity_line"] != "" || parsed[1]["children_active"] != float64(0) {
		t.Fatalf("old JSON = %v", parsed[1])
	}
	if _, ok := parsed[1]["activity_at"]; ok {
		t.Fatalf("old JSON has activity_at: %v", parsed[1])
	}
}

func TestTicketActiveRunsEmptyAndError(t *testing.T) {
	ticket := model.Ticket{ID: "t-30", ProjectSlug: "infrastructure", Key: "INFRA-30"}
	items, err := ticketActiveRuns(context.Background(), &stubTicketRuns{}, ticket, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if items == nil || len(items) != 0 {
		t.Fatalf("no active runs = %#v, want empty non-nil slice", items)
	}
	raw, err := json.Marshal(map[string]any{"runs": items})
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"runs":[]}` {
		t.Fatalf("empty runs JSON = %s", raw)
	}

	wantErr := errors.New("db down")
	if _, err := ticketActiveRuns(context.Background(), &stubTicketRuns{err: wantErr}, ticket, time.Now()); !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want %v", err, wantErr)
	}
}

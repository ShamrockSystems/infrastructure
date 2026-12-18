package api

// capacity.changed (INFRA-37-F) against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set: a runner usage report that changes
// which tiers have budget emits one capacity.changed per project; a report
// that changes nothing emits none.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/store"
)

func TestCapacityChangedAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownSpecialRolesTestDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	projA, err := st.CreateProject(ctx, "cap-a", "CAPA", "Capacity A", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	projB, err := st.CreateProject(ctx, "cap-b", "CAPB", "Capacity B", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.Parse([]byte(`{
	  "models": [
	    {"id": "opus", "tier": 4, "backend": "pi:claude-bridge/claude-opus-5-5:high", "quota": "claude", "max_concurrent": 2},
	    {"id": "deepseek", "tier": 2, "backend": "go:deepseek-v4.1-flash:high", "quota": "opencode-go", "max_concurrent": 3},
	    {"id": "qwen", "tier": 1, "backend": "qwen:high", "max_concurrent": 1}
	  ],
	  "tiers": {"4": "strong", "3": "high-mid", "2": "mid", "1": "low-mid"},
	  "policy": {"orchestrator": "deepseek", "reviewer_min_tier": 3, "reserve_5h_pct": 80, "pace_slack_pct": 10}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	// SeedDefaults may create projects of its own: every project counts.
	var nProj int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM projects`).Scan(&nProj); err != nil {
		t.Fatal(err)
	}
	srv := NewInternalServer(st, fakeWorkloadVerifier{}, nil, nil, nil, dispatch.New(st, cat)).Handler()

	report := func(claude5h, goWeekly float64) {
		t.Helper()
		now := time.Now().UTC()
		weekReset := now.Add(24 * time.Hour) // 6/7 of the week elapsed
		body, _ := json.Marshal(map[string]any{"reports": []catalog.ProviderUsage{
			{Provider: "claude", FetchedAt: now, Windows: []catalog.Window{{Name: "5h", UsedPct: claude5h}}},
			{Provider: "opencode-go", FetchedAt: now, Windows: []catalog.Window{{Name: "weekly", UsedPct: goWeekly, ResetsAt: &weekReset}}},
		}})
		req := httptest.NewRequest(http.MethodPost, "/v1/runner/usage", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer fake")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("usage report: HTTP %d %s", rec.Code, rec.Body.String())
		}
	}
	type capEvent struct {
		project string
		data    events.CapacityChangedData
	}
	capacityEvents := func() []capEvent {
		t.Helper()
		rows, err := pool.Query(ctx, `
			SELECT project_id, data FROM events WHERE type = $1 ORDER BY seq
		`, events.TypeCapacityChanged)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []capEvent
		for rows.Next() {
			var e capEvent
			var raw []byte
			if err := rows.Scan(&e.project, &raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &e.data); err != nil {
				t.Fatal(err)
			}
			out = append(out, e)
		}
		return out
	}

	// First report: every project learns the tiers (previous []).
	report(10, 10)
	got := capacityEvents()
	if len(got) != nProj {
		t.Fatalf("first report: %d capacity.changed events, want one per project: %+v", len(got), got)
	}
	for _, e := range got {
		if !slices.Equal(e.data.TiersAvailable, []int{1, 2, 4}) || len(e.data.Previous) != 0 || e.data.Previous == nil {
			t.Fatalf("first capacity.changed: %+v", e)
		}
	}
	if !slices.ContainsFunc(got, func(e capEvent) bool { return e.project == projA.ID }) ||
		!slices.ContainsFunc(got, func(e capEvent) bool { return e.project == projB.ID }) {
		t.Fatalf("capacity.changed projects: %+v", got)
	}

	// Usage moved but the same tiers have budget: no event.
	report(50, 20)
	if n := len(capacityEvents()); n != nProj {
		t.Fatalf("unchanged tiers emitted: %d events", n)
	}

	// Claude's 5h window past the reserve: tier 4 loses its budget.
	report(90, 20)
	got = capacityEvents()
	if len(got) != 2*nProj {
		t.Fatalf("tier 4 spent: %d events, want %d", len(got), 2*nProj)
	}
	for _, e := range got[nProj:] {
		if !slices.Equal(e.data.TiersAvailable, []int{1, 2}) || !slices.Equal(e.data.Previous, []int{1, 2, 4}) {
			t.Fatalf("tier 4 spent: %+v", e)
		}
	}
	// Still spent: nothing new. Then OpenCode Go ahead of pace too.
	report(95, 20)
	if n := len(capacityEvents()); n != 2*nProj {
		t.Fatalf("still-spent report emitted: %d events", n)
	}
	report(95, 99)
	got = capacityEvents()
	if last := got[len(got)-1]; len(got) != 3*nProj || !slices.Equal(last.data.TiersAvailable, []int{1}) || !slices.Equal(last.data.Previous, []int{1, 2}) {
		t.Fatalf("tier 2 spent: %+v", got)
	}
	// Budget returns.
	report(5, 5)
	got = capacityEvents()
	if last := got[len(got)-1]; len(got) != 4*nProj || !slices.Equal(last.data.TiersAvailable, []int{1, 2, 4}) || !slices.Equal(last.data.Previous, []int{1}) {
		t.Fatalf("budget back: %+v", got)
	}

	// A project created later gets its first capacity.changed at the next
	// report, without re-emitting into the others.
	projC, err := st.CreateProject(ctx, "cap-c", "CAPC", "Capacity C", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	report(5, 5)
	got = capacityEvents()
	if len(got) != 4*nProj+1 || got[len(got)-1].project != projC.ID || got[len(got)-1].data.Previous == nil {
		t.Fatalf("new project: %+v", got)
	}
}

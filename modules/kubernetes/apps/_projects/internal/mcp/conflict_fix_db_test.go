package mcp

// dispatch_conflict_fix (INFRA-74) end to end against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set: the tool's refusals, the run it queues
// (worker, purpose conflict_fix, the server's brief, tier 2 then tier 3),
// the attempt recorded in pull_requests, and the store's re-check under
// the row locks. Every rule's refusal is unit-tested in
// orchestration/conflicts_test.go; here, one of each kind goes through the
// tool.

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

	"github.com/jackc/pgx/v5/pgxpool"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

// ownConflictFixTestDatabase makes a database of the test's own beside the
// shared one (go test runs packages in parallel), or shares it when it may
// not create one.
func ownConflictFixTestDatabase(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	shared, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("projects_test_conflict_fix_%d", time.Now().UnixNano())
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

// callTool calls an MCP tool as caller and returns its text and isError.
func callTool(t *testing.T, srv *Server, caller auth.Caller, name string, args any) (string, bool) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	srv.HTTPHandler().ServeHTTP(rec, req.WithContext(auth.WithCaller(req.Context(), caller)))
	var resp struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(extractJSONPayload(rec.Header().Get("Content-Type"), rec.Body.Bytes()), &resp); err != nil || len(resp.Result.Content) == 0 {
		t.Fatalf("%s: unreadable response %q: %v", name, rec.Body.String(), err)
	}
	return resp.Result.Content[0].Text, resp.Result.IsError
}

func TestDispatchConflictFixAgainstPostgres(t *testing.T) {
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

	// A project of its own (unique slug, in case the database is shared).
	slug := fmt.Sprintf("cf%d", time.Now().UnixNano()%1_000_000)
	proj, err := st.CreateProject(ctx, slug, strings.ToUpper(slug), "Conflict fixes", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repo := "https://github.com/Example/Repo.git"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repo}); err != nil {
		t.Fatal(err)
	}

	cat, err := catalog.Parse([]byte(`{
	  "models": [
	    {"id": "cf-high", "tier": 3, "backend": "qwen4:high", "max_concurrent": 5},
	    {"id": "cf-mid", "tier": 2, "backend": "qwen9b:high", "max_concurrent": 5}
	  ],
	  "tiers": {"4": "strong", "3": "high-mid", "2": "mid", "1": "low-mid"},
	  "policy": {"orchestrator": "cf-mid"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(st, nil, nil, dispatch.New(st, cat), "https://project.example")
	srv.MaxDispatchesPerPass = 10

	pass, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, AssumedRole: "orchestrator", Backend: "qwen9b:high", RequestedByPrincipalID: &opID})
	if err != nil {
		t.Fatal(err)
	}
	orchestrator := auth.Caller{
		Principal:    model.Principal{ID: opID, DisplayName: "herdr VM", TrustTier: model.TrustInternal},
		Role:         model.VirtualRole{Name: "orchestrator", Capabilities: []string{model.CapRunDispatch}},
		ProjectScope: []string{proj.Slug},
		SessionRef:   model.RunSessionRef(pass.ID),
	}

	// mkPR makes an in-review ticket with a PR and records a probe of it.
	mkPR := func(title string, n int, mut func(*model.PRObservation)) model.Ticket {
		t.Helper()
		tk, err := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: proj.ID, Title: title, Status: model.StatusInReview, SourceTrust: model.TrustInternal})
		if err != nil {
			t.Fatal(err)
		}
		prURL := fmt.Sprintf("https://github.com/Example/Repo/pull/%d", n)
		if tk, err = st.UpdateTicket(ctx, tk.ID, store.UpdateTicketParams{PRURL: &prURL}, nil, "test"); err != nil {
			t.Fatal(err)
		}
		if mut == nil {
			return tk
		}
		o := model.PRObservation{
			TicketKey: tk.Key, URL: prURL, Number: n,
			HeadRef: "agent/" + strings.ToLower(tk.Key), HeadSHA: "head1",
			BaseRef: "main", BaseSHA: "base1", Author: "app/shamrock-agents",
			Mergeable: model.MergeableConflicting, ConflictFiles: []string{"AGENTS.md"},
		}
		mut(&o)
		probe(t, st, proj.Slug, o)
		return tk
	}
	keep := func(*model.PRObservation) {}

	fix := mkPR("conflicting", 7, keep)
	stacked := mkPR("stacked", 8, func(o *model.PRObservation) { o.BaseRef = "agent/x" })
	secret := mkPR("secrets", 9, func(o *model.PRObservation) { o.ConflictFiles = []string{"secrets/common.yaml"} })
	unprobed := mkPR("not probed", 10, nil)
	spare := mkPR("spare", 11, keep)

	// Refusals through the tool: manual ones, and ones a later pass may retry.
	for _, c := range []struct {
		key, want string
	}{
		{stacked.Key, "(manual: leave it for a human)"},
		{secret.Key, "off-limits files"},
		{unprobed.Key, "(retry later)"},
	} {
		text, isErr := callTool(t, srv, orchestrator, "dispatch_conflict_fix", map[string]string{"key": c.key})
		if !isErr || !strings.Contains(text, c.want) {
			t.Fatalf("%s: want a refusal with %q, got %v %q", c.key, c.want, isErr, text)
		}
	}
	worker := orchestrator
	worker.Role = model.VirtualRole{Name: "worker"}
	if text, isErr := callTool(t, srv, worker, "dispatch_conflict_fix", map[string]string{"key": fix.Key}); !isErr || !strings.Contains(text, "lacks capability") {
		t.Fatalf("a role without run:dispatch was not refused: %q", text)
	}

	// The first attempt: tier 2, recorded against (head1, base1).
	type queued struct {
		RunID   string   `json:"run_id"`
		Attempt int      `json:"attempt"`
		Model   string   `json:"model"`
		Tier    int      `json:"tier"`
		Files   []string `json:"files"`
	}
	dispatchFix := func(key string) queued {
		t.Helper()
		text, isErr := callTool(t, srv, orchestrator, "dispatch_conflict_fix", map[string]string{"key": key})
		if isErr {
			t.Fatalf("%s refused: %s", key, text)
		}
		var q queued
		if err := json.Unmarshal([]byte(text), &q); err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := dispatchFix(fix.Key)
	if q.Attempt != 1 || q.Model != "cf-mid" || q.Tier != 2 || len(q.Files) != 1 {
		t.Fatalf("first attempt: %+v", q)
	}
	run, err := st.GetRun(ctx, q.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Purpose != model.PurposeConflictFix || run.AssumedRole != "worker" || run.ParentRunID == nil || *run.ParentRunID != pass.ID ||
		!strings.Contains(run.Prompt, "git push --force-with-lease=agent/"+strings.ToLower(fix.Key)+":$OLD") {
		t.Fatalf("queued run: purpose %q role %q parent %v prompt %.80q", run.Purpose, run.AssumedRole, run.ParentRunID, run.Prompt)
	}
	pr, err := st.GetPullRequestForTicket(ctx, fix.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Attempts != 1 || pr.LastAttemptHead != "head1" || pr.LastAttemptBase != "base1" || pr.LastAttemptRunID != run.ID {
		t.Fatalf("attempt not recorded: %+v", pr)
	}

	// While it runs, and after it ends on the same (head, base): refused.
	if text, isErr := callTool(t, srv, orchestrator, "dispatch_conflict_fix", map[string]string{"key": fix.Key}); !isErr || !strings.Contains(text, "(retry later)") {
		t.Fatalf("second fix while one is queued: %v %q", isErr, text)
	}
	if at, err := st.LastConflictFixEndedAt(ctx, fix.ID); err != nil || at != nil {
		t.Fatalf("active conflict fix counted as ended: %v %v", at, err)
	}
	finish := func(id string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE agent_runs SET status = 'finished', finished_at = now() WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}
	finish(run.ID)
	if at, err := st.LastConflictFixEndedAt(ctx, fix.ID); err != nil || at == nil {
		t.Fatalf("ended conflict fix not found: %v %v", at, err)
	}
	if text, isErr := callTool(t, srv, orchestrator, "dispatch_conflict_fix", map[string]string{"key": fix.Key}); !isErr || !strings.Contains(text, "already attempted at this head and base") {
		t.Fatalf("same pair again: %v %q", isErr, text)
	}

	// Main moved and the PR still conflicts: one retry, at tier 3.
	probe(t, st, proj.Slug, model.PRObservation{
		TicketKey: fix.Key, URL: pr.PRURL, Number: 7, HeadRef: pr.HeadRef, HeadSHA: "head1",
		BaseRef: "main", BaseSHA: "base2", Author: "app/shamrock-agents",
		Mergeable: model.MergeableConflicting, ConflictFiles: []string{"AGENTS.md", "flake.lock"},
	})
	q = dispatchFix(fix.Key)
	if q.Attempt != 2 || q.Model != "cf-high" || q.Tier != 3 || len(q.Files) != 2 {
		t.Fatalf("retry: %+v", q)
	}
	finish(q.RunID)

	// Then the budget is spent, however main moves.
	probe(t, st, proj.Slug, model.PRObservation{
		TicketKey: fix.Key, URL: pr.PRURL, Number: 7, HeadRef: pr.HeadRef, HeadSHA: "head2",
		BaseRef: "main", BaseSHA: "base3", Author: "app/shamrock-agents",
		Mergeable: model.MergeableConflicting, ConflictFiles: []string{"AGENTS.md"},
	})
	if text, isErr := callTool(t, srv, orchestrator, "dispatch_conflict_fix", map[string]string{"key": fix.Key}); !isErr || !strings.Contains(text, "(manual: leave it for a human)") || !strings.Contains(text, "the limit") {
		t.Fatalf("third attempt: %v %q", isErr, text)
	}

	// The store re-checks under the row locks: a stale expectation, or a run
	// that started since the check, writes nothing.
	sparePR, err := st.GetPullRequestForTicket(ctx, spare.ID)
	if err != nil {
		t.Fatal(err)
	}
	stale := store.ConflictFixExpect{PRURL: sparePR.PRURL, HeadSHA: sparePR.HeadSHA, BaseSHA: "base0", Attempts: 0}
	if _, _, err := st.CreateConflictFixRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &spare.ID, AssumedRole: "worker", Backend: "qwen9b:high"}, stale); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale base: %v", err)
	}
	other, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &spare.ID, AssumedRole: "worker", Backend: "qwen9b:high"})
	if err != nil {
		t.Fatal(err)
	}
	fresh := store.ConflictFixExpect{PRURL: sparePR.PRURL, HeadSHA: sparePR.HeadSHA, BaseSHA: sparePR.BaseSHA, Attempts: 0}
	if _, _, err := st.CreateConflictFixRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &spare.ID, AssumedRole: "worker", Backend: "qwen9b:high"}, fresh); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("active run: %v", err)
	}
	if got, _ := st.GetPullRequestForTicket(ctx, spare.ID); got.Attempts != 0 {
		t.Fatalf("a refused attempt was recorded: %+v", got)
	}
	finish(other.ID)

	// The pass budget applies as to any dispatch.
	n, err := st.CountChildRuns(ctx, pass.ID)
	if err != nil {
		t.Fatal(err)
	}
	srv.MaxDispatchesPerPass = n
	if text, isErr := callTool(t, srv, orchestrator, "dispatch_conflict_fix", map[string]string{"key": spare.Key}); !isErr || !strings.Contains(text, "this pass has already queued") {
		t.Fatalf("pass budget: %v %q", isErr, text)
	}
	srv.MaxDispatchesPerPass = n + 1
	if q := dispatchFix(spare.Key); q.Attempt != 1 || q.Tier != 2 {
		t.Fatalf("spare: %+v", q)
	}
}

// probe records one runner observation, failing the test if it is skipped.
func probe(t *testing.T, st *store.Store, project string, o model.PRObservation) {
	t.Helper()
	res, err := st.RecordPullRequests(context.Background(), model.PRReport{Project: project, PRs: []model.PRObservation{o}})
	if err != nil || res.Recorded != 1 {
		t.Fatalf("probe %s: %+v %v", o.TicketKey, res, err)
	}
}

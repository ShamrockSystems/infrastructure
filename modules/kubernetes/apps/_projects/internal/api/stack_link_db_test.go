package api

// Runner stack-link endpoints against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set (INFRA-151): link-targets is dormant
// with PROJECTS_STACKED_DISPATCH off and lists ready stacked edges when on;
// linked records a linked outcome with stack number and method, or counts
// bounded failed attempts and posts one thread note once failed.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/workspace"
)

func TestRunnerStackLinkEndpointsAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownTicketLinksAPITestDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	st.StackedDispatch = false
	lc := lifecycle.New(st, nil)

	slug := fmt.Sprintf("apilink%d", time.Now().UnixNano()%1_000_000)
	proj, err := st.CreateProject(ctx, slug, "LNK", "API stack link", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repoURL := "https://github.com/ShamrockSystems/infrastructure"
	baseBranch := "main"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repoURL, BaseBranch: &baseBranch}); err != nil {
		t.Fatal(err)
	}

	mkTicket := func(title string, status model.TicketStatus) model.Ticket {
		t.Helper()
		tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: title, Status: status, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	probePR := func(tk model.Ticket, number int, baseRef string) string {
		t.Helper()
		prURL := fmt.Sprintf("%s/pull/%d", repoURL, number)
		if _, err := st.UpdateTicket(ctx, tk.ID, store.UpdateTicketParams{PRURL: &prURL}, nil, "test"); err != nil {
			t.Fatal(err)
		}
		if _, err := st.RecordPullRequests(ctx, model.PRReport{Project: proj.Slug, PRs: []model.PRObservation{{
			TicketKey: tk.Key, URL: prURL, Number: number,
			HeadRef: workspace.BranchFor(tk.Key, ""), HeadSHA: fmt.Sprintf("head%04d", number),
			BaseRef: baseRef, BaseSHA: "base0000", Author: "app/shamrock-agents",
			Mergeable: model.MergeableMergeable, GitHubLabels: []string{},
		}}}); err != nil {
			t.Fatal(err)
		}
		return prURL
	}

	blocker := mkTicket("blocker", model.StatusInReview)
	blockerPR := probePR(blocker, 501, "main")
	dep := mkTicket("dependent", model.StatusReady)
	depPR := probePR(dep, 502, workspace.BranchFor(blocker.Key, ""))
	if _, err := st.AddTicketDependency(ctx, dep.ID, blocker.Key, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	st.StackedDispatch = true
	if _, err := st.SetDependencyStacked(ctx, dep.ID, blocker.Key, true, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	st.StackedDispatch = false

	internal := NewInternalServer(st, fakeWorkloadVerifier{}, nil, nil, lc, nil)
	srv := internal.Handler()
	post := func(path string, body any, wantCode int, dst any) {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer fake")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != wantCode {
			t.Fatalf("%s = %d %s, want %d", path, rec.Code, rec.Body.String(), wantCode)
		}
		if dst != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
				t.Fatalf("%s decode: %v (%s)", path, err, rec.Body.String())
			}
		}
	}
	type targetsResp struct {
		Projects []model.StackLinkTargetProject `json:"projects"`
	}

	// Dormant with PROJECTS_STACKED_DISPATCH off.
	var off targetsResp
	post("/v1/runner/stacks/link-targets", map[string]any{}, http.StatusOK, &off)
	if len(off.Projects) != 0 {
		t.Fatalf("dormant link-targets = %+v, want none", off.Projects)
	}
	st.StackedDispatch = true
	var on targetsResp
	post("/v1/runner/stacks/link-targets", map[string]any{}, http.StatusOK, &on)
	if len(on.Projects) != 1 || len(on.Projects[0].Targets) != 1 {
		t.Fatalf("link-targets = %+v", on.Projects)
	}
	tg := on.Projects[0].Targets[0]
	if tg.Key != dep.Key || tg.BlockerKey != blocker.Key || tg.PRURL != model.CanonicalPRURL(depPR) ||
		tg.BasePRURL != model.CanonicalPRURL(blockerPR) || tg.Number != 502 || tg.BaseNumber != 501 {
		t.Fatalf("link target = %+v", tg)
	}

	// Missing fields -> 400; invalid method -> 409.
	post("/v1/runner/stacks/linked", map[string]any{}, http.StatusBadRequest, nil)
	post("/v1/runner/stacks/linked", map[string]any{
		"project": proj.Slug, "ticket_key": dep.Key, "pr_url": depPR, "linked": true, "stack_number": 7, "method": "merge",
	}, http.StatusConflict, nil)

	// Three failed reports: pending twice then failed with one thread note.
	failBody := map[string]any{
		"project": proj.Slug, "ticket_key": dep.Key, "blocker_key": blocker.Key,
		"pr_url": depPR, "base_pr_url": blockerPR, "linked": false, "error": "Another stack operation is in progress",
	}
	for i := 1; i <= model.MaxStackLinkAttempts; i++ {
		var res model.StackLinkResult
		post("/v1/runner/stacks/linked", failBody, http.StatusOK, &res)
		wantStatus := store.StackLinkStatusPending
		if i == model.MaxStackLinkAttempts {
			wantStatus = store.StackLinkStatusFailed
		}
		if res.Linked || res.Status != wantStatus || res.Attempts != i {
			t.Fatalf("failure %d result = %+v", i, res)
		}
	}
	msgs, err := st.ListMessages(ctx, model.OwnerTicket, dep.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range msgs {
		if strings.Contains(m.Content, "Stack link failed") && strings.Contains(m.Content, "Another stack operation is in progress") {
			found = true
		}
	}
	if !found {
		t.Fatalf("failed stack link posted no note: %+v", msgs)
	}
	var afterFail targetsResp
	post("/v1/runner/stacks/link-targets", map[string]any{}, http.StatusOK, &afterFail)
	if len(afterFail.Projects) != 0 {
		t.Fatalf("failed edge still targeted: %+v", afterFail.Projects)
	}

	// Re-stack and record a linked outcome with stack number + method.
	if _, err := st.SetDependencyStacked(ctx, dep.ID, blocker.Key, false, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetDependencyStacked(ctx, dep.ID, blocker.Key, true, nil, "orchestrator"); err != nil {
		t.Fatal(err)
	}
	var linked model.StackLinkResult
	post("/v1/runner/stacks/linked", map[string]any{
		"project": proj.Slug, "ticket_key": dep.Key, "blocker_key": blocker.Key,
		"pr_url": depPR, "base_pr_url": blockerPR, "linked": true, "stack_number": 42, "method": "rest",
	}, http.StatusOK, &linked)
	if !linked.Linked || !linked.Changed || linked.Status != store.StackLinkStatusLinked ||
		linked.StackNumber != 42 || linked.Method != model.StackLinkMethodREST {
		t.Fatalf("linked result = %+v", linked)
	}
	pr, err := st.GetPullRequest(ctx, depPR)
	if err != nil {
		t.Fatal(err)
	}
	_ = pr
	var status, method string
	var number int
	if err := pool.QueryRow(ctx, `
		SELECT d.stack_link_status, d.stack_link_number, d.stack_link_method
		FROM ticket_dependencies d JOIN tickets t ON t.id = d.ticket_id
		WHERE t.key = $1 AND t.project_id = $2
	`, dep.Key, proj.ID).Scan(&status, &number, &method); err != nil {
		t.Fatal(err)
	}
	if status != store.StackLinkStatusLinked || number != 42 || method != model.StackLinkMethodREST {
		t.Fatalf("stored edge = %q %d %q", status, number, method)
	}
	var afterLinked targetsResp
	post("/v1/runner/stacks/link-targets", map[string]any{}, http.StatusOK, &afterLinked)
	if len(afterLinked.Projects) != 0 {
		t.Fatalf("linked edge still targeted: %+v", afterLinked.Projects)
	}
}

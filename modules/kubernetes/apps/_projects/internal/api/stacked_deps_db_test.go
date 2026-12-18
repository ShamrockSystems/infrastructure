package api

// Stacked dependency UI API surface (INFRA-149, sub-ticket 2 of INFRA-143)
// against a real PostgreSQL when PROJECTS_TEST_DATABASE_URL is set: detail
// and list responses expose the stacked edge fields (including on board/list
// summaries), satisfied stacked edges pass transition and run dispatch, done
// stays blocked, and invalidated stacked edges return clear 409 errors.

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

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/workspace"
)

func TestStackedDependencyAPIHandlersAgainstPostgres(t *testing.T) {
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
	st.StackedDispatch = true
	var opID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE subject = 'op'`).Scan(&opID); err != nil {
		t.Fatal(err)
	}

	slug := fmt.Sprintf("apistk%d", time.Now().UnixNano()%1_000_000)
	proj, err := st.CreateProject(ctx, slug, "AST", "API stacked deps", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repoURL := "https://github.com/ShamrockSystems/infrastructure"
	baseBranch := "main"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repoURL, BaseBranch: &baseBranch}); err != nil {
		t.Fatal(err)
	}

	cat, err := catalog.Parse([]byte(`{
	  "models": [
	    {"id": "as-high", "tier": 3, "backend": "qwen4:high", "max_concurrent": 10},
	    {"id": "as-mid", "tier": 2, "backend": "qwen9b:high", "max_concurrent": 10}
	  ],
	  "tiers": {"4": "strong", "3": "high-mid", "2": "mid", "1": "low-mid"},
	  "policy": {"orchestrator": "as-mid", "reviewer_min_tier": 2}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	ui := &UIServer{store: st, dispatch: dispatch.New(st, cat)}

	allTrans := make([]model.TransitionRule, 0, len(model.AllStatuses)*len(model.AllStatuses))
	for _, from := range model.AllStatuses {
		for _, to := range model.AllStatuses {
			allTrans = append(allTrans, model.TransitionRule{From: from, To: to})
		}
	}
	admin := auth.Caller{
		Principal: model.Principal{ID: opID, DisplayName: "API stacked test", TrustTier: model.TrustInternal},
		Role: model.VirtualRole{
			Name:                  "orchestrator",
			Capabilities:          []string{model.CapTicketCreate, model.CapTicketEdit, model.CapTicketTransition, model.CapTicketCloseDone, model.CapRunDispatch},
			AllowedCreateStatuses: model.AllStatuses,
			AllowedTransitions:    allTrans,
		},
		ProjectScope: []string{proj.Slug},
	}

	mkTicket := func(title string, status model.TicketStatus) model.Ticket {
		t.Helper()
		tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: title, Status: status, SourceTrust: model.TrustInternal,
			CreatedBy: &opID, AssumedRole: "operator",
		})
		if err != nil {
			t.Fatal(err)
		}
		return tk
	}
	prNum := 7000
	probeStackedPR := func(tk model.Ticket) string {
		t.Helper()
		prNum++
		prURL := fmt.Sprintf("%s/pull/%d", repoURL, prNum)
		if _, err := st.UpdateTicket(ctx, tk.ID, store.UpdateTicketParams{PRURL: &prURL}, nil, "test"); err != nil {
			t.Fatal(err)
		}
		res, err := st.RecordPullRequests(ctx, model.PRReport{Project: proj.Slug, PRs: []model.PRObservation{{
			TicketKey: tk.Key, URL: prURL, Number: prNum,
			HeadRef: workspace.BranchFor(tk.Key, ""), HeadSHA: fmt.Sprintf("head%04d", prNum),
			BaseRef: "main", BaseSHA: "base0000", Author: "app/shamrock-agents",
			Mergeable: model.MergeableMergeable, GitHubLabels: []string{},
		}}})
		if err != nil || res.Recorded != 1 {
			t.Fatalf("probe %s: %+v %v", tk.Key, res, err)
		}
		return prURL
	}
	newStackedPair := func(tag string) (blocker, dep model.Ticket, blockerPR string) {
		t.Helper()
		blocker = mkTicket("blocker-"+tag, model.StatusInReview)
		blockerPR = probeStackedPR(blocker)
		dep = mkTicket("dep-"+tag, model.StatusReady)
		added, err := st.AddTicketDependency(ctx, dep.ID, blocker.Key, &opID, admin.Role.Name)
		if err != nil {
			t.Fatal(err)
		}
		if len(added.BlockedBy) != 1 || added.BlockedBy[0].Stacked || !added.DependencyBlocked {
			t.Fatalf("hard dependency default: %+v", added.BlockedBy)
		}
		stacked, err := st.SetDependencyStacked(ctx, dep.ID, blocker.Key, true, &opID, admin.Role.Name)
		if err != nil {
			t.Fatalf("SetDependencyStacked: %v", err)
		}
		if stacked.DependencyBlocked || len(stacked.BlockedBy) != 1 || !stacked.BlockedBy[0].Stacked || !stacked.BlockedBy[0].StackSatisfied {
			t.Fatalf("stacked edge: %+v", stacked.BlockedBy)
		}
		return blocker, dep, blockerPR
	}

	getDetail := func(key string) (*httptest.ResponseRecorder, model.Ticket) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/tickets/"+key, nil)
		req.SetPathValue("key", key)
		rec := httptest.NewRecorder()
		ui.handleGetTicket(rec, req, auth.Caller{})
		if rec.Code != http.StatusOK {
			t.Fatalf("get ticket %s = %d %s", key, rec.Code, rec.Body.String())
		}
		var body struct {
			Ticket model.Ticket `json:"ticket"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode get ticket %s: %v (%s)", key, err, rec.Body.String())
		}
		return rec, body.Ticket
	}
	listTickets := func() (*httptest.ResponseRecorder, []model.Ticket) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+proj.Slug+"/tickets", nil)
		req.SetPathValue("slug", proj.Slug)
		rec := httptest.NewRecorder()
		ui.handleListTickets(rec, req, auth.Caller{})
		if rec.Code != http.StatusOK {
			t.Fatalf("list tickets = %d %s", rec.Code, rec.Body.String())
		}
		var list []model.Ticket
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
			t.Fatalf("decode ticket list: %v (%s)", err, rec.Body.String())
		}
		return rec, list
	}
	transition := func(key, to, prURL string) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(map[string]string{"to_status": to, "pr_url": prURL})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/tickets/"+key+"/transition", bytes.NewReader(b))
		req.SetPathValue("key", key)
		rec := httptest.NewRecorder()
		ui.handleTransitionTicket(rec, req, admin)
		return rec
	}
	createRun := func(key string) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"project": proj.Slug, "ticket_key": key, "assumed_role": "worker",
			"backend": "qwen9b:high", "prompt": "api stacked work",
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/runs", bytes.NewReader(b))
		rec := httptest.NewRecorder()
		ui.handleCreateRun(rec, req, admin)
		return rec
	}
	checkDependency := func(where string, d model.TicketDependency, wantBase, wantPR, wantLink string) {
		t.Helper()
		if !d.Stacked || !d.StackSatisfied || d.Resolved ||
			d.StackBaseRef != wantBase || d.StackBasePRURL != wantPR || d.StackLinkStatus != wantLink {
			t.Fatalf("%s dependency = %+v, want base=%q pr=%q link=%q", where, d, wantBase, wantPR, wantLink)
		}
	}
	checkRawFields := func(where string, raw map[string]any, wantLink string) {
		t.Helper()
		for _, field := range []string{"stacked", "stack_satisfied", "stack_base_ref", "stack_base_pr_url", "stack_link_status"} {
			if _, ok := raw[field]; !ok {
				t.Fatalf("%s blocked_by missing %q: %+v", where, field, raw)
			}
		}
		if raw["stack_link_status"] != wantLink {
			t.Fatalf("%s stack_link_status = %v, want %q", where, raw["stack_link_status"], wantLink)
		}
	}

	blocker1, dep1, blocker1PR := newStackedPair("one")
	wantBase1 := workspace.BranchFor(blocker1.Key, "")
	wantPR1 := model.CanonicalPRURL(blocker1PR)
	if _, err := pool.Exec(ctx, `UPDATE ticket_dependencies SET stack_link_status = 'linked' WHERE ticket_id = $1 AND blocker_id = $2`, dep1.ID, blocker1.ID); err != nil {
		t.Fatal(err)
	}

	// Detail exposes the stacked edge fields and keeps resolved status-only.
	rec, detail := getDetail(dep1.Key)
	if detail.DependencyBlocked || len(detail.BlockedBy) != 1 {
		t.Fatalf("detail stacked relation: %+v", detail.BlockedBy)
	}
	checkDependency("detail", detail.BlockedBy[0], wantBase1, wantPR1, "linked")
	var rawDetail struct {
		Ticket struct {
			BlockedBy []map[string]any `json:"blocked_by"`
		} `json:"ticket"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rawDetail); err != nil {
		t.Fatal(err)
	}
	if len(rawDetail.Ticket.BlockedBy) != 1 {
		t.Fatalf("detail raw blocked_by: %s", rec.Body.String())
	}
	checkRawFields("detail", rawDetail.Ticket.BlockedBy[0], "linked")

	// List (the board's UI API) carries blocked_by summaries with the same
	// stacked metadata while omitting parent/subtasks/blocks detail arrays.
	listRec, list := listTickets()
	var listDep *model.Ticket
	for i := range list {
		if list[i].Key == dep1.Key {
			tk := list[i]
			listDep = &tk
		}
	}
	if listDep == nil || listDep.DependencyBlocked || len(listDep.BlockedBy) != 1 ||
		listDep.Parent != nil || len(listDep.Subtasks) != 0 || len(listDep.Blocks) != 0 {
		t.Fatalf("list stacked summary: %+v", listDep)
	}
	checkDependency("list", listDep.BlockedBy[0], wantBase1, wantPR1, "linked")
	var rawList []map[string]any
	if err := json.Unmarshal(listRec.Body.Bytes(), &rawList); err != nil {
		t.Fatal(err)
	}
	for _, item := range rawList {
		if item["key"] != dep1.Key {
			continue
		}
		blocked, ok := item["blocked_by"].([]any)
		if !ok || len(blocked) != 1 {
			t.Fatalf("list raw blocked_by for %s: %v", dep1.Key, item["blocked_by"])
		}
		checkRawFields("list", blocked[0].(map[string]any), "linked")
	}

	// A satisfied stacked edge permits a forward transition and a queued run
	// snapshotting the stacked base; done stays blocked.
	if rec := transition(dep1.Key, "in_progress", ""); rec.Code != http.StatusOK {
		t.Fatalf("satisfied stacked transition = %d %s", rec.Code, rec.Body.String())
	}
	if rec := transition(dep1.Key, "done", ""); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "stacked dependency satisfied") ||
		!strings.Contains(rec.Body.String(), blocker1.Key) {
		t.Fatalf("satisfied stacked done = %d %s, want 409 stacked satisfied", rec.Code, rec.Body.String())
	}
	runRec := createRun(dep1.Key)
	if runRec.Code != http.StatusCreated {
		t.Fatalf("satisfied stacked run = %d %s", runRec.Code, runRec.Body.String())
	}
	var run model.AgentRun
	if err := json.Unmarshal(runRec.Body.Bytes(), &run); err != nil {
		t.Fatalf("decode stacked run: %v (%s)", err, runRec.Body.String())
	}
	if run.BaseBranch != wantBase1 || run.StackBlockerKey != blocker1.Key || run.StackBlockerPRURL != wantPR1 {
		t.Fatalf("stacked run snapshot = (%q, %q, %q), want (%q, %q, %q)",
			run.BaseBranch, run.StackBlockerKey, run.StackBlockerPRURL, wantBase1, blocker1.Key, wantPR1)
	}

	// An invalidated stacked edge returns clear 409s for transitions and run
	// creation, with no run queued.
	blocker2, dep2, _ := newStackedPair("two")
	if _, err := st.TransitionTicket(ctx, blocker2.ID, model.StatusInReview, model.StatusBlocked, "", &opID, admin.Role.Name); err != nil {
		t.Fatal(err)
	}
	_, invDetail := getDetail(dep2.Key)
	if !invDetail.DependencyBlocked || len(invDetail.BlockedBy) != 1 ||
		!invDetail.BlockedBy[0].Stacked || invDetail.BlockedBy[0].StackSatisfied || invDetail.BlockedBy[0].Resolved {
		t.Fatalf("invalidated detail: %+v", invDetail.BlockedBy)
	}
	rec = transition(dep2.Key, "in_progress", "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "stacked dependency invalidated") ||
		!strings.Contains(rec.Body.String(), blocker2.Key) || !strings.Contains(rec.Body.String(), "stack_dependency") {
		t.Fatalf("invalidated transition = %d %s, want 409 invalidated", rec.Code, rec.Body.String())
	}
	rec = createRun(dep2.Key)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "stacked dependency invalidated") ||
		!strings.Contains(rec.Body.String(), blocker2.Key) {
		t.Fatalf("invalidated run = %d %s, want 409 invalidated", rec.Code, rec.Body.String())
	}
	var runCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_runs WHERE ticket_id = $1`, dep2.ID).Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if runCount != 0 {
		t.Fatalf("invalidated stacked edge queued %d run(s)", runCount)
	}
}

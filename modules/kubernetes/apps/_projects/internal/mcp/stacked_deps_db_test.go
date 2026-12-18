package mcp

// Stacked dependency MCP surface (INFRA-149, sub-ticket 2 of INFRA-143)
// against a real PostgreSQL when PROJECTS_TEST_DATABASE_URL is set: the
// stack_dependency tool's ValidateEditTicket authorization and flag gate,
// hard-blocking defaults for add_dependency/create_ticket, stacked metadata in
// get_ticket/get_board, relaxed dispatch_run/dispatch_review/transition_ticket
// gating for satisfied edges with clear invalidated-edge errors, and the
// unchanged refusals for dispatch_conflict_fix and CheckArmTarget.

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestStackedDependencyToolsAgainstPostgres(t *testing.T) {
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

	slug := fmt.Sprintf("stk%d", time.Now().UnixNano()%1_000_000)
	proj, err := st.CreateProject(ctx, slug, "STK", "Stacked tools", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repoURL := "https://github.com/ShamrockSystems/infrastructure"
	baseBranch := "main"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repoURL, BaseBranch: &baseBranch}); err != nil {
		t.Fatal(err)
	}
	proj.RepoURL, proj.BaseBranch = repoURL, baseBranch

	cat, err := catalog.Parse([]byte(`{
	  "models": [
	    {"id": "st-high", "tier": 3, "backend": "qwen4:high", "max_concurrent": 10},
	    {"id": "st-mid", "tier": 2, "backend": "qwen9b:high", "max_concurrent": 10}
	  ],
	  "tiers": {"4": "strong", "3": "high-mid", "2": "mid", "1": "low-mid"},
	  "policy": {"orchestrator": "st-mid", "reviewer_min_tier": 2}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(st, nil, nil, dispatch.New(st, cat), "https://project.example")

	allTrans := make([]model.TransitionRule, 0, len(model.AllStatuses)*len(model.AllStatuses))
	for _, from := range model.AllStatuses {
		for _, to := range model.AllStatuses {
			allTrans = append(allTrans, model.TransitionRule{From: from, To: to})
		}
	}
	admin := auth.Caller{
		Principal: model.Principal{ID: opID, DisplayName: "herdr VM", TrustTier: model.TrustInternal},
		Role: model.VirtualRole{
			Name:                  "orchestrator",
			Capabilities:          []string{model.CapTicketCreate, model.CapTicketEdit, model.CapTicketTransition, model.CapTicketCloseDone, model.CapRunDispatch},
			AllowedCreateStatuses: model.AllStatuses,
			AllowedTransitions:    allTrans,
		},
		ProjectScope: []string{proj.Slug},
	}
	mustCall := func(c auth.Caller, name string, args any) string {
		t.Helper()
		text, isErr := callTool(t, srv, c, name, args)
		if isErr {
			t.Fatalf("%s refused: %s", name, text)
		}
		return text
	}
	refused := func(c auth.Caller, name string, args any, wants ...string) {
		t.Helper()
		text, isErr := callTool(t, srv, c, name, args)
		if !isErr {
			t.Fatalf("%s unexpectedly succeeded: %s", name, text)
		}
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Fatalf("%s: refusal %q does not contain %q", name, text, want)
			}
		}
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
	prNum := 8000
	probeStackedPR := func(tk model.Ticket, baseRef string) string {
		t.Helper()
		prNum++
		prURL := fmt.Sprintf("%s/pull/%d", repoURL, prNum)
		if _, err := st.UpdateTicket(ctx, tk.ID, store.UpdateTicketParams{PRURL: &prURL}, nil, "test"); err != nil {
			t.Fatal(err)
		}
		probe(t, st, proj.Slug, model.PRObservation{
			TicketKey: tk.Key, URL: prURL, Number: prNum,
			HeadRef: workspace.BranchFor(tk.Key, ""), HeadSHA: fmt.Sprintf("head%04d", prNum),
			BaseRef: baseRef, BaseSHA: "base0000", Author: "app/shamrock-agents",
			Mergeable: model.MergeableMergeable, GitHubLabels: []string{},
		})
		return prURL
	}
	newHardPair := func(tag string) (blocker, dep model.Ticket, blockerPR string) {
		t.Helper()
		blocker = mkTicket("blocker-"+tag, model.StatusInReview)
		blockerPR = probeStackedPR(blocker, "main")
		dep = mkTicket("dep-"+tag, model.StatusReady)
		added := decodeStackedTool[model.Ticket](t, "add_dependency", mustCall(admin, "add_dependency", map[string]string{
			"ticket_key": dep.Key, "blocker_key": blocker.Key,
		}))
		if len(added.BlockedBy) != 1 || added.BlockedBy[0].Key != blocker.Key ||
			added.BlockedBy[0].Stacked || added.BlockedBy[0].StackSatisfied || !added.DependencyBlocked {
			t.Fatalf("add_dependency must stay hard-blocking by default: %+v", added.BlockedBy)
		}
		return blocker, dep, blockerPR
	}
	stackEdge := func(dep, blocker model.Ticket) model.Ticket {
		t.Helper()
		return decodeStackedTool[model.Ticket](t, "stack_dependency", mustCall(admin, "stack_dependency", map[string]any{
			"ticket_key": dep.Key, "blocker_key": blocker.Key, "stacked": true,
		}))
	}
	runCount := func(ticketID string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_runs WHERE ticket_id = $1`, ticketID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if st.StackedDispatch {
		t.Fatal("store.StackedDispatch must default off")
	}
	blocker1, dep1, blocker1PR := newHardPair("one")

	// Flag off: opting in is refused, and the hard dependency still blocks
	// dispatch_run. create_ticket with depends_on also stays hard-blocking.
	refused(admin, "stack_dependency", map[string]any{
		"ticket_key": dep1.Key, "blocker_key": blocker1.Key, "stacked": true,
	}, "PROJECTS_STACKED_DISPATCH", "disabled")
	refused(admin, "dispatch_run", map[string]any{
		"project": proj.Slug, "ticket_key": dep1.Key, "prompt": "must not run",
	}, dep1.Key+" is blocked by", blocker1.Key+" (in_review)")
	created := decodeStackedTool[model.Ticket](t, "create_ticket", mustCall(admin, "create_ticket", map[string]any{
		"project": proj.Slug, "title": "created hard dep", "status": "ready", "depends_on": []string{blocker1.Key},
	}))
	if !created.DependencyBlocked || len(created.BlockedBy) != 1 ||
		created.BlockedBy[0].Key != blocker1.Key || created.BlockedBy[0].Stacked || created.BlockedBy[0].StackSatisfied {
		t.Fatalf("create_ticket depends_on must stay hard-blocking by default: %+v", created.BlockedBy)
	}

	// stack_dependency is authorized with ValidateEditTicket, like the other
	// link edits.
	noEdit := auth.Caller{
		Principal:    model.Principal{ID: opID, DisplayName: "viewer", TrustTier: model.TrustInternal},
		Role:         model.VirtualRole{Name: "viewer"},
		ProjectScope: []string{proj.Slug},
	}
	wrongScope := auth.Caller{
		Principal:    model.Principal{ID: opID, DisplayName: "worker", TrustTier: model.TrustInternal},
		Role:         model.VirtualRole{Name: "worker", Capabilities: []string{model.CapTicketEdit}},
		ProjectScope: []string{"elsewhere"},
	}
	foreignRole := auth.Caller{
		Principal: model.Principal{ID: opID, DisplayName: "foreign", TrustTier: model.TrustInternal},
		Role: model.VirtualRole{
			Name:                 "foreign-contributor",
			Capabilities:         []string{model.CapTicketEdit},
			RequireSwarmEligible: true,
		},
		ProjectScope: []string{proj.Slug},
	}
	stackArgs := map[string]any{"ticket_key": dep1.Key, "blocker_key": blocker1.Key, "stacked": true}
	refused(noEdit, "stack_dependency", stackArgs, `lacks capability "ticket:edit"`)
	refused(wrongScope, "stack_dependency", stackArgs, "not scoped to project")
	refused(foreignRole, "stack_dependency", stackArgs, "may only edit tickets labeled swarm-eligible")

	st.StackedDispatch = true
	unlinked := mkTicket("unlinked", model.StatusReady)
	refused(admin, "stack_dependency", map[string]any{
		"ticket_key": unlinked.Key, "blocker_key": blocker1.Key, "stacked": true,
	}, "does not depend on")
	refused(admin, "stack_dependency", map[string]any{
		"ticket_key": blocker1.Key, "blocker_key": blocker1.Key, "stacked": true,
	}, "itself")

	// Opt the edge in: satisfied stacked edge exposes all stack metadata and
	// clears dependency_blocked while Resolved stays done/wontfix only.
	stacked1 := stackEdge(dep1, blocker1)
	wantBase1 := workspace.BranchFor(blocker1.Key, "")
	wantPR1 := model.CanonicalPRURL(blocker1PR)
	checkDependency := func(where string, d model.TicketDependency, wantLink string) {
		t.Helper()
		if !d.Stacked || !d.StackSatisfied || d.Resolved ||
			d.StackBaseRef != wantBase1 || d.StackBasePRURL != wantPR1 || d.StackLinkStatus != wantLink {
			t.Fatalf("%s stacked dependency = %+v, want base=%q pr=%q link=%q", where, d, wantBase1, wantPR1, wantLink)
		}
	}
	if stacked1.DependencyBlocked || len(stacked1.BlockedBy) != 1 {
		t.Fatalf("stacked dependency result: %+v", stacked1)
	}
	checkDependency("stack_dependency", stacked1.BlockedBy[0], "")
	if _, err := pool.Exec(ctx, `UPDATE ticket_dependencies SET stack_link_status = 'linked' WHERE ticket_id = $1 AND blocker_id = $2`, dep1.ID, blocker1.ID); err != nil {
		t.Fatal(err)
	}

	getText := mustCall(admin, "get_ticket", map[string]string{"key": dep1.Key})
	var rawGet struct {
		Ticket struct {
			BlockedBy []map[string]any `json:"blocked_by"`
		} `json:"ticket"`
	}
	if err := json.Unmarshal([]byte(getText), &rawGet); err != nil {
		t.Fatalf("decode raw get_ticket: %v (%s)", err, getText)
	}
	if len(rawGet.Ticket.BlockedBy) != 1 {
		t.Fatalf("get_ticket raw blocked_by = %s", getText)
	}
	for _, field := range []string{"stacked", "stack_satisfied", "stack_base_ref", "stack_base_pr_url", "stack_link_status"} {
		if _, ok := rawGet.Ticket.BlockedBy[0][field]; !ok {
			t.Fatalf("get_ticket blocked_by missing %q: %s", field, getText)
		}
	}
	if rawGet.Ticket.BlockedBy[0]["stack_link_status"] != "linked" {
		t.Fatalf("get_ticket stack_link_status = %v", rawGet.Ticket.BlockedBy[0]["stack_link_status"])
	}
	gotDetail := decodeStackedTool[struct {
		Ticket model.Ticket `json:"ticket"`
	}](t, "get_ticket", getText).Ticket
	if gotDetail.DependencyBlocked || len(gotDetail.BlockedBy) != 1 {
		t.Fatalf("get_ticket stacked relation: %+v", gotDetail.BlockedBy)
	}
	checkDependency("get_ticket", gotDetail.BlockedBy[0], "linked")

	board := decodeStackedTool[struct {
		Columns map[model.TicketStatus][]model.TicketSummary `json:"columns"`
	}](t, "get_board", mustCall(admin, "get_board", map[string]string{"project": proj.Slug}))
	var dep1Summary *model.TicketSummary
	for _, col := range board.Columns {
		for i := range col {
			if col[i].Key == dep1.Key {
				s := col[i]
				dep1Summary = &s
			}
		}
	}
	if dep1Summary == nil || dep1Summary.DependencyBlocked || len(dep1Summary.BlockedBy) != 1 {
		t.Fatalf("get_board dep summary: %+v", dep1Summary)
	}
	checkDependency("get_board", dep1Summary.BlockedBy[0], "linked")

	// dispatch_run accepts the satisfied stacked edge and snapshots its base.
	runResp := decodeStackedTool[struct {
		RunID string `json:"run_id"`
	}](t, "dispatch_run", mustCall(admin, "dispatch_run", map[string]any{
		"project": proj.Slug, "ticket_key": dep1.Key, "prompt": "stacked work",
	}))
	run, err := st.GetRun(ctx, runResp.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.BaseBranch != wantBase1 || run.StackBlockerKey != blocker1.Key || run.StackBlockerPRURL != wantPR1 {
		t.Fatalf("stacked run snapshot = (%q, %q, %q), want (%q, %q, %q)",
			run.BaseBranch, run.StackBlockerKey, run.StackBlockerPRURL, wantBase1, blocker1.Key, wantPR1)
	}
	// transition_ticket accepts satisfied stacked edges for forward moves...
	moved := decodeStackedTool[model.Ticket](t, "transition_ticket", mustCall(admin, "transition_ticket", map[string]string{
		"key": dep1.Key, "to_status": "in_progress",
	}))
	if moved.Status != model.StatusInProgress {
		t.Fatalf("satisfied stacked transition status = %s", moved.Status)
	}
	// ...but done still requires the blocker itself to be done/wontfix.
	refused(admin, "transition_ticket", map[string]string{
		"key": dep1.Key, "to_status": "done",
	}, "stacked dependency satisfied", blocker1.Key+" (in_review")

	// dispatch_review accepts a satisfied stacked edge too.
	blocker2, dep2, _ := newHardPair("two")
	stackEdge(dep2, blocker2)
	dep2PR := fmt.Sprintf("%s/pull/9100", repoURL)
	if _, err := st.UpdateTicket(ctx, dep2.ID, store.UpdateTicketParams{PRURL: &dep2PR}, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if got := decodeStackedTool[model.Ticket](t, "transition_ticket", mustCall(admin, "transition_ticket", map[string]string{
		"key": dep2.Key, "to_status": "in_progress",
	})); got.Status != model.StatusInProgress {
		t.Fatalf("dep2 -> in_progress: %s", got.Status)
	}
	if got := decodeStackedTool[model.Ticket](t, "transition_ticket", mustCall(admin, "transition_ticket", map[string]string{
		"key": dep2.Key, "to_status": "in_review", "pr_url": dep2PR,
	})); got.Status != model.StatusInReview {
		t.Fatalf("dep2 -> in_review: %s", got.Status)
	}
	reviewResp := decodeStackedTool[struct {
		RunID string `json:"run_id"`
	}](t, "dispatch_review", mustCall(admin, "dispatch_review", map[string]string{"key": dep2.Key}))
	if reviewResp.RunID == "" {
		t.Fatal("dispatch_review returned no run_id")
	}
	reviewRun, err := st.GetRun(ctx, reviewResp.RunID)
	if err != nil {
		t.Fatal(err)
	}
	wantBase2 := workspace.BranchFor(blocker2.Key, "")
	if reviewRun.AssumedRole != "reviewer" || reviewRun.BaseBranch != wantBase2 || reviewRun.StackBlockerKey != blocker2.Key {
		t.Fatalf("stacked review run = role %q base %q blocker %q, want reviewer/%q/%q",
			reviewRun.AssumedRole, reviewRun.BaseBranch, reviewRun.StackBlockerKey, wantBase2, blocker2.Key)
	}

	// Invalidated stacked edge: dispatch_run, dispatch_review and
	// transition_ticket all refuse with a clear invalidated error naming the
	// blocker and the stack_dependency/unstack recovery.
	blocker3, dep3, _ := newHardPair("three")
	stackEdge(dep3, blocker3)
	dep3PR := fmt.Sprintf("%s/pull/9200", repoURL)
	if _, err := st.UpdateTicket(ctx, dep3.ID, store.UpdateTicketParams{PRURL: &dep3PR}, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if got := decodeStackedTool[model.Ticket](t, "transition_ticket", mustCall(admin, "transition_ticket", map[string]string{
		"key": blocker3.Key, "to_status": "blocked",
	})); got.Status != model.StatusBlocked {
		t.Fatalf("blocker3 -> blocked: %s", got.Status)
	}
	invDetail := decodeStackedTool[struct {
		Ticket model.Ticket `json:"ticket"`
	}](t, "get_ticket", mustCall(admin, "get_ticket", map[string]string{"key": dep3.Key})).Ticket
	if !invDetail.DependencyBlocked || len(invDetail.BlockedBy) != 1 ||
		!invDetail.BlockedBy[0].Stacked || invDetail.BlockedBy[0].StackSatisfied || invDetail.BlockedBy[0].Resolved {
		t.Fatalf("invalidated stacked relation: %+v", invDetail.BlockedBy)
	}
	invWant := []string{"stacked dependency invalidated", blocker3.Key, "stack_dependency", "unstack"}
	refused(admin, "dispatch_run", map[string]any{
		"project": proj.Slug, "ticket_key": dep3.Key, "prompt": "must not run",
	}, invWant...)
	refused(admin, "dispatch_review", map[string]string{"key": dep3.Key}, invWant...)
	refused(admin, "transition_ticket", map[string]string{
		"key": dep3.Key, "to_status": "in_progress",
	}, invWant...)
	if n := runCount(dep3.ID); n != 0 {
		t.Fatalf("invalidated stacked edge queued %d run(s)", n)
	}

	// dispatch_conflict_fix still refuses the satisfied stacked edge (stacked
	// conflicts stay manual), even when the PR itself would pass
	// CheckConflictFix.
	blocker4, dep4, _ := newHardPair("four")
	stackEdge(dep4, blocker4)
	dep4PR := fmt.Sprintf("%s/pull/9300", repoURL)
	if _, err := st.UpdateTicket(ctx, dep4.ID, store.UpdateTicketParams{PRURL: &dep4PR}, nil, "test"); err != nil {
		t.Fatal(err)
	}
	for _, to := range []model.TicketStatus{model.StatusInProgress, model.StatusInReview} {
		args := map[string]string{"key": dep4.Key, "to_status": string(to)}
		if to == model.StatusInReview {
			args["pr_url"] = dep4PR
		}
		if got := decodeStackedTool[model.Ticket](t, "transition_ticket", mustCall(admin, "transition_ticket", args)); got.Status != to {
			t.Fatalf("dep4 -> %s: %s", to, got.Status)
		}
	}
	probe(t, st, proj.Slug, model.PRObservation{
		TicketKey: dep4.Key, URL: dep4PR, Number: 9300,
		HeadRef: workspace.BranchFor(dep4.Key, ""), HeadSHA: "head9300",
		BaseRef: "main", BaseSHA: "base9300", Author: "app/shamrock-agents",
		Mergeable: model.MergeableConflicting, ConflictFiles: []string{"AGENTS.md"},
	})
	refused(admin, "dispatch_conflict_fix", map[string]string{"key": dep4.Key},
		"stacked dependency", blocker4.Key, "manual")

	// CheckArmTarget stays refused for stacked PRs.
	armTicket := decodeStackedTool[struct {
		Ticket model.Ticket `json:"ticket"`
	}](t, "get_ticket", mustCall(admin, "get_ticket", map[string]string{"key": dep4.Key})).Ticket
	armPR, err := st.GetPullRequest(ctx, dep4PR)
	if err != nil {
		t.Fatal(err)
	}
	armPR.Stack = &model.PRStack{Number: 55, Position: 1, Size: 2, BaseRef: "base9300"}
	armTicket.Labels = []string{"review-approved"}
	if err := store.CheckArmTarget(armTicket, "main", &armPR, armPR.HeadSHA); err == nil || !strings.Contains(err.Error(), "stack") {
		t.Fatalf("CheckArmTarget(stacked PR) = %v, want stacked refusal", err)
	}

	// Unstack works over MCP even when PROJECTS_STACKED_DISPATCH is off again,
	// restoring hard depends_on blocking on the invalidated edge.
	st.StackedDispatch = false
	detached := decodeStackedTool[model.Ticket](t, "stack_dependency", mustCall(admin, "stack_dependency", map[string]any{
		"ticket_key": dep3.Key, "blocker_key": blocker3.Key, "stacked": false,
	}))
	if len(detached.BlockedBy) != 1 || detached.BlockedBy[0].Stacked || detached.BlockedBy[0].StackSatisfied || !detached.DependencyBlocked {
		t.Fatalf("detached stacked edge: %+v", detached.BlockedBy)
	}
}

func decodeStackedTool[T any](t *testing.T, name, text string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("%s: decode response: %v (%s)", name, err, text)
	}
	return v
}

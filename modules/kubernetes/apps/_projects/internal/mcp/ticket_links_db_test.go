package mcp

// MCP ticket relationship tools (INFRA-105) end to end against a real
// PostgreSQL when PROJECTS_TEST_DATABASE_URL is set: create_ticket with
// parent_key/depends_on (and its subtask thread), the set_parent /
// add_dependency / remove_dependency tools through ValidateEditTicket
// permissions, relations in get_ticket/get_board/search_tickets, and the
// dependency-blocked refusals from transition_ticket and every dispatch tool.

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
	"shamrock.systems/projects/internal/discord"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

// linkThreadRecorder is a minimal discord.ChannelManager that records the
// ticket threads ensured by MCP create_ticket/get_ticket calls.
type linkThreadRecorder struct {
	enabled bool
	ensured []string
}

func (r *linkThreadRecorder) Enabled() bool { return r.enabled }

func (r *linkThreadRecorder) EnsureBoardChannel(context.Context, model.Project) (model.ChannelBinding, error) {
	return model.ChannelBinding{}, fmt.Errorf("unused")
}

func (r *linkThreadRecorder) EnsureTicketThread(_ context.Context, t model.Ticket) (model.ChannelBinding, error) {
	r.ensured = append(r.ensured, t.Key)
	return model.ChannelBinding{
		Kind:             model.ChannelKindThread,
		DiscordGuildID:   "guild1",
		DiscordChannelID: "chan-" + t.Key,
	}, nil
}

func (r *linkThreadRecorder) Post(context.Context, discord.PostTarget, *string, string, string, string, model.TrustTier, string, bool, *discord.MessageEmbed) (model.ChannelMessage, error) {
	return model.ChannelMessage{}, fmt.Errorf("unused")
}

func decodeLinkTool[T any](t *testing.T, name, text string, isErr bool) T {
	t.Helper()
	if isErr {
		t.Fatalf("%s refused: %s", name, text)
	}
	var v T
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("%s: decode response: %v (%s)", name, err, text)
	}
	return v
}

func TestTicketLinksToolsAgainstPostgres(t *testing.T) {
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

	slug := fmt.Sprintf("tl%d", time.Now().UnixNano()%1_000_000)
	proj, err := st.CreateProject(ctx, slug, strings.ToUpper(slug), "Ticket links", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repo := "https://github.com/Example/Repo.git"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repo}); err != nil {
		t.Fatal(err)
	}
	otherSlug := slug + "o"
	otherProj, err := st.CreateProject(ctx, otherSlug, "O"+strings.ToUpper(slug), "Other project", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}

	cat, err := catalog.Parse([]byte(`{
	  "models": [
	    {"id": "tl-high", "tier": 3, "backend": "qwen4:high", "max_concurrent": 10},
	    {"id": "tl-mid", "tier": 2, "backend": "qwen9b:high", "max_concurrent": 10}
	  ],
	  "tiers": {"4": "strong", "3": "high-mid", "2": "mid", "1": "low-mid"},
	  "policy": {"orchestrator": "tl-mid", "reviewer_min_tier": 2}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	threads := &linkThreadRecorder{enabled: true}
	srv := NewServer(st, threads, nil, dispatch.New(st, cat), "https://project.example")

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
	createTicket := func(args map[string]any) model.Ticket {
		t.Helper()
		text := mustCall(admin, "create_ticket", args)
		return decodeLinkTool[model.Ticket](t, "create_ticket", text, false)
	}
	getTicket := func(key string) model.Ticket {
		t.Helper()
		text := mustCall(admin, "get_ticket", map[string]string{"key": key})
		resp := decodeLinkTool[struct {
			Ticket model.Ticket `json:"ticket"`
		}](t, "get_ticket", text, false)
		return resp.Ticket
	}

	// create_ticket with parent_key and depends_on links atomically, and the
	// subtask still gets its thread.
	parent := createTicket(map[string]any{"project": proj.Slug, "title": "parent " + slug, "status": "ready"})
	blocker := createTicket(map[string]any{"project": proj.Slug, "title": "blocker " + slug, "status": "ready"})
	child := createTicket(map[string]any{
		"project": proj.Slug, "title": "child " + slug, "status": "ready",
		"parent_key": parent.Key, "depends_on": []string{blocker.Key},
	})
	if child.Parent == nil || child.Parent.Key != parent.Key || child.ParentKey != parent.Key {
		t.Fatalf("created child parent: %+v / %q", child.Parent, child.ParentKey)
	}
	if !child.DependencyBlocked || len(child.BlockedBy) != 1 || child.BlockedBy[0].Key != blocker.Key ||
		len(child.BlockedByKeys) != 1 || child.BlockedByKeys[0] != blocker.Key || child.BlockedByCount != 1 {
		t.Fatalf("created child dependencies: blocked=%v blocked_by=%+v keys=%v", child.DependencyBlocked, child.BlockedBy, child.BlockedByKeys)
	}
	if child.DiscordThreadID != "chan-"+child.Key || child.DiscordURL == "" {
		t.Fatalf("subtask thread not ensured: thread=%q url=%q", child.DiscordThreadID, child.DiscordURL)
	}
	if !containsStr(threads.ensured, child.Key) {
		t.Fatalf("EnsureTicketThread was not called for subtask %s: %v", child.Key, threads.ensured)
	}

	// get_ticket returns the detail relations from both sides of the links.
	parentDetail := getTicket(parent.Key)
	if len(parentDetail.Subtasks) != 1 || parentDetail.Subtasks[0].Key != child.Key ||
		parentDetail.SubtaskTotal != 1 || parentDetail.SubtaskDone != 0 || parentDetail.DependencyBlocked {
		t.Fatalf("parent detail: subtasks=%+v progress=%d/%d blocked=%v", parentDetail.Subtasks, parentDetail.SubtaskDone, parentDetail.SubtaskTotal, parentDetail.DependencyBlocked)
	}
	blockerDetail := getTicket(blocker.Key)
	if len(blockerDetail.Blocks) != 1 || blockerDetail.Blocks[0].Key != child.Key {
		t.Fatalf("blocker detail blocks: %+v", blockerDetail.Blocks)
	}
	childDetail := getTicket(child.Key)
	if childDetail.Parent == nil || childDetail.Parent.Key != parent.Key ||
		len(childDetail.BlockedBy) != 1 || childDetail.BlockedBy[0].Key != blocker.Key || !childDetail.DependencyBlocked {
		t.Fatalf("child detail relations: parent=%+v blocked_by=%+v blocked=%v", childDetail.Parent, childDetail.BlockedBy, childDetail.DependencyBlocked)
	}

	// set_parent: cycles, self-links, cross-project parents and closed
	// tickets are refused by the store with readable errors; empty clears.
	refused(admin, "set_parent", map[string]string{"ticket_key": parent.Key, "parent_key": child.Key}, "cycle")
	refused(admin, "set_parent", map[string]string{"ticket_key": child.Key, "parent_key": child.Key}, "itself")
	foreign, err := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: otherProj.ID, Title: "foreign " + slug, Status: model.StatusReady, SourceTrust: model.TrustInternal})
	if err != nil {
		t.Fatal(err)
	}
	refused(admin, "set_parent", map[string]string{"ticket_key": child.Key, "parent_key": foreign.Key}, "same project")

	cleared := decodeLinkTool[model.Ticket](t, "set_parent",
		mustCall(admin, "set_parent", map[string]string{"ticket_key": child.Key, "parent_key": ""}), false)
	if cleared.Parent != nil || cleared.ParentKey != "" {
		t.Fatalf("cleared parent: %+v / %q", cleared.Parent, cleared.ParentKey)
	}
	if pd := getTicket(parent.Key); len(pd.Subtasks) != 0 {
		t.Fatalf("parent still lists subtasks after clear: %+v", pd.Subtasks)
	}
	relinked := decodeLinkTool[model.Ticket](t, "set_parent",
		mustCall(admin, "set_parent", map[string]string{"ticket_key": child.Key, "parent_key": parent.Key}), false)
	if relinked.Parent == nil || relinked.Parent.Key != parent.Key || relinked.ParentKey != parent.Key {
		t.Fatalf("relinked parent: %+v / %q", relinked.Parent, relinked.ParentKey)
	}

	// add_dependency / remove_dependency: idempotent add, readable
	// self/cross-project errors, removal and missing-edge error.
	refused(admin, "add_dependency", map[string]string{"ticket_key": child.Key, "blocker_key": child.Key}, "itself")
	refused(admin, "add_dependency", map[string]string{"ticket_key": child.Key, "blocker_key": foreign.Key}, "same project")
	idem := decodeLinkTool[model.Ticket](t, "add_dependency",
		mustCall(admin, "add_dependency", map[string]string{"ticket_key": child.Key, "blocker_key": blocker.Key}), false)
	if len(idem.BlockedBy) != 1 || idem.BlockedBy[0].Key != blocker.Key {
		t.Fatalf("idempotent add_dependency: %+v", idem.BlockedBy)
	}
	removed := decodeLinkTool[model.Ticket](t, "remove_dependency",
		mustCall(admin, "remove_dependency", map[string]string{"ticket_key": child.Key, "blocker_key": blocker.Key}), false)
	if removed.DependencyBlocked || len(removed.BlockedBy) != 0 || len(removed.BlockedByKeys) != 0 {
		t.Fatalf("removed dependency: blocked=%v blocked_by=%+v keys=%v", removed.DependencyBlocked, removed.BlockedBy, removed.BlockedByKeys)
	}
	refused(admin, "remove_dependency", map[string]string{"ticket_key": child.Key, "blocker_key": blocker.Key}, "does not depend on")
	// Restore the blocking edge for the refusal checks below.
	restored := decodeLinkTool[model.Ticket](t, "add_dependency",
		mustCall(admin, "add_dependency", map[string]string{"ticket_key": child.Key, "blocker_key": blocker.Key}), false)
	if !restored.DependencyBlocked || len(restored.BlockedBy) != 1 {
		t.Fatalf("restored dependency: %+v", restored)
	}

	// Closed tickets refuse all three link edits.
	closed, err := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: proj.ID, Title: "closed " + slug, Status: model.StatusDone, SourceTrust: model.TrustInternal})
	if err != nil {
		t.Fatal(err)
	}
	refused(admin, "set_parent", map[string]string{"ticket_key": closed.Key, "parent_key": parent.Key}, "closed")
	refused(admin, "add_dependency", map[string]string{"ticket_key": closed.Key, "blocker_key": blocker.Key}, "closed")
	refused(admin, "remove_dependency", map[string]string{"ticket_key": closed.Key, "blocker_key": blocker.Key}, "closed")

	// Link edits go through ValidateEditTicket: capability, project scope and
	// the existing swarm-eligible check are unchanged.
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
	for _, tc := range []struct {
		name string
		args map[string]string
	}{
		{"set_parent", map[string]string{"ticket_key": child.Key, "parent_key": parent.Key}},
		{"add_dependency", map[string]string{"ticket_key": child.Key, "blocker_key": blocker.Key}},
		{"remove_dependency", map[string]string{"ticket_key": child.Key, "blocker_key": blocker.Key}},
	} {
		refused(noEdit, tc.name, tc.args, `lacks capability "ticket:edit"`)
		refused(wrongScope, tc.name, tc.args, `not scoped to project`)
		refused(foreignRole, tc.name, tc.args, `may only edit tickets labeled swarm-eligible`)
	}
	swarmTicket := createTicket(map[string]any{
		"project": proj.Slug, "title": "swarm " + slug, "status": "ready", "labels": []string{"swarm-eligible"},
	})
	if got := decodeLinkTool[model.Ticket](t, "add_dependency",
		mustCall(foreignRole, "add_dependency", map[string]string{"ticket_key": swarmTicket.Key, "blocker_key": blocker.Key}), false); !got.DependencyBlocked {
		t.Fatalf("foreign-contributor could not link a swarm-eligible ticket: %+v", got)
	}

	// get_board and search_tickets summaries carry parent, subtask progress
	// and dependency-blocked state with blocker keys.
	doneSub := createTicket(map[string]any{
		"project": proj.Slug, "title": "done sub " + slug, "status": "ready", "parent_key": parent.Key,
	})
	if got := decodeLinkTool[model.Ticket](t, "transition_ticket",
		mustCall(admin, "transition_ticket", map[string]string{"key": doneSub.Key, "to_status": "done"}), false); got.Status != model.StatusDone {
		t.Fatalf("done subtask status: %s", got.Status)
	}
	board := decodeLinkTool[struct {
		Columns map[model.TicketStatus][]model.TicketSummary `json:"columns"`
	}](t, "get_board", mustCall(admin, "get_board", map[string]string{"project": proj.Slug}), false)
	var parentSummary, childSummary *model.TicketSummary
	for _, col := range board.Columns {
		for i := range col {
			switch col[i].Key {
			case parent.Key:
				s := col[i]
				parentSummary = &s
			case child.Key:
				s := col[i]
				childSummary = &s
			}
		}
	}
	if parentSummary == nil || parentSummary.SubtaskTotal != 2 || parentSummary.SubtaskDone != 1 || parentSummary.DependencyBlocked {
		t.Fatalf("get_board parent summary: %+v", parentSummary)
	}
	if childSummary == nil || childSummary.ParentKey != parent.Key || !childSummary.DependencyBlocked ||
		childSummary.BlockedByCount != 1 || len(childSummary.BlockedByKeys) != 1 || childSummary.BlockedByKeys[0] != blocker.Key {
		t.Fatalf("get_board child summary: %+v", childSummary)
	}
	found := decodeLinkTool[[]model.Ticket](t, "search_tickets",
		mustCall(admin, "search_tickets", map[string]string{"project": proj.Slug, "query": slug}), false)
	var searchParent, searchChild *model.Ticket
	for i := range found {
		switch found[i].Key {
		case parent.Key:
			tk := found[i]
			searchParent = &tk
		case child.Key:
			tk := found[i]
			searchChild = &tk
		}
	}
	if searchParent == nil || searchParent.SubtaskTotal != 2 || searchParent.SubtaskDone != 1 {
		t.Fatalf("search_tickets parent summary: %+v", searchParent)
	}
	if searchChild == nil || searchChild.ParentKey != parent.Key || !searchChild.DependencyBlocked ||
		len(searchChild.BlockedByKeys) != 1 || searchChild.BlockedByKeys[0] != blocker.Key {
		t.Fatalf("search_tickets child summary: %+v", searchChild)
	}

	countRuns := func(ticketID string) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_runs WHERE ticket_id = $1`, ticketID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	wantBlocker := blocker.Key + " (ready)"

	// Forward transitions refuse with the store's blocker list; parking to
	// backlog still works.
	refused(admin, "transition_ticket", map[string]string{"key": child.Key, "to_status": "in_progress"},
		child.Key+" is blocked by", wantBlocker)
	if got := getTicket(child.Key); got.Status != model.StatusReady {
		t.Fatalf("blocked transition changed status to %s", got.Status)
	}

	// dispatch_run refuses a blocked ticket and lists its unfinished blockers.
	refused(admin, "dispatch_run", map[string]any{
		"project": proj.Slug, "ticket_key": child.Key, "prompt": "should not run",
	}, child.Key+" is blocked by", wantBlocker)
	if n := countRuns(child.ID); n != 0 {
		t.Fatalf("blocked dispatch_run queued %d run(s)", n)
	}

	// dispatch_review refuses a blocked in-review ticket with a PR.
	reviewDep, err := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: proj.ID, Title: "review dep " + slug, Status: model.StatusInReview, SourceTrust: model.TrustInternal})
	if err != nil {
		t.Fatal(err)
	}
	reviewPR := fmt.Sprintf("https://github.com/Example/Repo/pull/%d", reviewDep.Number)
	if _, err := st.UpdateTicket(ctx, reviewDep.ID, store.UpdateTicketParams{PRURL: &reviewPR}, nil, "test"); err != nil {
		t.Fatal(err)
	}
	mustCall(admin, "add_dependency", map[string]string{"ticket_key": reviewDep.Key, "blocker_key": blocker.Key})
	refused(admin, "dispatch_review", map[string]string{"key": reviewDep.Key},
		reviewDep.Key+" is blocked by", wantBlocker)
	if n := countRuns(reviewDep.ID); n != 0 {
		t.Fatalf("blocked dispatch_review queued %d run(s)", n)
	}

	// dispatch_conflict_fix refuses a blocked conflicting PR without recording
	// an attempt.
	cfDep, err := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: proj.ID, Title: "conflict dep " + slug, Status: model.StatusInReview, SourceTrust: model.TrustInternal})
	if err != nil {
		t.Fatal(err)
	}
	cfPR := fmt.Sprintf("https://github.com/Example/Repo/pull/%d", cfDep.Number)
	if _, err := st.UpdateTicket(ctx, cfDep.ID, store.UpdateTicketParams{PRURL: &cfPR}, nil, "test"); err != nil {
		t.Fatal(err)
	}
	probe(t, st, proj.Slug, model.PRObservation{
		TicketKey: cfDep.Key, URL: cfPR, Number: cfDep.Number,
		HeadRef: "agent/" + strings.ToLower(cfDep.Key), HeadSHA: "head1",
		BaseRef: "main", BaseSHA: "base1", Author: "app/shamrock-agents",
		Mergeable: model.MergeableConflicting, ConflictFiles: []string{"AGENTS.md"},
		GitHubLabels: []string{"other", "ci:ready"},
	})
	// get_board exposes the stored PR summary (number, head/base SHA,
	// mergeable, GitHub labels) from pull_requests, with no GitHub call.
	boardWithPR := decodeLinkTool[struct {
		Columns map[model.TicketStatus][]model.TicketSummary `json:"columns"`
	}](t, "get_board", mustCall(admin, "get_board", map[string]string{"project": proj.Slug}), false)
	var cfSummary *model.TicketSummary
	for _, col := range boardWithPR.Columns {
		for i := range col {
			if col[i].Key == cfDep.Key {
				s := col[i]
				cfSummary = &s
			}
		}
	}
	if cfSummary == nil || cfSummary.PR == nil || cfSummary.PR.Number != cfDep.Number ||
		cfSummary.PR.HeadSHA != "head1" || cfSummary.PR.BaseSHA != "base1" ||
		cfSummary.PR.Mergeable != model.MergeableConflicting ||
		len(cfSummary.PR.GitHubLabels) != 2 || cfSummary.PR.GitHubLabels[0] != "ci:ready" || cfSummary.PR.GitHubLabels[1] != "other" {
		t.Fatalf("get_board PR summary: %+v", cfSummary)
	}
	mustCall(admin, "add_dependency", map[string]string{"ticket_key": cfDep.Key, "blocker_key": blocker.Key})
	refused(admin, "dispatch_conflict_fix", map[string]string{"key": cfDep.Key},
		cfDep.Key+" is blocked by", wantBlocker)
	if n := countRuns(cfDep.ID); n != 0 {
		t.Fatalf("blocked dispatch_conflict_fix queued %d run(s)", n)
	}
	if pr, err := st.GetPullRequestForTicket(ctx, cfDep.ID); err != nil || pr.Attempts != 0 {
		t.Fatalf("blocked conflict fix recorded an attempt: %+v %v", pr, err)
	}

	// Parking a blocked ticket is still allowed.
	if got := decodeLinkTool[model.Ticket](t, "transition_ticket",
		mustCall(admin, "transition_ticket", map[string]string{"key": child.Key, "to_status": "backlog"}), false); got.Status != model.StatusBacklog {
		t.Fatalf("parking blocked ticket failed: %s", got.Status)
	}
}

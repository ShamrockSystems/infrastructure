package api

// REST API ticket relationships (INFRA-104) end to end against a real
// PostgreSQL when PROJECTS_TEST_DATABASE_URL is set: create-time
// parent_key/depends_on, PATCH parent set/clear, dependency add/remove,
// relation summaries on get/list/search, blocked dispatch/transition 409s
// and the 400/409 mapping for self, cycle, cross-project and closed links.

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

	"github.com/jackc/pgx/v5/pgxpool"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

func ownTicketLinksAPITestDatabase(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	shared, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("projects_test_ticket_links_api_%d", time.Now().UnixNano())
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

func TestTicketLinksAPIHandlersAgainstPostgres(t *testing.T) {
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
	var opID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE subject = 'op'`).Scan(&opID); err != nil {
		t.Fatal(err)
	}

	slug := fmt.Sprintf("apilinks%d", time.Now().UnixNano()%1_000_000)
	proj, err := st.CreateProject(ctx, slug, strings.ToUpper(slug), "API ticket links", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.CreateProject(ctx, slug+"o", "O"+strings.ToUpper(slug), "Other project", "", nil, "", "")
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
	ui := &UIServer{store: st, dispatch: dispatch.New(st, cat)}

	allTrans := make([]model.TransitionRule, 0, len(model.AllStatuses)*len(model.AllStatuses))
	for _, from := range model.AllStatuses {
		for _, to := range model.AllStatuses {
			allTrans = append(allTrans, model.TransitionRule{From: from, To: to})
		}
	}
	admin := auth.Caller{
		Principal: model.Principal{ID: opID, DisplayName: "API links test", TrustTier: model.TrustInternal},
		Role: model.VirtualRole{
			Name:                  "orchestrator",
			Capabilities:          []string{model.CapTicketCreate, model.CapTicketEdit, model.CapTicketTransition, model.CapTicketCloseDone, model.CapRunDispatch},
			AllowedCreateStatuses: model.AllStatuses,
			AllowedTransitions:    allTrans,
		},
		ProjectScope: []string{proj.Slug},
	}
	noEdit := auth.Caller{
		Principal:    model.Principal{ID: opID, DisplayName: "viewer", TrustTier: model.TrustInternal},
		Role:         model.VirtualRole{Name: "viewer"},
		ProjectScope: []string{proj.Slug},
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

	createTicket := func(c auth.Caller, body any) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+proj.Slug+"/tickets", bytes.NewReader(b))
		req.SetPathValue("slug", proj.Slug)
		rec := httptest.NewRecorder()
		ui.handleCreateTicket(rec, req, c)
		return rec
	}
	mustCreate := func(c auth.Caller, body any) model.Ticket {
		t.Helper()
		rec := createTicket(c, body)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create ticket = %d %s", rec.Code, rec.Body.String())
		}
		var tk model.Ticket
		if err := json.Unmarshal(rec.Body.Bytes(), &tk); err != nil {
			t.Fatalf("decode created ticket: %v (%s)", err, rec.Body.String())
		}
		return tk
	}
	getTicket := func(key string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/tickets/"+key, nil)
		req.SetPathValue("key", key)
		rec := httptest.NewRecorder()
		ui.handleGetTicket(rec, req, auth.Caller{})
		return rec
	}
	getDetail := func(key string) model.Ticket {
		t.Helper()
		rec := getTicket(key)
		if rec.Code != http.StatusOK {
			t.Fatalf("get ticket %s = %d %s", key, rec.Code, rec.Body.String())
		}
		var body struct {
			Ticket model.Ticket `json:"ticket"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode get ticket %s: %v (%s)", key, err, rec.Body.String())
		}
		return body.Ticket
	}
	patchTicket := func(c auth.Caller, key string, body any) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/tickets/"+key, bytes.NewReader(b))
		req.SetPathValue("key", key)
		rec := httptest.NewRecorder()
		ui.handleUpdateTicket(rec, req, c)
		return rec
	}
	decodeTicket := func(rec *httptest.ResponseRecorder) model.Ticket {
		t.Helper()
		var tk model.Ticket
		if err := json.Unmarshal(rec.Body.Bytes(), &tk); err != nil {
			t.Fatalf("decode ticket: %v (%s)", err, rec.Body.String())
		}
		return tk
	}
	addDependency := func(c auth.Caller, key string, body any) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/tickets/"+key+"/dependencies", bytes.NewReader(b))
		req.SetPathValue("key", key)
		rec := httptest.NewRecorder()
		ui.handleAddTicketDependency(rec, req, c)
		return rec
	}
	removeDependency := func(c auth.Caller, key, blockerKey string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/tickets/"+key+"/dependencies/"+blockerKey, nil)
		req.SetPathValue("key", key)
		req.SetPathValue("blocker_key", blockerKey)
		rec := httptest.NewRecorder()
		ui.handleRemoveTicketDependency(rec, req, c)
		return rec
	}
	transitionTicket := func(c auth.Caller, key string, body any) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/tickets/"+key+"/transition", bytes.NewReader(b))
		req.SetPathValue("key", key)
		rec := httptest.NewRecorder()
		ui.handleTransitionTicket(rec, req, c)
		return rec
	}
	createRun := func(c auth.Caller, body any) *httptest.ResponseRecorder {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/runs", bytes.NewReader(b))
		rec := httptest.NewRecorder()
		ui.handleCreateRun(rec, req, c)
		return rec
	}
	listTickets := func(query string) []model.Ticket {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+proj.Slug+"/tickets?"+query, nil)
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
		return list
	}

	foreign, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: other.ID, Title: "foreign", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}

	// ── Create with parent_key and depends_on, atomically enriched ──
	parent := mustCreate(admin, map[string]any{"title": "parent", "status": "ready"})
	blocker := mustCreate(admin, map[string]any{"title": "blocker", "status": "ready"})
	rec := createTicket(admin, map[string]any{
		"title": "child", "status": "ready",
		"parent_key": parent.Key, "depends_on": []string{blocker.Key},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create child with links = %d %s", rec.Code, rec.Body.String())
	}
	child := decodeTicket(rec)
	if child.Parent == nil || child.Parent.Key != parent.Key || child.ParentKey != parent.Key {
		t.Fatalf("created child parent: %+v / %q", child.Parent, child.ParentKey)
	}
	if len(child.BlockedBy) != 1 || child.BlockedBy[0].Key != blocker.Key || !child.DependencyBlocked ||
		child.BlockedByCount != 1 || len(child.BlockedByKeys) != 1 || child.BlockedByKeys[0] != blocker.Key {
		t.Fatalf("created child dependencies: blocked=%v blocked_by=%+v keys=%v count=%d",
			child.DependencyBlocked, child.BlockedBy, child.BlockedByKeys, child.BlockedByCount)
	}

	// GET detail returns both sides of the links.
	childDetail := getDetail(child.Key)
	if childDetail.Parent == nil || childDetail.Parent.Key != parent.Key ||
		len(childDetail.BlockedBy) != 1 || childDetail.BlockedBy[0].Key != blocker.Key ||
		!childDetail.DependencyBlocked {
		t.Fatalf("child detail relations: parent=%+v blocked_by=%+v blocked=%v",
			childDetail.Parent, childDetail.BlockedBy, childDetail.DependencyBlocked)
	}
	parentDetail := getDetail(parent.Key)
	if len(parentDetail.Subtasks) != 1 || parentDetail.Subtasks[0].Key != child.Key ||
		parentDetail.SubtaskTotal != 1 || parentDetail.SubtaskDone != 0 {
		t.Fatalf("parent detail subtasks: %+v total=%d done=%d",
			parentDetail.Subtasks, parentDetail.SubtaskTotal, parentDetail.SubtaskDone)
	}
	blockerDetail := getDetail(blocker.Key)
	if len(blockerDetail.Blocks) != 1 || blockerDetail.Blocks[0].Key != child.Key {
		t.Fatalf("blocker detail blocks: %+v", blockerDetail.Blocks)
	}

	// A subtask finished done updates parent progress on list/search.
	doneSub := mustCreate(admin, map[string]any{"title": "done sub", "status": "ready", "parent_key": parent.Key})
	if rec := transitionTicket(admin, doneSub.Key, map[string]any{"to_status": "done"}); rec.Code != http.StatusOK {
		t.Fatalf("transition subtask to done = %d %s", rec.Code, rec.Body.String())
	}
	// List/search returns light summaries (blocked_by summaries with stack
	// metadata, no parent/subtasks/blocks arrays) without N+1 per ticket; the
	// list query filters by q like search.
	foundParent, foundChild := false, false
	for _, tk := range listTickets("q=parent") {
		if tk.Key == parent.Key {
			foundParent = true
			if tk.SubtaskTotal != 2 || tk.SubtaskDone != 1 {
				t.Fatalf("list parent progress: total=%d done=%d", tk.SubtaskTotal, tk.SubtaskDone)
			}
			if tk.Parent != nil || len(tk.Subtasks) != 0 || len(tk.BlockedBy) != 0 || len(tk.Blocks) != 0 {
				t.Fatalf("list parent returned detail relations: %+v", tk)
			}
		}
	}
	if !foundParent {
		t.Fatalf("list/search did not return parent %s", parent.Key)
	}
	for _, tk := range listTickets("q=child") {
		if tk.Key == child.Key {
			foundChild = true
			if tk.ParentKey != parent.Key || !tk.DependencyBlocked ||
				tk.BlockedByCount != 1 || len(tk.BlockedByKeys) != 1 || tk.BlockedByKeys[0] != blocker.Key {
				t.Fatalf("list child summary: parent=%q blocked=%v count=%d keys=%v",
					tk.ParentKey, tk.DependencyBlocked, tk.BlockedByCount, tk.BlockedByKeys)
			}
			if len(tk.BlockedBy) != 1 || tk.BlockedBy[0].Key != blocker.Key || tk.BlockedBy[0].Resolved ||
				tk.Parent != nil || len(tk.Subtasks) != 0 || len(tk.Blocks) != 0 {
				t.Fatalf("list child blocked_by summary/detail relations: %+v", tk)
			}
		}
	}
	if !foundChild {
		t.Fatalf("list/search did not return child %s", child.Key)
	}

	// ── PATCH parent_key: set (with a scalar field), null/"" clear ──
	rec = patchTicket(admin, child.Key, map[string]any{"parent_key": parent.Key, "title": "child renamed"})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch parent set = %d %s", rec.Code, rec.Body.String())
	}
	patched := decodeTicket(rec)
	if patched.Title != "child renamed" || patched.Parent == nil || patched.Parent.Key != parent.Key || patched.ParentKey != parent.Key {
		t.Fatalf("patched parent set: title=%q parent=%+v key=%q", patched.Title, patched.Parent, patched.ParentKey)
	}
	rec = patchTicket(admin, child.Key, map[string]any{"parent_key": nil})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch parent null clear = %d %s", rec.Code, rec.Body.String())
	}
	if got := decodeTicket(rec); got.Parent != nil || got.ParentKey != "" {
		t.Fatalf("null did not clear parent: %+v %q", got.Parent, got.ParentKey)
	}
	rec = patchTicket(admin, child.Key, map[string]any{"parent_key": parent.Key})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch parent relink = %d %s", rec.Code, rec.Body.String())
	}
	rec = patchTicket(admin, child.Key, map[string]any{"parent_key": ""})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch parent empty clear = %d %s", rec.Code, rec.Body.String())
	}
	if got := decodeTicket(rec); got.Parent != nil || got.ParentKey != "" {
		t.Fatalf("empty string did not clear parent: %+v %q", got.Parent, got.ParentKey)
	}
	rec = patchTicket(admin, child.Key, map[string]any{"parent_key": parent.Key})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch parent final relink = %d %s", rec.Code, rec.Body.String())
	}

	// ── PATCH relation errors: cycle 409, self 400, cross-project 400, closed 409 ──
	rec = patchTicket(admin, child.Key, map[string]any{"parent_key": child.Key})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "itself") {
		t.Fatalf("patch self parent = %d %s, want 400 itself", rec.Code, rec.Body.String())
	}
	rec = patchTicket(admin, parent.Key, map[string]any{"parent_key": child.Key})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "cycle") {
		t.Fatalf("patch parent cycle = %d %s, want 409 cycle", rec.Code, rec.Body.String())
	}
	rec = patchTicket(admin, child.Key, map[string]any{"parent_key": foreign.Key})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "same project") {
		t.Fatalf("patch cross-project parent = %d %s, want 400 same project", rec.Code, rec.Body.String())
	}
	closed := mustCreate(admin, map[string]any{"title": "closed ticket", "status": "done"})
	rec = patchTicket(admin, closed.Key, map[string]any{"parent_key": parent.Key})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "closed") {
		t.Fatalf("patch closed ticket parent = %d %s, want 409 closed", rec.Code, rec.Body.String())
	}

	// ── Dependency add/remove endpoints ──
	dep := mustCreate(admin, map[string]any{"title": "dependent", "status": "ready"})
	rec = addDependency(admin, dep.Key, map[string]any{"blocker_key": blocker.Key})
	if rec.Code != http.StatusOK {
		t.Fatalf("add dependency = %d %s", rec.Code, rec.Body.String())
	}
	gotDep := decodeTicket(rec)
	if !gotDep.DependencyBlocked || len(gotDep.BlockedBy) != 1 || gotDep.BlockedBy[0].Key != blocker.Key ||
		gotDep.BlockedByCount != 1 || len(gotDep.BlockedByKeys) != 1 || gotDep.BlockedByKeys[0] != blocker.Key {
		t.Fatalf("added dependency detail: blocked=%v blocked_by=%+v keys=%v count=%d",
			gotDep.DependencyBlocked, gotDep.BlockedBy, gotDep.BlockedByKeys, gotDep.BlockedByCount)
	}
	// Adding an existing edge is idempotent.
	if rec = addDependency(admin, dep.Key, map[string]any{"blocker_key": blocker.Key}); rec.Code != http.StatusOK {
		t.Fatalf("idempotent add dependency = %d %s", rec.Code, rec.Body.String())
	}
	if got := decodeTicket(rec); len(got.BlockedBy) != 1 {
		t.Fatalf("idempotent add duplicated edge: %+v", got.BlockedBy)
	}
	rec = removeDependency(admin, dep.Key, blocker.Key)
	if rec.Code != http.StatusOK {
		t.Fatalf("remove dependency = %d %s", rec.Code, rec.Body.String())
	}
	if got := decodeTicket(rec); got.DependencyBlocked || len(got.BlockedBy) != 0 || len(got.BlockedByKeys) != 0 {
		t.Fatalf("removed dependency detail: blocked=%v blocked_by=%+v keys=%v", got.DependencyBlocked, got.BlockedBy, got.BlockedByKeys)
	}
	rec = removeDependency(admin, dep.Key, blocker.Key)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "does not depend") {
		t.Fatalf("remove missing dependency = %d %s, want 404", rec.Code, rec.Body.String())
	}
	rec = addDependency(admin, dep.Key, map[string]any{})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "blocker_key") {
		t.Fatalf("add dependency without blocker = %d %s, want 400", rec.Code, rec.Body.String())
	}
	rec = addDependency(admin, dep.Key, map[string]any{"blocker_key": dep.Key})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "itself") {
		t.Fatalf("add self dependency = %d %s, want 400 itself", rec.Code, rec.Body.String())
	}
	rec = addDependency(admin, dep.Key, map[string]any{"blocker_key": foreign.Key})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "same project") {
		t.Fatalf("add cross-project dependency = %d %s, want 400 same project", rec.Code, rec.Body.String())
	}
	rec = addDependency(admin, dep.Key, map[string]any{"blocker_key": "APL-999"})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("add missing blocker = %d %s, want 404", rec.Code, rec.Body.String())
	}
	// Dependency cycle: depA depends on depB, then depB -> depA is refused.
	depA := mustCreate(admin, map[string]any{"title": "dep a", "status": "ready"})
	depB := mustCreate(admin, map[string]any{"title": "dep b", "status": "ready"})
	if rec = addDependency(admin, depA.Key, map[string]any{"blocker_key": depB.Key}); rec.Code != http.StatusOK {
		t.Fatalf("add depA -> depB = %d %s", rec.Code, rec.Body.String())
	}
	rec = addDependency(admin, depB.Key, map[string]any{"blocker_key": depA.Key})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "cycle") {
		t.Fatalf("add dependency cycle = %d %s, want 409 cycle", rec.Code, rec.Body.String())
	}
	rec = addDependency(admin, closed.Key, map[string]any{"blocker_key": blocker.Key})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "closed") {
		t.Fatalf("add dependency on closed ticket = %d %s, want 409 closed", rec.Code, rec.Body.String())
	}
	rec = removeDependency(admin, closed.Key, blocker.Key)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "closed") {
		t.Fatalf("remove dependency on closed ticket = %d %s, want 409 closed", rec.Code, rec.Body.String())
	}

	// ── Auth/permissions: ticket:edit + scope + swarm-eligible check ──
	if rec = patchTicket(noEdit, child.Key, map[string]any{"parent_key": parent.Key}); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer patch parent = %d %s, want 403", rec.Code, rec.Body.String())
	}
	if rec = addDependency(noEdit, child.Key, map[string]any{"blocker_key": blocker.Key}); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer add dependency = %d %s, want 403", rec.Code, rec.Body.String())
	}
	rec = addDependency(foreignRole, dep.Key, map[string]any{"blocker_key": blocker.Key})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "swarm-eligible") {
		t.Fatalf("foreign role add dependency on non-swarm ticket = %d %s, want 403 swarm-eligible", rec.Code, rec.Body.String())
	}
	swarmTicket := mustCreate(admin, map[string]any{"title": "swarm ticket", "status": "ready", "labels": []string{"swarm-eligible"}})
	if rec = addDependency(foreignRole, swarmTicket.Key, map[string]any{"blocker_key": blocker.Key}); rec.Code != http.StatusOK {
		t.Fatalf("foreign role add dependency on swarm ticket = %d %s, want 200", rec.Code, rec.Body.String())
	}

	// ── Create-time link errors and create-only capability ──
	rec = createTicket(admin, map[string]any{"title": "bad parent", "status": "ready", "parent_key": foreign.Key})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "same project") {
		t.Fatalf("create cross-project parent = %d %s, want 400 same project", rec.Code, rec.Body.String())
	}
	rec = createTicket(admin, map[string]any{"title": "bad dep", "status": "ready", "depends_on": []string{foreign.Key}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "same project") {
		t.Fatalf("create cross-project dependency = %d %s, want 400 same project", rec.Code, rec.Body.String())
	}
	rec = createTicket(admin, map[string]any{"title": "done with parent", "status": "done", "parent_key": parent.Key})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "closed") {
		t.Fatalf("create closed ticket with links = %d %s, want 409 closed", rec.Code, rec.Body.String())
	}
	if rec = createTicket(noEdit, map[string]any{"title": "viewer create", "parent_key": parent.Key}); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer create with links = %d %s, want 403", rec.Code, rec.Body.String())
	}
	createOnly := auth.Caller{
		Principal: admin.Principal,
		Role: model.VirtualRole{
			Name:                  "creator",
			Capabilities:          []string{model.CapTicketCreate},
			AllowedCreateStatuses: model.AllStatuses,
		},
		ProjectScope: []string{proj.Slug},
	}
	if rec = createTicket(createOnly, map[string]any{
		"title": "create-only links", "status": "ready", "parent_key": parent.Key, "depends_on": []string{blocker.Key},
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create with links needing only ticket:create = %d %s", rec.Code, rec.Body.String())
	}

	// ── Blocked dispatch and transition return 409 with the blocker list ──
	wantBlocker := blocker.Key + " (ready)"
	rec = createRun(admin, map[string]any{
		"project": proj.Slug, "ticket_key": child.Key, "backend": "qwen9b:high", "prompt": "should not run",
	})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), child.Key+" is blocked by") ||
		!strings.Contains(rec.Body.String(), wantBlocker) {
		t.Fatalf("blocked create run = %d %s, want 409 with %s", rec.Code, rec.Body.String(), wantBlocker)
	}
	var runCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_runs WHERE ticket_id = $1`, child.ID).Scan(&runCount); err != nil {
		t.Fatal(err)
	}
	if runCount != 0 {
		t.Fatalf("blocked create run queued %d run(s)", runCount)
	}
	rec = transitionTicket(admin, child.Key, map[string]any{"to_status": "in_progress"})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), child.Key+" is blocked by") ||
		!strings.Contains(rec.Body.String(), wantBlocker) {
		t.Fatalf("blocked transition = %d %s, want 409 with %s", rec.Code, rec.Body.String(), wantBlocker)
	}
	if got := getDetail(child.Key); got.Status != model.StatusReady {
		t.Fatalf("blocked transition changed child status to %s", got.Status)
	}
}

package store_test

// DB-gated tests for ticket relationships and hard blocking (INFRA-96-A).
// Runs against PostgreSQL when PROJECTS_TEST_DATABASE_URL is set; builds its
// own throwaway database beside that URL (like the other db tests) so package
// parallelism does not collide on migrations.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

func ownTicketLinksDatabase(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	shared, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("projects_test_ticket_links_%d", time.Now().UnixNano())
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

func newTicketLinksStore(t *testing.T) (context.Context, *store.Store, *pgxpool.Pool) {
	t.Helper()
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownTicketLinksDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	return ctx, store.New(pool), pool
}

func mkTestProject(t *testing.T, ctx context.Context, st *store.Store, slug, prefix string) model.Project {
	t.Helper()
	proj, err := st.CreateProject(ctx, slug, prefix, "Ticket relations "+slug, "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return proj
}

func mkTestTicket(t *testing.T, ctx context.Context, st *store.Store, projectID, title string, status model.TicketStatus) model.Ticket {
	t.Helper()
	tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: projectID, Title: title, Status: status, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func mkTestRun(t *testing.T, ctx context.Context, st *store.Store, projectID string, ticketID *string, role string) model.AgentRun {
	t.Helper()
	r, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: projectID, TicketID: ticketID, AssumedRole: role, Backend: "qwen9b:test", Prompt: "x",
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestTicketRelationshipsAgainstPostgres(t *testing.T) {
	ctx, st, pool := newTicketLinksStore(t)
	proj := mkTestProject(t, ctx, st, "relations", "REL")
	other := mkTestProject(t, ctx, st, "relations-other", "OTH")

	// Schema checks: parent partial index, dependency blocker index, FKs and
	// self-edge CHECK, plus ON DELETE behaviors.
	for _, idx := range []struct{ table, name, def string }{
		{"tickets", "idx_tickets_parent", "parent_id IS NOT NULL"},
		{"ticket_dependencies", "idx_ticket_dependencies_blocker", "blocker_id"},
	} {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM pg_indexes WHERE tablename = $1 AND indexname = $2 AND indexdef ILIKE $3)
		`, idx.table, idx.name, "%"+idx.def+"%").Scan(&exists); err != nil || !exists {
			t.Fatalf("index %s missing or wrong: exists=%v err=%v", idx.name, exists, err)
		}
	}
	var parentFK, cascadeFKs, setNullFKs int
	if err := pool.QueryRow(ctx, `
		SELECT
		  (SELECT count(*) FROM pg_constraint WHERE conrelid = 'tickets'::regclass AND contype = 'f'
		     AND pg_get_constraintdef(oid) ILIKE '%parent_id%' AND pg_get_constraintdef(oid) ILIKE '%ON DELETE SET NULL%'),
		  (SELECT count(*) FROM pg_constraint WHERE conrelid = 'ticket_dependencies'::regclass AND contype = 'f'
		     AND pg_get_constraintdef(oid) ILIKE '%ON DELETE CASCADE%'),
		  (SELECT count(*) FROM pg_constraint WHERE conrelid = 'ticket_dependencies'::regclass AND contype = 'f'
		     AND pg_get_constraintdef(oid) ILIKE '%ON DELETE SET NULL%')
	`).Scan(&parentFK, &cascadeFKs, &setNullFKs); err != nil {
		t.Fatal(err)
	}
	if parentFK != 1 || cascadeFKs != 2 || setNullFKs != 2 {
		t.Fatalf("relationship foreign keys: parent=%d cascade=%d setnull=%d", parentFK, cascadeFKs, setNullFKs)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO tickets (project_id, number, key, title) VALUES ($1, 900, 'REL-900', 'x')`, proj.ID); err != nil {
		t.Fatal(err)
	}
	var selfID string
	if err := pool.QueryRow(ctx, `SELECT id FROM tickets WHERE key = 'REL-900'`).Scan(&selfID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO ticket_dependencies (ticket_id, blocker_id) VALUES ($1, $1)`, selfID); err == nil {
		t.Fatal("self dependency edge accepted by the schema")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM tickets WHERE key = 'REL-900'`); err != nil {
		t.Fatal(err)
	}
	// ON DELETE SET NULL detaches subtasks; ON DELETE CASCADE removes edges.
	cascadeParent := mkTestTicket(t, ctx, st, proj.ID, "deleted parent", model.StatusReady)
	cascadeChild := mkTestTicket(t, ctx, st, proj.ID, "detached child", model.StatusReady)
	if _, err := st.SetTicketParent(ctx, cascadeChild.ID, cascadeParent.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM tickets WHERE id = $1`, cascadeParent.ID); err != nil {
		t.Fatal(err)
	}
	if tk, err := st.GetTicketByID(ctx, cascadeChild.ID); err != nil || tk.Parent != nil {
		t.Fatalf("deleted parent did not detach child: %+v %v", tk.Parent, err)
	}
	cascadeBlocker := mkTestTicket(t, ctx, st, proj.ID, "deleted blocker", model.StatusReady)
	cascadeDep := mkTestTicket(t, ctx, st, proj.ID, "orphan edge", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, cascadeDep.ID, cascadeBlocker.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM tickets WHERE id = $1`, cascadeBlocker.ID); err != nil {
		t.Fatal(err)
	}
	if tk, err := st.GetTicketByID(ctx, cascadeDep.ID); err != nil || len(tk.BlockedBy) != 0 {
		t.Fatalf("deleted blocker edge not cascaded: %+v %v", tk.BlockedBy, err)
	}

	// Create with initial ParentKey and DependsOn, atomically and enriched.
	parent := mkTestTicket(t, ctx, st, proj.ID, "parent", model.StatusReady)
	blocker := mkTestTicket(t, ctx, st, proj.ID, "blocker", model.StatusReady)
	child, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "child", Status: model.StatusReady, SourceTrust: model.TrustInternal,
		ParentKey: parent.Key, DependsOn: []string{blocker.Key},
	})
	if err != nil {
		t.Fatal(err)
	}
	if child.Parent == nil || child.Parent.Key != parent.Key || child.ParentKey != parent.Key {
		t.Fatalf("created child parent: %+v / %q", child.Parent, child.ParentKey)
	}
	if len(child.BlockedBy) != 1 || child.BlockedBy[0].Key != blocker.Key || child.BlockedBy[0].Resolved {
		t.Fatalf("created child blocked_by: %+v", child.BlockedBy)
	}
	if !child.DependencyBlocked || child.BlockedByCount != 1 || len(child.BlockedByKeys) != 1 || child.BlockedByKeys[0] != blocker.Key {
		t.Fatalf("created child summary fields: blocked=%v count=%d keys=%v", child.DependencyBlocked, child.BlockedByCount, child.BlockedByKeys)
	}
	gotParent, err := st.GetTicketByKey(ctx, parent.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotParent.Subtasks) != 1 || gotParent.Subtasks[0].Key != child.Key || gotParent.SubtaskTotal != 1 || gotParent.SubtaskDone != 0 {
		t.Fatalf("parent subtasks: %+v total=%d done=%d", gotParent.Subtasks, gotParent.SubtaskTotal, gotParent.SubtaskDone)
	}
	gotBlocker, err := st.GetTicketByKey(ctx, blocker.Key)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotBlocker.Blocks) != 1 || gotBlocker.Blocks[0].Key != child.Key || gotBlocker.Blocks[0].Resolved {
		t.Fatalf("blocker blocks: %+v", gotBlocker.Blocks)
	}
	// Read helpers agree with the detail view.
	if p, err := st.GetTicketParent(ctx, child.ID); err != nil || p == nil || p.Key != parent.Key {
		t.Fatalf("GetTicketParent: %+v %v", p, err)
	}
	if subs, err := st.ListTicketSubtasks(ctx, parent.ID); err != nil || len(subs) != 1 || subs[0].Key != child.Key {
		t.Fatalf("ListTicketSubtasks: %+v %v", subs, err)
	}
	if bb, err := st.ListTicketBlockedBy(ctx, child.ID); err != nil || len(bb) != 1 || bb[0].Key != blocker.Key {
		t.Fatalf("ListTicketBlockedBy: %+v %v", bb, err)
	}
	if bl, err := st.ListTicketBlocks(ctx, blocker.ID); err != nil || len(bl) != 1 || bl[0].Key != child.Key {
		t.Fatalf("ListTicketBlocks: %+v %v", bl, err)
	}
	if ub, err := st.ListUnresolvedTicketBlockers(ctx, child.ID); err != nil || len(ub) != 1 || ub[0].Key != blocker.Key {
		t.Fatalf("ListUnresolvedTicketBlockers: %+v %v", ub, err)
	}

	// Create-time link changes wrote an audit row and ticket.updated event in
	// the same transaction as ticket.created.
	evs, cursor, err := st.ListEvents(ctx, store.EventFilter{Project: proj.Slug, TicketKey: child.Key, Types: []string{events.TypeTicketUpdated}})
	if err != nil || len(evs) != 1 || cursor == 0 {
		t.Fatalf("create-with-links ticket.updated events: %+v %v", evs, err)
	}
	var upd events.TicketUpdatedData
	if err := json.Unmarshal([]byte(eventDataString(t, evs[0])), &upd); err != nil {
		t.Fatal(err)
	}
	if !containsString(upd.Fields, "parent_id") || !containsString(upd.Fields, "dependencies") {
		t.Fatalf("create link event fields: %v", upd.Fields)
	}

	// Empty relation lists are omitted from JSON; dependency_blocked is present.
	plain := mkTestTicket(t, ctx, st, proj.ID, "plain", model.StatusReady)
	raw, _ := json.Marshal(plain)
	for _, absent := range []string{`"parent"`, `"subtasks"`, `"blocked_by"`, `"blocks"`} {
		if strings.Contains(string(raw), absent) {
			t.Fatalf("empty relation field %s leaked into JSON: %s", absent, raw)
		}
	}
	if !strings.Contains(string(raw), `"dependency_blocked":false`) {
		t.Fatalf("dependency_blocked missing from JSON: %s", raw)
	}

	// Subtask progress on list summaries (set-based ListTickets).
	doneChild := mkTestTicket(t, ctx, st, proj.ID, "done child", model.StatusReady)
	if _, err := st.SetTicketParent(ctx, doneChild.ID, parent.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTicket(ctx, doneChild.ID, model.StatusReady, model.StatusDone, "", nil, "test"); err != nil {
		t.Fatal(err)
	}
	list, err := st.ListTickets(ctx, proj.Slug, "", "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]model.Ticket{}
	for _, tk := range list {
		byKey[tk.Key] = tk
	}
	if p := byKey[parent.Key]; p.SubtaskTotal != 2 || p.SubtaskDone != 1 {
		t.Fatalf("list parent progress: total=%d done=%d", p.SubtaskTotal, p.SubtaskDone)
	}
	if c := byKey[child.Key]; c.ParentKey != parent.Key || !c.DependencyBlocked || c.BlockedByCount != 1 || len(c.BlockedByKeys) != 1 {
		t.Fatalf("list child summary: parent=%q blocked=%v count=%d keys=%v", c.ParentKey, c.DependencyBlocked, c.BlockedByCount, c.BlockedByKeys)
	}
	if c := byKey[child.Key]; len(c.BlockedBy) != 1 || c.BlockedBy[0].Key != blocker.Key || c.BlockedBy[0].Resolved ||
		len(c.Subtasks) != 0 || len(c.Blocks) != 0 || c.Parent != nil {
		t.Fatalf("list child blocked_by summary/detail lists: %+v", c)
	}

	// Parent mutations: set, clear, self, cross-project, missing, cycles at depth.
	a := mkTestTicket(t, ctx, st, proj.ID, "a", model.StatusReady)
	b := mkTestTicket(t, ctx, st, proj.ID, "b", model.StatusReady)
	c := mkTestTicket(t, ctx, st, proj.ID, "c", model.StatusReady)
	foreign := mkTestTicket(t, ctx, st, other.ID, "foreign", model.StatusReady)

	if _, err := st.SetTicketParent(ctx, a.ID, a.Key, nil, "test"); !errors.Is(err, store.ErrSelfRelation) {
		t.Fatalf("self parent: %v", err)
	}
	if _, err := st.SetTicketParent(ctx, a.ID, foreign.Key, nil, "test"); !errors.Is(err, store.ErrCrossProject) {
		t.Fatalf("cross-project parent: %v", err)
	}
	if _, err := st.SetTicketParent(ctx, a.ID, "REL-999", nil, "test"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing parent: %v", err)
	}
	// b.parent = a, c.parent = b; then a.parent = c is a 3-node cycle.
	if _, err := st.SetTicketParent(ctx, b.ID, a.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	updatedC, err := st.SetTicketParent(ctx, c.ID, b.Key, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	if updatedC.Parent == nil || updatedC.Parent.Key != b.Key {
		t.Fatalf("c parent: %+v", updatedC.Parent)
	}
	if _, err := st.SetTicketParent(ctx, a.ID, c.Key, nil, "test"); !errors.Is(err, store.ErrRelationCycle) {
		t.Fatalf("deep parent cycle: %v", err)
	}
	// Direct visibility only: c shows parent b; a shows direct child b, not c.
	gotA, _ := st.GetTicketByKey(ctx, a.Key)
	if len(gotA.Subtasks) != 1 || gotA.Subtasks[0].Key != b.Key {
		t.Fatalf("a direct subtasks: %+v", gotA.Subtasks)
	}
	// Explicit clear.
	cleared, err := st.SetTicketParent(ctx, c.ID, "", nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	if cleared.Parent != nil || cleared.ParentKey != "" {
		t.Fatalf("parent not cleared: %+v %q", cleared.Parent, cleared.ParentKey)
	}
	// Clearing an already-top-level parent is an explicit no-op.
	if _, err := st.SetTicketParent(ctx, a.ID, "", nil, "test"); err != nil {
		t.Fatalf("clear top-level parent: %v", err)
	}
	// Audit row for parent change has parent_id from/to keys.
	evs, _, err = st.ListEvents(ctx, store.EventFilter{Project: proj.Slug, TicketKey: b.Key, Types: []string{events.TypeTicketUpdated}})
	if err != nil || len(evs) != 1 {
		t.Fatalf("parent set events: %+v %v", evs, err)
	}
	if !strings.Contains(eventDataString(t, evs[0]), `"parent_id"`) {
		t.Fatalf("parent update event missing field: %s", eventDataString(t, evs[0]))
	}
	bEvents, err := st.ListTicketEvents(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundParentAudit := false
	for _, ev := range bEvents {
		if ev.Kind != "updated" {
			continue
		}
		var payload struct {
			Changes map[string]map[string]string `json:"changes"`
		}
		if json.Unmarshal(ev.Payload, &payload) != nil {
			continue
		}
		if ch := payload.Changes["parent_id"]; ch["from"] == "" && ch["to"] == a.Key {
			foundParentAudit = true
		}
	}
	if !foundParentAudit {
		t.Fatalf("parent audit row missing changes: %+v", bEvents)
	}

	// Dependency mutations: self, cross-project, missing, cycle, idempotent,
	// remove.
	d1 := mkTestTicket(t, ctx, st, proj.ID, "d1", model.StatusReady)
	d2 := mkTestTicket(t, ctx, st, proj.ID, "d2", model.StatusReady)
	d3 := mkTestTicket(t, ctx, st, proj.ID, "d3", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, d1.ID, d1.Key, nil, "test"); !errors.Is(err, store.ErrSelfRelation) {
		t.Fatalf("self dependency: %v", err)
	}
	if _, err := st.AddTicketDependency(ctx, d1.ID, foreign.Key, nil, "test"); !errors.Is(err, store.ErrCrossProject) {
		t.Fatalf("cross-project dependency: %v", err)
	}
	if _, err := st.AddTicketDependency(ctx, d1.ID, "REL-999", nil, "test"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing blocker: %v", err)
	}
	if _, err := st.AddTicketDependency(ctx, d1.ID, d2.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	beforeAddEvents, _, err := st.ListEvents(ctx, store.EventFilter{Project: proj.Slug, TicketKey: d1.Key, Types: []string{events.TypeTicketUpdated}})
	if err != nil {
		t.Fatal(err)
	}
	// Idempotent re-add: no error, no duplicate row, no duplicate event.
	if _, err := st.AddTicketDependency(ctx, d1.ID, d2.Key, nil, "test"); err != nil {
		t.Fatalf("idempotent add: %v", err)
	}
	afterAddEvents, _, err := st.ListEvents(ctx, store.EventFilter{Project: proj.Slug, TicketKey: d1.Key, Types: []string{events.TypeTicketUpdated}})
	if err != nil {
		t.Fatal(err)
	}
	if len(afterAddEvents) != len(beforeAddEvents) {
		t.Fatalf("idempotent add emitted another event: %d -> %d", len(beforeAddEvents), len(afterAddEvents))
	}
	var edgeCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ticket_dependencies WHERE ticket_id = $1 AND blocker_id = $2`, d1.ID, d2.ID).Scan(&edgeCount); err != nil || edgeCount != 1 {
		t.Fatalf("dependency row count = %d (%v)", edgeCount, err)
	}
	// d1 depends d2; d2 depends d3; d3 depends d1 would cycle.
	if _, err := st.AddTicketDependency(ctx, d2.ID, d3.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddTicketDependency(ctx, d3.ID, d1.Key, nil, "test"); !errors.Is(err, store.ErrRelationCycle) {
		t.Fatalf("dependency cycle: %v", err)
	}
	if _, err := st.RemoveTicketDependency(ctx, d1.ID, d3.Key, nil, "test"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("remove missing edge: %v", err)
	}
	removed, err := st.RemoveTicketDependency(ctx, d1.ID, d2.Key, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(removed.BlockedBy) != 0 {
		t.Fatalf("removed dependency still present: %+v", removed.BlockedBy)
	}

	// Link edits on closed tickets are refused; reads still work.
	for _, closedStatus := range []model.TicketStatus{model.StatusDone, model.StatusWontFix} {
		closed := mkTestTicket(t, ctx, st, proj.ID, "closed "+string(closedStatus), closedStatus)
		if _, err := st.SetTicketParent(ctx, closed.ID, parent.Key, nil, "test"); !errors.Is(err, store.ErrTicketClosed) {
			t.Fatalf("parent edit on %s: %v", closedStatus, err)
		}
		if _, err := st.AddTicketDependency(ctx, closed.ID, blocker.Key, nil, "test"); !errors.Is(err, store.ErrTicketClosed) {
			t.Fatalf("dependency add on %s: %v", closedStatus, err)
		}
		if _, err := st.RemoveTicketDependency(ctx, closed.ID, blocker.Key, nil, "test"); !errors.Is(err, store.ErrTicketClosed) {
			t.Fatalf("dependency remove on %s: %v", closedStatus, err)
		}
		if _, err := st.GetTicketByKey(ctx, closed.Key); err != nil {
			t.Fatalf("reading closed %s: %v", closedStatus, err)
		}
	}
	if _, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "closed with link", Status: model.StatusDone, SourceTrust: model.TrustInternal,
		ParentKey: parent.Key,
	}); !errors.Is(err, store.ErrTicketClosed) {
		t.Fatalf("create done ticket with parent: %v", err)
	}
	if _, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "cross-project parent", Status: model.StatusReady, SourceTrust: model.TrustInternal,
		ParentKey: foreign.Key,
	}); !errors.Is(err, store.ErrCrossProject) {
		t.Fatalf("create with cross-project parent: %v", err)
	}
	if _, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "cross-project dep", Status: model.StatusReady, SourceTrust: model.TrustInternal,
		DependsOn: []string{foreign.Key},
	}); !errors.Is(err, store.ErrCrossProject) {
		t.Fatalf("create with cross-project dependency: %v", err)
	}

	// Resolved blocker (done) clears dependency_blocked while the edge stays.
	resDep := mkTestTicket(t, ctx, st, proj.ID, "resolved dep", model.StatusReady)
	resBlocker := mkTestTicket(t, ctx, st, proj.ID, "resolved blocker", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, resDep.ID, resBlocker.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTicket(ctx, resBlocker.ID, model.StatusReady, model.StatusDone, "", nil, "test"); err != nil {
		t.Fatal(err)
	}
	resDetail, err := st.GetTicketByID(ctx, resDep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resDetail.DependencyBlocked || len(resDetail.BlockedBy) != 1 || !resDetail.BlockedBy[0].Resolved {
		t.Fatalf("resolved blocker detail: blocked=%v blocked_by=%+v", resDetail.DependencyBlocked, resDetail.BlockedBy)
	}
	if resDetail.BlockedBy[0].Status != model.StatusDone {
		t.Fatalf("blocker status = %s", resDetail.BlockedBy[0].Status)
	}

	// Dependencies are stored in the same project's rows and created_by is
	// recorded when supplied.
	var creator string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(created_by, '') FROM ticket_dependencies WHERE blocker_id = $1 LIMIT 1
	`, blocker.ID).Scan(&creator); err != nil {
		t.Fatal(err)
	}
	if creator != "" {
		t.Fatalf("nil actor recorded created_by = %q", creator)
	}
}

func TestDependencyBlockingAgainstPostgres(t *testing.T) {
	ctx, st, pool := newTicketLinksStore(t)
	proj := mkTestProject(t, ctx, st, "blocking", "BLK")

	blocker := mkTestTicket(t, ctx, st, proj.ID, "unfinished blocker", model.StatusReady)
	dep := mkTestTicket(t, ctx, st, proj.ID, "dependent", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, dep.ID, blocker.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}

	// Dispatch is refused centrally with the typed error carrying blockers.
	_, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &dep.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "x",
	})
	if !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("blocked dispatch error = %v", err)
	}
	var blocked *store.DependencyBlockedError
	if !errors.As(err, &blocked) || blocked.TicketKey != dep.Key || len(blocked.Blockers) != 1 ||
		blocked.Blockers[0].Key != blocker.Key || blocked.Blockers[0].Status != model.StatusReady || blocked.Blockers[0].InFlight {
		t.Fatalf("typed blocked error: %+v", blocked)
	}
	if !strings.Contains(err.Error(), dep.Key) || !strings.Contains(err.Error(), blocker.Key) || !strings.Contains(err.Error(), "ready") {
		t.Fatalf("blocked error message: %q", err.Error())
	}
	// Non-ticket runs are unaffected.
	if _, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, AssumedRole: "orchestrator", Backend: "qwen9b:test", Prompt: "x",
	}); err != nil {
		t.Fatalf("project run refused: %v", err)
	}

	// Forward transitions to ready/in_progress/in_review/done are refused.
	if _, err := st.TransitionTicket(ctx, dep.ID, model.StatusReady, model.StatusInProgress, "", nil, "test"); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("ready -> in_progress while blocked: %v", err)
	}
	if _, err := st.TransitionTicket(ctx, dep.ID, model.StatusReady, model.StatusInReview, "", nil, "test"); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("ready -> in_review while blocked: %v", err)
	}
	if _, err := st.TransitionTicket(ctx, dep.ID, model.StatusReady, model.StatusDone, "", nil, "test"); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("ready -> done while blocked: %v", err)
	}
	backlogDep := mkTestTicket(t, ctx, st, proj.ID, "backlog dependent", model.StatusBacklog)
	if _, err := st.AddTicketDependency(ctx, backlogDep.ID, blocker.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTicket(ctx, backlogDep.ID, model.StatusBacklog, model.StatusReady, "", nil, "test"); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("backlog -> ready while blocked: %v", err)
	}

	// Same-status no-op is allowed even though the target normally requires
	// resolved blockers.
	if tk, err := st.TransitionTicket(ctx, dep.ID, model.StatusReady, model.StatusReady, "", nil, "test"); err != nil || tk.Status != model.StatusReady {
		t.Fatalf("same-status no-op while blocked: %v %v", tk, err)
	}

	// Parking/blocking/wontfix targets are always allowed while blocked.
	for _, to := range []model.TicketStatus{model.StatusTriage, model.StatusBacklog, model.StatusBlocked, model.StatusWontFix} {
		tk := mkTestTicket(t, ctx, st, proj.ID, "park to "+string(to), model.StatusReady)
		if _, err := st.AddTicketDependency(ctx, tk.ID, blocker.Key, nil, "test"); err != nil {
			t.Fatal(err)
		}
		if got, err := st.TransitionTicket(ctx, tk.ID, model.StatusReady, to, "", nil, "test"); err != nil || got.Status != to {
			t.Fatalf("ready -> %s while blocked: %v %v", to, got, err)
		}
	}

	// Only done and wontfix satisfy: done and wontfix allow dispatch, blocked
	// and in-flight blockers do not.
	for _, satisfying := range []model.TicketStatus{model.StatusDone, model.StatusWontFix} {
		b := mkTestTicket(t, ctx, st, proj.ID, "resolved "+string(satisfying), satisfying)
		d := mkTestTicket(t, ctx, st, proj.ID, "dep on "+string(satisfying), model.StatusReady)
		if _, err := st.AddTicketDependency(ctx, d.ID, b.Key, nil, "test"); err != nil {
			t.Fatal(err)
		}
		detail, err := st.GetTicketByID(ctx, d.ID)
		if err != nil || detail.DependencyBlocked || len(detail.BlockedBy) != 1 || !detail.BlockedBy[0].Resolved {
			t.Fatalf("resolved blocker %s: %+v %v", satisfying, detail, err)
		}
		mkTestRun(t, ctx, st, proj.ID, &d.ID, "worker")
		if got, err := st.TransitionTicket(ctx, d.ID, model.StatusReady, model.StatusInProgress, "", nil, "test"); err == nil && got.Status != model.StatusInProgress {
			// The run above is active but the transition itself is allowed;
			// just sanity-check the status change.
			t.Fatalf("dep on %s transitioned to %s", satisfying, got.Status)
		} else if err != nil {
			t.Fatalf("transition with resolved blocker %s: %v", satisfying, err)
		}
	}

	blockedStateBlocker := mkTestTicket(t, ctx, st, proj.ID, "blocked blocker", model.StatusBlocked)
	blockedDep := mkTestTicket(t, ctx, st, proj.ID, "dep on blocked", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, blockedDep.ID, blockedStateBlocker.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &blockedDep.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "x",
	}); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("blocked-status blocker did not block: %v", err)
	}

	// An in-flight blocker still blocks, and carries in_flight=true.
	inflightBlocker := mkTestTicket(t, ctx, st, proj.ID, "in-flight blocker", model.StatusInProgress)
	mkTestRun(t, ctx, st, proj.ID, &inflightBlocker.ID, "worker")
	inflightDep := mkTestTicket(t, ctx, st, proj.ID, "dep on in-flight", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, inflightDep.ID, inflightBlocker.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &inflightDep.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "x",
	}); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("in-flight blocker did not block: %v", err)
	}
	inflightDetail, err := st.GetTicketByID(ctx, inflightDep.ID)
	if err != nil || len(inflightDetail.BlockedBy) != 1 || !inflightDetail.BlockedBy[0].InFlight || inflightDetail.BlockedBy[0].Resolved {
		t.Fatalf("in-flight blocker detail: %+v %v", inflightDetail.BlockedBy, err)
	}
	list, err := st.ListTickets(ctx, proj.Slug, "", "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range list {
		if tk.ID == inflightDep.ID && (!tk.DependencyBlocked || tk.BlockedByCount != 1 || len(tk.BlockedByKeys) != 1 || tk.BlockedByKeys[0] != inflightBlocker.Key) {
			t.Fatalf("list in-flight dependent summary: %+v", tk)
		}
	}

	// Reopening a done blocker re-blocks dependents automatically.
	reopenBlocker := mkTestTicket(t, ctx, st, proj.ID, "reopen blocker", model.StatusReady)
	reopenDep := mkTestTicket(t, ctx, st, proj.ID, "reopen dependent", model.StatusReady)
	if _, err := st.AddTicketDependency(ctx, reopenDep.ID, reopenBlocker.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTicket(ctx, reopenBlocker.ID, model.StatusReady, model.StatusDone, "", nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &reopenDep.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "x",
	}); err != nil {
		t.Fatalf("dispatch after blocker done: %v", err)
	}
	if _, err := st.TransitionTicket(ctx, reopenBlocker.ID, model.StatusDone, model.StatusReady, "", nil, "test"); err != nil {
		t.Fatalf("reopen blocker: %v", err)
	}
	reopened, err := st.GetTicketByID(ctx, reopenDep.ID)
	if err != nil || !reopened.DependencyBlocked || len(reopened.BlockedBy) != 1 || reopened.BlockedBy[0].Resolved {
		t.Fatalf("reopen did not re-block: %+v %v", reopened, err)
	}
	if _, err := st.TransitionTicket(ctx, reopenDep.ID, model.StatusReady, model.StatusInProgress, "", nil, "test"); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("transition after reopen: %v", err)
	}

	// Adding a dependency to a ticket with an active run or in review is
	// allowed, does not cancel the run or change its status; forward moves
	// are then refused.
	activeT := mkTestTicket(t, ctx, st, proj.ID, "active work", model.StatusInProgress)
	activeRun := mkTestRun(t, ctx, st, proj.ID, &activeT.ID, "worker")
	if _, err := st.AddTicketDependency(ctx, activeT.ID, blocker.Key, nil, "test"); err != nil {
		t.Fatalf("add dependency with active run: %v", err)
	}
	gotActive, err := st.GetTicketByID(ctx, activeT.ID)
	if err != nil || gotActive.Status != model.StatusInProgress || !gotActive.DependencyBlocked {
		t.Fatalf("active ticket after link edit: %+v %v", gotActive, err)
	}
	gotRun, err := st.GetRun(ctx, activeRun.ID)
	if err != nil || gotRun.Status != model.RunQueued {
		t.Fatalf("active run after link edit: %+v %v", gotRun, err)
	}
	if _, err := st.TransitionTicket(ctx, activeT.ID, model.StatusInProgress, model.StatusInReview, "", nil, "test"); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("forward transition with active blocked ticket: %v", err)
	}

	reviewT := mkTestTicket(t, ctx, st, proj.ID, "in review", model.StatusInReview)
	if _, err := st.AddTicketDependency(ctx, reviewT.ID, blocker.Key, nil, "test"); err != nil {
		t.Fatalf("add dependency in review: %v", err)
	}
	gotReview, err := st.GetTicketByID(ctx, reviewT.ID)
	if err != nil || gotReview.Status != model.StatusInReview || !gotReview.DependencyBlocked {
		t.Fatalf("in-review ticket after link edit: %+v %v", gotReview, err)
	}
	if _, err := st.TransitionTicket(ctx, reviewT.ID, model.StatusInReview, model.StatusDone, "", nil, "test"); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("done transition while dependency-blocked in review: %v", err)
	}

	// CreateConflictFixRun goes through createRunTx and is refused too.
	repo := "https://github.com/Example/Repo.git"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repo}); err != nil {
		t.Fatal(err)
	}
	cfTicket := mkTestTicket(t, ctx, st, proj.ID, "conflict fix blocked", model.StatusInReview)
	prURL := fmt.Sprintf("https://github.com/Example/Repo/pull/%d", cfTicket.Number)
	if _, err := st.UpdateTicket(ctx, cfTicket.ID, store.UpdateTicketParams{PRURL: &prURL}, nil, "test"); err != nil {
		t.Fatal(err)
	}
	obs := model.PRObservation{
		TicketKey: cfTicket.Key, URL: prURL, Number: cfTicket.Number,
		HeadRef: "agent/" + strings.ToLower(cfTicket.Key), HeadSHA: "head1",
		BaseRef: "main", BaseSHA: "base1", Author: "app/shamrock-agents",
		Mergeable: model.MergeableConflicting, ConflictFiles: []string{"AGENTS.md"},
	}
	if res, err := st.RecordPullRequests(ctx, model.PRReport{Project: proj.Slug, PRs: []model.PRObservation{obs}}); err != nil || res.Recorded != 1 {
		t.Fatalf("record conflicting PR: %+v %v", res, err)
	}
	if _, err := st.AddTicketDependency(ctx, cfTicket.ID, blocker.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	pr, err := st.GetPullRequestForTicket(ctx, cfTicket.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := store.ConflictFixExpect{PRURL: pr.PRURL, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA, Attempts: pr.Attempts}
	if _, _, err := st.CreateConflictFixRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &cfTicket.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "resolve",
	}, want); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("blocked conflict fix run: %v", err)
	}
	prAfter, err := st.GetPullRequestForTicket(ctx, cfTicket.ID)
	if err != nil || prAfter.Attempts != pr.Attempts {
		t.Fatalf("refused conflict fix recorded an attempt: %+v %v", prAfter, err)
	}

	// Sanity: no run was inserted for the blocked dependent.
	var runsForDep int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_runs WHERE ticket_id = $1`, dep.ID).Scan(&runsForDep); err != nil || runsForDep != 0 {
		t.Fatalf("blocked dependent has %d runs (%v)", runsForDep, err)
	}
}

func TestTicketRelationshipLockingAgainstPostgres(t *testing.T) {
	ctx, st, pool := newTicketLinksStore(t)
	proj := mkTestProject(t, ctx, st, "locking", "LCK")
	waitForLockWaiter := func() {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var n int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n > 0 {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("operation did not wait on the ticket row lock")
	}
	start := func(fn func() error) <-chan error {
		ch := make(chan error, 1)
		go func() { ch <- fn() }()
		return ch
	}
	await := func(ch <-chan error) error {
		t.Helper()
		select {
		case err := <-ch:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("operation did not finish after the lock was released")
			return nil
		}
	}

	// Order 1: a link mutation holds the ticket row lock with an uncommitted
	// dependency edge; CreateRun waits on the row lock and then sees the edge
	// (without the lock it could check before commit and insert the run).
	dep1 := mkTestTicket(t, ctx, st, proj.ID, "dispatch waits for link", model.StatusReady)
	blk1 := mkTestTicket(t, ctx, st, proj.ID, "blocker 1", model.StatusReady)
	tx1, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx1.Exec(ctx, `SELECT 1 FROM tickets WHERE id = $1 FOR UPDATE`, dep1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx1.Exec(ctx, `INSERT INTO ticket_dependencies (ticket_id, blocker_id) VALUES ($1, $2)`, dep1.ID, blk1.ID); err != nil {
		t.Fatal(err)
	}
	runErr := start(func() error {
		_, err := st.CreateRun(ctx, model.AgentRun{
			ProjectID: proj.ID, TicketID: &dep1.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "x",
		})
		return err
	})
	waitForLockWaiter()
	if err := tx1.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := await(runErr); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("dispatch after link commit: %v", err)
	}

	// Order 2: a dispatch/transition path holds the ticket row lock; the link
	// mutation waits for it and then succeeds, leaving the ticket/run intact.
	dep2 := mkTestTicket(t, ctx, st, proj.ID, "link waits for dispatch", model.StatusReady)
	blk2 := mkTestTicket(t, ctx, st, proj.ID, "blocker 2", model.StatusReady)
	tx2, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx2.Exec(ctx, `SELECT 1 FROM tickets WHERE id = $1 FOR UPDATE`, dep2.ID); err != nil {
		t.Fatal(err)
	}
	addErr := start(func() error {
		_, err := st.AddTicketDependency(ctx, dep2.ID, blk2.Key, nil, "test")
		return err
	})
	waitForLockWaiter()
	if err := tx2.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := await(addErr); err != nil {
		t.Fatalf("link mutation after lock release: %v", err)
	}
	gotDep2, err := st.GetTicketByID(ctx, dep2.ID)
	if err != nil || len(gotDep2.BlockedBy) != 1 || gotDep2.BlockedBy[0].Key != blk2.Key {
		t.Fatalf("link mutation result: %+v %v", gotDep2, err)
	}

	// Order 3: a transition waits on the ticket row lock while a dependency
	// edge is uncommitted, then refuses with the typed blocked error.
	dep3 := mkTestTicket(t, ctx, st, proj.ID, "transition waits for link", model.StatusReady)
	blk3 := mkTestTicket(t, ctx, st, proj.ID, "blocker 3", model.StatusReady)
	tx3, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx3.Exec(ctx, `SELECT 1 FROM tickets WHERE id = $1 FOR UPDATE`, dep3.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx3.Exec(ctx, `INSERT INTO ticket_dependencies (ticket_id, blocker_id) VALUES ($1, $2)`, dep3.ID, blk3.ID); err != nil {
		t.Fatal(err)
	}
	transErr := start(func() error {
		_, err := st.TransitionTicket(ctx, dep3.ID, model.StatusReady, model.StatusInProgress, "", nil, "test")
		return err
	})
	waitForLockWaiter()
	if err := tx3.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := await(transErr); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("transition after link commit: %v", err)
	}

	// Concurrent Link-vs-dispatch race: whichever locks first wins
	// consistently; the dependency always exists afterwards and either the
	// run was allowed (dispatch first) or refused (link first).
	for i := 0; i < 8; i++ {
		d := mkTestTicket(t, ctx, st, proj.ID, fmt.Sprintf("race dep %d", i), model.StatusReady)
		b := mkTestTicket(t, ctx, st, proj.ID, fmt.Sprintf("race blocker %d", i), model.StatusReady)
		ready := make(chan struct{})
		type raceResult struct {
			runID string
			err   error
		}
		runCh := make(chan raceResult, 1)
		addCh := make(chan error, 1)
		go func() {
			<-ready
			r, err := st.CreateRun(ctx, model.AgentRun{
				ProjectID: proj.ID, TicketID: &d.ID, AssumedRole: "worker", Backend: "qwen9b:test", Prompt: "x",
			})
			runCh <- raceResult{runID: r.ID, err: err}
		}()
		go func() {
			<-ready
			_, err := st.AddTicketDependency(ctx, d.ID, b.Key, nil, "test")
			addCh <- err
		}()
		close(ready)
		addRes := <-addCh
		runRes := <-runCh
		if addRes != nil {
			t.Fatalf("race %d: add dependency: %v", i, addRes)
		}
		if runRes.err != nil && !errors.Is(runRes.err, store.ErrDependencyBlocked) {
			t.Fatalf("race %d: unexpected dispatch error: %v", i, runRes.err)
		}
		var edge, run int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM ticket_dependencies WHERE ticket_id = $1 AND blocker_id = $2`, d.ID, b.ID).Scan(&edge); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM agent_runs WHERE ticket_id = $1`, d.ID).Scan(&run); err != nil {
			t.Fatal(err)
		}
		if edge != 1 {
			t.Fatalf("race %d: dependency edge count = %d", i, edge)
		}
		if runRes.err == nil && run != 1 {
			t.Fatalf("race %d: allowed run missing (count %d)", i, run)
		}
		if errors.Is(runRes.err, store.ErrDependencyBlocked) && run != 0 {
			t.Fatalf("race %d: blocked dispatch inserted %d run(s)", i, run)
		}
	}
}

func TestLifecycleSystemTransitionsBypassBlockingAgainstPostgres(t *testing.T) {
	ctx, st, pool := newTicketLinksStore(t)
	proj := mkTestProject(t, ctx, st, "lifecycle-bypass", "LBY")
	lc := lifecycle.New(st, nil)
	var actorID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE azp = 'herdr'`).Scan(&actorID); err != nil {
		t.Fatal(err)
	}
	actor := lifecycle.Actor{PrincipalID: &actorID, Role: "worker", Display: "herdr VM", Trust: model.TrustInternal}
	blocker := mkTestTicket(t, ctx, st, proj.ID, "unfinished blocker", model.StatusReady)

	// Worker finish_run records delivered work (in_review) even though a
	// dependency was added while the run was in flight.
	dep := mkTestTicket(t, ctx, st, proj.ID, "worker delivered", model.StatusReady)
	run := mkTestRun(t, ctx, st, proj.ID, &dep.ID, "worker")
	if _, err := st.AddTicketDependency(ctx, dep.ID, blocker.Key, &actorID, "worker"); err != nil {
		t.Fatal(err)
	}
	pr := fmt.Sprintf("https://github.com/ShamrockSystems/infrastructure/pull/%d", dep.Number+9000)
	finished, _, err := lc.Finish(ctx, run, actor, model.OutcomePROpened, "did the work", pr, "")
	if err != nil {
		t.Fatalf("finish_run with added dependency: %v", err)
	}
	if finished.Status != model.RunFinished {
		t.Fatalf("finished run status: %s", finished.Status)
	}
	afterFinish, err := st.GetTicketByID(ctx, dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterFinish.Status != model.StatusInReview || afterFinish.PRURL != pr || !afterFinish.DependencyBlocked {
		t.Fatalf("ticket after finish_run: status=%s pr=%q blocked=%v", afterFinish.Status, afterFinish.PRURL, afterFinish.DependencyBlocked)
	}

	// MarkMerged still records the real merge (done) despite the dependency.
	ok, err := lc.MarkMerged(ctx, dep.Key, pr)
	if err != nil || !ok {
		t.Fatalf("MarkMerged on dependency-blocked ticket: %v %v", ok, err)
	}
	afterMerge, err := st.GetTicketByID(ctx, dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterMerge.Status != model.StatusDone || afterMerge.ClosedAt == nil || !afterMerge.DependencyBlocked {
		t.Fatalf("ticket after MarkMerged: %+v", afterMerge)
	}
	// User transitions remain guarded after the system finish: a second
	// blocked dependent in review cannot be moved done through TransitionTicket.
	guarded := mkTestTicket(t, ctx, st, proj.ID, "guarded in review", model.StatusInReview)
	if _, err := st.AddTicketDependency(ctx, guarded.ID, blocker.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.TransitionTicket(ctx, guarded.ID, model.StatusInReview, model.StatusDone, "", nil, "test"); !errors.Is(err, store.ErrDependencyBlocked) {
		t.Fatalf("user done transition bypassed guard: %v", err)
	}

	// Reviewer finish_run moving in_review -> ready still records the review
	// verdict (a system transition bypassing the guard).
	revTicket := mkTestTicket(t, ctx, st, proj.ID, "reviewer verdict", model.StatusInReview)
	revRun := mkTestRun(t, ctx, st, proj.ID, &revTicket.ID, "reviewer")
	if _, err := st.AddTicketDependency(ctx, revTicket.ID, blocker.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	revActor := actor
	revActor.Role = "reviewer"
	if _, _, err := lc.Finish(ctx, revRun, revActor, model.OutcomeDone, "changes needed", "", model.VerdictChangesRequested); err != nil {
		t.Fatalf("reviewer finish_run moving to ready: %v", err)
	}
	afterReview, err := st.GetTicketByID(ctx, revTicket.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterReview.Status != model.StatusReady || !afterReview.DependencyBlocked || !containsString(afterReview.Labels, "changes-requested") {
		t.Fatalf("ticket after reviewer verdict: status=%s labels=%v blocked=%v", afterReview.Status, afterReview.Labels, afterReview.DependencyBlocked)
	}

	// Watchdog/abandon path also records its system transition without
	// tripping the dependency guard.
	abTicket := mkTestTicket(t, ctx, st, proj.ID, "watchdog abandoned", model.StatusInProgress)
	abRun := mkTestRun(t, ctx, st, proj.ID, &abTicket.ID, "worker")
	if _, err := st.AddTicketDependency(ctx, abTicket.ID, blocker.Key, nil, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := lc.Abandon(ctx, abRun, model.RunAbandoned, "went idle", "", nil); err != nil {
		t.Fatalf("abandon on dependency-blocked ticket: %v", err)
	}
	afterAbandon, err := st.GetTicketByID(ctx, abTicket.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterAbandon.Status != model.StatusBlocked || !containsString(afterAbandon.Labels, "needs-triage") {
		t.Fatalf("ticket after abandon: status=%s labels=%v", afterAbandon.Status, afterAbandon.Labels)
	}
}

func eventDataString(t *testing.T, ev events.Event) string {
	t.Helper()
	switch d := ev.Data.(type) {
	case json.RawMessage:
		return string(d)
	case []byte:
		return string(d)
	default:
		b, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

package events_test

// Event log and store event sources (INFRA-51) against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set. It builds its own throwaway database when
// it may (CREATE DATABASE), like dispatch_db_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/mcp"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

func TestEventsAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)

	// event_cursors is part of migration 020.
	if _, err := pool.Exec(ctx, `INSERT INTO event_cursors (consumer, last_seq) VALUES ('test-consumer', 0)`); err != nil {
		t.Fatalf("event_cursors: %v", err)
	}

	principal, err := st.CreatePrincipal(ctx, model.Principal{
		Kind:        model.PrincipalWorkload,
		Issuer:      "https://id.example/realms/test",
		Subject:     "workload:events-test",
		Azp:         "events-test",
		DisplayName: "Events Test Agent",
		TrustTier:   model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	projA, err := st.CreateProject(ctx, "events-a", "EVA", "Events A", "", &principal.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	projB, err := st.CreateProject(ctx, "events-b", "EVB", "Events B", "", &principal.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}

	runID := "1111111111111111"
	caller := auth.Caller{
		Principal:    principal,
		Role:         model.VirtualRole{Name: "worker"},
		ProjectScope: []string{projA.Slug},
		SessionRef:   model.RunSessionRef(runID),
	}
	runCtx := auth.WithCaller(ctx, caller)

	eventsFor := func(projectID string) []events.Event {
		t.Helper()
		var out []events.Event
		rows, err := pool.Query(ctx, `
			SELECT seq, id, type, source, COALESCE(project_id, ''), COALESCE(ticket_id, ''),
			       COALESCE(run_id, ''), subject, COALESCE(actor_principal_id, ''), trust_tier,
			       COALESCE(caused_by_run_id, ''), data, schema_version, COALESCE(dedupe_key, ''),
			       occurred_at, recorded_at
			FROM events WHERE project_id = $1 ORDER BY seq
		`, projectID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var ev events.Event
			var raw []byte
			if err := rows.Scan(&ev.Seq, &ev.ID, &ev.Type, &ev.Source, &ev.ProjectID, &ev.TicketID,
				&ev.RunID, &ev.Subject, &ev.ActorPrincipalID, &ev.TrustTier,
				&ev.CausedByRunID, &raw, &ev.SchemaVersion, &ev.DedupeKey,
				&ev.Time, &ev.RecordedAt); err != nil {
				t.Fatal(err)
			}
			ev.SpecVersion = events.SpecVersion
			ev.Data = json.RawMessage(raw)
			out = append(out, ev)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	countAll := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM events`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	expectOne := func(before int, projectID, typ string) events.Event {
		t.Helper()
		all := eventsFor(projectID)
		delta := countAll() - before
		if delta != 1 {
			t.Fatalf("%s wrote %d events, want 1", typ, delta)
		}
		last := all[len(all)-1]
		if last.Type != typ || last.Source != events.SourceProjects {
			t.Fatalf("last event = %s/%s, want %s/%s", last.Type, last.Source, typ, events.SourceProjects)
		}
		return last
	}

	// ── Each store change writes one event, caused_by_run_id from the STS session ──
	before := countAll()
	ticket, err := st.CreateTicket(runCtx, store.CreateTicketParams{
		ProjectID:   projA.ID,
		Title:       "Event source ticket",
		BodyMD:      "body",
		Status:      model.StatusReady,
		Priority:    "high",
		Labels:      []string{"x"},
		SourceTrust: model.TrustInternal,
		CreatedBy:   &principal.ID,
		AssumedRole: "worker",
	})
	if err != nil {
		t.Fatal(err)
	}
	ev := expectOne(before, projA.ID, events.TypeTicketCreated)
	if ev.TicketID != ticket.ID || ev.Subject != ticket.Key || ev.ActorPrincipalID != principal.ID || ev.CausedByRunID != runID {
		t.Fatalf("ticket.created envelope: %+v", ev)
	}
	var created events.TicketCreatedData
	if err := json.Unmarshal(ev.Data.(json.RawMessage), &created); err != nil {
		t.Fatal(err)
	}
	if created.Title != "Event source ticket" || created.Status != model.StatusReady || created.Priority != "high" {
		t.Fatalf("ticket.created data: %+v", created)
	}

	before = countAll()
	title := "Renamed ticket"
	if _, err := st.UpdateTicket(runCtx, ticket.ID, store.UpdateTicketParams{
		Title: &title, Labels: []string{"x", "y"}, HasLabels: true,
	}, &principal.ID, "worker"); err != nil {
		t.Fatal(err)
	}
	ev = expectOne(before, projA.ID, events.TypeTicketUpdated)
	if ev.TicketID != ticket.ID || ev.CausedByRunID != runID {
		t.Fatalf("ticket.updated envelope: %+v", ev)
	}
	var updated events.TicketUpdatedData
	if err := json.Unmarshal(ev.Data.(json.RawMessage), &updated); err != nil {
		t.Fatal(err)
	}
	if len(updated.Fields) != 2 || updated.Fields[0] != "labels" || updated.Fields[1] != "title" ||
		len(updated.LabelsAdded) != 1 || updated.LabelsAdded[0] != "y" {
		t.Fatalf("ticket.updated data: %+v", updated)
	}

	before = countAll()
	if _, err := st.TransitionTicket(runCtx, ticket.ID, model.StatusReady, model.StatusInProgress, "", &principal.ID, "worker"); err != nil {
		t.Fatal(err)
	}
	ev = expectOne(before, projA.ID, events.TypeTicketTransitioned)
	var transitioned events.TicketTransitionedData
	if err := json.Unmarshal(ev.Data.(json.RawMessage), &transitioned); err != nil {
		t.Fatal(err)
	}
	if transitioned.From != model.StatusReady || transitioned.To != model.StatusInProgress || ev.CausedByRunID != runID {
		t.Fatalf("ticket.transitioned: %+v envelope %+v", transitioned, ev)
	}

	before = countAll()
	run, err := st.CreateRun(runCtx, model.AgentRun{
		ProjectID:              projA.ID,
		TicketID:               &ticket.ID,
		RequestedByPrincipalID: &principal.ID,
		AssumedRole:            "worker",
		Backend:                "qwen:high",
		Prompt:                 "do the work",
		Status:                 model.RunQueued,
	})
	if err != nil {
		t.Fatal(err)
	}
	ev = expectOne(before, projA.ID, events.TypeRunQueued)
	if ev.RunID != run.ID || ev.TicketID != ticket.ID || ev.CausedByRunID != runID {
		t.Fatalf("run.queued envelope: %+v", ev)
	}

	before = countAll()
	claimed, err := st.ClaimNextQueuedRun(runCtx, func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if claimed.ID != run.ID {
		t.Fatalf("claimed %s, want %s", claimed.ID, run.ID)
	}
	ev = expectOne(before, projA.ID, events.TypeRunStarted)
	if ev.RunID != run.ID || ev.CausedByRunID != runID {
		t.Fatalf("run.started envelope: %+v", ev)
	}

	before = countAll()
	if _, err := st.CloseRun(runCtx, run.ID, model.RunFinished, model.OutcomeDone, "finished", ""); err != nil {
		t.Fatal(err)
	}
	ev = expectOne(before, projA.ID, events.TypeRunFinished)
	var finished events.RunFinishedData
	if err := json.Unmarshal(ev.Data.(json.RawMessage), &finished); err != nil {
		t.Fatal(err)
	}
	if ev.RunID != run.ID || ev.CausedByRunID != runID || finished.Outcome != model.OutcomeDone {
		t.Fatalf("run.finished: %+v %+v", ev, finished)
	}

	// A second CloseRun conflicts and writes no event (its transaction rolls back).
	before = countAll()
	if _, err := st.CloseRun(runCtx, run.ID, model.RunFinished, model.OutcomeDone, "again", ""); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("second close: %v", err)
	}
	if got := countAll(); got != before {
		t.Fatalf("conflicting close wrote %d event(s)", got-before)
	}

	// A lost run closes as run.abandoned.
	before = countAll()
	lost, err := st.CreateRun(runCtx, model.AgentRun{ProjectID: projA.ID, TicketID: &ticket.ID, AssumedRole: "worker", Backend: "qwen:high", Prompt: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ClaimNextQueuedRun(ctx, func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	before = countAll()
	if _, err := st.CloseRun(ctx, lost.ID, model.RunAbandoned, model.OutcomeUnreported, "", "went idle"); err != nil {
		t.Fatal(err)
	}
	ev = expectOne(before, projA.ID, events.TypeRunAbandoned)
	var abandoned events.RunAbandonedData
	if err := json.Unmarshal(ev.Data.(json.RawMessage), &abandoned); err != nil {
		t.Fatal(err)
	}
	if ev.RunID != lost.ID || ev.CausedByRunID != "" || abandoned.Status != model.RunAbandoned || abandoned.Reason != "went idle" {
		t.Fatalf("run.abandoned: %+v %+v", ev, abandoned)
	}

	before = countAll()
	msg, err := st.AppendMessage(runCtx, model.ChannelMessage{
		OwnerType:        model.OwnerTicket,
		OwnerID:          ticket.ID,
		Source:           "mcp",
		ActorPrincipalID: &principal.ID,
		AssumedRole:      "worker",
		SessionID:        &run.ID,
		AuthorDisplay:    "Events Test Agent",
		TrustTier:        model.TrustInternal,
		Content:          "secret message text must stay out of events",
	})
	if err != nil {
		t.Fatal(err)
	}
	ev = expectOne(before, projA.ID, events.TypeMessagePosted)
	var posted events.MessagePostedData
	if err := json.Unmarshal(ev.Data.(json.RawMessage), &posted); err != nil {
		t.Fatal(err)
	}
	if ev.TicketID != ticket.ID || ev.RunID != run.ID || ev.CausedByRunID != runID ||
		posted.Owner != "ticket" || posted.OwnerID != ticket.ID || posted.Source != "mcp" ||
		posted.Trust != model.TrustInternal || posted.MessageID != msg.ID {
		t.Fatalf("message.posted: %+v %+v", ev, posted)
	}
	if bytes.Contains(ev.Data.(json.RawMessage), []byte("secret message text")) {
		t.Fatal("message.posted data contains the message text")
	}

	// ── A transaction that rolls back writes no event ──
	before = countAll()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rolled, err := events.Emit(ctx, tx, events.Event{
		Type: "test.rollback", Source: events.SourceProjects, ProjectID: projA.ID,
		Data: map[string]string{"why": "rollback"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got := countAll(); got != before {
		t.Fatalf("rolled-back emit left %d event(s)", got-before)
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE id = $1)`, rolled.ID).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("rolled-back event is visible")
	}

	// ── Concurrent emitters commit in seq order ──
	// The advisory lock is held until commit: a second transaction's Emit
	// blocks while the first is open.
	tx1, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ev1, err := events.Emit(ctx, tx1, events.Event{
		Type: "test.lock", Source: events.SourceProjects, ProjectID: projA.ID, Data: map[string]int{"n": 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	type emitResult struct {
		ev  events.Event
		err error
	}
	second := make(chan emitResult, 1)
	go func() {
		tx2, err := pool.Begin(ctx)
		if err != nil {
			second <- emitResult{err: err}
			return
		}
		ev2, err := events.Emit(ctx, tx2, events.Event{
			Type: "test.lock", Source: events.SourceProjects, ProjectID: projA.ID, Data: map[string]int{"n": 2},
		})
		if err != nil {
			_ = tx2.Rollback(ctx)
			second <- emitResult{err: err}
			return
		}
		if err := tx2.Commit(ctx); err != nil {
			second <- emitResult{err: err}
			return
		}
		second <- emitResult{ev: ev2}
	}()
	select {
	case got := <-second:
		t.Fatalf("second emitter did not wait for the first transaction: %+v", got)
	case <-time.After(150 * time.Millisecond):
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got := <-second
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.ev.Seq <= ev1.Seq {
		t.Fatalf("second emitter seq %d <= first %d", got.ev.Seq, ev1.Seq)
	}

	const n = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var committed []int64
	var errs []error
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			tx, err := pool.Begin(ctx)
			if err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				return
			}
			ev, err := events.Emit(ctx, tx, events.Event{
				Type: "test.concurrent", Source: events.SourceProjects, ProjectID: projA.ID,
				Data: map[string]int{"i": i},
			})
			if err != nil {
				_ = tx.Rollback(ctx)
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				return
			}
			// Hold the advisory lock for a moment so commits overlap in time.
			time.Sleep(time.Duration(5+i%3*5) * time.Millisecond)
			mu.Lock()
			if err := tx.Commit(ctx); err != nil {
				errs = append(errs, err)
			} else {
				committed = append(committed, ev.Seq)
			}
			mu.Unlock()
		}(i)
	}
	close(start)
	wg.Wait()
	if len(errs) > 0 {
		t.Fatalf("concurrent emits: %v", errs)
	}
	if len(committed) != n {
		t.Fatalf("committed %d events, want %d", len(committed), n)
	}
	for i := 1; i < len(committed); i++ {
		if committed[i] <= committed[i-1] {
			t.Fatalf("events committed out of seq order: %v", committed)
		}
	}
	concurrent, _, err := st.ListEvents(ctx, store.EventFilter{Project: projA.Slug, Types: []string{"test.concurrent"}, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(concurrent) != n {
		t.Fatalf("stored %d concurrent events, want %d", len(concurrent), n)
	}
	for i := 1; i < len(concurrent); i++ {
		if concurrent[i].Seq <= concurrent[i-1].Seq {
			t.Fatalf("concurrent events not in seq order: %d then %d", concurrent[i-1].Seq, concurrent[i].Seq)
		}
	}

	// ── list_events respects scope (and filters) ──
	before = countAll()
	ticketB, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: projB.ID, Title: "Ticket B", Status: model.StatusTriage, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ev := expectOne(before, projB.ID, events.TypeTicketCreated); ev.TicketID != ticketB.ID {
		t.Fatalf("ticket B event: %+v", ev)
	}

	evsA, cursorA, err := st.ListEvents(ctx, store.EventFilter{Scope: []string{projA.Slug}, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	if len(evsA) == 0 {
		t.Fatal("no events for scope A")
	}
	for _, e := range evsA {
		if e.ProjectID != projA.ID {
			t.Fatalf("scope A leaked event from project %q", e.ProjectID)
		}
	}
	if cursorA != evsA[len(evsA)-1].Seq {
		t.Fatalf("cursor %d, want last seq %d", cursorA, evsA[len(evsA)-1].Seq)
	}

	evsB, _, err := st.ListEvents(ctx, store.EventFilter{Scope: []string{projB.Slug}, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	if len(evsB) != 1 || evsB[0].ProjectID != projB.ID || evsB[0].TicketID != ticketB.ID {
		t.Fatalf("scope B events: %+v", evsB)
	}

	all, _, err := st.ListEvents(ctx, store.EventFilter{Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	var sawA, sawB bool
	for _, e := range all {
		if e.ProjectID == projA.ID {
			sawA = true
		}
		if e.ProjectID == projB.ID {
			sawB = true
		}
	}
	if !sawA || !sawB {
		t.Fatalf("unscoped list saw A=%v B=%v", sawA, sawB)
	}

	// filters: types glob, ticket key, after_seq cursor and limit.
	transitions, _, err := st.ListEvents(ctx, store.EventFilter{
		Scope: []string{projA.Slug}, Types: []string{"ticket.transitioned", "run.*"}, Limit: 500,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(transitions) == 0 {
		t.Fatal("type filter returned nothing")
	}
	for _, e := range transitions {
		if e.Type != events.TypeTicketTransitioned && (len(e.Type) < 4 || e.Type[:4] != "run.") {
			t.Fatalf("type filter returned %q", e.Type)
		}
	}
	byTicket, _, err := st.ListEvents(ctx, store.EventFilter{Scope: []string{projB.Slug}, TicketKey: ticketB.Key, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	if len(byTicket) != 1 || byTicket[0].TicketID != ticketB.ID {
		t.Fatalf("ticket filter: %+v", byTicket)
	}
	page1, cur1, err := st.ListEvents(ctx, store.EventFilter{Scope: []string{projA.Slug}, Limit: 1})
	if err != nil || len(page1) != 1 {
		t.Fatalf("page 1: %+v %v", page1, err)
	}
	page2, cur2, err := st.ListEvents(ctx, store.EventFilter{Scope: []string{projA.Slug}, AfterSeq: cur1, Limit: 1})
	if err != nil || len(page2) != 1 {
		t.Fatalf("page 2: %+v %v", page2, err)
	}
	if page2[0].Seq <= page1[0].Seq || cur2 <= cur1 {
		t.Fatalf("cursor pagination: %d -> %d (cursors %d -> %d)", page1[0].Seq, page2[0].Seq, cur1, cur2)
	}
	filteredByType, _, err := st.ListEvents(ctx, store.EventFilter{
		Scope: []string{projA.Slug}, TicketKey: ticketB.Key, Limit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(filteredByType) != 0 {
		t.Fatalf("scope A saw ticket B: %+v", filteredByType)
	}

	// MCP list_events uses the caller's STS project scope.
	srv := mcp.NewServer(st, nil, nil, nil, "https://project.example")
	reqBody := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_events","arguments":{"limit":500}}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	srv.HTTPHandler().ServeHTTP(rec, req.WithContext(auth.WithCaller(req.Context(), caller)))
	if rec.Code != http.StatusOK {
		t.Fatalf("MCP list_events status %d: %s", rec.Code, rec.Body.String())
	}
	var rpcResp struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpcResp); err != nil {
		t.Fatalf("MCP response: %v (%s)", err, rec.Body.String())
	}
	if len(rpcResp.Result.Content) != 1 {
		t.Fatalf("MCP list_events result: %s", rec.Body.String())
	}
	var listed struct {
		Events []events.Event `json:"events"`
		Cursor int64          `json:"cursor"`
	}
	if err := json.Unmarshal([]byte(rpcResp.Result.Content[0].Text), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Events) == 0 {
		t.Fatal("MCP list_events returned no events")
	}
	for _, e := range listed.Events {
		if e.ProjectID != projA.ID {
			t.Fatalf("MCP list_events leaked project %q", e.ProjectID)
		}
	}
	if listed.Cursor != listed.Events[len(listed.Events)-1].Seq {
		t.Fatalf("MCP cursor %d, want %d", listed.Cursor, listed.Events[len(listed.Events)-1].Seq)
	}

	// ── Daily prune removes events past retention ──
	oldTime := time.Now().Add(-40 * 24 * time.Hour)
	oldTx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	oldEv, err := events.Emit(ctx, oldTx, events.Event{
		Type: "test.old", Source: events.SourceProjects, ProjectID: projA.ID, Time: oldTime,
		Data: map[string]string{"age": "old"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := oldTx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	pruned, err := st.PruneEvents(ctx, time.Now().Add(-30*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if pruned < 1 {
		t.Fatalf("pruned %d events, want at least 1", pruned)
	}
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE id = $1)`, oldEv.ID).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("old event survived prune")
	}
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE id = $1)`, ev1.ID).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Fatal("recent event was pruned")
	}
}

func ownDatabase(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	shared, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("projects_test_events_%d", time.Now().UnixNano())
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

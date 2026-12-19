package subscriptions_test

// Event subscriptions and the matcher (INFRA-37-B) against a real PostgreSQL
// when PROJECTS_TEST_DATABASE_URL is set, in a database of its own (testdb).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"shamrock.systems/projects/internal/testdb"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/api"
	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/mcp"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

type actionCall struct {
	subID       string
	eventSeq    int64
	eventType   string
	ticketKey   string
	deliveryRow bool
}

type testAction struct {
	mu       sync.Mutex
	attempts int
	calls    []actionCall
	fail     error
}

func (a *testAction) Deliver(ctx context.Context, tx pgx.Tx, sub subscriptions.Subscription, ev events.Event) error {
	var n int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM event_deliveries WHERE subscription_id = $1 AND event_seq = $2
	`, sub.ID, ev.Seq).Scan(&n); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.attempts++
	if a.fail != nil {
		return a.fail
	}
	a.calls = append(a.calls, actionCall{
		subID:       sub.ID,
		eventSeq:    ev.Seq,
		eventType:   ev.Type,
		ticketKey:   sub.TicketKey,
		deliveryRow: n == 1,
	})
	return nil
}

func (a *testAction) setFail(err error) {
	a.mu.Lock()
	a.fail = err
	a.mu.Unlock()
}

func (a *testAction) reset() {
	a.mu.Lock()
	a.attempts = 0
	a.calls = nil
	a.fail = nil
	a.mu.Unlock()
}

func (a *testAction) snapshot() (int, []actionCall) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.attempts, append([]actionCall(nil), a.calls...)
}

func (a *testAction) callsFor(subID string) []actionCall {
	_, calls := a.snapshot()
	var out []actionCall
	for _, c := range calls {
		if c.subID == subID {
			out = append(out, c)
		}
	}
	return out
}

func TestSubscriptionsAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)

	principal, err := st.CreatePrincipal(ctx, model.Principal{
		Kind:        model.PrincipalWorkload,
		Issuer:      "https://id.example/realms/test",
		Subject:     "workload:subs-test",
		Azp:         "subs-test",
		DisplayName: "Subscriptions Test Agent",
		TrustTier:   model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	projA, err := st.CreateProject(ctx, "subs-a", "SUBA", "Subs A", "", &principal.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	projB, err := st.CreateProject(ctx, "subs-b", "SUBB", "Subs B", "", &principal.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	ticketA, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: projA.ID, Title: "Ticket A", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	ticketA2, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: projA.ID, Title: "Ticket A2", Status: model.StatusReady, SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	runA, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: projA.ID, TicketID: &ticketA.ID, AssumedRole: "worker",
		Backend: "qwen:high", Prompt: "wait", Status: model.RunWorking,
	})
	if err != nil {
		t.Fatal(err)
	}

	emit := func(ev events.Event) events.Event {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		emitted, err := events.Emit(ctx, tx, ev)
		if err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return emitted
	}
	cursor := func() int64 {
		t.Helper()
		var seq int64
		if err := pool.QueryRow(ctx, `SELECT last_seq FROM event_cursors WHERE consumer = $1`, subscriptions.MatcherConsumer).Scan(&seq); err != nil {
			t.Fatal(err)
		}
		return seq
	}
	deliveryCount := func(subID string, seq int64) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM event_deliveries WHERE subscription_id = $1 AND event_seq = $2`, subID, seq).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	act := &testAction{}
	matcher := subscriptions.NewMatcher(pool, act)
	// Drain the ticket/run events emitted by the setup writes; the matcher
	// cursor is then current for the subscription scenarios.
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	if _, calls := act.snapshot(); len(calls) != 0 {
		t.Fatalf("setup drain called action: %+v", calls)
	}
	if cursor() == 0 {
		t.Fatal("setup drain did not advance the matcher cursor")
	}

	// ── match and no match (structured prefilter + CEL where) ──
	ev1 := emit(events.Event{
		Type:      events.TypeGithubCheckSuiteCompleted,
		Source:    events.SourceGitHub,
		ProjectID: projA.ID,
		TicketID:  ticketA.ID,
		Subject:   ticketA.Key,
		TrustTier: model.TrustInternal,
		Data:      events.CheckData{Name: "ci", Conclusion: "failure", HeadSHA: "abc123"},
	})
	expiry := time.Now().Add(time.Hour)
	subMatch, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		Filter: subscriptions.Filter{
			Types:    []string{"github.check_suite.*"},
			Project:  projA.Slug,
			Ticket:   ticketA.Key,
			Source:   events.SourceGitHub,
			MinTrust: model.TrustInternal,
		},
		WhereExpr: `event.data.conclusion in ['success', 'failure'] && event.data.name == 'ci'`,
		AfterSeq:  ev1.Seq - 1,
		OwnerKind: subscriptions.OwnerRun,
		RunID:     runA.ID,
		CreatedBy: principal.ID,
		ExpiresAt: expiry,
		Note:      "CI on my PR",
	})
	if err != nil {
		t.Fatal(err)
	}
	if subMatch.Status != subscriptions.StatusOpen || subMatch.ProjectSlug != projA.Slug ||
		subMatch.TicketID != ticketA.ID || subMatch.TicketKey != ticketA.Key || subMatch.Filter.Project != projA.Slug {
		t.Fatalf("created subscription: %+v", subMatch)
	}
	subWhereFalse, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: projA.ID,
		OwnerKind: subscriptions.OwnerTrigger,
		Filter: subscriptions.Filter{
			Types: []string{"github.check_suite.*"},
		},
		WhereExpr: `event.data.conclusion == 'success'`,
		AfterSeq:  ev1.Seq - 1,
		CreatedBy: principal.ID,
		ExpiresAt: expiry,
	})
	if err != nil {
		t.Fatal(err)
	}
	subTypeNoMatch, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: projA.ID,
		OwnerKind: subscriptions.OwnerTrigger,
		Filter:    subscriptions.Filter{Types: []string{"github.pull_request.*"}},
		AfterSeq:  ev1.Seq - 1,
		CreatedBy: principal.ID,
		ExpiresAt: expiry,
	})
	if err != nil {
		t.Fatal(err)
	}
	subTicketNoMatch, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: projA.ID,
		OwnerKind: subscriptions.OwnerTrigger,
		Filter:    subscriptions.Filter{Ticket: ticketA2.Key},
		AfterSeq:  ev1.Seq - 1,
		CreatedBy: principal.ID,
		ExpiresAt: expiry,
	})
	if err != nil {
		t.Fatal(err)
	}

	// CEL compile errors go back to the caller and write no row.
	beforeList, err := st.ListSubscriptions(ctx, store.ListSubscriptionsFilter{Project: projA.Slug, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: projA.ID,
		OwnerKind: subscriptions.OwnerTrigger,
		Filter:    subscriptions.Filter{Types: []string{"github.*"}},
		WhereExpr: `event.data.conclusion ==`,
		AfterSeq:  ev1.Seq - 1,
		ExpiresAt: expiry,
	}); !errors.Is(err, subscriptions.ErrInvalidWhere) {
		t.Fatalf("bad where compile error = %v, want ErrInvalidWhere", err)
	}
	if _, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: projA.ID,
		OwnerKind: subscriptions.OwnerTrigger,
		Filter:    subscriptions.Filter{Types: []string{"github.*"}},
		WhereExpr: `1 + 2`,
		AfterSeq:  ev1.Seq - 1,
		ExpiresAt: expiry,
	}); !errors.Is(err, subscriptions.ErrInvalidWhere) {
		t.Fatalf("non-bool where compile error = %v, want ErrInvalidWhere", err)
	}
	afterList, err := st.ListSubscriptions(ctx, store.ListSubscriptionsFilter{Project: projA.Slug, Limit: 500})
	if err != nil {
		t.Fatal(err)
	}
	if len(afterList) != len(beforeList) {
		t.Fatalf("rejected subscriptions were stored: %d -> %d", len(beforeList), len(afterList))
	}

	delivered, err := matcher.ProcessPending(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if delivered != 1 {
		t.Fatalf("delivered %d, want 1", delivered)
	}
	if _, calls := act.snapshot(); len(calls) != 1 {
		t.Fatalf("action calls = %+v, want 1", calls)
	}
	calls := act.callsFor(subMatch.ID)
	if len(calls) != 1 || calls[0].eventSeq != ev1.Seq || calls[0].eventType != events.TypeGithubCheckSuiteCompleted ||
		calls[0].ticketKey != ticketA.Key || !calls[0].deliveryRow {
		t.Fatalf("match action call = %+v", calls)
	}
	gotMatch, err := st.GetSubscription(ctx, subMatch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotMatch.Status != subscriptions.StatusFired || gotMatch.FiredSeq == nil || *gotMatch.FiredSeq != ev1.Seq || gotMatch.MatchCount != 1 {
		t.Fatalf("fired subscription: %+v", gotMatch)
	}
	for name, id := range map[string]string{
		"where false": subWhereFalse.ID, "type": subTypeNoMatch.ID, "ticket": subTicketNoMatch.ID,
	} {
		sub, err := st.GetSubscription(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if sub.Status != subscriptions.StatusOpen || sub.FiredSeq != nil || sub.MatchCount != 0 {
			t.Fatalf("%s subscription changed on no-match: %+v", name, sub)
		}
		if n := deliveryCount(sub.ID, ev1.Seq); n != 0 {
			t.Fatalf("%s subscription recorded %d deliveries", name, n)
		}
	}
	if n := deliveryCount(subMatch.ID, ev1.Seq); n != 1 {
		t.Fatalf("match subscription deliveries = %d, want 1", n)
	}

	// A stored where expression that exceeds the cost limit is treated as a
	// no-match and must not stall the cursor.
	var b strings.Builder
	b.WriteString("[")
	for i := 0; i < 300; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("1")
	}
	b.WriteString("]")
	list := b.String()
	expensive := list + `.all(x, ` + list + `.exists(y, x == y * 2) || true)`
	subCost, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: projA.ID,
		OwnerKind: subscriptions.OwnerTrigger,
		Filter:    subscriptions.Filter{Types: []string{"test.cost"}},
		WhereExpr: expensive,
		AfterSeq:  cursor(),
		CreatedBy: principal.ID,
		ExpiresAt: expiry,
	})
	if err != nil {
		t.Fatal(err)
	}
	evCost := emit(events.Event{
		Type: "test.cost", Source: events.SourceProjects, ProjectID: projA.ID,
		TrustTier: model.TrustInternal, Data: map[string]string{"k": "v"},
	})
	beforeCostCalls := len(act.callsFor(subCost.ID))
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	if cursor() < evCost.Seq {
		t.Fatalf("cursor %d did not advance past cost-limited event %d", cursor(), evCost.Seq)
	}
	if got, _ := st.GetSubscription(ctx, subCost.ID); got.Status != subscriptions.StatusOpen || got.MatchCount != 0 {
		t.Fatalf("cost-limited subscription matched: %+v", got)
	}
	if n := deliveryCount(subCost.ID, evCost.Seq); n != 0 {
		t.Fatalf("cost-limited subscription recorded %d deliveries", n)
	}
	if len(act.callsFor(subCost.ID)) != beforeCostCalls {
		t.Fatal("cost-limited subscription called the action")
	}
	// Close it so later sections don't keep it open.
	if err := st.CancelSubscription(ctx, subCost.ID); err != nil {
		t.Fatal(err)
	}

	// ── delivery row and action in one transaction (action failure rolls back) ──
	evAtomic := emit(events.Event{
		Type:      events.TypeGithubCheckSuiteCompleted,
		Source:    events.SourceGitHub,
		ProjectID: projA.ID,
		TicketID:  ticketA.ID,
		Subject:   ticketA.Key,
		TrustTier: model.TrustInternal,
		Data:      events.CheckData{Name: "atomic", Conclusion: "success"},
	})
	subAtomic, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: projA.ID,
		OwnerKind: subscriptions.OwnerTrigger,
		Filter:    subscriptions.Filter{Types: []string{"github.check_suite.*"}, Ticket: ticketA.Key},
		WhereExpr: `event.data.name == 'atomic'`,
		AfterSeq:  evAtomic.Seq - 1,
		CreatedBy: principal.ID,
		ExpiresAt: expiry,
	})
	if err != nil {
		t.Fatal(err)
	}
	// A sub created after the event with after_seq before it is still a
	// candidate because the global cursor has not reached the event yet.
	cursorBeforeAtomic := cursor()
	if cursorBeforeAtomic >= evAtomic.Seq {
		t.Fatalf("cursor %d already past atomic event %d", cursorBeforeAtomic, evAtomic.Seq)
	}
	act.setFail(errors.New("action exploded"))
	if _, err := matcher.ProcessPending(ctx); err == nil {
		t.Fatal("action failure did not fail the scan")
	}
	if got := cursor(); got != cursorBeforeAtomic {
		t.Fatalf("cursor advanced to %d on failed action (was %d)", got, cursorBeforeAtomic)
	}
	if got, _ := st.GetSubscription(ctx, subAtomic.ID); got.Status != subscriptions.StatusOpen || got.MatchCount != 0 {
		t.Fatalf("subscription changed on failed action: %+v", got)
	}
	if n := deliveryCount(subAtomic.ID, evAtomic.Seq); n != 0 {
		t.Fatalf("delivery row survived rolled-back action: %d", n)
	}
	act.setFail(nil)
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	atomicCalls := act.callsFor(subAtomic.ID)
	if len(atomicCalls) != 1 || atomicCalls[0].eventSeq != evAtomic.Seq || !atomicCalls[0].deliveryRow {
		t.Fatalf("atomic calls after retry = %+v", atomicCalls)
	}
	if got, _ := st.GetSubscription(ctx, subAtomic.ID); got.Status != subscriptions.StatusFired || got.FiredSeq == nil || *got.FiredSeq != evAtomic.Seq || got.MatchCount != 1 {
		t.Fatalf("atomic subscription after retry: %+v", got)
	}
	if n := deliveryCount(subAtomic.ID, evAtomic.Seq); n != 1 {
		t.Fatalf("atomic deliveries = %d, want 1", n)
	}
	attemptsBeforeReplay, _ := act.snapshot()
	if attemptsBeforeReplay == 0 {
		t.Fatal("action never attempted")
	}

	// Replay dedupe: reset the cursor and reopen the subscription (as a
	// crash/cursor reset would); the delivery row must skip the action.
	if _, err := pool.Exec(ctx, `UPDATE event_cursors SET last_seq = $2 WHERE consumer = $1`, subscriptions.MatcherConsumer, evAtomic.Seq-1); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE event_subscriptions SET status = 'open', fired_seq = NULL, match_count = 0 WHERE id = $1`, subAtomic.ID); err != nil {
		t.Fatal(err)
	}
	attemptsBefore, callsBefore := act.snapshot()
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	attemptsAfter, callsAfter := act.snapshot()
	if attemptsAfter != attemptsBefore || len(callsAfter) != len(callsBefore) {
		t.Fatalf("replay invoked the action: attempts %d->%d calls %d->%d", attemptsBefore, attemptsAfter, len(callsBefore), len(callsAfter))
	}
	gotReplay, err := st.GetSubscription(ctx, subAtomic.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotReplay.Status != subscriptions.StatusFired || gotReplay.FiredSeq == nil || *gotReplay.FiredSeq != evAtomic.Seq || gotReplay.MatchCount != 0 {
		t.Fatalf("replayed subscription: %+v", gotReplay)
	}
	if n := deliveryCount(subAtomic.ID, evAtomic.Seq); n != 1 {
		t.Fatalf("replay deliveries = %d, want 1", n)
	}
	if cursor() < evAtomic.Seq {
		t.Fatalf("cursor %d did not settle past replay event %d", cursor(), evAtomic.Seq)
	}

	// ── resume from the cursor (restart does not replay old events) ──
	evResume1 := emit(events.Event{
		Type: "test.resume", Source: events.SourceProjects, ProjectID: projA.ID,
		TrustTier: model.TrustInternal, Data: map[string]int{"n": 1},
	})
	subResume1, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: projA.ID,
		OwnerKind: subscriptions.OwnerTrigger,
		Filter:    subscriptions.Filter{Types: []string{"test.resume"}},
		AfterSeq:  evResume1.Seq - 1,
		CreatedBy: principal.ID,
		ExpiresAt: expiry,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := act.callsFor(subResume1.ID); len(calls) != 1 || calls[0].eventSeq != evResume1.Seq {
		t.Fatalf("resume1 calls: %+v", calls)
	}
	cursorAfterResume1 := cursor()
	evResume2 := emit(events.Event{
		Type: "test.resume", Source: events.SourceProjects, ProjectID: projA.ID,
		TrustTier: model.TrustInternal, Data: map[string]int{"n": 2},
	})
	if evResume2.Seq <= cursorAfterResume1 {
		t.Fatalf("event 2 seq %d <= cursor %d", evResume2.Seq, cursorAfterResume1)
	}
	// A fresh Matcher (server restart) resumes from the stored cursor; the
	// new subscription after_seq is set to the old cursor.
	restarted := subscriptions.NewMatcher(pool, act)
	subResume2, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: projA.ID,
		OwnerKind: subscriptions.OwnerTrigger,
		Filter:    subscriptions.Filter{Types: []string{"test.resume"}},
		AfterSeq:  cursorAfterResume1,
		CreatedBy: principal.ID,
		ExpiresAt: expiry,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := act.callsFor(subResume1.ID); len(calls) != 1 {
		t.Fatalf("resumed matcher replayed old subscription: %+v", calls)
	}
	if calls := act.callsFor(subResume2.ID); len(calls) != 1 || calls[0].eventSeq != evResume2.Seq {
		t.Fatalf("resume2 calls: %+v", calls)
	}
	if cursor() != evResume2.Seq {
		t.Fatalf("cursor = %d, want %d", cursor(), evResume2.Seq)
	}

	// ── expiry emits wait.timeout ──
	subStillOpen, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: projA.ID,
		OwnerKind: subscriptions.OwnerTrigger,
		Filter:    subscriptions.Filter{Types: []string{"test.never"}},
		AfterSeq:  cursor(),
		CreatedBy: principal.ID,
		ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	subExpired, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: projA.ID,
		OwnerKind: subscriptions.OwnerRun,
		RunID:     runA.ID,
		TicketID:  ticketA.ID,
		Filter:    subscriptions.Filter{Types: []string{"test.never"}},
		AfterSeq:  cursor(),
		CreatedBy: principal.ID,
		ExpiresAt: time.Now().Add(-time.Second),
		Note:      "will time out",
	})
	if err != nil {
		t.Fatal(err)
	}
	callsBeforeExpiry := len(act.callsFor(subExpired.ID))
	if _, err := restarted.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	gotExpired, err := st.GetSubscription(ctx, subExpired.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotExpired.Status != subscriptions.StatusExpired || gotExpired.FiredSeq != nil || gotExpired.MatchCount != 0 {
		t.Fatalf("expired subscription: %+v", gotExpired)
	}
	if got, _ := st.GetSubscription(ctx, subStillOpen.ID); got.Status != subscriptions.StatusOpen {
		t.Fatalf("unexpired subscription: %+v", got)
	}
	if calls := act.callsFor(subExpired.ID); len(calls) != callsBeforeExpiry+1 || calls[len(calls)-1].eventType != events.TypeWaitTimeout {
		t.Fatalf("timeout action calls: %+v", calls)
	}
	var timeoutSeq int64
	var timeoutCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*), COALESCE(max(seq), 0) FROM events WHERE type = $1 AND data->>'subscription_id' = $2
	`, events.TypeWaitTimeout, subExpired.ID).Scan(&timeoutCount, &timeoutSeq); err != nil {
		t.Fatal(err)
	}
	if timeoutCount != 1 {
		t.Fatalf("wait.timeout events = %d, want 1", timeoutCount)
	}
	var timeoutProject, timeoutTicket, timeoutRun, timeoutSource string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(project_id, ''), COALESCE(ticket_id, ''), COALESCE(run_id, ''), source
		FROM events WHERE seq = $1
	`, timeoutSeq).Scan(&timeoutProject, &timeoutTicket, &timeoutRun, &timeoutSource); err != nil {
		t.Fatal(err)
	}
	if timeoutProject != projA.ID || timeoutTicket != ticketA.ID || timeoutRun != runA.ID || timeoutSource != events.SourceProjects {
		t.Fatalf("wait.timeout envelope: project=%q ticket=%q run=%q source=%q", timeoutProject, timeoutTicket, timeoutRun, timeoutSource)
	}
	if n := deliveryCount(subExpired.ID, timeoutSeq); n != 1 {
		t.Fatalf("timeout delivery rows = %d, want 1", n)
	}
	if cursor() < timeoutSeq {
		t.Fatalf("cursor %d did not pass wait.timeout seq %d", cursor(), timeoutSeq)
	}
	if err := st.CancelSubscription(ctx, subStillOpen.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.CancelSubscription(ctx, subStillOpen.ID); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("second cancel = %v, want ErrConflict", err)
	}

	// ── prune keeps events an open subscription still references ──
	openSubB, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: projB.ID,
		OwnerKind: subscriptions.OwnerTrigger,
		Filter:    subscriptions.Filter{Types: []string{"test.old"}},
		AfterSeq:  0,
		CreatedBy: principal.ID,
		ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	oldEv := emit(events.Event{
		Type: "test.old", Source: events.SourceProjects, ProjectID: projB.ID,
		TrustTier: model.TrustInternal, Time: time.Now().Add(-40 * 24 * time.Hour),
	})
	if pruned, err := st.PruneEvents(ctx, time.Now().Add(-30*24*time.Hour)); err != nil {
		t.Fatal(err)
	} else if pruned != 0 {
		// Earlier sections' events are recent except this one; nothing else
		// occurred before the cutoff.
		t.Fatalf("pruned %d events while an open subscription references one", pruned)
	}
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE seq = $1)`, oldEv.Seq).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if !exists {
		t.Fatal("open subscription's event was pruned")
	}
	if err := st.CancelSubscription(ctx, openSubB.ID); err != nil {
		t.Fatal(err)
	}
	if pruned, err := st.PruneEvents(ctx, time.Now().Add(-30*24*time.Hour)); err != nil {
		t.Fatal(err)
	} else if pruned < 1 {
		t.Fatalf("pruned %d events after subscription closed, want >= 1", pruned)
	}

	// ── MCP list_subscriptions respects scope and filters ──
	callerA := auth.Caller{
		Principal:    principal,
		Role:         model.VirtualRole{Name: "worker"},
		ProjectScope: []string{projA.Slug},
		SessionRef:   model.RunSessionRef(runA.ID),
	}
	mcpSrv := mcp.NewServer(st, nil, nil, nil, "https://project.example")
	mcpCall := func(caller auth.Caller, args map[string]any) (map[string]any, string) {
		t.Helper()
		rawArgs, _ := json.Marshal(args)
		reqBody := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_subscriptions","arguments":%s}}`, rawArgs)
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(reqBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rec := httptest.NewRecorder()
		mcpSrv.HTTPHandler().ServeHTTP(rec, req.WithContext(auth.WithCaller(req.Context(), caller)))
		if rec.Code != http.StatusOK {
			t.Fatalf("MCP list_subscriptions status %d: %s", rec.Code, rec.Body.String())
		}
		var rpcResp struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &rpcResp); err != nil {
			t.Fatalf("MCP response: %v (%s)", err, rec.Body.String())
		}
		if len(rpcResp.Result.Content) != 1 {
			return nil, rec.Body.String()
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(rpcResp.Result.Content[0].Text), &out)
		return out, rpcResp.Result.Content[0].Text
	}
	listed, text := mcpCall(callerA, map[string]any{"limit": 500})
	if listed == nil {
		t.Fatalf("MCP list_subscriptions error: %s", text)
	}
	var listedSubs []subscriptions.Subscription
	rawSubs, _ := json.Marshal(listed["subscriptions"])
	if err := json.Unmarshal(rawSubs, &listedSubs); err != nil {
		t.Fatalf("decode MCP subscriptions: %v (%s)", err, text)
	}
	if len(listedSubs) == 0 {
		t.Fatal("MCP list_subscriptions returned nothing for project A")
	}
	foundMatch := false
	for _, s := range listedSubs {
		if s.ProjectID != projA.ID {
			t.Fatalf("MCP list_subscriptions leaked project %s", s.ProjectID)
		}
		if s.ID == subMatch.ID {
			foundMatch = true
			if s.Filter.Ticket != ticketA.Key || s.WhereExpr == "" || s.Status != subscriptions.StatusFired {
				t.Fatalf("MCP subscription detail: %+v", s)
			}
		}
	}
	if !foundMatch {
		t.Fatal("MCP list_subscriptions did not include the match subscription")
	}
	listedRun, text := mcpCall(callerA, map[string]any{"run": runA.ID, "limit": 500})
	if listedRun == nil {
		t.Fatalf("MCP list_subscriptions run filter: %s", text)
	}
	var runSubs []subscriptions.Subscription
	rawRunSubs, _ := json.Marshal(listedRun["subscriptions"])
	if err := json.Unmarshal(rawRunSubs, &runSubs); err != nil {
		t.Fatal(err)
	}
	runFoundMatch := false
	for _, s := range runSubs {
		if s.RunID != runA.ID {
			t.Fatalf("MCP run filter returned run %q: %+v", s.RunID, s)
		}
		if s.ID == subMatch.ID {
			runFoundMatch = true
		}
	}
	if !runFoundMatch {
		t.Fatalf("MCP run filter missed match subscription: %+v", runSubs)
	}
	callerB := callerA
	callerB.ProjectScope = []string{projB.Slug}
	listedB, text := mcpCall(callerB, map[string]any{"limit": 500})
	if listedB == nil {
		t.Fatalf("MCP list_subscriptions scope B: %s", text)
	}
	var bSubs []subscriptions.Subscription
	rawBSubs, _ := json.Marshal(listedB["subscriptions"])
	if err := json.Unmarshal(rawBSubs, &bSubs); err != nil {
		t.Fatal(err)
	}
	for _, s := range bSubs {
		if s.ProjectID != projB.ID {
			t.Fatalf("MCP scope B saw project %s subscription: %+v", s.ProjectSlug, s)
		}
	}

	// ── GET /api/v1/subscriptions ──
	human, err := st.CreatePrincipal(ctx, model.Principal{
		Kind:        model.PrincipalHuman,
		Issuer:      "https://id.example/realms/test",
		Subject:     "human-subs",
		DisplayName: "Operator",
		TrustTier:   model.TrustOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.BindPrincipalRole(ctx, human.ID, "operator", nil); err != nil {
		t.Fatal(err)
	}
	signer := auth.NewTokenSigner([]byte("0123456789abcdef0123456789abcdef"))
	oidcWeb := auth.NewOIDCWeb("https://project.example", "projects", "", "", "", nil, signer)
	uiSrv := api.NewUIServer(st, oidcWeb, nil, nil, nil, "https://id.example/realms/test", "https://project.example")
	cookieReq := httptest.NewRequest(http.MethodGet, "/", nil)
	cookieRec := httptest.NewRecorder()
	if err := oidcWeb.IssueCookie(cookieRec, cookieReq, human.ID, "https://id.example/realms/test", "human-subs", "Operator"); err != nil {
		t.Fatal(err)
	}
	cookies := cookieRec.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("issue session cookie: %d cookies", len(cookies))
	}
	apiReq := httptest.NewRequest(http.MethodGet, "/api/v1/subscriptions?project="+projA.Slug+"&limit=500", nil)
	apiReq.AddCookie(cookies[0])
	apiRec := httptest.NewRecorder()
	uiSrv.Handler().ServeHTTP(apiRec, apiReq)
	if apiRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/subscriptions status %d: %s", apiRec.Code, apiRec.Body.String())
	}
	var apiResp struct {
		Subscriptions []subscriptions.Subscription `json:"subscriptions"`
		Count         int                          `json:"count"`
	}
	if err := json.Unmarshal(apiRec.Body.Bytes(), &apiResp); err != nil {
		t.Fatalf("decode subscriptions API: %v (%s)", err, apiRec.Body.String())
	}
	if len(apiResp.Subscriptions) == 0 || apiResp.Count != len(apiResp.Subscriptions) {
		t.Fatalf("API subscriptions: count=%d len=%d", apiResp.Count, len(apiResp.Subscriptions))
	}
	apiFound := false
	for _, s := range apiResp.Subscriptions {
		if s.ProjectSlug != projA.Slug {
			t.Fatalf("API project filter leaked %s", s.ProjectSlug)
		}
		if s.ID == subMatch.ID {
			apiFound = true
		}
	}
	if !apiFound {
		t.Fatal("API subscriptions did not include the match subscription")
	}
	apiTicketReq := httptest.NewRequest(http.MethodGet, "/api/v1/subscriptions?ticket="+ticketA.Key+"&status=fired", nil)
	apiTicketReq.AddCookie(cookies[0])
	apiTicketRec := httptest.NewRecorder()
	uiSrv.Handler().ServeHTTP(apiTicketRec, apiTicketReq)
	if apiTicketRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/subscriptions ticket status %d: %s", apiTicketRec.Code, apiTicketRec.Body.String())
	}
	var apiTicketResp struct {
		Subscriptions []subscriptions.Subscription `json:"subscriptions"`
	}
	if err := json.Unmarshal(apiTicketRec.Body.Bytes(), &apiTicketResp); err != nil {
		t.Fatal(err)
	}
	if len(apiTicketResp.Subscriptions) == 0 {
		t.Fatal("API ticket/status filter returned nothing")
	}
	for _, s := range apiTicketResp.Subscriptions {
		if s.TicketKey != ticketA.Key || s.Status != subscriptions.StatusFired {
			t.Fatalf("API ticket/status filter leak: %+v", s)
		}
	}
	unauthReq := httptest.NewRequest(http.MethodGet, "/api/v1/subscriptions", nil)
	unauthRec := httptest.NewRecorder()
	uiSrv.Handler().ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/v1/subscriptions = %d, want 401", unauthRec.Code)
	}

	// ── LISTEN wakes the matcher well before the poll interval ──
	actListen := &testAction{}
	mListen := subscriptions.NewMatcher(pool, actListen)
	mListen.PollInterval = time.Hour
	listenCtx, cancelListen := context.WithCancel(ctx)
	listenDone := make(chan struct{})
	go func() {
		defer close(listenDone)
		mListen.Run(listenCtx)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		var n int
		if err := pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid() AND query LIKE 'LISTEN%'
		`).Scan(&n); err != nil {
			cancelListen()
			<-listenDone
			t.Fatal(err)
		}
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			cancelListen()
			<-listenDone
			t.Fatal("matcher LISTEN connection did not appear")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Let the initial startup scan finish so the delivery below must come
	// from NOTIFY, not from a scan.
	time.Sleep(100 * time.Millisecond)
	subListen, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: projA.ID,
		OwnerKind: subscriptions.OwnerTrigger,
		Filter:    subscriptions.Filter{Types: []string{"test.listen"}},
		AfterSeq:  cursor(),
		CreatedBy: principal.ID,
		ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		cancelListen()
		<-listenDone
		t.Fatal(err)
	}
	emit(events.Event{
		Type: "test.listen", Source: events.SourceProjects, ProjectID: projA.ID,
		TrustTier: model.TrustInternal, Data: map[string]string{"wake": "notify"},
	})
	waitDeadline := time.Now().Add(2 * time.Second)
	for len(actListen.callsFor(subListen.ID)) == 0 && time.Now().Before(waitDeadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancelListen()
	<-listenDone
	if calls := actListen.callsFor(subListen.ID); len(calls) != 1 || calls[0].eventType != "test.listen" {
		t.Fatalf("LISTEN delivery calls = %+v, want 1 test.listen (poll interval was an hour)", calls)
	}
}

// TestMatcherDeadLettersAgainstPostgres: a delivery whose Action keeps
// failing holds the global cursor for MaxDeliveryAttempts scans, then is
// skipped alone; the event's other subscriptions still deliver.
func TestMatcherDeadLettersAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	principal, err := st.CreatePrincipal(ctx, model.Principal{
		Kind: model.PrincipalWorkload, Issuer: "https://id.example/realms/test", Subject: "workload:dead",
		Azp: "dead", DisplayName: "Dead letters", TrustTier: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, "dead", "DEAD", "Dead letters", "", &principal.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: proj.ID, Title: "t", Status: model.StatusReady, SourceTrust: model.TrustInternal})
	if err != nil {
		t.Fatal(err)
	}
	newSub := func(note string) subscriptions.Subscription {
		t.Helper()
		run, err := st.CreateRun(ctx, model.AgentRun{ProjectID: proj.ID, TicketID: &tk.ID, AssumedRole: "worker", Backend: "qwen:high", Prompt: "w", Status: model.RunWorking})
		if err != nil {
			t.Fatal(err)
		}
		sub, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
			ProjectID: proj.ID, Filter: subscriptions.Filter{Types: []string{"test.dead"}, Project: proj.Slug},
			OwnerKind: subscriptions.OwnerRun, RunID: run.ID, CreatedBy: principal.ID,
			ExpiresAt: time.Now().Add(time.Hour), Note: note,
		})
		if err != nil {
			t.Fatal(err)
		}
		return sub
	}
	bad, good := newSub("bad"), newSub("good")
	var mu sync.Mutex
	delivered := map[string]int{}
	matcher := subscriptions.NewMatcher(pool, subscriptions.ActionFunc(func(ctx context.Context, tx pgx.Tx, sub subscriptions.Subscription, ev events.Event) error {
		if ev.Type != "test.dead" {
			return nil
		}
		if sub.ID == bad.ID {
			// A failed statement aborts the transaction: the savepoint
			// must bring it back for the other delivery.
			_, err := tx.Exec(ctx, `SELECT 1/0`)
			return err
		}
		mu.Lock()
		delivered[sub.ID]++
		mu.Unlock()
		return nil
	}))
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := events.Emit(ctx, tx, events.Event{Type: "test.dead", Source: events.SourceProjects, ProjectID: proj.ID, TrustTier: model.TrustInternal})
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < subscriptions.MaxDeliveryAttempts; i++ {
		if _, err := matcher.ProcessPending(ctx); err == nil {
			t.Fatalf("scan %d passed a failing delivery", i)
		}
	}
	if _, err := matcher.ProcessPending(ctx); err != nil {
		t.Fatalf("scan after %d attempts: %v", subscriptions.MaxDeliveryAttempts, err)
	}
	var cur int64
	if err := pool.QueryRow(ctx, `SELECT last_seq FROM event_cursors WHERE consumer = $1`, subscriptions.MatcherConsumer).Scan(&cur); err != nil || cur < ev.Seq {
		t.Fatalf("cursor %d not past event %d: %v", cur, ev.Seq, err)
	}
	if delivered[good.ID] == 0 || delivered[bad.ID] != 0 || matcher.DeadLetters() != 1 {
		t.Fatalf("delivered=%v dead=%d", delivered, matcher.DeadLetters())
	}
	if g, _ := st.GetSubscription(ctx, good.ID); g.Status != subscriptions.StatusFired {
		t.Fatalf("good subscription: %+v", g)
	}
	if b, _ := st.GetSubscription(ctx, bad.ID); b.Status != subscriptions.StatusOpen {
		t.Fatalf("dead-lettered subscription changed: %+v", b)
	}
}

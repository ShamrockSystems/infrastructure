package subscriptions

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

var (
	_ Action = ActionFunc(nil)
	_ Action = LogAction{}
)

func testEvent() events.Event {
	return events.Event{
		Seq:         9,
		SpecVersion: events.SpecVersion,
		ID:          "ev-1",
		Source:      events.SourceGitHub,
		Type:        events.TypeGithubCheckSuiteCompleted,
		Subject:     "INFRA-37",
		ProjectID:   "proj-1",
		TicketID:    "ticket-1",
		TrustTier:   model.TrustInternal,
		Time:        time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC),
		Data:        json.RawMessage(`{"name":"ci","conclusion":"failure","number":42}`),
	}
}

func TestPrefilterAndWhereMatch(t *testing.T) {
	ev := testEvent()
	sub := Subscription{
		ProjectID: "proj-1",
		TicketID:  "ticket-1",
		AfterSeq:  8,
		Filter: Filter{
			Types:    []string{"github.check_suite.*"},
			Ticket:   "INFRA-37",
			Source:   events.SourceGitHub,
			MinTrust: model.TrustInternal,
		},
	}
	if !sub.MatchesPrefilter(ev) {
		t.Fatal("matching event did not pass the structured prefilter")
	}
	prog, err := CompileWhere(`event.data.conclusion in ['success', 'failure'] && event.data.number == 42`)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := prog.Eval(ev)
	if err != nil || !ok {
		t.Fatalf("where match = %v, %v; want true", ok, err)
	}

	// No-match variants on the structured prefilter.
	noMatch := []struct {
		name string
		sub  Subscription
	}{
		{"type", Subscription{ProjectID: "proj-1", Filter: Filter{Types: []string{"github.pull_request.*"}}}},
		{"project", Subscription{ProjectID: "proj-2", Filter: Filter{Types: []string{"github.*"}}}},
		{"ticket id", Subscription{ProjectID: "proj-1", TicketID: "ticket-2", Filter: Filter{Types: []string{"github.*"}}}},
		{"ticket key", Subscription{ProjectID: "proj-1", Filter: Filter{Ticket: "INFRA-99"}}},
		{"subject", Subscription{ProjectID: "proj-1", Filter: Filter{Subject: "other"}}},
		{"source", Subscription{ProjectID: "proj-1", Filter: Filter{Source: events.SourceProjects}}},
		{"min trust", Subscription{ProjectID: "proj-1", Filter: Filter{MinTrust: model.TrustOperator}}},
		{"after_seq", Subscription{ProjectID: "proj-1", AfterSeq: ev.Seq, Filter: Filter{Types: []string{"github.*"}}}},
	}
	for _, tc := range noMatch {
		if tc.sub.MatchesPrefilter(ev) {
			t.Errorf("%s: prefilter matched, want no match", tc.name)
		}
	}

	// Where false, where runtime error (missing field) and cost limit do not
	// match.
	falseProg, err := CompileWhere(`event.data.conclusion == 'success'`)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := falseProg.Eval(ev); err != nil || ok {
		t.Fatalf("where false = %v, %v; want false", ok, err)
	}
	missingProg, err := CompileWhere(`event.data.no_such_field == 'x'`)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := missingProg.Eval(ev); err == nil || ok {
		t.Fatalf("missing field = %v, %v; want runtime error", ok, err)
	}
}

func TestCompileWhereErrors(t *testing.T) {
	for _, expr := range []string{
		`event.type ==`,        // syntax
		`undeclared == 'x'`,    // unknown identifier
		`1 + 2`,                // not bool
		`size(1)`,              // checker type error
		`event.data.foo(1, 2)`, // no such function on dyn? syntax/checker error
	} {
		if _, err := CompileWhere(expr); err == nil {
			t.Errorf("CompileWhere(%q) succeeded, want error", expr)
		} else if !errors.Is(err, ErrInvalidWhere) {
			t.Errorf("CompileWhere(%q) error = %v, want ErrInvalidWhere", expr, err)
		}
	}
}

const costWhere = `event.data.items.all(x, event.data.items.exists(y, x == y * 2) || true)`

func costEvent(n int) events.Event {
	ev := testEvent()
	list := make([]int, n)
	for i := range list {
		list[i] = 1
	}
	raw, _ := json.Marshal(map[string]any{"items": list})
	ev.Data = json.RawMessage(raw)
	return ev
}

func TestWhereCostLimit(t *testing.T) {
	// Small explicit limit: a modest comprehension exceeds it.
	prog, err := CompileWhereWithLimit(costWhere, 20)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := prog.Eval(costEvent(8)); !errors.Is(err, ErrCostLimit) || ok {
		t.Fatalf("explicit limit = %v, %v; want ErrCostLimit", ok, err)
	}

	// The default limit stops a runaway expression too (and stops early, so
	// it is quick).
	defaultProg, err := CompileWhere(costWhere)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := defaultProg.Eval(costEvent(300)); !errors.Is(err, ErrCostLimit) || ok {
		t.Fatalf("default limit = %v, %v; want ErrCostLimit", ok, err)
	}

	// A normal expression stays well under it.
	normal, err := CompileWhere(`event.type.startsWith('github.') && event.data.name != ''`)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := normal.Eval(testEvent()); err != nil || !ok {
		t.Fatalf("normal expression = %v, %v; want true", ok, err)
	}
}

func TestFilterValidate(t *testing.T) {
	if err := (Filter{}).Validate(); err == nil {
		t.Fatal("empty filter accepted")
	}
	if err := (Filter{MinTrust: model.TrustInternal}).Validate(); err == nil {
		t.Fatal("trust-only filter accepted")
	}
	if err := (Filter{Types: []string{"github.*"}}).Validate(); err != nil {
		t.Fatalf("valid filter rejected: %v", err)
	}
	if err := (Filter{Types: []string{"["}}).Validate(); err == nil {
		t.Fatal("malformed glob accepted")
	}
	if err := (Filter{Types: []string{"*"}, MinTrust: "bogus"}).Validate(); err == nil {
		t.Fatal("bogus min_trust accepted")
	}
	for _, s := range []string{StatusOpen, StatusFired, StatusCancelled, StatusExpired} {
		if !ValidStatus(s) {
			t.Errorf("ValidStatus(%q) = false", s)
		}
	}
	if ValidStatus("bogus") {
		t.Fatal("ValidStatus(bogus) = true")
	}
}

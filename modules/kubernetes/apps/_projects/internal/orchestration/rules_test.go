package orchestration

import (
	"testing"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/subscriptions"
)

func ruleSpecByID(t *testing.T, rule string) RuleSpec {
	t.Helper()
	for _, spec := range RuleSpecs("infrastructure", []string{rule}) {
		if spec.Rule == rule {
			return spec
		}
	}
	t.Fatalf("rule spec %q not found", rule)
	return RuleSpec{}
}

func TestRuleReviewOnInReviewFilter(t *testing.T) {
	spec := ruleSpecByID(t, RuleReviewOnInReview)
	if spec.Note != RuleNotePrefix+RuleReviewOnInReview {
		t.Fatalf("note = %q", spec.Note)
	}
	if spec.Filter.Source != events.SourceProjects || len(spec.Filter.Types) != 1 || spec.Filter.Types[0] != events.TypeTicketTransitioned {
		t.Fatalf("filter = %+v", spec.Filter)
	}
	prog, err := subscriptions.CompileWhere(spec.Where)
	if err != nil {
		t.Fatalf("where does not compile: %v", err)
	}
	eval := func(ev events.Event) bool {
		ev.ProjectID = "p1"
		sub := subscriptions.Subscription{ProjectID: "p1", Filter: spec.Filter, WhereExpr: spec.Where}
		if !sub.MatchesPrefilter(ev) {
			return false
		}
		ok, err := prog.Eval(ev)
		if err != nil {
			t.Fatalf("where eval: %v", err)
		}
		return ok
	}
	for _, tc := range []struct {
		name string
		ev   events.Event
		want bool
	}{
		{
			name: "ready to in_review with PR",
			ev: events.Event{Type: events.TypeTicketTransitioned, Source: events.SourceProjects, TrustTier: model.TrustInternal,
				Data: events.TicketTransitionedData{From: model.StatusReady, To: model.StatusInReview, PRURL: "https://github.com/o/r/pull/1"}},
			want: true,
		},
		{
			name: "in_progress to in_review with PR",
			ev: events.Event{Type: events.TypeTicketTransitioned, Source: events.SourceProjects, TrustTier: model.TrustInternal,
				Data: events.TicketTransitionedData{From: model.StatusInProgress, To: model.StatusInReview, PRURL: "https://github.com/o/r/pull/1"}},
			want: true,
		},
		{
			name: "in_review to in_review is not entering",
			ev: events.Event{Type: events.TypeTicketTransitioned, Source: events.SourceProjects, TrustTier: model.TrustInternal,
				Data: events.TicketTransitionedData{From: model.StatusInReview, To: model.StatusInReview, PRURL: "https://github.com/o/r/pull/1"}},
			want: false,
		},
		{
			name: "entering in_review without PR",
			ev: events.Event{Type: events.TypeTicketTransitioned, Source: events.SourceProjects, TrustTier: model.TrustInternal,
				Data: events.TicketTransitionedData{From: model.StatusReady, To: model.StatusInReview}},
			want: false,
		},
		{
			name: "entering another status with PR",
			ev: events.Event{Type: events.TypeTicketTransitioned, Source: events.SourceProjects, TrustTier: model.TrustInternal,
				Data: events.TicketTransitionedData{From: model.StatusReady, To: model.StatusInProgress, PRURL: "https://github.com/o/r/pull/1"}},
			want: false,
		},
		{
			name: "another event source",
			ev: events.Event{Type: events.TypeTicketTransitioned, Source: events.SourceGitHub, TrustTier: model.TrustInternal,
				Data: events.TicketTransitionedData{From: model.StatusReady, To: model.StatusInReview, PRURL: "https://github.com/o/r/pull/1"}},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := eval(tc.ev); got != tc.want {
				t.Fatalf("matched = %v, want %v", got, tc.want)
			}
		})
	}

	ev := events.Event{
		ProjectID: "p1", Type: events.TypeTicketTransitioned, Source: events.SourceProjects,
		Data: events.TicketTransitionedData{From: model.StatusReady, To: model.StatusInReview, PRURL: "https://github.com/o/r/pull/1"},
	}
	sub := subscriptions.Subscription{ProjectID: "p2", Filter: spec.Filter, WhereExpr: spec.Where}
	if sub.MatchesPrefilter(ev) {
		t.Fatal("rule scoped to another project matched")
	}
}

func TestRuleSpecs(t *testing.T) {
	if got := RuleSpecs("infrastructure", nil); len(got) != 0 {
		t.Fatalf("no rules enabled returned %+v", got)
	}
	specs := RuleSpecs("infrastructure", []string{" ", RuleReviewOnInReview, RuleReviewOnInReview, "unknown_rule"})
	if len(specs) != 1 || specs[0].Rule != RuleReviewOnInReview {
		t.Fatalf("specs = %+v", specs)
	}
	if specs[0].Filter.Project != "infrastructure" {
		t.Fatalf("spec project = %q", specs[0].Filter.Project)
	}

	if id, ok := RuleFromNote(RuleNote(RuleReviewOnInReview)); !ok || id != RuleReviewOnInReview {
		t.Fatalf("ruleFromNote = %q, %v", id, ok)
	}
	if _, ok := RuleFromNote("orchestration:trigger:ticket_created"); ok {
		t.Fatal("trigger note parsed as a rule note")
	}
}

func TestRuleSpecMatchesReconciliation(t *testing.T) {
	spec := ruleSpecByID(t, RuleReviewOnInReview)
	matching := subscriptions.Subscription{Note: spec.Note, Filter: spec.Filter, WhereExpr: spec.Where}
	if !subscriptionMatchesSpec(matching, spec.Filter, spec.Where) {
		t.Fatal("identical rule subscription does not match")
	}
	changedWhere := matching
	changedWhere.WhereExpr = "event.data.to == 'in_review'"
	if subscriptionMatchesSpec(changedWhere, spec.Filter, spec.Where) {
		t.Fatal("rule subscription with a changed where matched")
	}
	changedTypes := matching
	changedTypes.Filter.Types = []string{events.TypeTicketUpdated}
	if subscriptionMatchesSpec(changedTypes, spec.Filter, spec.Where) {
		t.Fatal("rule subscription with different types matched")
	}
}

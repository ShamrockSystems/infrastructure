package orchestration

import (
	"testing"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/subscriptions"
)

func triggerSpecByNote(t *testing.T, note string) TriggerSpec {
	t.Helper()
	for _, spec := range TriggerSpecs("infrastructure") {
		if spec.Note == note {
			return spec
		}
	}
	t.Fatalf("trigger spec %q not found", note)
	return TriggerSpec{}
}

// TestTriggerSpecFilters covers the INFRA-131 wakes at the matcher level:
// only main pushes and review-approved/changes-requested ticket label changes
// get through, and review verdicts require internal or operator trust.
func TestTriggerSpecFilters(t *testing.T) {
	eval := func(t *testing.T, spec TriggerSpec, ev events.Event) bool {
		t.Helper()
		ev.ProjectID = "p1"
		sub := subscriptions.Subscription{ProjectID: "p1", Filter: spec.Filter, WhereExpr: spec.Where}
		if !sub.MatchesPrefilter(ev) {
			return false
		}
		prog, err := subscriptions.CompileWhere(spec.Where)
		if spec.Where != "" && err != nil {
			t.Fatalf("%s where does not compile: %v", spec.Note, err)
		}
		ok, err := prog.Eval(ev)
		if err != nil {
			t.Fatalf("%s where eval: %v", spec.Note, err)
		}
		return ok
	}

	push := triggerSpecByNote(t, TriggerDefaultBranchPush)
	for _, tc := range []struct {
		name string
		ref  string
		want bool
	}{
		{"main", "refs/heads/main", true},
		{"merge queue", "refs/heads/gh-readonly-queue/main/pr-12-abc123", false},
		{"tag", "refs/tags/v1.2.3", false},
		{"other branch", "refs/heads/agent/infra-12", false},
	} {
		t.Run("push/"+tc.name, func(t *testing.T) {
			ev := events.Event{
				Type: events.TypeGithubPush, Source: events.SourceGitHub, TrustTier: model.TrustInternal,
				Data: events.PushData{Ref: tc.ref, After: "abcdef"},
			}
			if got := eval(t, push, ev); got != tc.want {
				t.Fatalf("push %q matched = %v, want %v", tc.ref, got, tc.want)
			}
		})
	}

	label := triggerSpecByNote(t, TriggerReviewLabel)
	for _, tc := range []struct {
		name string
		data events.TicketUpdatedData
		want bool
	}{
		{"review-approved", events.TicketUpdatedData{Fields: []string{"labels"}, LabelsAdded: []string{"review-approved"}}, true},
		{"changes-requested", events.TicketUpdatedData{Fields: []string{"labels"}, LabelsAdded: []string{"changes-requested"}}, true},
		{"other label", events.TicketUpdatedData{Fields: []string{"labels"}, LabelsAdded: []string{"needs-info"}}, false},
		{"removed only", events.TicketUpdatedData{Fields: []string{"labels"}, LabelsRemoved: []string{"review-approved"}}, false},
		{"no labels field", events.TicketUpdatedData{Fields: []string{"priority"}}, false},
	} {
		t.Run("ticket.updated/"+tc.name, func(t *testing.T) {
			ev := events.Event{
				Type: events.TypeTicketUpdated, Source: events.SourceProjects, TrustTier: model.TrustInternal,
				Subject: "INFRA-1", Data: tc.data,
			}
			if got := eval(t, label, ev); got != tc.want {
				t.Fatalf("ticket.updated %s matched = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
	foreignUpdated := events.Event{
		Type: events.TypeTicketUpdated, Source: events.SourceProjects, TrustTier: model.TrustForeign,
		Subject: "INFRA-1", Data: events.TicketUpdatedData{Fields: []string{"labels"}, LabelsAdded: []string{"review-approved"}},
	}
	if eval(t, label, foreignUpdated) {
		t.Fatal("a foreign ticket.updated review-approved matched")
	}

	review := triggerSpecByNote(t, TriggerReviewVerdict)
	for _, tc := range []struct {
		name  string
		trust model.TrustTier
		want  bool
	}{
		{"internal", model.TrustInternal, true},
		{"operator", model.TrustOperator, true},
		{"foreign", model.TrustForeign, false},
	} {
		t.Run("review/"+tc.name, func(t *testing.T) {
			ev := events.Event{
				Type: events.TypeGithubPullRequestReviewSubmitted, Source: events.SourceGitHub,
				TrustTier: tc.trust, Subject: "ShamrockSystems/infrastructure#1",
				Data: events.PullRequestReviewData{State: "APPROVED"},
			}
			if got := eval(t, review, ev); got != tc.want {
				t.Fatalf("review by %s matched = %v, want %v", tc.trust, got, tc.want)
			}
		})
	}
}

func TestTriggerSpecMatchesReconciliation(t *testing.T) {
	spec := triggerSpecByNote(t, TriggerReviewVerdict)
	matching := subscriptions.Subscription{
		Note:      TriggerReviewVerdict,
		Filter:    spec.Filter,
		WhereExpr: spec.Where,
	}
	if !triggerSpecMatches(matching, spec) {
		t.Fatal("identical trigger does not match")
	}
	stale := matching
	stale.Filter.MinTrust = ""
	if triggerSpecMatches(stale, spec) {
		t.Fatal("subscription without the new MinTrust floor still matches")
	}
	changedWhere := matching
	changedWhere.WhereExpr = "event.data.state == 'APPROVED'"
	if triggerSpecMatches(changedWhere, spec) {
		t.Fatal("subscription with a changed where still matches")
	}
	changedTypes := matching
	changedTypes.Filter.Types = []string{"github.issue_comment.created"}
	if triggerSpecMatches(changedTypes, spec) {
		t.Fatal("subscription with different types still matches")
	}
	changedNote := matching
	changedNote.Note = TriggerPRClosed
	if triggerSpecMatches(changedNote, spec) {
		t.Fatal("subscription with another note matches")
	}
}

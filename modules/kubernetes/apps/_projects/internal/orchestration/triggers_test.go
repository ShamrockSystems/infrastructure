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

	// Raw check and push events are not trigger specs at all (INFRA-136).
	for _, spec := range TriggerSpecs("infrastructure") {
		for _, typ := range spec.Filter.Types {
			if typ == events.TypeGithubPush || typ == events.TypeGithubCheckRunCreated ||
				typ == events.TypeGithubCheckRunCompleted || typ == events.TypeGithubCheckSuiteRequested ||
				typ == events.TypeGithubCheckSuiteCompleted {
				t.Fatalf("raw event %q is still a trigger spec (%s)", typ, spec.Note)
			}
		}
	}

	ciChanged := triggerSpecByNote(t, TriggerCIChanged)
	for _, tc := range []struct {
		name     string
		from     string
		to       string
		redEnded bool
		want     bool
	}{
		{"into failing", "running", "failing", false, true},
		{"into effects_failing", "running", "effects_failing", false, true},
		{"into stuck", "running", "stuck", false, true},
		{"failing set grows", "failing", "failing", false, true},
		{"green ending a red episode", "running", "green", true, true},
		{"green straight from failing", "failing", "green", true, true},
		// Every healthy push goes green -> running -> green: no wake.
		{"healthy push settling is ignored", "running", "green", false, false},
		{"green after unknown is ignored", "unknown", "green", false, false},
		{"green after green is ignored", "green", "green", false, false},
		{"into running is ignored", "green", "running", false, false},
		{"into unknown is ignored", "running", "unknown", false, false},
	} {
		t.Run("ci.main.changed/"+tc.name, func(t *testing.T) {
			ev := events.Event{
				Type: events.TypeCIMainChanged, Source: events.SourceProjects, TrustTier: model.TrustInternal,
				Data: events.CIMainChangedData{From: tc.from, To: tc.to, State: tc.to, Branch: "main", RedEnded: tc.redEnded},
			}
			if got := eval(t, ciChanged, ev); got != tc.want {
				t.Fatalf("ci.main.changed %s -> %s (red_ended %v) matched = %v, want %v", tc.from, tc.to, tc.redEnded, got, tc.want)
			}
			if got := ciTransitionActionable(ev.Data.(events.CIMainChangedData)); got != tc.want {
				t.Fatalf("ciTransitionActionable %s -> %s (red_ended %v) = %v, want %v", tc.from, tc.to, tc.redEnded, got, tc.want)
			}
		})
	}
	rawCheck := events.Event{
		Type: events.TypeGithubCheckRunCompleted, Source: events.SourceGitHub, TrustTier: model.TrustInternal,
		Data: events.CheckData{Name: "nixbot/nix-build", Conclusion: "failure"},
	}
	if eval(t, ciChanged, rawCheck) {
		t.Fatal("raw github.check_run.completed matched the CI trigger")
	}
	rawPush := events.Event{
		Type: events.TypeGithubPush, Source: events.SourceGitHub, TrustTier: model.TrustInternal,
		Data: events.PushData{Ref: "refs/heads/main", After: "abcdef"},
	}
	if eval(t, ciChanged, rawPush) {
		t.Fatal("raw github.push matched the CI trigger")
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

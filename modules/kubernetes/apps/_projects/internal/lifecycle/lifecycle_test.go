package lifecycle

import (
	"testing"

	"shamrock.systems/projects/internal/model"
)

func TestEffectFor(t *testing.T) {
	cases := map[model.RunOutcome]ticketEffect{
		model.OutcomePROpened:   {to: model.StatusInReview},
		model.OutcomeDone:       {to: model.StatusInReview},
		model.OutcomeNoChange:   {to: model.StatusInReview},
		model.OutcomeNeedsInfo:  {to: model.StatusBlocked, label: "needs-info"},
		model.OutcomeBlocked:    {to: model.StatusBlocked, label: "agent-blocked"},
		model.OutcomeFailed:     {to: model.StatusBlocked, label: "agent-failed"},
		model.OutcomeUnreported: {to: model.StatusBlocked, label: "needs-triage"},
	}
	for o, want := range cases {
		if got := effectFor(o); got != want {
			t.Fatalf("effectFor(%s) = %+v, want %+v", o, got, want)
		}
	}
}

func TestMovableFrom(t *testing.T) {
	for _, s := range []model.TicketStatus{model.StatusInReview, model.StatusDone, model.StatusWontFix} {
		if movableFrom(s) {
			t.Fatalf("an outcome must not move a ticket out of %s", s)
		}
	}
	if !movableFrom(model.StatusInProgress) || !movableFrom(model.StatusReady) {
		t.Fatalf("in_progress and ready must be movable")
	}
}

func TestValidPRURL(t *testing.T) {
	if !ValidPRURL("https://github.com/ShamrockSystems/infrastructure/pull/112") {
		t.Fatal("rejected a PR URL")
	}
	for _, u := range []string{"", "https://github.com/ShamrockSystems/infrastructure", "http://example.com/pull/1"} {
		if ValidPRURL(u) {
			t.Fatalf("accepted %q", u)
		}
	}
}

func TestRunSessionRef(t *testing.T) {
	id := "b9db94b8aa947580e60a5a85"
	if got := model.RunIDFromSessionRef(model.RunSessionRef(id)); got != id {
		t.Fatalf("round trip: %q", got)
	}
	if model.RunIDFromSessionRef("run:b9db94b8") != "" || model.RunIDFromSessionRef("hc:t14") != "" {
		t.Fatal("short or foreign refs must not map to a run")
	}
}

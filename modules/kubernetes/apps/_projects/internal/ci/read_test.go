package ci

import (
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

func mustFP(t *testing.T, raw string) model.CIFingerprint {
	t.Helper()
	fp, err := model.ParseCIFingerprint(raw)
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

func TestBuildTicketCI(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	f1 := "ci:ShamrockSystems/infrastructure:main:build:nixbot/nix-build github:ShamrockSystems/infrastructure#checks.x86_64-linux.foo"
	f2 := "ci:ShamrockSystems/infrastructure:main:eval:nixbot/nix-eval"
	f3 := "ci:ShamrockSystems/infrastructure:main:effect:nixbot/effect github:ShamrockSystems/infrastructure#default.deploy-greennet"
	seen := now.Add(-20 * time.Minute)
	confirmed := now.Add(-10 * time.Minute)
	cleared := now.Add(-5 * time.Minute)
	redSince := now.Add(-25 * time.Minute)
	updated := now.Add(-time.Minute)
	snap := Snapshot{
		Status: Status{
			Repo: "ShamrockSystems/infrastructure", Branch: "main", HeadSHA: strings.Repeat("a", 40),
			State: StateFailing, Why: "eval/build failing on aaaaaaa (2 item(s))",
			RedSince: &redSince, LastGreenSHA: "oldgreen", UpdatedAt: updated,
			Fingerprints: []string{f1, f2},
		},
		Failures: []Failure{
			{Fingerprint: f1, Kind: "build", Name: "nixbot/nix-build github:ShamrockSystems/infrastructure#checks.x86_64-linux.foo",
				Conclusion: "failure", HeadSHA: strings.Repeat("a", 40), FirstSeenAt: seen, ConfirmedAt: &confirmed},
			{Fingerprint: f2, Kind: "eval", Name: "nixbot/nix-eval", Conclusion: "failure",
				HeadSHA: strings.Repeat("a", 40), FirstSeenAt: seen, ConfirmedAt: &confirmed},
		},
	}
	coverage := map[string]model.FingerprintCoverage{
		f1: {Fingerprint: f1, TicketID: "t1", TicketKey: "INFRA-10", Status: model.StatusTriage},
	}
	history := map[string]FailureState{
		f3: {
			Failure: Failure{Fingerprint: f3, Kind: "effect", Name: "nixbot/effect github:ShamrockSystems/infrastructure#default.deploy-greennet",
				Conclusion: "failure", HeadSHA: "old", FirstSeenAt: seen.Add(-time.Hour)},
			ClearedAt: &cleared,
		},
	}
	got := BuildTicketCI("main", snap, true,
		[]model.CIFingerprint{mustFP(t, f1), mustFP(t, f2), mustFP(t, f3)}, coverage, history, now)
	if got.State != StateFailing || got.HeadSHA != strings.Repeat("a", 40) || got.Why == "" ||
		got.RedSince == nil || got.LastGreenSHA != "oldgreen" || got.UpdatedAt == nil {
		t.Fatalf("ticket CI summary = %+v", got)
	}
	if len(got.Fingerprints) != 3 {
		t.Fatalf("fingerprints = %+v", got.Fingerprints)
	}
	by := map[string]TicketFingerprintStatus{}
	for _, fp := range got.Fingerprints {
		by[fp.Fingerprint] = fp
	}
	if st := by[f1]; st.Status != "covered" || st.CoveredBy != "INFRA-10" || st.AgeMin != 20 ||
		st.HeadSHA != strings.Repeat("a", 40) || st.FailureHeadSHA != strings.Repeat("a", 40) {
		t.Fatalf("covered fingerprint = %+v", st)
	}
	if st := by[f2]; st.Status != "failing" || st.CoveredBy != "" || st.AgeMin != 20 {
		t.Fatalf("uncovered active fingerprint = %+v", st)
	}
	if st := by[f3]; st.Status != "cleared" || st.ClearedAt == nil || st.AgeMin != 5 {
		t.Fatalf("cleared fingerprint = %+v", st)
	}
	if got.UncoveredCount != 1 {
		t.Fatalf("uncovered count = %d, want 1", got.UncoveredCount)
	}

	// No ci_status row yet: unknown with the no-backfill reason, no failures.
	empty := BuildTicketCI("main", Snapshot{}, false, []model.CIFingerprint{mustFP(t, f1)}, nil, nil, now)
	if empty.State != StateUnknown || !strings.Contains(empty.UnknownReason, "no push to main") {
		t.Fatalf("unknown ticket CI = %+v", empty)
	}
	if len(empty.Fingerprints) != 1 || empty.Fingerprints[0].Status != "cleared" {
		t.Fatalf("unknown fingerprint = %+v", empty.Fingerprints)
	}
}

func TestTransitionNotes(t *testing.T) {
	fEval := "ci:ShamrockSystems/infrastructure:main:eval:nixbot/nix-eval"
	fBuild := "ci:ShamrockSystems/infrastructure:main:build:nixbot/nix-build github:ShamrockSystems/infrastructure#checks.x86_64-linux.foo"
	fEffect := "ci:ShamrockSystems/infrastructure:main:effect:nixbot/effect github:ShamrockSystems/infrastructure#default.deploy-greennet"
	fStuck := "ci:ShamrockSystems/infrastructure:main:stuck:build"
	tickets := []TicketFingerprints{
		{ID: "t1", Key: "INFRA-1", Fingerprints: []string{fBuild}},
		{ID: "t2", Key: "INFRA-2", Fingerprints: []string{fEval}},
		{ID: "t3", Key: "INFRA-3", Fingerprints: []string{fEffect}},
		{ID: "t4", Key: "INFRA-4", Fingerprints: []string{fStuck}},
		{ID: "t5", Key: "INFRA-5", Fingerprints: []string{"ci:ShamrockSystems/infrastructure:main:suite:Shamrock CI"}},
	}
	head := "abcdef1234567890abcdef1234567890abcdef12"

	// New failure joining the set: only the ticket covering the added fp gets one.
	notes := TransitionNotes(events.CIMainChangedData{
		Branch: "main", From: StateRunning, To: StateFailing, State: StateFailing, HeadSHA: head,
		Fingerprints: []string{fBuild, fEval}, Added: []string{fBuild},
	}, tickets)
	if len(notes) != 1 || notes[0].TicketKey != "INFRA-1" {
		t.Fatalf("new failure notes = %+v", notes)
	}
	if !strings.Contains(notes[0].Content, "main failing at abcdef1: new failure joining the set") ||
		!strings.Contains(notes[0].Content, "nixbot/nix-build") {
		t.Fatalf("new failure note = %q", notes[0].Content)
	}

	// Green after red with the covered fingerprint cleared: exact please-close line.
	notes = TransitionNotes(events.CIMainChangedData{
		Branch: "main", From: StateFailing, To: StateGreen, State: StateGreen, HeadSHA: head,
		Fingerprints: []string{}, Removed: []string{fBuild},
	}, tickets)
	if len(notes) != len(tickets) {
		t.Fatalf("green notes = %+v, want one for every open ci-main ticket (main is green)", notes)
	}
	for _, n := range notes {
		if got, want := n.Content, "main green at abcdef1; please close"; got != want {
			t.Fatalf("green note for %s = %q, want %q", n.TicketKey, got, want)
		}
	}

	// Stuck note on the ticket covering the stuck fingerprint.
	notes = TransitionNotes(events.CIMainChangedData{
		Branch: "main", From: StateRunning, To: StateStuck, State: StateStuck, HeadSHA: head,
		Why:          "eval/build on abcdef1 not finished 30m after the push",
		Fingerprints: []string{fStuck}, Added: []string{fStuck},
	}, tickets)
	if len(notes) != 1 || notes[0].TicketKey != "INFRA-4" {
		t.Fatalf("stuck notes = %+v", notes)
	}
	if !strings.Contains(notes[0].Content, "main stuck at abcdef1") || !strings.Contains(notes[0].Content, "not finished 30m") {
		t.Fatalf("stuck note = %q", notes[0].Content)
	}

	// effects_failing notes a possible grants failure on the covering ticket.
	notes = TransitionNotes(events.CIMainChangedData{
		Branch: "main", From: StateRunning, To: StateEffectsFailing, State: StateEffectsFailing, HeadSHA: head,
		Fingerprints: []string{fEffect}, Added: []string{fEffect},
	}, tickets)
	if len(notes) != 1 || notes[0].TicketKey != "INFRA-3" {
		t.Fatalf("effects notes = %+v", notes)
	}
	if !strings.Contains(notes[0].Content, "main effects failing at abcdef1") ||
		!strings.Contains(notes[0].Content, "possible grants approval failure") {
		t.Fatalf("effects note = %q", notes[0].Content)
	}

	// Unrelated transitions and tickets produce no note.
	if notes := TransitionNotes(events.CIMainChangedData{
		Branch: "main", From: StateGreen, To: StateRunning, State: StateRunning, HeadSHA: head,
	}, tickets); len(notes) != 0 {
		t.Fatalf("running transition notes = %+v", notes)
	}
	if notes := TransitionNotes(events.CIMainChangedData{
		Branch: "main", From: StateRunning, To: StateFailing, State: StateFailing, HeadSHA: head,
		Fingerprints: []string{fEval}, Added: []string{fEval},
	}, []TicketFingerprints{{ID: "t1", Key: "INFRA-1", Fingerprints: []string{fBuild}}}); len(notes) != 0 {
		t.Fatalf("uncovered new failure got a note: %+v", notes)
	}
}

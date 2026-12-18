package orchestration

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/ci"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

// fakeBriefCIStore is fakeBriefStore plus the optional CI reads used by the
// brief (INFRA-136).
type fakeBriefCIStore struct {
	*fakeBriefStore
	snapshot store.CISnapshot
	has      bool
	coverage map[string]model.FingerprintCoverage
}

func (f *fakeBriefCIStore) LoadCISnapshot(context.Context, string, string) (store.CISnapshot, bool, error) {
	return f.snapshot, f.has, nil
}

func (f *fakeBriefCIStore) FingerprintCoverage(context.Context, string, time.Time) (map[string]model.FingerprintCoverage, error) {
	return f.coverage, nil
}

func newBriefCITestStore() *fakeBriefCIStore {
	return &fakeBriefCIStore{fakeBriefStore: newFakeBriefStore(), coverage: map[string]model.FingerprintCoverage{}}
}

func TestBuildBriefWithoutCISource(t *testing.T) {
	st := newFakeBriefStore()
	b, err := BuildBrief(context.Background(), st, st.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	if b.CI != nil {
		t.Fatalf("brief from a source without CI has ci = %+v", b.CI)
	}
	raw, _ := json.Marshal(b)
	if strings.Contains(string(raw), `"ci"`) {
		t.Fatalf("brief JSON includes ci without a CI source: %s", raw)
	}
}

func TestBuildBriefCIUnknownWithoutRow(t *testing.T) {
	st := newBriefCITestStore()
	b, err := BuildBrief(context.Background(), st, st.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	if b.CI == nil {
		t.Fatal("brief lacks CI section with a CI source")
	}
	if b.CI.State != ci.StateUnknown || b.CI.Branch != "main" {
		t.Fatalf("unknown CI = %+v", b.CI)
	}
	if !strings.Contains(b.CI.UnknownReason, "no push to main") || len(b.CI.Items) != 0 {
		t.Fatalf("unknown CI reason/items = %+v", b.CI)
	}
}

func TestBuildBriefCIFailingItemsAndCoverage(t *testing.T) {
	st := newBriefCITestStore()
	headAt := briefNow.Add(-30 * time.Minute)
	redSince := briefNow.Add(-25 * time.Minute)
	updated := briefNow.Add(-5 * time.Minute)
	confirmed := briefNow.Add(-20 * time.Minute)
	f1 := "ci:ShamrockSystems/infrastructure:main:build:nixbot/nix-build github:ShamrockSystems/infrastructure#checks.x86_64-linux.foo"
	f2 := "ci:ShamrockSystems/infrastructure:main:eval:nixbot/nix-eval"
	f3 := "ci:ShamrockSystems/infrastructure:main:build:nixbot/nix-build github:ShamrockSystems/infrastructure#checks.x86_64-linux.bar"
	st.has = true
	st.coverage = map[string]model.FingerprintCoverage{
		f1: {Fingerprint: f1, TicketID: "t-50", TicketKey: "INFRA-50", Status: model.StatusReady},
	}
	st.snapshot = store.CISnapshot{
		Status: store.CIStatus{
			Repo: "ShamrockSystems/infrastructure", Branch: "main", HeadSHA: strings.Repeat("a", 40),
			HeadAt: &headAt, State: ci.StateFailing, Why: "eval/build failing on aaaaaaa (2 item(s))",
			RedSince: &redSince, LastGreenSHA: "oldgreen", LastFinishedSHA: "oldfinish",
			CulpritPR: 240, CulpritTicket: "INFRA-240", Fingerprints: []string{f1, f2},
			UpdatedAt: &updated,
		},
		Failures: []store.CIFailure{
			{Fingerprint: f1, Kind: "build", Name: "nixbot/nix-build github:ShamrockSystems/infrastructure#checks.x86_64-linux.foo",
				Conclusion: "failure", DetailsURL: "https://nixbot.shamrock.systems/builds/1", HeadSHA: strings.Repeat("a", 40),
				FirstBadSHA: strings.Repeat("b", 40), FirstSeenAt: redSince, ConfirmedAt: &confirmed},
			{Fingerprint: f2, Kind: "eval", Name: "nixbot/nix-eval", Conclusion: "failure",
				HeadSHA: strings.Repeat("a", 40), FirstBadSHA: strings.Repeat("b", 40), FirstSeenAt: redSince, ConfirmedAt: &confirmed},
			// A provisional failure is not actionable yet and only shows as why.
			{Fingerprint: f3, Kind: "build", Name: "nixbot/nix-build github:ShamrockSystems/infrastructure#checks.x86_64-linux.bar",
				Conclusion: "failure", HeadSHA: strings.Repeat("a", 40), FirstSeenAt: briefNow.Add(-time.Minute)},
		},
	}
	b, err := BuildBrief(context.Background(), st, st.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	if b.CI == nil {
		t.Fatal("brief lacks CI section")
	}
	got := b.CI
	if got.Branch != "main" || got.HeadSHA != strings.Repeat("a", 40) || got.HeadAgeMin != 30 ||
		got.State != ci.StateFailing || got.Why == "" || got.RedSince == nil ||
		got.LastGreenSHA != "oldgreen" || got.LastFinishedSHA != "oldfinish" || got.UpdatedAt == nil {
		t.Fatalf("CI summary = %+v", got)
	}
	if len(got.Items) != 2 {
		t.Fatalf("items = %+v, want only the 2 confirmed failures", got.Items)
	}
	var item1, item2 *CIFailureItem
	for i := range got.Items {
		switch got.Items[i].Fingerprint {
		case f1:
			item1 = &got.Items[i]
		case f2:
			item2 = &got.Items[i]
		case f3:
			t.Fatal("provisional failure appeared as an item")
		}
	}
	if item1 == nil || item2 == nil {
		t.Fatalf("missing items: %+v", got.Items)
	}
	if !item1.Confirmed || item1.Kind != "build" || item1.Conclusion != "failure" || item1.DetailsURL == "" ||
		item1.HeadSHA == "" || item1.FirstBadSHA == "" || item1.FirstSeenAt == nil ||
		item1.CulpritPR != 240 || item1.CulpritTicket != "INFRA-240" {
		t.Fatalf("covered item = %+v", item1)
	}
	if item1.CoveredBy != "INFRA-50" {
		t.Fatalf("covered_by = %q, want INFRA-50", item1.CoveredBy)
	}
	if item2.CoveredBy != "" || !item2.Confirmed {
		t.Fatalf("uncovered item = %+v", item2)
	}
}

func TestBuildBriefCIRunningProvisionalOnlyWhy(t *testing.T) {
	st := newBriefCITestStore()
	headAt := briefNow.Add(-2 * time.Minute)
	updated := briefNow.Add(-time.Minute)
	st.has = true
	st.snapshot = store.CISnapshot{
		Status: store.CIStatus{
			Branch: "main", HeadSHA: "abcdef0123456789", HeadAt: &headAt, State: ci.StateRunning,
			Why: "failure seen on abcdef0, confirming", UpdatedAt: &updated,
		},
		Failures: []store.CIFailure{{
			Fingerprint: "ci:ShamrockSystems/infrastructure:main:eval:nixbot/nix-eval",
			Kind:        "eval", Name: "nixbot/nix-eval", FirstSeenAt: briefNow.Add(-time.Minute),
		}},
	}
	b, err := BuildBrief(context.Background(), st, st.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	if b.CI == nil || b.CI.State != ci.StateRunning || len(b.CI.Items) != 0 {
		t.Fatalf("running CI = %+v", b.CI)
	}
	if !strings.Contains(b.CI.Why, "confirming") {
		t.Fatalf("why does not carry the provisional failure: %q", b.CI.Why)
	}
}

func TestBuildBriefCIStuckItem(t *testing.T) {
	st := newBriefCITestStore()
	stuckSince := briefNow.Add(-10 * time.Minute)
	updated := briefNow.Add(-time.Minute)
	stuckFP := ci.Fingerprint("ShamrockSystems/infrastructure", "main", "stuck", ci.StuckBuild)
	st.has = true
	st.coverage = map[string]model.FingerprintCoverage{
		stuckFP: {Fingerprint: stuckFP, TicketID: "t-2", TicketKey: "INFRA-2", Status: model.StatusTriage},
	}
	st.snapshot = store.CISnapshot{Status: store.CIStatus{
		Repo: "ShamrockSystems/infrastructure", Branch: "main", HeadSHA: "abcdef0123456789",
		State: ci.StateStuck, Why: "eval/build on abcdef0 not finished 30m after the push",
		StuckPhase: ci.StuckBuild, StuckSince: &stuckSince, Fingerprints: []string{stuckFP},
		UpdatedAt: &updated,
	}}
	b, err := BuildBrief(context.Background(), st, st.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	if b.CI == nil || b.CI.State != ci.StateStuck || b.CI.StuckSince == nil || len(b.CI.Items) != 1 {
		t.Fatalf("stuck CI = %+v", b.CI)
	}
	item := b.CI.Items[0]
	if item.Kind != "stuck" || item.Name != ci.StuckBuild || item.Fingerprint != stuckFP || !item.Confirmed ||
		item.CoveredBy != "INFRA-2" || item.FirstSeenAt == nil || item.HeadSHA != "abcdef0123456789" {
		t.Fatalf("stuck item = %+v", item)
	}
}

func TestBuildBriefCIFreshness(t *testing.T) {
	// Recent event: age is shown, no stale warning.
	st := newBriefCITestStore()
	recent := briefNow.Add(-2 * time.Hour)
	st.has = true
	st.snapshot = store.CISnapshot{
		LastEventAt: &recent,
		Status: store.CIStatus{
			Branch: "main", State: ci.StateGreen, Why: "eval, build and effects green",
			UpdatedAt: &recent,
		},
	}
	b, err := BuildBrief(context.Background(), st, st.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	if b.CI == nil || b.CI.LastEventAt == nil || !b.CI.LastEventAt.Equal(recent) ||
		b.CI.LastEventAgeMin != 120 || b.CI.Stale || b.CI.StaleWarning != "" {
		t.Fatalf("recent CI freshness = %+v", b.CI)
	}

	// No ci_status row yet, but an old event in the log: state stays unknown
	// (no backfill) while freshness still warns that the feed is stale.
	old := briefNow.Add(-25 * time.Hour)
	st2 := newBriefCITestStore()
	st2.snapshot = store.CISnapshot{LastEventAt: &old}
	b, err = BuildBrief(context.Background(), st2, st2.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	if b.CI == nil || b.CI.State != ci.StateUnknown || !strings.Contains(b.CI.UnknownReason, "no push to main") ||
		b.CI.LastEventAgeMin != 1500 || !b.CI.Stale ||
		!strings.Contains(strings.ToLower(b.CI.StaleWarning), "no ci event") ||
		!strings.Contains(b.CI.StaleWarning, "stale") {
		t.Fatalf("stale unknown CI freshness = %+v", b.CI)
	}

	// The stale threshold is configurable through BuildBriefWithCIStaleAfter.
	st3 := newBriefCITestStore()
	st3.has = true
	st3.snapshot = store.CISnapshot{
		LastEventAt: &recent,
		Status: store.CIStatus{
			Branch: "main", State: ci.StateGreen,
			UnknownReason: model.WebhookMissingEventsReason([]string{"check_suite"}),
			UpdatedAt:     &recent,
		},
	}
	b, err = BuildBriefWithCIStaleAfter(context.Background(), st3, st3.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if b.CI == nil || !b.CI.Stale || !strings.Contains(b.CI.UnknownReason, "check_suite") {
		t.Fatalf("custom stale threshold / hook health CI = %+v", b.CI)
	}

	// No event in the log at all: no baseline, no warning.
	st4 := newBriefCITestStore()
	b, err = BuildBrief(context.Background(), st4, st4.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	if b.CI == nil || b.CI.LastEventAt != nil || b.CI.LastEventAgeMin != 0 || b.CI.Stale {
		t.Fatalf("no-event CI freshness = %+v", b.CI)
	}
}

package catalog

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func ptr[T any](v T) *T { return &v }

func ids(c *Catalog) []string { return c.ids() }

func TestApplyNothingIsTheBase(t *testing.T) {
	c := mustParse(t)
	for name, o := range map[string]Overrides{
		"zero":        {},
		"empty map":   {Models: map[string]ModelOverride{}},
		"unset model": {Models: map[string]ModelOverride{"opus": {}}},
		"metadata":    {Policy: PolicyOverride{UpdatedBy: "x", UpdatedAt: ptr(now)}},
	} {
		got, warnings := c.Apply(o)
		if len(warnings) > 0 {
			t.Fatalf("%s: warnings %v", name, warnings)
		}
		if !reflect.DeepEqual(got, c) {
			t.Fatalf("%s: applied catalog differs from the base:\n%+v\n%+v", name, got, c)
		}
		if got == c {
			t.Fatalf("%s: Apply returned the receiver, not a copy", name)
		}
	}
	if !(Overrides{Models: map[string]ModelOverride{"opus": {}}}).IsZero() {
		t.Fatal("an override with nothing set is not zero")
	}
	var nilCat *Catalog
	if got, w := nilCat.Apply(Overrides{Policy: PolicyOverride{Reserve5hPct: ptr(50.0)}}); got != nil || w != nil {
		t.Fatalf("nil catalog: %v %v", got, w)
	}
}

func TestApplyPolicyKnobsBeatDefaults(t *testing.T) {
	c := mustParse(t)
	got, warnings := c.Apply(Overrides{Policy: PolicyOverride{
		Reserve5hPct:    ptr(95.0),
		PaceSlackPct:    ptr(25.0),
		ReviewerMinTier: ptr(4),
		TrivialMaxTier:  ptr(1),
		Orchestrator:    ptr("flash-next"),
	}})
	if len(warnings) > 0 {
		t.Fatal(warnings)
	}
	want := Policy{Orchestrator: "flash-next", ReviewerMinTier: 4, TrivialMaxTier: 1, Reserve5hPct: 95, PaceSlackPct: 25}
	if got.Policy != want {
		t.Fatalf("policy %+v, want %+v", got.Policy, want)
	}
	if c.Policy.Reserve5hPct != 80 || c.Policy.Orchestrator != "deepseek" {
		t.Fatalf("Apply changed the base: %+v", c.Policy)
	}
	// And selection follows them.
	st := healthy()
	if ch, err := got.Resolve(Request{Role: "orchestrator"}, st); err != nil || ch.ModelID != "flash-next" {
		t.Fatalf("orchestrator override: %+v %v", ch, err)
	}
	if ch, err := got.Resolve(Request{Role: "worker", Trivial: true}, st); err != nil || ch.ModelID != "flash-next" {
		t.Fatalf("trivial_max_tier override: %+v %v", ch, err)
	}
	st.Active["pi:claude-bridge/claude-opus-5-5:high"] = 2
	if _, err := got.Resolve(Request{Role: "reviewer"}, st); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("reviewer_min_tier 4 with opus full must not fall to hydrogen: %v", err)
	}
	if ch, err := c.Resolve(Request{Role: "reviewer"}, st); err != nil || ch.ModelID != "hydrogen" {
		t.Fatalf("base reviewer: %+v %v", ch, err)
	}
}

func TestApplyBudgetKnobsFlipBudget(t *testing.T) {
	c := mustParse(t)
	u := &ProviderUsage{Provider: "claude", FetchedAt: now, Windows: []Window{{Name: "5h", UsedPct: 85, ResetsAt: at(time.Hour)}}}
	if ok, _, _ := c.Budget(u, now); ok {
		t.Fatal("85% used must be past the default 80% reserve")
	}
	raised, _ := c.Apply(Overrides{Policy: PolicyOverride{Reserve5hPct: ptr(90.0)}})
	if ok, _, why := raised.Budget(u, now); !ok {
		t.Fatalf("reserve 90%%: %s", why)
	}
	lowered, _ := c.Apply(Overrides{Policy: PolicyOverride{Reserve5hPct: ptr(50.0)}})
	u.Windows[0].UsedPct = 60
	if ok, _, _ := lowered.Budget(u, now); ok {
		t.Fatal("reserve 50% with 60% used")
	}

	// Weekly: 5 of 7 days left is 28.6% elapsed; 35% used is within the
	// default 10% slack, and ahead of pace with none.
	w := &ProviderUsage{Provider: "antigravity", FetchedAt: now, Windows: []Window{{Name: "weekly", UsedPct: 35, ResetsAt: at(5 * 24 * time.Hour)}}}
	if ok, _, why := c.Budget(w, now); !ok {
		t.Fatalf("default slack: %s", why)
	}
	strict, warnings := c.Apply(Overrides{Policy: PolicyOverride{PaceSlackPct: ptr(0.0)}})
	if len(warnings) > 0 || strict.Policy.PaceSlackPct != 0 {
		t.Fatalf("pace_slack_pct 0 not applied: %+v %v", strict.Policy, warnings)
	}
	if ok, _, why := strict.Budget(w, now); ok || !strings.Contains(why, "ahead of pace") {
		t.Fatalf("pace_slack_pct 0 must be honoured, not read as unset: %v %q", ok, why)
	}
}

func TestApplyModelOverrides(t *testing.T) {
	c := mustParse(t)
	if got := ids(c); !slices.Equal(got, []string{"opus", "hydrogen", "deepseek-cc-max", "deepseek", "deepseek-cc", "flash-next"}) {
		t.Fatalf("base order %v", got)
	}

	// Opus down to tier 3: still first among the tier-3s (catalog order:
	// opus is listed before hydrogen), but nothing is tier 4 any more.
	demoted, _ := c.Apply(Overrides{Models: map[string]ModelOverride{"opus": {Tier: ptr(3)}}})
	if m, _ := demoted.ByID("opus"); m.Tier != 3 {
		t.Fatalf("tier override: %+v", m)
	}
	if _, err := demoted.Resolve(Request{Role: "worker", TierMin: 4}, healthy()); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("tier_min 4 with opus demoted: %v", err)
	}
	// Opus down to tier 2: hydrogen is the strongest; at tier 2 the catalog
	// order is deepseek, deepseek-cc, opus.
	demoted, _ = c.Apply(Overrides{Models: map[string]ModelOverride{"opus": {Tier: ptr(2)}}})
	if got := ids(demoted); !slices.Equal(got, []string{"hydrogen", "deepseek-cc-max", "deepseek", "deepseek-cc", "opus", "flash-next"}) {
		t.Fatalf("re-sorted order %v", got)
	}
	if ch, err := demoted.Resolve(Request{Role: "worker"}, healthy()); err != nil || ch.ModelID != "hydrogen" {
		t.Fatalf("pick after demotion: %+v %v", ch, err)
	}
	if m, ok := demoted.ByBackend("pi:claude-bridge/claude-opus-5-5:high"); !ok || m.ID != "opus" || m.Tier != 2 {
		t.Fatalf("backend index not rebuilt: %+v", m)
	}
	// Flash Next up to tier 4 joins opus there, before it: the catalog
	// lists it first.
	promoted, _ := c.Apply(Overrides{Models: map[string]ModelOverride{"flash-next": {Tier: ptr(4)}}})
	if got := ids(promoted); !slices.Equal(got, []string{"flash-next", "opus", "hydrogen", "deepseek-cc-max", "deepseek", "deepseek-cc"}) {
		t.Fatalf("promoted order %v", got)
	}

	// max_concurrent flips availability, either way.
	st := healthy()
	st.Active["pi:antigravity/gemini-4-hydrogen:high"] = 1
	if c.Availability(mustModel(t, c, "hydrogen"), st).Available {
		t.Fatal("hydrogen at its default limit of 1")
	}
	raised, warnings := c.Apply(Overrides{Models: map[string]ModelOverride{"hydrogen": {MaxConcurrent: ptr(2)}}})
	if a := raised.Availability(mustModel(t, raised, "hydrogen"), st); !a.Available || !a.ConcurrentOK {
		t.Fatalf("hydrogen raised to 2: %+v", a)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "above its Nix default of 1") {
		t.Fatalf("raising above the default must warn: %v", warnings)
	}
	st.Active["go:deepseek-v4.1-flash:high"] = 1
	lowered, warnings := c.Apply(Overrides{Models: map[string]ModelOverride{"deepseek": {MaxConcurrent: ptr(1)}}})
	if len(warnings) > 0 {
		t.Fatal(warnings)
	}
	if lowered.Availability(mustModel(t, lowered, "deepseek"), st).Available {
		t.Fatal("deepseek lowered to 1 with one active")
	}
	if !c.Availability(mustModel(t, c, "deepseek"), st).Available {
		t.Fatal("Apply changed the base's deepseek")
	}

	// Command Code entries are ordinary models: their tier and
	// max_concurrent can be overridden independently of OpenCode Go.
	st = healthy()
	st.Active["pi:commandcode/deepseek/deepseek-v4.1-flash:high"] = 2
	if c.Availability(mustModel(t, c, "deepseek-cc"), st).Available {
		t.Fatal("deepseek-cc at its default limit of 2")
	}
	if !c.Availability(mustModel(t, c, "deepseek"), st).Available {
		t.Fatal("Command Code active runs must not count against deepseek")
	}
	ccRaised, warnings := c.Apply(Overrides{Models: map[string]ModelOverride{"deepseek-cc": {MaxConcurrent: ptr(3)}}})
	if a := ccRaised.Availability(mustModel(t, ccRaised, "deepseek-cc"), st); !a.Available || !a.ConcurrentOK {
		t.Fatalf("deepseek-cc raised to 3: %+v", a)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], `model "deepseek-cc": max_concurrent 3 is above its Nix default of 2`) {
		t.Fatalf("raising deepseek-cc above its default must warn: %v", warnings)
	}
	ccDemoted, warnings := c.Apply(Overrides{Models: map[string]ModelOverride{"deepseek-cc": {Tier: ptr(1)}}})
	if len(warnings) > 0 {
		t.Fatal(warnings)
	}
	if m, _ := ccDemoted.ByID("deepseek-cc"); m.Tier != 1 {
		t.Fatalf("deepseek-cc tier override: %+v", m)
	}
	if m, ok := ccDemoted.ByBackend("pi:commandcode/deepseek/deepseek-v4.1-flash:high"); !ok || m.ID != "deepseek-cc" || m.Tier != 1 {
		t.Fatalf("deepseek-cc backend index not rebuilt: %+v", m)
	}
}

func TestApplySkipsStaleOverrides(t *testing.T) {
	c := mustParse(t)
	got, warnings := c.Apply(Overrides{
		Policy: PolicyOverride{
			Reserve5hPct:    ptr(0.0),
			PaceSlackPct:    ptr(-1.0),
			ReviewerMinTier: ptr(9),
			TrivialMaxTier:  ptr(0),
			Orchestrator:    ptr("sonnet"),
		},
		Models: map[string]ModelOverride{
			"gone":     {Tier: ptr(4)},
			"opus":     {Tier: ptr(7), MaxConcurrent: ptr(1)},
			"hydrogen": {MaxConcurrent: ptr(0)},
			"empty":    {},
		},
	})
	if got.Policy != c.Policy {
		t.Fatalf("invalid policy overrides applied: %+v", got.Policy)
	}
	if m, _ := got.ByID("opus"); m.Tier != 4 || m.MaxConcurrent != 1 {
		t.Fatalf("opus: the bad tier must be skipped and the good limit kept: %+v", m)
	}
	if m, _ := got.ByID("hydrogen"); m.MaxConcurrent != 1 {
		t.Fatalf("hydrogen's 0 must be skipped: %+v", m)
	}
	all := strings.Join(warnings, "\n")
	for _, want := range []string{"reserve_5h_pct", "pace_slack_pct", "reviewer_min_tier", "trivial_max_tier", `"sonnet" is not a model id`, `model "gone" ignored`, `tier for model "opus"`, `max_concurrent for model "hydrogen"`} {
		if !strings.Contains(all, want) {
			t.Errorf("no warning about %s in:\n%s", want, all)
		}
	}
	if strings.Contains(all, "empty") {
		t.Errorf("an empty row for an unknown model needs no warning:\n%s", all)
	}
	if len(warnings) != 8 {
		t.Errorf("%d warnings, want 8:\n%s", len(warnings), all)
	}
}

func TestValidate(t *testing.T) {
	c := mustParse(t)
	good := Overrides{
		Policy: PolicyOverride{Reserve5hPct: ptr(100.0), PaceSlackPct: ptr(0.0), ReviewerMinTier: ptr(4), TrivialMaxTier: ptr(1), Orchestrator: ptr("opus")},
		Models: map[string]ModelOverride{
			"hydrogen":    {MaxConcurrent: ptr(5)}, // above the Nix default is allowed
			"opus":        {Tier: ptr(1)},
			"deepseek-cc": {MaxConcurrent: ptr(3)},
		},
	}
	if err := c.Validate(good); err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(Overrides{}); err != nil {
		t.Fatal(err)
	}
	for name, o := range map[string]Overrides{
		"unknown model":        {Models: map[string]ModelOverride{"sonnet": {Tier: ptr(2)}}},
		"unknown orchestrator": {Policy: PolicyOverride{Orchestrator: ptr("sonnet")}},
		"empty orchestrator":   {Policy: PolicyOverride{Orchestrator: ptr("")}},
		"tier 0":               {Models: map[string]ModelOverride{"opus": {Tier: ptr(0)}}},
		"tier 5":               {Models: map[string]ModelOverride{"opus": {Tier: ptr(5)}}},
		"max_concurrent 0":     {Models: map[string]ModelOverride{"opus": {MaxConcurrent: ptr(0)}}},
		"reviewer tier 5":      {Policy: PolicyOverride{ReviewerMinTier: ptr(5)}},
		"trivial tier 0":       {Policy: PolicyOverride{TrivialMaxTier: ptr(0)}},
		"reserve 0":            {Policy: PolicyOverride{Reserve5hPct: ptr(0.0)}},
		"reserve 101":          {Policy: PolicyOverride{Reserve5hPct: ptr(101.0)}},
		"pace slack -1":        {Policy: PolicyOverride{PaceSlackPct: ptr(-1.0)}},
		"pace slack 150":       {Policy: PolicyOverride{PaceSlackPct: ptr(150.0)}},
	} {
		if err := c.Validate(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	err := c.Validate(Overrides{Policy: PolicyOverride{Orchestrator: ptr("sonnet")}, Models: map[string]ModelOverride{"opus": {Tier: ptr(9)}}})
	if err == nil || !strings.Contains(err.Error(), "policy.orchestrator") || !strings.Contains(err.Error(), "models.opus.tier") {
		t.Fatalf("every problem must be named: %v", err)
	}
}

// Without tier names, a tier is valid up to the strongest model's.
func TestValidateWithoutTierNames(t *testing.T) {
	c, err := Parse([]byte(`{"models": [{"id": "a", "tier": 2, "backend": "qwen:high"}, {"id": "b", "tier": 1, "backend": "qwen4:low"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(Overrides{Models: map[string]ModelOverride{"b": {Tier: ptr(2)}}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(Overrides{Models: map[string]ModelOverride{"b": {Tier: ptr(3)}}}); err == nil {
		t.Fatal("tier 3 accepted with the strongest model at 2")
	}
	got, _ := c.Apply(Overrides{Models: map[string]ModelOverride{"b": {Tier: ptr(2)}}})
	if !slices.Equal(ids(got), []string{"a", "b"}) {
		t.Fatalf("tie must keep catalog order: %v", ids(got))
	}
}

package catalog

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

const testCatalog = `{
  "models": [
    {"id": "flash-next", "label": "Qwen Flash Next", "tier": 1, "backend": "qwen:high", "max_concurrent": 1, "cache_ttl": "0s"},
    {"id": "deepseek", "label": "DeepSeek", "tier": 2, "backend": "go:deepseek-v4.1-flash:high", "quota": "opencode-go", "max_concurrent": 3},
    {"id": "deepseek-cc", "label": "DeepSeek (Command Code)", "tier": 2, "backend": "pi:commandcode/deepseek/deepseek-v4.1-flash:high", "quota": "commandcode", "max_concurrent": 2},
    {"id": "opus", "label": "Opus", "tier": 4, "backend": "pi:claude-bridge/claude-opus-5-5:high", "quota": "claude", "max_concurrent": 2, "cache_ttl": "5m"},
    {"id": "helium", "label": "Helium", "tier": 3, "backend": "pi:antigravity/gemini-helium-high:high", "quota": "antigravity", "max_concurrent": 1},
    {"id": "deepseek-cc-max", "label": "DeepSeek max (Command Code)", "tier": 3, "backend": "pi:commandcode/deepseek/deepseek-v4.1-flash:max", "quota": "commandcode", "max_concurrent": 2}
  ],
  "tiers": {"4": "strong", "3": "high-mid", "2": "mid", "1": "low-mid"},
  "policy": {"orchestrator": "deepseek", "reviewer_min_tier": 3, "trivial_max_tier": 2, "reserve_5h_pct": 80, "pace_slack_pct": 10}
}`

var now = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

func at(d time.Duration) *time.Time { t := now.Add(d); return &t }

func healthy() State {
	return State{Now: now, Active: map[string]int{}, Usage: map[string]*ProviderUsage{
		"claude":      {Provider: "claude", FetchedAt: now, Windows: []Window{{Name: "5h", UsedPct: 10, ResetsAt: at(3 * time.Hour)}, {Name: "weekly", UsedPct: 40, ResetsAt: at(3 * 24 * time.Hour)}}},
		"antigravity": {Provider: "antigravity", FetchedAt: now, Windows: []Window{{Name: "5h", UsedPct: 0, ResetsAt: at(5 * time.Hour)}, {Name: "weekly", UsedPct: 20, ResetsAt: at(5 * 24 * time.Hour)}}},
		"opencode-go": {Provider: "opencode-go", FetchedAt: now, Windows: []Window{{Name: "5h", UsedPct: 0, ResetsAt: at(5 * time.Hour)}, {Name: "monthly", UsedPct: 72, ResetsAt: at(9 * 24 * time.Hour)}}},
		"commandcode": {Provider: "commandcode", FetchedAt: now, Windows: []Window{{Name: "5h", UsedPct: 0, ResetsAt: at(5 * time.Hour)}, {Name: "weekly", UsedPct: 10, ResetsAt: at(5 * 24 * time.Hour)}}},
	}}
}

func mustParse(t *testing.T) *Catalog {
	c, err := Parse([]byte(testCatalog))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestStrongestFirst(t *testing.T) {
	c := mustParse(t)
	if got := c.ids(); !slices.Equal(got, []string{"opus", "helium", "deepseek-cc-max", "deepseek", "deepseek-cc", "flash-next"}) {
		t.Fatalf("not ordered strongest first: %v", got)
	}
	ch, err := c.Resolve(Request{Role: "worker"}, healthy())
	if err != nil || ch.ModelID != "opus" {
		t.Fatalf("default worker: %+v %v", ch, err)
	}
}

func TestTrivialStaysCheap(t *testing.T) {
	c := mustParse(t)
	ch, err := c.Resolve(Request{Role: "worker", Trivial: true}, healthy())
	if err != nil || ch.ModelID != "deepseek" {
		t.Fatalf("trivial: %+v %v", ch, err)
	}
	st := healthy()
	st.Active["go:deepseek-v4.1-flash:high"] = 3
	ch, err = c.Resolve(Request{Role: "worker", Trivial: true, TierMin: 2}, st)
	if err != nil || ch.ModelID != "deepseek-cc" {
		t.Fatalf("trivial with Go full falls to Command Code at tier 2: %+v %v", ch, err)
	}
	st.Active["pi:commandcode/deepseek/deepseek-v4.1-flash:high"] = 2
	if ch, err := c.Resolve(Request{Role: "worker", Trivial: true, TierMin: 2}, st); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("trivial with both tier-2 models full and tier_min 2: %+v %v", ch, err)
	}
	ch, err = c.Resolve(Request{Role: "worker", Trivial: true}, st)
	if err != nil || ch.ModelID != "flash-next" {
		t.Fatalf("trivial falls to local: %+v %v", ch, err)
	}
}

func TestBudgetFallsThroughTiers(t *testing.T) {
	c := mustParse(t)
	st := healthy()
	st.Usage["claude"].Windows[0].UsedPct = 85 // 5h past the reserve
	ch, err := c.Resolve(Request{Role: "worker", TierMin: 3, TierPref: 4}, st)
	if err != nil || ch.ModelID != "helium" || !strings.Contains(ch.Note, "opus: 5h window 85% used") {
		t.Fatalf("claude reserve: %+v %v", ch, err)
	}
	// Weekly ahead of pace: 3 of 7 days left means 57% elapsed; 80% used.
	st.Usage["antigravity"].Windows[1] = Window{Name: "weekly", UsedPct: 80, ResetsAt: at(3 * 24 * time.Hour)}
	ch, err = c.Resolve(Request{Role: "worker", TierMin: 3}, st)
	if err != nil || ch.ModelID != "deepseek-cc-max" || !strings.Contains(ch.Note, "helium: weekly window ahead of pace") {
		t.Fatalf("Command Code max is the tier-3 fallback: %+v %v", ch, err)
	}
	// Command Code out of budget too: nothing at tier >= 3.
	st.Usage["commandcode"].Windows[0].UsedPct = 85
	if _, err := c.Resolve(Request{Role: "worker", TierMin: 3}, st); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("all tier-3 out: %v", err)
	}
	ch, err = c.Resolve(Request{Role: "worker", TierMin: 2}, st)
	if err != nil || ch.ModelID != "deepseek" {
		t.Fatalf("falls to mid: %+v %v", ch, err)
	}
}

func TestLimitedAndUnknownQuota(t *testing.T) {
	c := mustParse(t)
	st := healthy()
	st.Usage["claude"].Windows[1].Limited = true
	if a := c.Availability(mustModel(t, c, "opus"), st); a.Available {
		t.Fatal("rate-limited provider available")
	}
	st = healthy()
	st.Usage["claude"].FetchedAt = now.Add(-time.Hour)
	a := c.Availability(mustModel(t, c, "opus"), st)
	if !a.Available || a.QuotaKnown {
		t.Fatalf("stale probe must count as available but unknown: %+v", a)
	}
}

func TestPreferenceAndReviewer(t *testing.T) {
	c := mustParse(t)
	ch, _ := c.Resolve(Request{Role: "worker", TierMin: 1, TierPref: 3}, healthy())
	if ch.ModelID != "helium" {
		t.Fatalf("pref 3: %+v", ch)
	}
	st := healthy()
	st.Active["pi:antigravity/gemini-helium-high:high"] = 1
	ch, _ = c.Resolve(Request{Role: "worker", TierMin: 1, TierPref: 3}, st)
	if ch.ModelID != "deepseek-cc-max" {
		t.Fatalf("pref 3 busy falls to the next tier-3 model: %+v", ch)
	}
	st.Active["pi:commandcode/deepseek/deepseek-v4.1-flash:max"] = 2
	ch, _ = c.Resolve(Request{Role: "worker", TierMin: 1, TierPref: 3}, st)
	if ch.ModelID != "opus" {
		t.Fatalf("pref 3 busy goes up before down: %+v", ch)
	}
	st.Active["pi:claude-bridge/claude-opus-5-5:high"] = 2
	if _, err := c.Resolve(Request{Role: "reviewer"}, st); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("reviewer must not fall below tier 3: %v", err)
	}
	// With opus full but the tier-3 fallback free, a reviewer takes it.
	st.Active["pi:commandcode/deepseek/deepseek-v4.1-flash:max"] = 1
	if ch, err := c.Resolve(Request{Role: "reviewer"}, st); err != nil || ch.ModelID != "deepseek-cc-max" {
		t.Fatalf("reviewer tier-3 fallback: %+v %v", ch, err)
	}
}

func TestNamedAndSpecs(t *testing.T) {
	c := mustParse(t)
	ch, err := c.Resolve(Request{Role: "orchestrator"}, healthy())
	if err != nil || ch.ModelID != "deepseek" {
		t.Fatalf("orchestrator default: %+v %v", ch, err)
	}
	ch, err = c.Resolve(Request{Backend: "helium"}, healthy())
	if err != nil || ch.Backend != "pi:antigravity/gemini-helium-high:high" {
		t.Fatalf("by id: %+v %v", ch, err)
	}
	ch, err = c.Resolve(Request{Backend: "deepseek-cc"}, healthy())
	if err != nil || ch.Backend != "pi:commandcode/deepseek/deepseek-v4.1-flash:high" || ch.ModelID != "deepseek-cc" || ch.Tier != 2 {
		t.Fatalf("Command Code by id: %+v %v", ch, err)
	}
	ch, err = c.Resolve(Request{Backend: "pi:commandcode/deepseek/deepseek-v4.1-flash:max"}, healthy())
	if err != nil || ch.ModelID != "deepseek-cc-max" || ch.Backend != "pi:commandcode/deepseek/deepseek-v4.1-flash:max" {
		t.Fatalf("Command Code by spec: %+v %v", ch, err)
	}
	ch, err = c.Resolve(Request{Backend: "qwen4:low"}, healthy())
	if err != nil || ch.Backend != "qwen4:low" || ch.ModelID != "" {
		t.Fatalf("raw spec: %+v %v", ch, err)
	}
	if _, err := c.Resolve(Request{Backend: "sonnet"}, healthy()); err == nil {
		t.Fatal("unknown id accepted")
	}
}

func TestCommandCodeDeepSeekSeparateQuota(t *testing.T) {
	c := mustParse(t)
	st := healthy()
	st.Usage["opencode-go"].Windows[0].UsedPct = 85
	ch, err := c.Resolve(Request{Role: "worker", Trivial: true}, st)
	if err != nil || ch.ModelID != "deepseek-cc" || !strings.Contains(ch.Note, "deepseek: 5h window 85% used") {
		t.Fatalf("Command Code takes over when OpenCode Go is out: %+v %v", ch, err)
	}

	// Command Code's quota is its own: OpenCode Go stays usable while
	// Command Code is spent.
	st = healthy()
	st.Usage["commandcode"].Windows[0].UsedPct = 85
	ch, err = c.Resolve(Request{Role: "worker", Trivial: true}, st)
	if err != nil || ch.ModelID != "deepseek" {
		t.Fatalf("OpenCode Go stays available with Command Code out: %+v %v", ch, err)
	}
	ch, err = c.Resolve(Request{Backend: "deepseek-cc"}, st)
	if err != nil || ch.ModelID != "deepseek-cc" || !strings.Contains(ch.Note, "over its budget or concurrency") {
		t.Fatalf("named Command Code over budget: %+v %v", ch, err)
	}
}

func TestParseRejects(t *testing.T) {
	for _, bad := range []string{
		`{"models": []}`,
		`{"models": [{"id": "a:b", "tier": 1, "backend": "qwen:high"}]}`,
		`{"models": [{"id": "a", "tier": 1, "backend": "qwen:high"}], "policy": {"orchestrator": "nope"}}`,
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func mustModel(t *testing.T, c *Catalog, id string) Model {
	m, ok := c.ByID(id)
	if !ok {
		t.Fatal(id)
	}
	return m
}

// Parses the catalog Nix renders when PROJECTS_TEST_CATALOG names a file.
func TestRenderedCatalog(t *testing.T) {
	f := os.Getenv("PROJECTS_TEST_CATALOG")
	if f == "" {
		t.Skip("PROJECTS_TEST_CATALOG not set")
	}
	raw, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if c.Policy.Orchestrator != "deepseek" || c.TierName(4) != "strong" || len(c.Models) != 7 {
		t.Fatalf("rendered catalog: %+v", c)
	}
	ch, err := c.Resolve(Request{Role: "worker", Trivial: true}, healthy())
	if err != nil || ch.ModelID != "deepseek" {
		t.Fatalf("rendered catalog, trivial: %+v %v", ch, err)
	}
	cc, ok := c.ByID("deepseek-cc")
	if !ok || cc.Tier != 2 || cc.Label != "DeepSeek V4.1 Flash · high (Command Code)" || cc.Backend != "pi:commandcode/deepseek/deepseek-v4.1-flash:high" || cc.Quota != "commandcode" {
		t.Fatalf("rendered catalog, deepseek-cc: %+v ok=%v", cc, ok)
	}
	if ccMax, ok := c.ByID("deepseek-cc-max"); !ok || ccMax.Tier != 3 || ccMax.Backend != "pi:commandcode/deepseek/deepseek-v4.1-flash:max" || ccMax.Quota != "commandcode" {
		t.Fatalf("rendered catalog, deepseek-cc-max: %+v ok=%v", ccMax, ok)
	}
	// cache_ttl (INFRA-37-D): the operator's values, Nix-only.
	for id, want := range map[string]time.Duration{
		"opus": 5 * time.Minute, "helium": 5 * time.Minute,
		"deepseek-max": 30 * time.Minute, "deepseek-cc-max": 30 * time.Minute,
		"deepseek": 30 * time.Minute, "deepseek-cc": 30 * time.Minute,
		"flash-next": 0,
	} {
		if d, ok := mustModel(t, c, id).CacheTTLDuration(); !ok || d != want {
			t.Fatalf("rendered catalog, %s cache_ttl = %v ok=%v, want %v", id, d, ok, want)
		}
	}
	st := healthy()
	st.Usage["opencode-go"].Windows[0].Limited = true
	ch, err = c.Resolve(Request{Role: "worker", Trivial: true}, st)
	if err != nil || ch.ModelID != "deepseek-cc" {
		t.Fatalf("rendered catalog, Go out falls to Command Code: %+v %v", ch, err)
	}
}

// cache_ttl is parsed as a duration: set, zero ("0s", no cache), unset
// (unknown) and malformed or negative values, which Parse rejects.
func TestCacheTTL(t *testing.T) {
	c := mustParse(t)
	if d, ok := mustModel(t, c, "opus").CacheTTLDuration(); !ok || d != 5*time.Minute {
		t.Fatalf("opus cache_ttl = %v ok=%v", d, ok)
	}
	if d, ok := mustModel(t, c, "flash-next").CacheTTLDuration(); !ok || d != 0 {
		t.Fatalf("flash-next cache_ttl = %v ok=%v, want 0 and set", d, ok)
	}
	if _, ok := mustModel(t, c, "deepseek").CacheTTLDuration(); ok {
		t.Fatal("deepseek has no cache_ttl in the test catalog: want unset")
	}
	for _, bad := range []string{"5 minutes", "-1m", "5"} {
		raw := strings.Replace(testCatalog, `"cache_ttl": "5m"`, `"cache_ttl": "`+bad+`"`, 1)
		if _, err := Parse([]byte(raw)); err == nil || !strings.Contains(err.Error(), "cache_ttl") {
			t.Fatalf("cache_ttl %q: err=%v, want a cache_ttl error", bad, err)
		}
	}
}

func TestTiersWithBudget(t *testing.T) {
	c := mustParse(t)
	st := healthy()
	if got := c.TiersWithBudget(st.Usage, now); !slices.Equal(got, []int{1, 2, 3, 4}) {
		t.Fatalf("healthy tiers %v", got)
	}
	// Concurrency is not budget: a full lane keeps its tier.
	st.Active["pi:claude-bridge/claude-opus-5-5:high"] = 2
	st.Usage["claude"].Windows[0].UsedPct = 85 // opus out
	if got := c.TiersWithBudget(st.Usage, now); !slices.Equal(got, []int{1, 2, 3}) {
		t.Fatalf("opus spent: %v", got)
	}
	// Tier 3 has two models: one spent keeps the tier, both spent drop it.
	st.Usage["antigravity"].Windows[1].Limited = true
	if got := c.TiersWithBudget(st.Usage, now); !slices.Equal(got, []int{1, 2, 3}) {
		t.Fatalf("helium spent, Command Code max left: %v", got)
	}
	st.Usage["commandcode"].Windows[0].UsedPct = 90
	if got := c.TiersWithBudget(st.Usage, now); !slices.Equal(got, []int{1, 2}) {
		t.Fatalf("tier 3 spent: %v", got)
	}
	// Unknown quota counts as budget (as selection does); a model without a
	// quota always has it.
	delete(st.Usage, "claude")
	if got := c.TiersWithBudget(st.Usage, now); !slices.Equal(got, []int{1, 2, 4}) {
		t.Fatalf("claude unknown: %v", got)
	}
	if got := c.TiersWithBudget(map[string]*ProviderUsage{
		"opencode-go": {Provider: "opencode-go", FetchedAt: now, Windows: []Window{{Name: "5h", Limited: true}}},
		"commandcode": {Provider: "commandcode", FetchedAt: now, Windows: []Window{{Name: "5h", Limited: true}}},
		"claude":      {Provider: "claude", FetchedAt: now, Windows: []Window{{Name: "5h", Limited: true}}},
		"antigravity": {Provider: "antigravity", FetchedAt: now, Windows: []Window{{Name: "5h", Limited: true}}},
	}, now); !slices.Equal(got, []int{1}) {
		t.Fatalf("all spent: %v", got)
	}
}

func TestCommandCodeMonthlyWindowUsesOpenCodeGoSemantics(t *testing.T) {
	c := mustParse(t)
	st := healthy()
	monthly := Window{Name: "monthly", UsedPct: 85, ResetsAt: at(9 * 24 * time.Hour)}
	st.Usage["commandcode"] = &ProviderUsage{Provider: "commandcode", FetchedAt: now, Windows: []Window{
		{Name: "5h", UsedPct: 0, ResetsAt: at(5 * time.Hour)},
		{Name: "weekly", UsedPct: 10, ResetsAt: at(5 * 24 * time.Hour)},
		monthly,
	}}
	st.Usage["opencode-go"] = &ProviderUsage{Provider: "opencode-go", FetchedAt: now, Windows: []Window{
		{Name: "5h", UsedPct: 0, ResetsAt: at(5 * time.Hour)},
		monthly,
	}}
	for _, provider := range []string{"commandcode", "opencode-go"} {
		ok, known, why := c.Budget(st.Usage[provider], now)
		if ok || !known || !strings.Contains(why, "monthly window ahead of pace: 85% used, 70% elapsed") {
			t.Fatalf("%s monthly pace: ok=%v known=%v why=%q", provider, ok, known, why)
		}
	}
	// Exhausted monthly (used 100 or limited) spends the provider budget.
	st.Usage["commandcode"].Windows[2] = Window{Name: "monthly", UsedPct: 100, ResetsAt: at(9 * 24 * time.Hour)}
	if ok, known, why := c.Budget(st.Usage["commandcode"], now); ok || !known || !strings.Contains(why, "monthly window spent") {
		t.Fatalf("commandcode monthly spent: ok=%v known=%v why=%q", ok, known, why)
	}
	st.Usage["commandcode"].Windows[2] = Window{Name: "monthly", UsedPct: 50, Limited: true, ResetsAt: at(9 * 24 * time.Hour)}
	if ok, known, why := c.Budget(st.Usage["commandcode"], now); ok || !known || !strings.Contains(why, "monthly window spent") {
		t.Fatalf("commandcode monthly limited: ok=%v known=%v why=%q", ok, known, why)
	}
}

func TestWorkerPrefDefaultsToMin(t *testing.T) {
	c := mustParse(t)
	// tier_min 2 alone means tier 2, not Opus.
	if ch, err := c.Resolve(Request{Role: "worker", TierMin: 2}, healthy()); err != nil || ch.Tier != 2 {
		t.Fatalf("worker tier_min 2: %+v %v", ch, err)
	}
	// A preference below the floor is the floor.
	if ch, err := c.Resolve(Request{Role: "worker", TierMin: 3, TierPref: 1}, healthy()); err != nil || ch.Tier != 3 {
		t.Fatalf("pref below min: %+v %v", ch, err)
	}
	// Tier 2 full: look up before giving up.
	st := healthy()
	st.Active["go:deepseek-v4.1-flash:high"] = 99
	st.Active["pi:commandcode/deepseek/deepseek-v4.1-flash:high"] = 99
	if ch, err := c.Resolve(Request{Role: "worker", TierMin: 2}, st); err != nil || ch.Tier != 3 {
		t.Fatalf("tier 2 full goes up: %+v %v", ch, err)
	}
	// No tier_min, reviews and passes keep strongest-first.
	if ch, _ := c.Resolve(Request{Role: "worker"}, healthy()); ch.Tier != 4 {
		t.Fatalf("no tier_min: %+v", ch)
	}
	if ch, _ := c.Resolve(Request{Role: "reviewer", TierMin: 3}, healthy()); ch.Tier != 4 {
		t.Fatalf("reviewer: %+v", ch)
	}
}

func TestBudgetGraces(t *testing.T) {
	c := mustParse(t)
	c.Policy.Reserve5hPct, c.Policy.PaceSlackPct = 80, 10
	u := func(ws ...Window) *ProviderUsage { return &ProviderUsage{Provider: "p", FetchedAt: now, Windows: ws} }
	for _, tc := range []struct {
		name string
		w    Window
		ok   bool
	}{
		{"reserve, 2h to reset", Window{Name: "5h", UsedPct: 90, ResetsAt: at(2 * time.Hour)}, false},
		{"reserve, 20m to reset", Window{Name: "5h", UsedPct: 90, ResetsAt: at(20 * time.Minute)}, true},
		{"spent, 20m to reset", Window{Name: "5h", UsedPct: 100, ResetsAt: at(20 * time.Minute)}, false},
		{"spent, reset 3m ago", Window{Name: "5h", UsedPct: 100, Limited: true, ResetsAt: at(-3 * time.Minute)}, true},
		{"ahead of pace, 3 days left", Window{Name: "weekly", UsedPct: 80, ResetsAt: at(3 * 24 * time.Hour)}, false},
		{"ahead of pace, 20h left", Window{Name: "weekly", UsedPct: 95, ResetsAt: at(20 * time.Hour)}, true},
		{"monthly reset passed", Window{Name: "monthly", UsedPct: 99, ResetsAt: at(-time.Hour)}, true},
	} {
		ok, known, why := c.Budget(u(tc.w), now)
		if ok != tc.ok || !known {
			t.Errorf("%s: ok=%v known=%v why=%q, want ok=%v", tc.name, ok, known, why, tc.ok)
		}
	}
}

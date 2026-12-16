package catalog

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

const testCatalog = `{
  "models": [
    {"id": "flash-next", "label": "Qwen Flash Next", "tier": 1, "backend": "qwen:high", "max_concurrent": 1},
    {"id": "deepseek", "label": "DeepSeek", "tier": 2, "backend": "go:deepseek-v4.1-flash:high", "quota": "opencode-go", "max_concurrent": 3},
    {"id": "opus", "label": "Opus", "tier": 4, "backend": "pi:claude-bridge/claude-opus-5-5:high", "quota": "claude", "max_concurrent": 2},
    {"id": "hydrogen", "label": "Hydrogen", "tier": 3, "backend": "pi:antigravity/gemini-4-hydrogen:high", "quota": "antigravity", "max_concurrent": 1}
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
	if c.Models[0].ID != "opus" || c.Models[3].ID != "flash-next" {
		t.Fatalf("not ordered strongest first: %v", c.ids())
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
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("trivial with deepseek full and tier_min 2: %+v %v", ch, err)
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
	ch, err := c.Resolve(Request{Role: "worker", TierMin: 3}, st)
	if err != nil || ch.ModelID != "hydrogen" || !strings.Contains(ch.Note, "opus: 5h window 85% used") {
		t.Fatalf("claude reserve: %+v %v", ch, err)
	}
	// Weekly ahead of pace: 3 of 7 days left means 57% elapsed; 80% used.
	st.Usage["antigravity"].Windows[1] = Window{Name: "weekly", UsedPct: 80, ResetsAt: at(3 * 24 * time.Hour)}
	if _, err := c.Resolve(Request{Role: "worker", TierMin: 3}, st); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("both premium out: %v", err)
	}
	ch, err = c.Resolve(Request{Role: "worker", TierMin: 1}, st)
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
	if ch.ModelID != "hydrogen" {
		t.Fatalf("pref 3: %+v", ch)
	}
	st := healthy()
	st.Active["pi:antigravity/gemini-4-hydrogen:high"] = 1
	ch, _ = c.Resolve(Request{Role: "worker", TierMin: 1, TierPref: 3}, st)
	if ch.ModelID != "opus" {
		t.Fatalf("pref 3 busy goes up before down: %+v", ch)
	}
	st.Active["pi:claude-bridge/claude-opus-5-5:high"] = 2
	if _, err := c.Resolve(Request{Role: "reviewer"}, st); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("reviewer must not fall below tier 3: %v", err)
	}
}

func TestNamedAndSpecs(t *testing.T) {
	c := mustParse(t)
	ch, err := c.Resolve(Request{Role: "orchestrator"}, healthy())
	if err != nil || ch.ModelID != "deepseek" {
		t.Fatalf("orchestrator default: %+v %v", ch, err)
	}
	ch, err = c.Resolve(Request{Backend: "hydrogen"}, healthy())
	if err != nil || ch.Backend != "pi:antigravity/gemini-4-hydrogen:high" {
		t.Fatalf("by id: %+v %v", ch, err)
	}
	ch, err = c.Resolve(Request{Backend: "qwen4:low"}, healthy())
	if err != nil || ch.Backend != "qwen4:low" || ch.ModelID != "" {
		t.Fatalf("raw spec: %+v %v", ch, err)
	}
	if _, err := c.Resolve(Request{Backend: "sonnet"}, healthy()); err == nil {
		t.Fatal("unknown id accepted")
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
	if c.Policy.Orchestrator != "deepseek" || c.TierName(4) != "strong" || len(c.Models) != 4 {
		t.Fatalf("rendered catalog: %+v", c)
	}
	ch, err := c.Resolve(Request{Role: "worker", Trivial: true}, healthy())
	if err != nil || ch.ModelID != "deepseek" {
		t.Fatalf("rendered catalog, trivial: %+v %v", ch, err)
	}
}

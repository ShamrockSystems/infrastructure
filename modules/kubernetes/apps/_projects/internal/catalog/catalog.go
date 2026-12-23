// Package catalog picks the model for a dispatched run from a ranked list,
// against what each subscription has left.
//
// Nothing here names a model. The catalog comes from Nix
// (modules/kubernetes/apps/projects.nix, PROJECTS_MODEL_CATALOG): each entry
// is a backend spec with a strength tier (4 strong ... 1 low-mid), the quota
// it draws on, and how many may run at once. Prompts and agents speak in
// tiers ("tier_min 3"); the catalog decides which model that is today.
// The Nix catalog holds the defaults: the operator's overrides from the
// database (policy knobs, each model's tier, max_concurrent and disabled)
// are laid over it on every call (overrides.go).
//
// The rule, as the operator set it (2026-12-16, revised 2026-12-19 with the
// survey): pick a model that has budget at the tier the work needs, and keep
// trivial work on the cheap, plentiful tiers.
// "Has budget" is read from the herdr runner's quota probes (internal/usage):
//
//   - a provider rate-limited in any window has none;
//   - its 5-hour window must be under Reserve5hPct used, unless it resets
//     within ReserveGrace (the reserve is about to refill anyway);
//   - its longer windows (weekly, monthly) must be on pace: used % no more
//     than the share of the window already elapsed, plus PaceSlackPct, so a
//     week's quota lasts the week. A window resetting within PaceGrace is
//     exempt: what is left of it would go unused otherwise;
//   - a window whose reset time has passed since the probe counts as reset;
//   - a model must be under its MaxConcurrent (queued runs count).
//
// Worker requests without a tier_pref start at tier_min and look up from
// there, so "tier 2 will do" gets tier 2. Strongest-first sent routine work
// to Opus whenever Claude had budget, which then spent the 5-hour window
// and killed a run mid-work (survey, 2026-12-18). Reviews and orchestrator
// passes keep strongest-first.
//
// A model whose quota is unknown (no probe yet, or a stale one) counts as
// available, flagged: a broken probe shouldn't stop all dispatching. A model
// without a quota (local) is always available but for concurrency. A model
// disabled by an operator override is never available: automatic selection
// skips it and explicit requests for it are refused.
package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

type Model struct {
	ID            string `json:"id"`
	Label         string `json:"label"`
	Tier          int    `json:"tier"`
	Backend       string `json:"backend"`
	Quota         string `json:"quota,omitempty"` // provider name in usage reports; "" = none
	MaxConcurrent int    `json:"max_concurrent,omitempty"`
	// Disabled comes from the operator's override (overrides.go), never
	// from Nix: a disabled model stays in the catalog and capacity view,
	// but selection never picks it and explicit requests are refused.
	Disabled bool   `json:"disabled"`
	Notes    string `json:"notes,omitempty"`
	// CacheTTL is how long the provider keeps a run's prompt cache warm
	// between requests, as a Go duration ("5m", "30m"; "0s" for none,
	// as on Strata, whose llama.cpp slot the next request reuses). The
	// runner compacts a woken run's context with pi-vcc when it waited
	// longer than this (INFRA-37-D), so the wake doesn't re-read the whole
	// context uncached. "" means unknown: the runner never compacts then.
	// Nix-only, like quota: it describes the provider, not a policy
	// choice, so it has no database override (overrides.go).
	CacheTTL string `json:"cache_ttl,omitempty"`
}

// CacheTTLDuration parses CacheTTL; ok is false when it is unset (Parse
// rejects a malformed or negative value).
func (m Model) CacheTTLDuration() (d time.Duration, ok bool) {
	if strings.TrimSpace(m.CacheTTL) == "" {
		return 0, false
	}
	d, err := time.ParseDuration(strings.TrimSpace(m.CacheTTL))
	if err != nil || d < 0 {
		return 0, false
	}
	return d, true
}

type Policy struct {
	// Orchestrator is the model id orchestrator runs use by default.
	Orchestrator string `json:"orchestrator"`
	// ReviewerMinTier is the least tier a review run may use.
	ReviewerMinTier int `json:"reviewer_min_tier"`
	// TrivialMaxTier caps the tier of work marked trivial.
	TrivialMaxTier int     `json:"trivial_max_tier"`
	Reserve5hPct   float64 `json:"reserve_5h_pct"`
	PaceSlackPct   float64 `json:"pace_slack_pct"`
}

type Catalog struct {
	Models []Model        `json:"models"`
	Tiers  map[int]string `json:"tiers"`
	Policy Policy         `json:"policy"`
	byID   map[string]int // index into Models
	byBack map[string]int // backend spec -> index
	nixPos map[string]int // model id -> position in the catalog as written (ties keep it)
}

// Parse reads and checks a catalog.
func Parse(raw []byte) (*Catalog, error) {
	var c Catalog
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("model catalog: %w", err)
	}
	if len(c.Models) == 0 {
		return nil, errors.New("model catalog has no models")
	}
	c.byID = map[string]int{}
	c.byBack = map[string]int{}
	c.nixPos = map[string]int{}
	for i, m := range c.Models {
		if m.ID == "" || m.Backend == "" || m.Tier < 1 {
			return nil, fmt.Errorf("model catalog entry %d needs id, backend and tier >= 1", i)
		}
		if strings.Contains(m.ID, ":") {
			return nil, fmt.Errorf("model id %q must not contain ':' (it would read as a backend spec)", m.ID)
		}
		if s := strings.TrimSpace(m.CacheTTL); s != "" {
			if d, err := time.ParseDuration(s); err != nil || d < 0 {
				return nil, fmt.Errorf("model %q: cache_ttl %q is not a duration >= 0 (e.g. \"5m\", \"0s\")", m.ID, m.CacheTTL)
			}
		}
		if _, dup := c.byID[m.ID]; dup {
			return nil, fmt.Errorf("model id %q listed twice", m.ID)
		}
		c.byID[m.ID] = i
		c.byBack[m.Backend] = i
		c.nixPos[m.ID] = i
	}
	if c.Policy.Orchestrator != "" {
		if _, ok := c.byID[c.Policy.Orchestrator]; !ok {
			return nil, fmt.Errorf("policy.orchestrator %q is not a model id", c.Policy.Orchestrator)
		}
	}
	if c.Policy.TrivialMaxTier == 0 {
		c.Policy.TrivialMaxTier = 2
	}
	if c.Policy.Reserve5hPct == 0 {
		c.Policy.Reserve5hPct = 80
	}
	c.order()
	return &c, nil
}

// order sorts the models strongest first, then in catalog order, and
// rebuilds the indexes.
func (c *Catalog) order() {
	sort.SliceStable(c.Models, func(i, j int) bool {
		if c.Models[i].Tier != c.Models[j].Tier {
			return c.Models[i].Tier > c.Models[j].Tier
		}
		return c.nixPos[c.Models[i].ID] < c.nixPos[c.Models[j].ID]
	})
	c.byID = make(map[string]int, len(c.Models))
	c.byBack = make(map[string]int, len(c.Models))
	for i, m := range c.Models {
		c.byID[m.ID] = i
		c.byBack[m.Backend] = i
	}
}

func (c *Catalog) ByID(id string) (Model, bool) {
	if c == nil {
		return Model{}, false
	}
	i, ok := c.byID[id]
	if !ok {
		return Model{}, false
	}
	return c.Models[i], true
}

func (c *Catalog) ByBackend(spec string) (Model, bool) {
	if c == nil {
		return Model{}, false
	}
	i, ok := c.byBack[spec]
	if !ok {
		return Model{}, false
	}
	return c.Models[i], true
}

func (c *Catalog) TierName(t int) string {
	if c != nil {
		if n, ok := c.Tiers[t]; ok {
			return n
		}
	}
	return fmt.Sprintf("tier %d", t)
}

// ── Usage ────────────────────────────────────────────────────────────────

// Window is one quota window of a provider, as the runner probed it.
type Window struct {
	Name     string     `json:"name"` // "5h", "weekly", "monthly"
	UsedPct  float64    `json:"used_pct"`
	ResetsAt *time.Time `json:"resets_at,omitempty"`
	Limited  bool       `json:"limited,omitempty"` // the provider says this window is spent
}

// ProviderUsage is one provider's latest probe.
type ProviderUsage struct {
	Provider  string    `json:"provider"`
	Windows   []Window  `json:"windows"`
	Error     string    `json:"error,omitempty"`
	FetchedAt time.Time `json:"fetched_at"`
}

// UsageStaleAfter: a probe older than this is treated as unknown.
const UsageStaleAfter = 20 * time.Minute

const (
	// ReserveGrace: a 5-hour window this close to its reset may use its
	// reserve.
	ReserveGrace = 30 * time.Minute
	// PaceGrace: a weekly or monthly window this close to its reset is not
	// held to pace. With a 10-point slack a weekly window 45% used at 17%
	// elapsed stayed blocked for 2.4 days.
	PaceGrace = 24 * time.Hour
)

var windowLength = map[string]time.Duration{
	"5h":      5 * time.Hour,
	"weekly":  7 * 24 * time.Hour,
	"monthly": 30 * 24 * time.Hour,
}

// ElapsedPct is how much of a window has passed, from its reset time.
func (w Window) ElapsedPct(now time.Time) (float64, bool) {
	l, ok := windowLength[w.Name]
	if !ok || w.ResetsAt == nil {
		return 0, false
	}
	left := w.ResetsAt.Sub(now)
	if left < 0 {
		return 100, true
	}
	if left > l {
		left = l
	}
	return 100 * (1 - float64(left)/float64(l)), true
}

// Budget says whether a provider can take more work, and why not.
func (c *Catalog) Budget(u *ProviderUsage, now time.Time) (ok bool, known bool, why string) {
	if u == nil || u.Error != "" || now.Sub(u.FetchedAt) > UsageStaleAfter || len(u.Windows) == 0 {
		why := "quota unknown"
		if u != nil && u.Error != "" {
			why += ": " + u.Error
		} else if u != nil && !u.FetchedAt.IsZero() {
			why += fmt.Sprintf(" (last probe %s ago)", now.Sub(u.FetchedAt).Round(time.Minute))
		}
		return true, false, why
	}
	var reasons []string
	for _, w := range u.Windows {
		if w.ResetsAt != nil && !w.ResetsAt.After(now) {
			// Reset since the probe ("resets in -3m" kept Opus locked
			// until the next probe).
			continue
		}
		if w.Limited || w.UsedPct >= 100 {
			reasons = append(reasons, fmt.Sprintf("%s window spent%s", w.Name, resets(w, now)))
			continue
		}
		if w.Name == "5h" {
			if w.UsedPct >= c.Policy.Reserve5hPct && !resetsWithin(w, now, ReserveGrace) {
				reasons = append(reasons, fmt.Sprintf("5h window %.0f%% used (reserve %.0f%%)%s", w.UsedPct, c.Policy.Reserve5hPct, resets(w, now)))
			}
			continue
		}
		if resetsWithin(w, now, PaceGrace) {
			continue
		}
		if el, ok := w.ElapsedPct(now); ok && w.UsedPct > el+c.Policy.PaceSlackPct {
			reasons = append(reasons, fmt.Sprintf("%s window ahead of pace: %.0f%% used, %.0f%% elapsed%s", w.Name, w.UsedPct, el, resets(w, now)))
		}
	}
	if len(reasons) > 0 {
		return false, true, strings.Join(reasons, "; ")
	}
	return true, true, ""
}

// resetsWithin reports whether w resets no later than d from now.
func resetsWithin(w Window, now time.Time, d time.Duration) bool {
	return w.ResetsAt != nil && w.ResetsAt.Sub(now) <= d
}

func resets(w Window, now time.Time) string {
	if w.ResetsAt == nil {
		return ""
	}
	return fmt.Sprintf(", resets in %s", w.ResetsAt.Sub(now).Round(time.Minute))
}

// ── Selection ────────────────────────────────────────────────────────────

// State is what selection reads: quota per provider and active runs
// (queued included) per backend spec.
type State struct {
	Usage  map[string]*ProviderUsage
	Active map[string]int
	Now    time.Time
}

// Availability of one model.
type Availability struct {
	Model
	TierName     string `json:"tier_name"`
	Available    bool   `json:"available"`
	QuotaKnown   bool   `json:"quota_known"`
	Why          string `json:"why,omitempty"`
	ActiveRuns   int    `json:"active_runs"`
	BudgetOK     bool   `json:"budget_ok"`
	ConcurrentOK bool   `json:"concurrency_ok"`
}

func (c *Catalog) Availability(m Model, st State) Availability {
	a := Availability{Model: m, TierName: c.TierName(m.Tier), ActiveRuns: st.Active[m.Backend], QuotaKnown: true}
	a.BudgetOK = true
	if m.Quota != "" {
		var why string
		a.BudgetOK, a.QuotaKnown, why = c.Budget(st.Usage[m.Quota], st.Now)
		a.Why = why
	}
	a.ConcurrentOK = m.MaxConcurrent <= 0 || a.ActiveRuns < m.MaxConcurrent
	if !a.ConcurrentOK {
		a.Why = strings.TrimPrefix(a.Why+fmt.Sprintf("; %d of %d running or queued", a.ActiveRuns, m.MaxConcurrent), "; ")
	}
	if m.Disabled {
		if a.Why == "" {
			a.Why = "disabled by operator"
		} else {
			a.Why = "disabled by operator; " + a.Why
		}
		a.Available = false
		return a
	}
	a.Available = a.BudgetOK && a.ConcurrentOK
	return a
}

// All returns every model's availability, strongest first.
func (c *Catalog) All(st State) []Availability {
	out := make([]Availability, 0, len(c.Models))
	for _, m := range c.Models {
		out = append(out, c.Availability(m, st))
	}
	return out
}

// Request is what a dispatcher asks for. Backend is "" or "auto" (choose
// by tier), a catalog model id, or a raw backend spec.
type Request struct {
	Backend  string
	Role     string
	TierMin  int
	TierPref int
	Trivial  bool
}

// Choice is the backend a run gets, and why.
type Choice struct {
	Backend string `json:"backend"`
	ModelID string `json:"model_id,omitempty"`
	Tier    int    `json:"tier,omitempty"`
	Note    string `json:"note"`
}

// ErrNoCapacity: nothing at the requested tier can take the work now.
var ErrNoCapacity = errors.New("no model at the requested tier has budget now")

// IsSpec reports whether s is a backend spec rather than a model id.
func IsSpec(s string) bool { return strings.Contains(s, ":") }

// Resolve picks a backend for a request.
func (c *Catalog) Resolve(req Request, st State) (Choice, error) {
	b := strings.TrimSpace(req.Backend)
	if b == "" && req.Role == "orchestrator" && c.Policy.Orchestrator != "" && req.TierMin == 0 {
		b = c.Policy.Orchestrator
	}
	switch {
	case b != "" && b != "auto" && !IsSpec(b):
		m, ok := c.ByID(b)
		if !ok {
			return Choice{}, fmt.Errorf("unknown model %q (known: %s)", b, strings.Join(c.ids(), ", "))
		}
		if m.Disabled {
			return Choice{}, fmt.Errorf("model %q is disabled by operator", m.ID)
		}
		a := c.Availability(m, st)
		note := fmt.Sprintf("%s (%s), asked for by name", m.ID, a.TierName)
		if !a.Available {
			note += "; over its budget or concurrency: " + a.Why
		}
		return Choice{Backend: m.Backend, ModelID: m.ID, Tier: m.Tier, Note: note}, nil
	case IsSpec(b):
		ch := Choice{Backend: b, Note: "backend spec given explicitly"}
		if m, ok := c.ByBackend(b); ok {
			if m.Disabled {
				return Choice{}, fmt.Errorf("model %q (backend %q) is disabled by operator", m.ID, b)
			}
			ch.ModelID, ch.Tier = m.ID, m.Tier
		}
		return ch, nil
	}

	lo, hi, pref := req.TierMin, 0, req.TierPref
	if req.Role == "reviewer" && lo < c.Policy.ReviewerMinTier {
		lo = c.Policy.ReviewerMinTier
	}
	if lo < 1 {
		lo = 1
	}
	switch {
	case pref > 0 && pref < lo:
		// A preference below the floor is the floor (it used to sort
		// as "nearest above the preference", i.e. weakest first, by
		// accident).
		pref = lo
	case pref <= 0 && (req.Role == "" || req.Role == "worker") && req.TierMin > 0:
		pref = lo
	}
	if req.Trivial {
		hi = c.Policy.TrivialMaxTier
		if lo > hi {
			lo = hi
		}
	}
	// Strongest first; with a preference, start at it and look up, then down.
	var order []Model
	for _, m := range c.Models {
		if m.Tier < lo || (hi > 0 && m.Tier > hi) {
			continue
		}
		order = append(order, m)
	}
	if pref > 0 {
		sort.SliceStable(order, func(i, j int) bool {
			di, dj := order[i].Tier-pref, order[j].Tier-pref
			if (di >= 0) != (dj >= 0) {
				return di >= 0 // at or above the preference before below it
			}
			if di >= 0 {
				return di < dj // nearest above first
			}
			return di > dj // nearest below first
		})
	}
	var skipped []string
	for _, m := range order {
		a := c.Availability(m, st)
		if !a.Available {
			skipped = append(skipped, fmt.Sprintf("%s: %s", m.ID, a.Why))
			continue
		}
		note := fmt.Sprintf("%s (%s, tier %d)", m.ID, a.TierName, m.Tier)
		if req.Trivial {
			note += ", trivial work capped at tier " + fmt.Sprint(hi)
		}
		if !a.QuotaKnown {
			note += "; " + a.Why
		}
		if len(skipped) > 0 {
			note += "; passed over " + strings.Join(skipped, "; ")
		}
		return Choice{Backend: m.Backend, ModelID: m.ID, Tier: m.Tier, Note: note}, nil
	}
	if len(order) == 0 {
		return Choice{}, fmt.Errorf("%w: no model between tier %d and %d", ErrNoCapacity, lo, hi)
	}
	return Choice{}, fmt.Errorf("%w (tier >= %d): %s", ErrNoCapacity, lo, strings.Join(skipped, "; "))
}

func (c *Catalog) ids() []string {
	var ids []string
	for _, m := range c.Models {
		ids = append(ids, m.ID)
	}
	return ids
}

// TiersWithBudget lists, ascending, the tiers that have at least one model
// whose subscription has budget now (Budget; a model without a quota, or
// whose quota is unknown, counts). Concurrency is left out on purpose: it is
// what capacity.changed reports, and a full lane frees up without a usage
// report.
func (c *Catalog) TiersWithBudget(usage map[string]*ProviderUsage, now time.Time) []int {
	seen := map[int]bool{}
	out := []int{}
	for _, m := range c.Models {
		if m.Disabled || seen[m.Tier] {
			continue
		}
		ok := true
		if m.Quota != "" {
			ok, _, _ = c.Budget(usage[m.Quota], now)
		}
		if ok {
			seen[m.Tier] = true
			out = append(out, m.Tier)
		}
	}
	sort.Ints(out)
	return out
}

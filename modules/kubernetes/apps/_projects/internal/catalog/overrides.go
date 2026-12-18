package catalog

// Overrides: the operator's live changes to the catalog, kept in Postgres
// (migration 009, store.LoadCatalogOverrides) and laid over the Nix catalog
// on every call (dispatch.Dispatcher.effective), so a save applies to the
// next dispatch, capacity check and runner claim without a restart.
//
// The operator's decisions (INFRA-33, 2026-12-17): the database overrides
// the catalog and Nix only describes the defaults; what can be overridden
// is the policy (the five knobs below) and each model's tier,
// max_concurrent and disabled. A model's quota, label and backend are its
// identity and probe wiring, so they stay Nix-only. So does its cache_ttl
// (INFRA-37-D):
// how long the provider keeps a prompt cache is a fact about the provider,
// not a dispatch policy, so there is nothing for the operator to tune live. A max_concurrent override may go
// above the Nix default (Apply warns about it); it can't be 0, which in Nix
// means unlimited, so an edit can't silently lift a cap such as
// Helium's.
//
// Every field is a pointer: nil means "use the Nix default", so a
// legitimate zero (pace_slack_pct = 0) is not mistaken for unset. Models
// are enabled by default in Nix (there is no per-model disabled default);
// disabled true stops both automatic selection and explicit requests, and
// disabled false is an explicit "enabled" override that round-trips.
//
// Validate is strict and is for writes (the API rejects bad input). Apply
// is lenient and is for reads: an override that no longer fits the Nix
// catalog (a model removed or renamed, a tier dropped) is skipped with a
// warning, because a stale row must never stop dispatching.

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// PolicyOverride overrides Policy's knobs; nil fields keep the default.
type PolicyOverride struct {
	Reserve5hPct    *float64 `json:"reserve_5h_pct,omitempty"`
	PaceSlackPct    *float64 `json:"pace_slack_pct,omitempty"`
	ReviewerMinTier *int     `json:"reviewer_min_tier,omitempty"`
	TrivialMaxTier  *int     `json:"trivial_max_tier,omitempty"`
	Orchestrator    *string  `json:"orchestrator,omitempty"`
	// Who last changed it, and when (read back from the store; Validate
	// and Apply ignore them).
	UpdatedBy string     `json:"updated_by,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// ModelOverride overrides one model's tier, concurrency and enabled state.
type ModelOverride struct {
	Tier          *int `json:"tier,omitempty"`
	MaxConcurrent *int `json:"max_concurrent,omitempty"`
	// Disabled true disables the model; false explicitly enables it (the
	// Nix default); nil leaves the default.
	Disabled  *bool      `json:"disabled,omitempty"`
	UpdatedBy string     `json:"updated_by,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// Overrides is the whole override document. The zero value overrides
// nothing.
type Overrides struct {
	Policy PolicyOverride           `json:"policy"`
	Models map[string]ModelOverride `json:"models,omitempty"`
}

// IsSet reports whether the policy overrides any knob.
func (p PolicyOverride) IsSet() bool {
	return p.Reserve5hPct != nil || p.PaceSlackPct != nil || p.ReviewerMinTier != nil || p.TrivialMaxTier != nil || p.Orchestrator != nil
}

// IsSet reports whether the model override changes anything.
func (m ModelOverride) IsSet() bool {
	return m.Tier != nil || m.MaxConcurrent != nil || m.Disabled != nil
}

// IsZero reports whether nothing is overridden.
func (o Overrides) IsZero() bool {
	if o.Policy.IsSet() {
		return false
	}
	for _, m := range o.Models {
		if m.IsSet() {
			return false
		}
	}
	return true
}

// tierOK: a tier is one the catalog names, or, with no tier names, one
// between 1 and the strongest model's.
func (c *Catalog) tierOK(t int) bool {
	if len(c.Tiers) > 0 {
		_, ok := c.Tiers[t]
		return ok
	}
	top := 0
	for _, m := range c.Models {
		top = max(top, m.Tier)
	}
	return t >= 1 && t <= top
}

func (c *Catalog) tierRange() string {
	if len(c.Tiers) > 0 {
		ts := slices.Sorted(maps.Keys(c.Tiers))
		return fmt.Sprint(ts)
	}
	top := 0
	for _, m := range c.Models {
		top = max(top, m.Tier)
	}
	return fmt.Sprintf("1..%d", top)
}

// policyProblems lists what is wrong with each set policy knob, keyed by
// its JSON name.
func (c *Catalog) policyProblems(p PolicyOverride) map[string]string {
	bad := map[string]string{}
	if v := p.Reserve5hPct; v != nil && !(*v > 0 && *v <= 100) {
		bad["reserve_5h_pct"] = fmt.Sprintf("%v is not in (0, 100]", *v)
	}
	if v := p.PaceSlackPct; v != nil && !(*v >= 0 && *v <= 100) {
		bad["pace_slack_pct"] = fmt.Sprintf("%v is not in [0, 100]", *v)
	}
	if v := p.ReviewerMinTier; v != nil && !c.tierOK(*v) {
		bad["reviewer_min_tier"] = fmt.Sprintf("%d is not a tier (%s)", *v, c.tierRange())
	}
	if v := p.TrivialMaxTier; v != nil && !c.tierOK(*v) {
		bad["trivial_max_tier"] = fmt.Sprintf("%d is not a tier (%s)", *v, c.tierRange())
	}
	if v := p.Orchestrator; v != nil {
		if _, ok := c.byID[*v]; !ok {
			bad["orchestrator"] = fmt.Sprintf("%q is not a model id", *v)
		}
	}
	return bad
}

// modelProblems lists what is wrong with one model's override.
func (c *Catalog) modelProblems(m ModelOverride) map[string]string {
	bad := map[string]string{}
	if v := m.Tier; v != nil && !c.tierOK(*v) {
		bad["tier"] = fmt.Sprintf("%d is not a tier (%s)", *v, c.tierRange())
	}
	if v := m.MaxConcurrent; v != nil && *v < 1 {
		bad["max_concurrent"] = fmt.Sprintf("%d is below 1", *v)
	}
	return bad
}

var policyFields = []string{"reserve_5h_pct", "pace_slack_pct", "reviewer_min_tier", "trivial_max_tier", "orchestrator"}

var modelFields = []string{"tier", "max_concurrent", "disabled"}

// Validate checks an override document against this (the Nix) catalog,
// strictly: unknown model ids, an orchestrator that isn't a model id,
// tiers the catalog doesn't have, percentages out of range and a
// max_concurrent below 1 are all errors. A max_concurrent above the Nix
// default is allowed.
func (c *Catalog) Validate(o Overrides) error {
	if c == nil {
		return errors.New("no model catalog configured")
	}
	var errs []string
	bad := c.policyProblems(o.Policy)
	for _, f := range policyFields {
		if why, ok := bad[f]; ok {
			errs = append(errs, "policy."+f+": "+why)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(o.Models)) {
		if _, ok := c.byID[id]; !ok {
			errs = append(errs, fmt.Sprintf("models.%s: unknown model (known: %s)", id, strings.Join(c.ids(), ", ")))
			continue
		}
		bad := c.modelProblems(o.Models[id])
		for _, f := range modelFields {
			if why, ok := bad[f]; ok {
				errs = append(errs, fmt.Sprintf("models.%s.%s: %s", id, f, why))
			}
		}
	}
	if len(errs) > 0 {
		return errors.New("invalid catalog overrides: " + strings.Join(errs, "; "))
	}
	return nil
}

// Apply returns a copy of the catalog with the overrides laid over it,
// re-sorted by tier (ties in catalog order) with its indexes rebuilt, and
// a warning for each override it skipped because it no longer fits the
// catalog, or that lifts a model's concurrency above its Nix default. The
// receiver is not changed.
func (c *Catalog) Apply(o Overrides) (*Catalog, []string) {
	if c == nil {
		return nil, nil
	}
	out := &Catalog{
		Models: slices.Clone(c.Models),
		Tiers:  maps.Clone(c.Tiers),
		Policy: c.Policy,
		nixPos: c.nixPos, // read-only
	}
	var warnings []string
	bad := c.policyProblems(o.Policy)
	for _, f := range policyFields {
		if why, ok := bad[f]; ok {
			warnings = append(warnings, fmt.Sprintf("policy override %s ignored: %s", f, why))
		}
	}
	p := o.Policy
	if v := p.Reserve5hPct; v != nil && bad["reserve_5h_pct"] == "" {
		out.Policy.Reserve5hPct = *v
	}
	if v := p.PaceSlackPct; v != nil && bad["pace_slack_pct"] == "" {
		out.Policy.PaceSlackPct = *v
	}
	if v := p.ReviewerMinTier; v != nil && bad["reviewer_min_tier"] == "" {
		out.Policy.ReviewerMinTier = *v
	}
	if v := p.TrivialMaxTier; v != nil && bad["trivial_max_tier"] == "" {
		out.Policy.TrivialMaxTier = *v
	}
	if v := p.Orchestrator; v != nil && bad["orchestrator"] == "" {
		out.Policy.Orchestrator = *v
	}

	for _, id := range slices.Sorted(maps.Keys(o.Models)) {
		mo := o.Models[id]
		i, ok := c.byID[id]
		if !ok {
			if mo.IsSet() {
				warnings = append(warnings, fmt.Sprintf("override for model %q ignored: no such model in the catalog", id))
			}
			continue
		}
		bad := c.modelProblems(mo)
		for _, f := range modelFields {
			if why, ok := bad[f]; ok {
				warnings = append(warnings, fmt.Sprintf("override of %s for model %q ignored: %s", f, id, why))
			}
		}
		m := &out.Models[i] // out.Models is still in c's order here
		if mo.Tier != nil && bad["tier"] == "" {
			m.Tier = *mo.Tier
		}
		if mo.MaxConcurrent != nil && bad["max_concurrent"] == "" {
			def := c.Models[i].MaxConcurrent
			if def > 0 && *mo.MaxConcurrent > def {
				warnings = append(warnings, fmt.Sprintf("model %q: max_concurrent %d is above its Nix default of %d", id, *mo.MaxConcurrent, def))
			}
			m.MaxConcurrent = *mo.MaxConcurrent
		}
		if mo.Disabled != nil {
			m.Disabled = *mo.Disabled
		}
	}
	out.order()
	return out, warnings
}

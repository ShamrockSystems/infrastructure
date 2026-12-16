// Package dispatch turns "run this, at about this strength" into a backend
// spec, for every place that queues runs (MCP dispatch_run, the web UI,
// Discord /run, schedules, the orchestrate button), and reports capacity
// (get_capacity, the UI's model picker). The choosing is internal/catalog's;
// this package feeds it the database's view: quota probes and active runs.
package dispatch

import (
	"context"
	"fmt"
	"sort"
	"time"

	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/runner"
	"shamrock.systems/projects/internal/store"
)

type Dispatcher struct {
	store *store.Store
	cat   *catalog.Catalog
	now   func() time.Time
}

func New(st *store.Store, cat *catalog.Catalog) *Dispatcher {
	return &Dispatcher{store: st, cat: cat, now: time.Now}
}

func (d *Dispatcher) Catalog() *catalog.Catalog { return d.cat }

func (d *Dispatcher) state(ctx context.Context) (catalog.State, error) {
	active, err := d.store.ActiveRunCounts(ctx)
	if err != nil {
		return catalog.State{}, err
	}
	usage, err := d.store.LoadUsage(ctx)
	if err != nil {
		return catalog.State{}, err
	}
	return catalog.State{Usage: usage, Active: active, Now: d.now()}, nil
}

// Resolve picks a backend and checks the runner can start it.
func (d *Dispatcher) Resolve(ctx context.Context, req catalog.Request) (catalog.Choice, error) {
	if d.cat == nil {
		if req.Backend == "" || req.Backend == "auto" {
			return catalog.Choice{}, fmt.Errorf("no model catalog configured: name a backend spec")
		}
		return catalog.Choice{Backend: req.Backend, Note: "no model catalog configured"}, validSpec(req.Backend)
	}
	st, err := d.state(ctx)
	if err != nil {
		return catalog.Choice{}, err
	}
	ch, err := d.cat.Resolve(req, st)
	if err != nil {
		return catalog.Choice{}, err
	}
	return ch, validSpec(ch.Backend)
}

func validSpec(spec string) error {
	if _, err := runner.ResolveBackendCommand(spec, func(string) (string, error) { return "/bin/true", nil }); err != nil {
		return fmt.Errorf("invalid backend %q: %w", spec, err)
	}
	return nil
}

// ValidBackendSetting accepts what a project or schedule may store: "",
// "auto", a model id, or a backend spec.
func (d *Dispatcher) ValidBackendSetting(b string) error {
	if b == "" || b == "auto" {
		return nil
	}
	if catalog.IsSpec(b) {
		return validSpec(b)
	}
	if _, ok := d.cat.ByID(b); !ok {
		return fmt.Errorf("unknown model %q", b)
	}
	return nil
}

// DefaultOrchestrator is the model id orchestrator runs default to.
func (d *Dispatcher) DefaultOrchestrator() string {
	if d.cat == nil {
		return ""
	}
	return d.cat.Policy.Orchestrator
}

// AtCapacity reports whether a launched-run count has filled a model's
// concurrency, for the runner's claims (queued runs don't count there).
func (d *Dispatcher) AtCapacity(backend string, launched int) bool {
	m, ok := d.cat.ByBackend(backend)
	return ok && m.MaxConcurrent > 0 && launched >= m.MaxConcurrent
}

// Report is what get_capacity and the UI show.
type Report struct {
	GeneratedAt time.Time              `json:"generated_at"`
	Models      []catalog.Availability `json:"models"`
	Providers   []ProviderReport       `json:"providers"`
	Lanes       map[runner.Lane]int    `json:"active_runs_by_lane"`
	Queued      int                    `json:"queued_runs"`
	Policy      catalog.Policy         `json:"policy"`
	Tiers       map[int]string         `json:"tiers"`
	Guidance    string                 `json:"guidance"`
	Unknown     []string               `json:"unprobed_providers,omitempty"`
}

type ProviderReport struct {
	catalog.ProviderUsage
	Windows   []WindowReport `json:"windows"`
	BudgetOK  bool           `json:"budget_ok"`
	Known     bool           `json:"known"`
	Why       string         `json:"why,omitempty"`
	AgeMinute int            `json:"age_minutes"`
}

type WindowReport struct {
	catalog.Window
	ElapsedPct float64 `json:"elapsed_pct,omitempty"`
}

const guidance = "Choose by tier, not by model: dispatch_run with tier_min (the least strength the task needs) and, optionally, tier_pref; set trivial for mechanical work so it stays on the cheap tiers. Selection prefers the strongest model with budget. A model is unavailable when its provider's 5h window is past the reserve, a longer window is ahead of pace, or it is at its concurrency limit. If nothing at the tier you need is available, defer the ticket to a later pass instead of lowering the tier."

func (d *Dispatcher) Capacity(ctx context.Context) (Report, error) {
	st, err := d.state(ctx)
	if err != nil {
		return Report{}, err
	}
	r := Report{GeneratedAt: st.Now, Lanes: map[runner.Lane]int{}, Guidance: guidance}
	if d.cat != nil {
		r.Models = d.cat.All(st)
		r.Policy = d.cat.Policy
		r.Tiers = d.cat.Tiers
	}
	for b, n := range st.Active {
		r.Lanes[runner.ClassifyLane(b)] += n
	}
	if q, err := d.store.QueuedRunCount(ctx); err == nil {
		r.Queued = q
	}
	quotas := map[string]bool{}
	if d.cat != nil {
		for _, m := range d.cat.Models {
			if m.Quota != "" {
				quotas[m.Quota] = true
			}
		}
	}
	for name := range quotas {
		u := st.Usage[name]
		if u == nil {
			r.Unknown = append(r.Unknown, name)
			continue
		}
		ok, known, why := d.cat.Budget(u, st.Now)
		pr := ProviderReport{ProviderUsage: *u, BudgetOK: ok, Known: known, Why: why, AgeMinute: int(st.Now.Sub(u.FetchedAt).Minutes())}
		for _, w := range u.Windows {
			wr := WindowReport{Window: w}
			if el, ok := w.ElapsedPct(st.Now); ok {
				wr.ElapsedPct = el
			}
			pr.Windows = append(pr.Windows, wr)
		}
		r.Providers = append(r.Providers, pr)
	}
	sort.Slice(r.Providers, func(i, j int) bool { return r.Providers[i].Provider < r.Providers[j].Provider })
	sort.Strings(r.Unknown)
	return r, nil
}

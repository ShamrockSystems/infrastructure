// Package dispatch turns "run this, at about this strength" into a backend
// spec, for every place that queues runs (MCP dispatch_run, the web UI,
// Discord /run, schedules, the orchestrate button), and reports capacity
// (get_capacity, the UI's model picker). The choosing is internal/catalog's;
// this package feeds it the database's view: quota probes and active runs.
package dispatch

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/runner"
	"shamrock.systems/projects/internal/store"
)

// Dispatcher resolves against the effective catalog: the Nix catalog
// (base, PROJECTS_MODEL_CATALOG) with the operator's overrides from the
// database laid over it (catalog.Apply). The overrides are read on every
// call, not cached: one replica, two small SELECTs, and a save applies to
// the very next dispatch, capacity report and runner claim.
type Dispatcher struct {
	store *store.Store
	base  *catalog.Catalog
	now   func() time.Time
	// loadOverrides reads the saved overrides; the store's, but for tests.
	loadOverrides func(context.Context) (catalog.Overrides, error)
}

func New(st *store.Store, cat *catalog.Catalog) *Dispatcher {
	d := &Dispatcher{store: st, base: cat, now: time.Now}
	if st != nil {
		d.loadOverrides = st.LoadCatalogOverrides
	}
	return d
}

// Catalog is the Nix catalog, without overrides. Overrides change tiers,
// concurrency and policy, never the set of model ids, so it is right for
// listing models.
func (d *Dispatcher) Catalog() *catalog.Catalog { return d.base }

// Effective is the catalog as selection sees it now, the overrides it was
// built from, and the warnings for overrides it skipped.
type Effective struct {
	Catalog   *catalog.Catalog
	Overrides catalog.Overrides
	Warnings  []string
}

type effectiveKey struct{}

// WithEffective loads the effective catalog once and pins it to the
// returned context, so a burst of calls (the runner's claim, which checks
// every queued run's model) reads the overrides once, not once per call.
func (d *Dispatcher) WithEffective(ctx context.Context) (context.Context, error) {
	e, err := d.effective(ctx)
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, effectiveKey{}, e), nil
}

// effective is the catalog pinned to ctx (WithEffective), or else the base
// with the overrides read now. With no catalog configured it is empty.
func (d *Dispatcher) effective(ctx context.Context) (*Effective, error) {
	if e, ok := ctx.Value(effectiveKey{}).(*Effective); ok && e != nil {
		return e, nil
	}
	if d.base == nil {
		return &Effective{}, nil
	}
	var o catalog.Overrides
	if d.loadOverrides != nil {
		var err error
		if o, err = d.loadOverrides(ctx); err != nil {
			return nil, fmt.Errorf("catalog overrides: %w", err)
		}
	}
	cat, warnings := d.base.Apply(o)
	return &Effective{Catalog: cat, Overrides: o, Warnings: warnings}, nil
}

// effectiveOrBase is for the callers that can't return an error: on a
// failed read they fall back to the Nix defaults, as before overrides.
func (d *Dispatcher) effectiveOrBase(ctx context.Context) *catalog.Catalog {
	e, err := d.effective(ctx)
	if err != nil {
		slog.Warn("dispatch: reading catalog overrides failed; using the Nix catalog", "err", err)
		return d.base
	}
	return e.Catalog
}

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
	if d.base == nil {
		if req.Backend == "" || req.Backend == "auto" {
			return catalog.Choice{}, fmt.Errorf("no model catalog configured: name a backend spec")
		}
		return catalog.Choice{Backend: req.Backend, Note: "no model catalog configured"}, validSpec(req.Backend)
	}
	e, err := d.effective(ctx)
	if err != nil {
		return catalog.Choice{}, err
	}
	st, err := d.state(ctx)
	if err != nil {
		return catalog.Choice{}, err
	}
	ch, err := e.Catalog.Resolve(req, st)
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
func (d *Dispatcher) ValidBackendSetting(ctx context.Context, b string) error {
	if b == "" || b == "auto" {
		return nil
	}
	if catalog.IsSpec(b) {
		return validSpec(b)
	}
	e, err := d.effective(ctx)
	if err != nil {
		return err
	}
	if _, ok := e.Catalog.ByID(b); !ok {
		return fmt.Errorf("unknown model %q", b)
	}
	return nil
}

// DefaultOrchestrator is the model id orchestrator runs default to.
func (d *Dispatcher) DefaultOrchestrator(ctx context.Context) string {
	if d.base == nil {
		return ""
	}
	return d.effectiveOrBase(ctx).Policy.Orchestrator
}

// AtCapacity reports whether a launched-run count has filled a model's
// concurrency (or the model is disabled), for the runner's claims (queued
// runs don't count there). Pin the catalog with WithEffective first when
// checking many runs.
func (d *Dispatcher) AtCapacity(ctx context.Context, backend string, launched int) bool {
	if d.base == nil {
		return false
	}
	m, ok := d.effectiveOrBase(ctx).ByBackend(backend)
	return ok && (m.Disabled || (m.MaxConcurrent > 0 && launched >= m.MaxConcurrent))
}

// TiersWithBudget is the tiers that have a model with budget now, from the
// stored usage probes and the effective catalog (capacity.changed). With no
// catalog it is empty.
func (d *Dispatcher) TiersWithBudget(ctx context.Context) ([]int, error) {
	e, err := d.effective(ctx)
	if err != nil {
		return nil, err
	}
	if e.Catalog == nil {
		return []int{}, nil
	}
	usage, err := d.store.LoadUsage(ctx)
	if err != nil {
		return nil, err
	}
	return e.Catalog.TiersWithBudget(usage, d.now()), nil
}

// Report is what get_capacity and the UI show.
type Report struct {
	GeneratedAt time.Time              `json:"generated_at"`
	Models      []catalog.Availability `json:"models"`
	Providers   []ProviderReport       `json:"providers"`
	Lanes       map[runner.Lane]int    `json:"active_runs_by_lane"`
	Queued      int                    `json:"queued_runs"`
	// Policy is what selection uses: the Nix defaults with Overrides
	// applied. Warnings name the overrides that were skipped (they no
	// longer fit the catalog) or that lift a model's concurrency above
	// its Nix default.
	Policy    catalog.Policy    `json:"policy"`
	Overrides catalog.Overrides `json:"overrides"`
	Warnings  []string          `json:"warnings"`
	Tiers     map[int]string    `json:"tiers"`
	Guidance  string            `json:"guidance"`
	Unknown   []string          `json:"unprobed_providers,omitempty"`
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

const guidance = "Choose by tier, not by model: dispatch_run with tier_min (the least strength the task needs) and, optionally, tier_pref; set trivial for mechanical work so it stays on the cheap tiers. Worker runs start at tier_pref (default tier_min) and look up; reviews and passes take the strongest model with budget. A model is unavailable when its provider's 5h window is past the reserve (unless it resets within 30m), a longer window is ahead of pace (unless it resets within 24h), or it is at its concurrency limit. If nothing at the tier you need is available, defer the ticket to a later pass instead of lowering the tier."

func (d *Dispatcher) Capacity(ctx context.Context) (Report, error) {
	e, err := d.effective(ctx)
	if err != nil {
		return Report{}, err
	}
	cat := e.Catalog
	st, err := d.state(ctx)
	if err != nil {
		return Report{}, err
	}
	r := Report{GeneratedAt: st.Now, Lanes: map[runner.Lane]int{}, Guidance: guidance, Overrides: e.Overrides, Warnings: e.Warnings}
	if r.Warnings == nil {
		r.Warnings = []string{}
	}
	if cat != nil {
		r.Models = cat.All(st)
		r.Policy = cat.Policy
		r.Tiers = cat.Tiers
	}
	for b, n := range st.Active {
		r.Lanes[runner.ClassifyLane(b)] += n
	}
	if q, err := d.store.QueuedRunCount(ctx); err == nil {
		r.Queued = q
	}
	quotas := map[string]bool{}
	if cat != nil {
		for _, m := range cat.Models {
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
		ok, known, why := cat.Budget(u, st.Now)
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

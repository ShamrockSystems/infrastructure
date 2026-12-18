package dispatch

import (
	"context"
	"errors"
	"testing"

	"shamrock.systems/projects/internal/catalog"
)

const testCatalog = `{
  "models": [
    {"id": "opus", "tier": 4, "backend": "pi:claude-bridge/claude-opus-5-5:high", "quota": "claude", "max_concurrent": 2},
    {"id": "deepseek", "tier": 2, "backend": "go:deepseek-v4.1-flash:high", "quota": "opencode-go", "max_concurrent": 3}
  ],
  "tiers": {"4": "strong", "3": "high-mid", "2": "mid", "1": "low-mid"},
  "policy": {"orchestrator": "deepseek", "reviewer_min_tier": 3}
}`

func ptr[T any](v T) *T { return &v }

// A Dispatcher without a store, reading overrides from o (or failing with
// err), counting the reads.
func stub(t *testing.T, o *catalog.Overrides, err *error) (*Dispatcher, *int) {
	t.Helper()
	cat, perr := catalog.Parse([]byte(testCatalog))
	if perr != nil {
		t.Fatal(perr)
	}
	d := New(nil, cat)
	reads := 0
	d.loadOverrides = func(context.Context) (catalog.Overrides, error) {
		reads++
		if *err != nil {
			return catalog.Overrides{}, *err
		}
		return *o, nil
	}
	return d, &reads
}

func TestOverridesReadPerCall(t *testing.T) {
	ctx := context.Background()
	var o catalog.Overrides
	var loadErr error
	d, reads := stub(t, &o, &loadErr)

	if got := d.DefaultOrchestrator(ctx); got != "deepseek" {
		t.Fatalf("default orchestrator %q", got)
	}
	if d.AtCapacity(ctx, "pi:claude-bridge/claude-opus-5-5:high", 1) || !d.AtCapacity(ctx, "pi:claude-bridge/claude-opus-5-5:high", 2) {
		t.Fatal("opus limit 2 from Nix")
	}

	// A save shows at the next call, with no new Dispatcher.
	o = catalog.Overrides{
		Policy: catalog.PolicyOverride{Orchestrator: ptr("opus")},
		Models: map[string]catalog.ModelOverride{"opus": {MaxConcurrent: ptr(1)}},
	}
	if got := d.DefaultOrchestrator(ctx); got != "opus" {
		t.Fatalf("overridden orchestrator %q", got)
	}
	if !d.AtCapacity(ctx, "pi:claude-bridge/claude-opus-5-5:high", 1) {
		t.Fatal("opus limit lowered to 1")
	}
	if d.AtCapacity(ctx, "qwen:high", 99) {
		t.Fatal("a backend outside the catalog has no limit")
	}
	if err := d.ValidBackendSetting(ctx, "opus"); err != nil {
		t.Fatal(err)
	}
	if err := d.ValidBackendSetting(ctx, "sonnet"); err == nil {
		t.Fatal("unknown model accepted")
	}
	if d.Catalog().Policy.Orchestrator != "deepseek" {
		t.Fatal("Catalog() must stay the Nix catalog")
	}

	// Pinned: one read for any number of checks.
	*reads = 0
	pinned, err := d.WithEffective(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		d.AtCapacity(pinned, "go:deepseek-v4.1-flash:high", i)
	}
	if *reads != 1 {
		t.Fatalf("%d override reads for one pinned claim", *reads)
	}
	o = catalog.Overrides{}
	if !d.AtCapacity(pinned, "pi:claude-bridge/claude-opus-5-5:high", 1) {
		t.Fatal("a pinned context must keep the catalog it was pinned with")
	}

	o = catalog.Overrides{Models: map[string]catalog.ModelOverride{"opus": {Disabled: ptr(true)}}}
	if !d.AtCapacity(ctx, "pi:claude-bridge/claude-opus-5-5:high", 0) {
		t.Fatal("a disabled model must not launch queued runs")
	}

	// A failed read: the claim errors; callers without an error fall back
	// to Nix.
	o = catalog.Overrides{Models: map[string]catalog.ModelOverride{"opus": {MaxConcurrent: ptr(1)}}}
	loadErr = errors.New("db down")
	if _, err := d.WithEffective(ctx); err == nil {
		t.Fatal("WithEffective hid a failed read")
	}
	if d.AtCapacity(ctx, "pi:claude-bridge/claude-opus-5-5:high", 1) {
		t.Fatal("fallback must be the Nix limit of 2")
	}
	if got := d.DefaultOrchestrator(ctx); got != "deepseek" {
		t.Fatalf("fallback orchestrator %q", got)
	}
	if err := d.ValidBackendSetting(ctx, "opus"); err == nil {
		t.Fatal("ValidBackendSetting hid a failed read")
	}
}

func TestNoCatalog(t *testing.T) {
	ctx := context.Background()
	d := New(nil, nil)
	d.loadOverrides = func(context.Context) (catalog.Overrides, error) {
		t.Fatal("no catalog, nothing to override")
		return catalog.Overrides{}, nil
	}
	if d.DefaultOrchestrator(ctx) != "" || d.AtCapacity(ctx, "qwen:high", 5) {
		t.Fatal("no catalog")
	}
	if _, err := d.WithEffective(ctx); err != nil {
		t.Fatal(err)
	}
}

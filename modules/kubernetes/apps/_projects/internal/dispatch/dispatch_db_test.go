package dispatch_test

// Runs against a real PostgreSQL when PROJECTS_TEST_DATABASE_URL is set
// (a throwaway database: it migrates it and writes to it).
//
// go test ./... runs packages in parallel, and the lifecycle test
// migrates the same database: two migrations of an empty database at once
// collide. So this test makes its own database beside it when it may
// (CREATE DATABASE), and drops it after. Where it may not, it shares the
// database, and then uses model ids and backends the lifecycle test's
// catalog doesn't, and a reserve override (88%) that leaves its claude
// checks (90% and 10% used) as they are, and resets the overrides when
// done.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/store"
)

func ptr[T any](v T) *T { return &v }

func TestCatalogOverridesAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	var opID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE subject = 'op'`).Scan(&opID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.ResetCatalogOverrides(context.Background(), "") })

	cat, err := catalog.Parse([]byte(`{
	  "models": [
	    {"id": "ovr-strong", "tier": 4, "backend": "qwen4:high", "quota": "ovr-quota", "max_concurrent": 1},
	    {"id": "ovr-mid", "tier": 2, "backend": "qwen9b:high", "max_concurrent": 2}
	  ],
	  "tiers": {"4": "strong", "3": "high-mid", "2": "mid", "1": "low-mid"},
	  "policy": {"orchestrator": "ovr-mid", "reserve_5h_pct": 80, "pace_slack_pct": 10}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	dp := dispatch.New(st, cat)
	reset := time.Now().Add(2 * time.Hour)
	if err := st.SaveUsage(ctx, []catalog.ProviderUsage{{Provider: "ovr-quota", FetchedAt: time.Now(), Windows: []catalog.Window{{Name: "5h", UsedPct: 85, ResetsAt: &reset}}}}); err != nil {
		t.Fatal(err)
	}

	// Nix defaults: ovr-strong is past its 80% reserve.
	if err := st.ResetCatalogOverrides(ctx, ""); err != nil {
		t.Fatal(err)
	}
	ch, err := dp.Resolve(ctx, catalog.Request{Role: "worker"})
	if err != nil || ch.ModelID != "ovr-mid" {
		t.Fatalf("defaults: %+v %v", ch, err)
	}
	if dp.AtCapacity(ctx, "qwen9b:high", 1) {
		t.Fatal("ovr-mid's Nix limit is 2")
	}

	// Save overrides: the same Dispatcher sees them at once.
	saved := catalog.Overrides{
		Policy: catalog.PolicyOverride{Reserve5hPct: ptr(88.0), PaceSlackPct: ptr(0.0), Orchestrator: ptr("ovr-strong")},
		Models: map[string]catalog.ModelOverride{
			"ovr-mid":  {MaxConcurrent: ptr(1), Disabled: ptr(true)},
			"ovr-gone": {Tier: ptr(3)}, // a model Nix no longer lists
		},
	}
	before := time.Now().Add(-time.Minute)
	if err := st.ReplaceCatalogOverrides(ctx, saved, opID); err != nil {
		t.Fatal(err)
	}
	ch, err = dp.Resolve(ctx, catalog.Request{Role: "worker"})
	if err != nil || ch.ModelID != "ovr-strong" {
		t.Fatalf("reserve raised to 88%%: %+v %v", ch, err)
	}
	if ch, err := dp.Resolve(ctx, catalog.Request{Role: "orchestrator"}); err != nil || ch.ModelID != "ovr-strong" {
		t.Fatalf("orchestrator override: %+v %v", ch, err)
	}
	if _, err := dp.Resolve(ctx, catalog.Request{Backend: "ovr-mid"}); err == nil || !strings.Contains(err.Error(), "disabled by operator") {
		t.Fatalf("disabled model by id: %v", err)
	}
	if _, err := dp.Resolve(ctx, catalog.Request{Backend: "qwen9b:high"}); err == nil || !strings.Contains(err.Error(), "disabled by operator") {
		t.Fatalf("disabled model by spec: %v", err)
	}
	if dp.DefaultOrchestrator(ctx) != "ovr-strong" {
		t.Fatal("DefaultOrchestrator ignores the override")
	}
	if !dp.AtCapacity(ctx, "qwen9b:high", 1) {
		t.Fatal("ovr-mid lowered to 1")
	}
	pinned, err := dp.WithEffective(ctx)
	if err != nil || !dp.AtCapacity(pinned, "qwen9b:high", 1) {
		t.Fatalf("pinned claim: %v", err)
	}
	rep, err := dp.Capacity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Policy.Reserve5hPct != 88 || rep.Policy.PaceSlackPct != 0 || rep.Policy.Orchestrator != "ovr-strong" {
		t.Fatalf("report policy is not the effective one: %+v", rep.Policy)
	}
	if rep.Overrides.Policy.Reserve5hPct == nil || rep.Overrides.Policy.ReviewerMinTier != nil || rep.Overrides.Models["ovr-mid"].MaxConcurrent == nil {
		t.Fatalf("report overrides: %+v", rep.Overrides)
	}
	if len(rep.Warnings) != 1 {
		t.Fatalf("report warnings (want the orphan's): %v", rep.Warnings)
	}
	for _, m := range rep.Models {
		if m.ID == "ovr-mid" && m.MaxConcurrent != 1 {
			t.Fatalf("report models: %+v", m)
		}
		if m.ID == "ovr-mid" && (!m.Disabled || m.Available || !strings.Contains(m.Why, "disabled by operator")) {
			t.Fatalf("report disabled model: %+v", m)
		}
	}
	for _, p := range rep.Providers {
		if p.Provider == "ovr-quota" && !p.BudgetOK {
			t.Fatalf("provider budget ignores the reserve override: %+v", p)
		}
	}

	// Who and when are recorded.
	got, err := st.LoadCatalogOverrides(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got.Policy.UpdatedBy != opID || got.Policy.UpdatedAt == nil || got.Policy.UpdatedAt.Before(before) {
		t.Fatalf("policy updated_by/at: %+v", got.Policy)
	}
	if got.Policy.PaceSlackPct == nil || *got.Policy.PaceSlackPct != 0 {
		t.Fatalf("pace_slack_pct 0 must round-trip as set: %+v", got.Policy)
	}
	if m := got.Models["ovr-mid"]; m.UpdatedBy != opID || m.UpdatedAt == nil || m.Tier != nil || *m.MaxConcurrent != 1 || m.Disabled == nil || !*m.Disabled {
		t.Fatalf("model row: %+v", m)
	}

	// Replacing drops what the new document leaves out, and keeps who last
	// changed an unchanged row.
	if err := st.ReplaceCatalogOverrides(ctx, catalog.Overrides{
		Policy: saved.Policy,
		Models: map[string]catalog.ModelOverride{"ovr-mid": {MaxConcurrent: ptr(1)}},
	}, ""); err != nil {
		t.Fatal(err)
	}
	got, err = st.LoadCatalogOverrides(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Models["ovr-gone"]; ok || len(got.Models) != 1 {
		t.Fatalf("replace kept a dropped row: %+v", got.Models)
	}
	if got.Models["ovr-mid"].Disabled != nil {
		t.Fatalf("replace kept the dropped disabled override: %+v", got.Models["ovr-mid"])
	}
	if got.Policy.UpdatedBy != opID || got.Models["ovr-mid"].UpdatedBy != opID {
		t.Fatalf("an unchanged row lost its author: %+v", got)
	}
	// Explicit disabled false round-trips too and re-enables the model.
	if err := st.ReplaceCatalogOverrides(ctx, catalog.Overrides{Models: map[string]catalog.ModelOverride{
		"ovr-mid": {Disabled: ptr(false)},
	}}, opID); err != nil {
		t.Fatal(err)
	}
	got, err = st.LoadCatalogOverrides(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if m := got.Models["ovr-mid"]; m.Disabled == nil || *m.Disabled || m.Tier != nil || m.MaxConcurrent != nil {
		t.Fatalf("explicit disabled false row: %+v", m)
	}
	if ch, err := dp.Resolve(ctx, catalog.Request{Backend: "ovr-mid"}); err != nil || ch.ModelID != "ovr-mid" {
		t.Fatalf("re-enabled model: %+v %v", ch, err)
	}

	// The database's checks back up Validate.
	if err := st.ReplaceCatalogOverrides(ctx, catalog.Overrides{Models: map[string]catalog.ModelOverride{"ovr-mid": {MaxConcurrent: ptr(0)}}}, opID); err == nil {
		t.Fatal("max_concurrent 0 stored")
	}

	// Reset: back to Nix, recording who did it.
	if err := st.ResetCatalogOverrides(ctx, opID); err != nil {
		t.Fatal(err)
	}
	got, err = st.LoadCatalogOverrides(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsZero() || got.Policy.UpdatedBy != opID || len(got.Models) != 0 {
		t.Fatalf("after reset: %+v", got)
	}
	if ch, err := dp.Resolve(ctx, catalog.Request{Role: "worker", TierMin: 4}); !errors.Is(err, catalog.ErrNoCapacity) {
		t.Fatalf("reset must restore the 80%% reserve: %+v %v", ch, err)
	}
	if dp.AtCapacity(ctx, "qwen9b:high", 1) || dp.DefaultOrchestrator(ctx) != "ovr-mid" {
		t.Fatal("reset must restore the Nix limit and orchestrator")
	}
	rep, err = dp.Capacity(ctx)
	if err != nil || rep.Policy != cat.Policy || len(rep.Warnings) != 0 || rep.Overrides.Policy.IsSet() {
		t.Fatalf("report after reset: %+v %v", rep, err)
	}
}

// ownDatabase connects to a fresh database made beside url's, or to url's
// own when that can't be done.
func ownDatabase(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	shared, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("projects_test_overrides_%d", time.Now().UnixNano())
	if _, err := shared.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Logf("sharing the test database (CREATE DATABASE: %v)", err)
		t.Cleanup(shared.Close)
		return shared
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = shared.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name)
		shared.Close()
	})
	return pool
}

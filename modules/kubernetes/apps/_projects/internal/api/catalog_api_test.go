package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/model"
)

const catalogAPITestCatalog = `{
  "models": [
    {"id": "alpha", "label": "Alpha", "tier": 4, "backend": "alpha:high", "quota": "claude", "max_concurrent": 2},
    {"id": "beta", "label": "Beta", "tier": 2, "backend": "beta:high", "quota": "opencode-go", "max_concurrent": 3},
    {"id": "gamma", "label": "Gamma", "tier": 1, "backend": "gamma:high", "max_concurrent": 1}
  ],
  "tiers": {"4": "strong", "3": "high-mid", "2": "mid", "1": "low-mid"},
  "policy": {"orchestrator": "beta", "reviewer_min_tier": 3, "trivial_max_tier": 2, "reserve_5h_pct": 80, "pace_slack_pct": 10}
}`

type fakeCatalogStore struct {
	overrides   catalog.Overrides
	replaced    bool
	replacedBy  string
	reset       bool
	resetBy     string
	loads       int
	replaceErrs error
	resetErrs   error
}

func (f *fakeCatalogStore) LoadCatalogOverrides(context.Context) (catalog.Overrides, error) {
	f.loads++
	return f.overrides, nil
}

func (f *fakeCatalogStore) ReplaceCatalogOverrides(_ context.Context, o catalog.Overrides, by string) error {
	if f.replaceErrs != nil {
		return f.replaceErrs
	}
	f.overrides = o
	f.replaced = true
	f.replacedBy = by
	return nil
}

func (f *fakeCatalogStore) ResetCatalogOverrides(_ context.Context, by string) error {
	if f.resetErrs != nil {
		return f.resetErrs
	}
	f.overrides = catalog.Overrides{}
	f.reset = true
	f.resetBy = by
	return nil
}

func catalogAPIServer(t *testing.T, fs *fakeCatalogStore) *UIServer {
	t.Helper()
	cat, err := catalog.Parse([]byte(catalogAPITestCatalog))
	if err != nil {
		t.Fatal(err)
	}
	return &UIServer{
		dispatch:     dispatch.New(nil, cat),
		catalogStore: fs,
	}
}

func catalogAPICallers() (readOnly, canManage auth.Caller) {
	operator := model.VirtualRole{Name: "operator", Capabilities: []string{model.CapProjectManage}}
	budgeter := model.VirtualRole{Name: "budgeter", Special: true, Capabilities: []string{model.CapBudgetManage}}
	readOnly = auth.Caller{
		Principal: model.Principal{ID: "p-reader", DisplayName: "Reader"},
		Role:      operator,
	}
	canManage = auth.Caller{
		Principal:    model.Principal{ID: "p-budget", DisplayName: "Budget Admin"},
		Role:         operator,
		ExtraCaps:    budgeter.Capabilities,
		SpecialRoles: []string{budgeter.Name},
	}
	return readOnly, canManage
}

func callJSON(t *testing.T, fn func(http.ResponseWriter, *http.Request, auth.Caller), method, path, body string, c auth.Caller) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	fn(rec, req, c)
	return rec
}

func ptr[T any](v T) *T { return &v }

func TestCatalogAPIGet(t *testing.T) {
	updated := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	fs := &fakeCatalogStore{overrides: catalog.Overrides{
		Policy: catalog.PolicyOverride{
			Reserve5hPct: ptr(95.0),
			UpdatedBy:    "p-budget",
			UpdatedAt:    &updated,
		},
		Models: map[string]catalog.ModelOverride{
			"alpha":   {Tier: ptr(2), UpdatedBy: "p-budget", UpdatedAt: &updated},
			"beta":    {Disabled: ptr(true)},
			"orphan":  {Tier: ptr(3)},
			"gamma":   {MaxConcurrent: ptr(4)},
			"missing": {MaxConcurrent: ptr(1)},
		},
	}}
	s := catalogAPIServer(t, fs)
	reader, manager := catalogAPICallers()

	rec := callJSON(t, s.handleGetCatalog, http.MethodGet, "/api/v1/catalog", "", reader)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET as reader = %d %s", rec.Code, rec.Body.String())
	}
	var view CatalogView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode GET: %v (%s)", err, rec.Body.String())
	}
	if view.Defaults.Policy.Reserve5hPct != 80 || view.Defaults.Policy.Orchestrator != "beta" {
		t.Fatalf("defaults policy = %+v", view.Defaults.Policy)
	}
	if len(view.Defaults.Models) != 3 || len(view.Effective.Models) != 3 {
		t.Fatalf("defaults/effective models = %d/%d", len(view.Defaults.Models), len(view.Effective.Models))
	}
	if view.Overrides.Policy.Reserve5hPct == nil || *view.Overrides.Policy.Reserve5hPct != 95 {
		t.Fatalf("overrides policy = %+v", view.Overrides.Policy)
	}
	if view.Overrides.Policy.UpdatedBy != "p-budget" || view.Overrides.Policy.UpdatedAt == nil {
		t.Fatalf("overrides metadata = %+v", view.Overrides.Policy)
	}
	if m := view.Overrides.Models["alpha"]; m.Tier == nil || *m.Tier != 2 || m.UpdatedBy != "p-budget" || m.UpdatedAt == nil {
		t.Fatalf("alpha override = %+v", m)
	}
	if view.Effective.Policy.Reserve5hPct != 95 {
		t.Fatalf("effective policy = %+v", view.Effective.Policy)
	}
	if a, ok := effectiveModel(view.Effective.Models, "alpha"); !ok || a.Tier != 2 {
		t.Fatalf("effective alpha = %+v ok=%v", a, ok)
	}
	if b := view.Overrides.Models["beta"]; b.Disabled == nil || !*b.Disabled {
		t.Fatalf("beta disabled override = %+v", b)
	}
	if b, ok := effectiveModel(view.Effective.Models, "beta"); !ok || !b.Disabled {
		t.Fatalf("effective beta should be disabled: %+v ok=%v", b, ok)
	}
	if !strings.Contains(rec.Body.String(), `"disabled":false`) {
		t.Fatalf("GET must expose disabled state on defaults/effective models: %s", rec.Body.String())
	}
	if len(view.Tiers) != 4 || view.Tiers[4] != "strong" {
		t.Fatalf("tiers = %+v", view.Tiers)
	}
	if len(view.Warnings) != 3 {
		t.Fatalf("warnings = %v", view.Warnings)
	}
	allWarnings := strings.Join(view.Warnings, "\n")
	if !strings.Contains(allWarnings, "orphan") || !strings.Contains(allWarnings, "missing") {
		t.Fatalf("missing orphan warnings: %v", view.Warnings)
	}
	if !strings.Contains(allWarnings, "above its Nix default") {
		t.Fatalf("missing max_concurrent warning: %v", view.Warnings)
	}
	if view.CanEdit {
		t.Fatal("reader can_edit = true")
	}

	rec = callJSON(t, s.handleGetCatalog, http.MethodGet, "/api/v1/catalog", "", manager)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET as manager = %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.CanEdit {
		t.Fatal("manager can_edit = false")
	}
}

func effectiveModel(ms []catalog.Model, id string) (catalog.Model, bool) {
	for _, m := range ms {
		if m.ID == id {
			return m, true
		}
	}
	return catalog.Model{}, false
}

func TestCatalogAPIPut(t *testing.T) {
	fs := &fakeCatalogStore{}
	s := catalogAPIServer(t, fs)
	reader, manager := catalogAPICallers()

	body := `{"policy":{"pace_slack_pct":0},"models":{"alpha":{"tier":2},"beta":{"disabled":true}}}`
	rec := callJSON(t, s.handlePutCatalogOverrides, http.MethodPut, "/api/v1/catalog/overrides", body, reader)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("PUT without budget:manage = %d %s, want 403", rec.Code, rec.Body.String())
	}
	if fs.replaced {
		t.Fatal("forbidden PUT reached the store")
	}

	rec = callJSON(t, s.handlePutCatalogOverrides, http.MethodPut, "/api/v1/catalog/overrides", body, manager)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT with budget:manage = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if !fs.replaced || fs.replacedBy != "p-budget" {
		t.Fatalf("PUT store call: replaced=%v by=%q", fs.replaced, fs.replacedBy)
	}
	if fs.overrides.Policy.Reserve5hPct != nil {
		t.Fatalf("absent reserve_5h_pct must stay nil: %+v", fs.overrides.Policy)
	}
	if fs.overrides.Policy.PaceSlackPct == nil || *fs.overrides.Policy.PaceSlackPct != 0 {
		t.Fatalf("pace_slack_pct 0 must be stored: %+v", fs.overrides.Policy)
	}
	if m := fs.overrides.Models["alpha"]; m.Tier == nil || *m.Tier != 2 || m.MaxConcurrent != nil {
		t.Fatalf("alpha override = %+v", m)
	}
	if m := fs.overrides.Models["beta"]; m.Disabled == nil || !*m.Disabled {
		t.Fatalf("beta disabled override = %+v", m)
	}
	var view CatalogView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.CanEdit || view.Effective.Policy.PaceSlackPct != 0 {
		t.Fatalf("PUT response = %+v", view)
	}
	if b, ok := effectiveModel(view.Effective.Models, "beta"); !ok || !b.Disabled {
		t.Fatalf("PUT effective beta = %+v ok=%v", b, ok)
	}

	// Explicit false round-trips as an override (pointer non-nil, false).
	fs.replaced = false
	rec = callJSON(t, s.handlePutCatalogOverrides, http.MethodPut, "/api/v1/catalog/overrides", `{"models":{"beta":{"disabled":false}}}`, manager)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT disabled false = %d %s", rec.Code, rec.Body.String())
	}
	if m := fs.overrides.Models["beta"]; m.Disabled == nil || *m.Disabled {
		t.Fatalf("beta explicit enabled override = %+v", m)
	}
	view = CatalogView{}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if b, ok := effectiveModel(view.Effective.Models, "beta"); !ok || b.Disabled {
		t.Fatalf("PUT disabled false effective beta = %+v ok=%v", b, ok)
	}

	// Null explicitly clears a field too, and the base catalog's Validate
	// rejects unknown models and out-of-range values with a reason.
	fs.replaced = false
	rec = callJSON(t, s.handlePutCatalogOverrides, http.MethodPut, "/api/v1/catalog/overrides", `{"policy":{"reserve_5h_pct":null,"pace_slack_pct":0},"models":{"alpha":{"tier":null}}}`, manager)
	if rec.Code != http.StatusOK || fs.overrides.Policy.Reserve5hPct != nil || fs.overrides.Policy.PaceSlackPct == nil {
		t.Fatalf("PUT nulls = %d %s overrides=%+v", rec.Code, rec.Body.String(), fs.overrides)
	}

	for name, bad := range map[string]string{
		"unknown model":          `{"models":{"nope":{"tier":2}}}`,
		"unknown disabled model": `{"models":{"nope":{"disabled":true}}}`,
		"disabled not bool":      `{"models":{"alpha":{"disabled":"yes"}}}`,
		"unknown orchestrator":   `{"policy":{"orchestrator":"nope"}}`,
		"tier out of range":      `{"models":{"alpha":{"tier":7}}}`,
		"max_concurrent 0":       `{"models":{"alpha":{"max_concurrent":0}}}`,
		"reserve 0":              `{"policy":{"reserve_5h_pct":0}}`,
		"malformed json":         `{"policy":`,
	} {
		fs.replaced = false
		rec = callJSON(t, s.handlePutCatalogOverrides, http.MethodPut, "/api/v1/catalog/overrides", bad, manager)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: PUT = %d %s, want 400", name, rec.Code, rec.Body.String())
		}
		if name != "malformed json" && !strings.Contains(rec.Body.String(), "error") {
			t.Errorf("%s: 400 body has no reason: %s", name, rec.Body.String())
		}
		if fs.replaced {
			t.Errorf("%s: invalid PUT reached the store", name)
		}
	}
}

func TestCatalogAPIDelete(t *testing.T) {
	fs := &fakeCatalogStore{overrides: catalog.Overrides{
		Policy: catalog.PolicyOverride{Reserve5hPct: ptr(90.0)},
	}}
	s := catalogAPIServer(t, fs)
	reader, manager := catalogAPICallers()

	rec := callJSON(t, s.handleDeleteCatalogOverrides, http.MethodDelete, "/api/v1/catalog/overrides", "", reader)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("DELETE without budget:manage = %d %s, want 403", rec.Code, rec.Body.String())
	}
	if fs.reset {
		t.Fatal("forbidden DELETE reached the store")
	}

	rec = callJSON(t, s.handleDeleteCatalogOverrides, http.MethodDelete, "/api/v1/catalog/overrides", "", manager)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE with budget:manage = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if !fs.reset || fs.resetBy != "p-budget" {
		t.Fatalf("DELETE store call: reset=%v by=%q", fs.reset, fs.resetBy)
	}
	var view CatalogView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.Overrides.IsZero() || view.Effective.Policy.Reserve5hPct != 80 || !view.CanEdit {
		t.Fatalf("DELETE response = %+v", view)
	}
}

// The runner learns a run's cache_ttl (INFRA-37-D) from claims and
// heartbeats: the Nix catalog's value by backend, nil when the backend
// isn't in the catalog or its model has none.
func TestWithCacheTTL(t *testing.T) {
	cat, err := catalog.Parse([]byte(strings.Replace(catalogAPITestCatalog,
		`"backend": "alpha:high",`, `"backend": "alpha:high", "cache_ttl": "5m",`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	s := &InternalServer{dispatch: dispatch.New(nil, cat)}
	run := model.AgentRun{Backend: "alpha:high"}
	s.withCacheTTL(&run)
	if run.CacheTTLSeconds == nil || *run.CacheTTLSeconds != 300 {
		t.Fatalf("alpha cache_ttl_seconds = %v", run.CacheTTLSeconds)
	}
	for _, b := range []string{"beta:high", "pi:unknown"} {
		run := model.AgentRun{Backend: b}
		s.withCacheTTL(&run)
		if run.CacheTTLSeconds != nil {
			t.Fatalf("%s: cache_ttl_seconds = %d, want unset", b, *run.CacheTTLSeconds)
		}
	}
}

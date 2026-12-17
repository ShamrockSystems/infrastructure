package api

// Runs against a real PostgreSQL when PROJECTS_TEST_DATABASE_URL is set
// (an empty, throwaway database like the other *_db_test.go suites). It
// makes its own database beside it when it may (CREATE DATABASE) so it can
// run beside the other packages' DB tests.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

type fakeWorkloadVerifier struct{}

func (fakeWorkloadVerifier) VerifyWorkload(context.Context, string) (string, string, string, error) {
	return "https://id.example/realms/x", "workload:herdr", "herdr", nil
}

func ownSpecialRolesTestDatabase(t *testing.T, ctx context.Context, url string) *pgxpool.Pool {
	t.Helper()
	shared, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("projects_test_special_roles_%d", time.Now().UnixNano())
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

func TestSpecialRolesAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownSpecialRolesTestDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	seedCfg := db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}
	if err := db.SeedDefaults(ctx, pool, seedCfg); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)

	// Seeded role shape: budgeter is special with only budget:manage;
	// operator does not gain it.
	budgeter, err := st.GetVirtualRole(ctx, "budgeter")
	if err != nil {
		t.Fatalf("get budgeter: %v", err)
	}
	if !budgeter.Special || !slices.Equal(budgeter.Capabilities, []string{model.CapBudgetManage}) {
		t.Fatalf("budgeter seed = special %v caps %v", budgeter.Special, budgeter.Capabilities)
	}
	operator, err := st.GetVirtualRole(ctx, "operator")
	if err != nil {
		t.Fatalf("get operator: %v", err)
	}
	if operator.Special || slices.Contains(operator.Capabilities, model.CapBudgetManage) {
		t.Fatalf("operator seed = special %v caps %v", operator.Special, operator.Capabilities)
	}

	var opID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE subject = 'op'`).Scan(&opID); err != nil {
		t.Fatal(err)
	}
	specials, err := st.ListGlobalSpecialRoles(ctx, opID)
	if err != nil || len(specials) != 1 || specials[0].Name != "budgeter" {
		t.Fatalf("operator special roles: %+v err=%v", specials, err)
	}

	// HighestHumanRole never picks a special role, either when an ordinary
	// role is present or when only a special role is bound.
	if role, err := st.HighestHumanRole(ctx, opID); err != nil || role.Name != "operator" {
		t.Fatalf("operator highest role: %+v err=%v", role, err)
	}
	onlySpecial, err := st.CreatePrincipal(ctx, model.Principal{
		Kind: model.PrincipalHuman, Issuer: seedCfg.Issuer, Subject: "special-only",
		DisplayName: "Special Only", TrustTier: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.BindPrincipalRole(ctx, onlySpecial.ID, "budgeter", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.HighestHumanRole(ctx, onlySpecial.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("highest role with only special bound: %v", err)
	}
	ok, err := st.CanAssumeRole(ctx, onlySpecial.ID, "budgeter", nil)
	if err != nil || ok {
		t.Fatalf("CanAssumeRole accepted special role: ok=%v err=%v", ok, err)
	}

	// Re-seeding restores the operator's budgeter binding after removal,
	// like the operator binding.
	var opBudgetBindingID string
	if err := pool.QueryRow(ctx, `
		SELECT id FROM principal_role_bindings
		WHERE principal_id = $1 AND role_name = 'budgeter' AND project_id IS NULL
	`, opID).Scan(&opBudgetBindingID); err != nil {
		t.Fatalf("operator budgeter binding: %v", err)
	}
	if _, err := st.DeleteRoleBinding(ctx, opBudgetBindingID); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, seedCfg); err != nil {
		t.Fatal(err)
	}
	if specials, err := st.ListGlobalSpecialRoles(ctx, opID); err != nil || len(specials) != 1 {
		t.Fatalf("re-seed did not restore operator budgeter: %+v err=%v", specials, err)
	}

	// STS assume refuses the special role even when it is bound globally to
	// the workload.
	var herdrID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE azp = 'herdr'`).Scan(&herdrID); err != nil {
		t.Fatal(err)
	}
	if err := st.BindPrincipalRole(ctx, herdrID, "budgeter", nil); err != nil {
		t.Fatal(err)
	}
	signer := auth.NewTokenSigner([]byte("0123456789abcdef0123456789abcdef"))
	internal := NewInternalServer(st, fakeWorkloadVerifier{}, signer, nil, nil, nil)
	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer fake")
		rec := httptest.NewRecorder()
		if path == "/v1/sts/assume" {
			internal.handleSTSAssume(rec, req)
		}
		return rec
	}
	if rec := post("/v1/sts/assume", `{"role":"worker"}`); rec.Code != http.StatusOK {
		t.Fatalf("worker assume should succeed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post("/v1/sts/assume", `{"role":"budgeter"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("special role assume = %d %s, want 403", rec.Code, rec.Body.String())
	} else if !strings.Contains(rec.Body.String(), "special") {
		t.Fatalf("special role refusal body = %s", rec.Body.String())
	}

	// Binding and unbinding the special role needs budget:manage, not just
	// project:manage, and project-scoped special bindings are rejected.
	target, err := st.CreatePrincipal(ctx, model.Principal{
		Kind: model.PrincipalHuman, Issuer: seedCfg.Issuer, Subject: "binding-target",
		DisplayName: "Binding Target", TrustTier: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	ui := &UIServer{store: st}
	operatorCaller := auth.Caller{
		Principal: model.Principal{ID: opID, DisplayName: "Operator"},
		Role:      operator,
	}
	budgetCaller := auth.Caller{
		Principal:    operatorCaller.Principal,
		Role:         operatorCaller.Role,
		ExtraCaps:    []string{model.CapBudgetManage},
		SpecialRoles: []string{"budgeter"},
	}
	createBinding := func(c auth.Caller, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/bindings", bytes.NewBufferString(body))
		rec := httptest.NewRecorder()
		ui.handleCreateBinding(rec, req, c)
		return rec
	}
	payload := fmt.Sprintf(`{"principal_id":%q,"role_name":"budgeter"}`, target.ID)
	if rec := createBinding(operatorCaller, payload); rec.Code != http.StatusForbidden {
		t.Fatalf("binding special role without budget:manage = %d %s, want 403", rec.Code, rec.Body.String())
	}
	if specials, _ := st.ListGlobalSpecialRoles(ctx, target.ID); len(specials) != 0 {
		t.Fatalf("forbidden binding was created: %+v", specials)
	}
	if rec := createBinding(budgetCaller, fmt.Sprintf(`{"principal_id":%q,"role_name":"budgeter","project_id":"some-project"}`, target.ID)); rec.Code != http.StatusBadRequest {
		t.Fatalf("project-scoped special binding = %d %s, want 400", rec.Code, rec.Body.String())
	}
	if rec := createBinding(budgetCaller, payload); rec.Code != http.StatusCreated {
		t.Fatalf("binding special role with budget:manage = %d %s, want 201", rec.Code, rec.Body.String())
	}
	if specials, err := st.ListGlobalSpecialRoles(ctx, target.ID); err != nil || len(specials) != 1 || specials[0].Name != "budgeter" {
		t.Fatalf("target special roles after bind: %+v err=%v", specials, err)
	}

	bindings, err := st.ListRoleBindings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var targetBinding model.PrincipalRoleBinding
	for _, b := range bindings {
		if b.PrincipalID == target.ID && b.RoleName == "budgeter" {
			targetBinding = b
			break
		}
	}
	if targetBinding.ID == "" {
		t.Fatal("target budgeter binding not found")
	}
	deleteBinding := func(c auth.Caller) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/bindings/"+targetBinding.ID, nil)
		req.SetPathValue("id", targetBinding.ID)
		rec := httptest.NewRecorder()
		ui.handleDeleteBinding(rec, req, c)
		return rec
	}
	if rec := deleteBinding(operatorCaller); rec.Code != http.StatusForbidden {
		t.Fatalf("unbinding special role without budget:manage = %d %s, want 403", rec.Code, rec.Body.String())
	}
	if specials, _ := st.ListGlobalSpecialRoles(ctx, target.ID); len(specials) != 1 {
		t.Fatalf("forbidden unbind removed the binding: %+v", specials)
	}
	if rec := deleteBinding(budgetCaller); rec.Code != http.StatusOK {
		t.Fatalf("unbinding special role with budget:manage = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if specials, _ := st.ListGlobalSpecialRoles(ctx, target.ID); len(specials) != 0 {
		t.Fatalf("binding remained after unbind: %+v", specials)
	}
}

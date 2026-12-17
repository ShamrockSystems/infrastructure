package db

import (
	"slices"
	"testing"

	"shamrock.systems/projects/internal/model"
)

func TestDefaultVirtualRolesBudgeter(t *testing.T) {
	roles := map[string]model.VirtualRole{}
	for _, r := range defaultVirtualRoles() {
		roles[r.Name] = r
	}

	budgeter, ok := roles["budgeter"]
	if !ok {
		t.Fatal("budgeter role missing from seed")
	}
	if !budgeter.Special {
		t.Fatal("budgeter seed must be special")
	}
	if !slices.Equal(budgeter.Capabilities, []string{model.CapBudgetManage}) {
		t.Fatalf("budgeter capabilities = %v, want only %s", budgeter.Capabilities, model.CapBudgetManage)
	}
	for name, r := range roles {
		if name == "budgeter" {
			continue
		}
		if r.Special {
			t.Fatalf("role %q unexpectedly special", name)
		}
		if slices.Contains(r.Capabilities, model.CapBudgetManage) {
			t.Fatalf("role %q unexpectedly holds %s", name, model.CapBudgetManage)
		}
	}
}

func TestDefaultVirtualRolesTicketCreate(t *testing.T) {
	roles := map[string]model.VirtualRole{}
	for _, r := range defaultVirtualRoles() {
		roles[r.Name] = r
	}

	orch, ok := roles["orchestrator"]
	if !ok {
		t.Fatal("orchestrator role missing from seed")
	}
	if !slices.Contains(orch.Capabilities, model.CapTicketCreate) {
		t.Fatal("orchestrator seed lacks ticket:create")
	}
	for _, status := range model.AllStatuses {
		want := status == model.StatusTriage || status == model.StatusBacklog || status == model.StatusReady
		if got := slices.Contains(orch.AllowedCreateStatuses, status); got != want {
			t.Fatalf("orchestrator create in %q: got %v, want %v", status, got, want)
		}
	}

	reviewer, ok := roles["reviewer"]
	if !ok {
		t.Fatal("reviewer role missing from seed")
	}
	if slices.Contains(reviewer.Capabilities, model.CapTicketCreate) {
		t.Fatal("reviewer seed unexpectedly gained ticket:create")
	}

	cve, ok := roles["cve-triage"]
	if !ok {
		t.Fatal("cve-triage role missing from seed")
	}
	if !slices.Equal(cve.AllowedCreateStatuses, []model.TicketStatus{model.StatusTriage}) {
		t.Fatalf("cve-triage create statuses changed: %v", cve.AllowedCreateStatuses)
	}
}

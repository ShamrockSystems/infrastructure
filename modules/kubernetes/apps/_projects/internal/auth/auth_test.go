package auth

import (
	"slices"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
)

func TestSTSSignAndVerify(t *testing.T) {
	signer := NewTokenSigner([]byte("0123456789abcdef0123456789abcdef"))
	now := time.Unix(1700000000, 0)
	tok, err := signer.SignSTS(STSTokenClaims{
		STSID:       "sts_1",
		PrincipalID: "p_1",
		AssumedRole: "worker",
		Projects:    []string{"infrastructure"},
		SessionRef:  "hc:t14",
		Iat:         now.Unix(),
		Exp:         now.Add(1 * time.Hour).Unix(),
	})
	if err != nil {
		t.Fatalf("SignSTS: %v", err)
	}
	got, err := signer.VerifySTS(tok, now.Add(10*time.Minute))
	if err != nil {
		t.Fatalf("VerifySTS: %v", err)
	}
	if got.AssumedRole != "worker" || got.SessionRef != "hc:t14" {
		t.Fatalf("unexpected claims: %+v", got)
	}
	if _, err := signer.VerifySTS(tok, now.Add(2*time.Hour)); err == nil {
		t.Fatalf("expected expiry error")
	}
}

func TestForeignContributorTransitionRBAC(t *testing.T) {
	caller := Caller{
		Principal: model.Principal{ID: "p_ext", TrustTier: model.TrustForeign},
		Role: model.VirtualRole{
			Name:                  "foreign-contributor",
			Capabilities:          []string{model.CapTicketCreate, model.CapTicketEdit, model.CapTicketTransition, model.CapTicketClaim},
			AllowedCreateStatuses: []model.TicketStatus{model.StatusTriage},
			AllowedTransitions: []model.TransitionRule{
				{From: model.StatusReady, To: model.StatusInProgress},
				{From: model.StatusInProgress, To: model.StatusInReview},
			},
			RequireSwarmEligible: true,
			RequirePRForReview:   true,
		},
		ProjectScope: []string{"infrastructure"},
	}

	nonSwarm := model.Ticket{Status: model.StatusReady, Labels: []string{"bug"}}
	if err := caller.ValidateClaimTicket("infrastructure", nonSwarm); err == nil {
		t.Fatalf("expected non-swarm-eligible ticket claim to be denied")
	}

	swarmReady := model.Ticket{Status: model.StatusReady, Labels: []string{"swarm-eligible"}}
	if err := caller.ValidateTransition("infrastructure", swarmReady, model.StatusInProgress, ""); err != nil {
		t.Fatalf("expected ready->in_progress to succeed: %v", err)
	}

	swarmInProg := model.Ticket{Status: model.StatusInProgress, Labels: []string{"swarm-eligible"}}
	if err := caller.ValidateTransition("infrastructure", swarmInProg, model.StatusInReview, ""); err == nil {
		t.Fatalf("expected missing PR URL for in_review to fail")
	}
	if err := caller.ValidateTransition("infrastructure", swarmInProg, model.StatusInReview, "https://github.com/ShamrockSystems/infrastructure/pull/1"); err != nil {
		t.Fatalf("expected transition with PR URL to succeed: %v", err)
	}
	if err := caller.ValidateTransition("infrastructure", swarmInProg, model.StatusDone, ""); err == nil {
		t.Fatalf("expected foreign-contributor closing ticket as done to be denied")
	}
	if err := caller.RequireCap(model.CapRunDispatch, "infrastructure"); err == nil {
		t.Fatalf("expected foreign-contributor run:dispatch to be denied")
	}
}

func TestOrchestratorCanCreateTicketsInAllowedStatuses(t *testing.T) {
	caller := Caller{
		Principal: model.Principal{ID: "p_orch", TrustTier: model.TrustInternal},
		Role: model.VirtualRole{
			Name:                  "orchestrator",
			Capabilities:          []string{model.CapTicketCreate},
			AllowedCreateStatuses: []model.TicketStatus{model.StatusTriage, model.StatusBacklog, model.StatusReady},
		},
		ProjectScope: []string{"infrastructure"},
	}
	for _, status := range []model.TicketStatus{model.StatusTriage, model.StatusBacklog, model.StatusReady} {
		if err := caller.ValidateCreateTicket("infrastructure", status); err != nil {
			t.Fatalf("orchestrator create in %q: %v", status, err)
		}
	}
	for _, status := range []model.TicketStatus{model.StatusInProgress, model.StatusInReview, model.StatusBlocked, model.StatusDone, model.StatusWontFix} {
		if err := caller.ValidateCreateTicket("infrastructure", status); err == nil {
			t.Fatalf("orchestrator create in %q unexpectedly allowed", status)
		}
	}
	if err := caller.ValidateCreateTicket("other-project", model.StatusTriage); err == nil {
		t.Fatal("orchestrator create outside project scope unexpectedly allowed")
	}
}

func TestCallerSpecialRoleCapabilities(t *testing.T) {
	operatorRole := model.VirtualRole{
		Name:         "operator",
		Capabilities: []string{model.CapProjectManage, model.CapRunDispatch},
	}
	budgeterRole := model.VirtualRole{
		Name:         "budgeter",
		Capabilities: []string{model.CapBudgetManage},
		Special:      true,
	}
	viewerRole := model.VirtualRole{Name: "viewer"}

	operator := Caller{Role: operatorRole, Principal: model.Principal{ID: "p_op"}}
	if operator.HasCap(model.CapBudgetManage) {
		t.Fatal("operator alone must not hold budget:manage")
	}
	if err := operator.RequireGrantRole(budgeterRole); err == nil {
		t.Fatal("operator without budget:manage must not grant the special role")
	}
	if err := operator.RequireGrantRole(model.VirtualRole{Name: "worker"}); err != nil {
		t.Fatalf("operator with project:manage should grant an ordinary role: %v", err)
	}

	withBudgeter := Caller{
		Role:         operatorRole,
		Principal:    model.Principal{ID: "p_op"},
		ExtraCaps:    budgeterRole.Capabilities,
		SpecialRoles: []string{budgeterRole.Name},
	}
	if !withBudgeter.HasCap(model.CapBudgetManage) {
		t.Fatal("operator + budgeter should hold budget:manage")
	}
	caps := withBudgeter.Capabilities()
	if !slices.Contains(caps, model.CapProjectManage) || !slices.Contains(caps, model.CapBudgetManage) {
		t.Fatalf("effective capabilities = %v, want operator and budgeter capabilities", caps)
	}
	if err := withBudgeter.RequireGrantRole(budgeterRole); err != nil {
		t.Fatalf("operator + budgeter should grant the special role: %v", err)
	}

	viewer := Caller{Role: viewerRole, ExtraCaps: budgeterRole.Capabilities, SpecialRoles: []string{budgeterRole.Name}}
	if !viewer.HasCap(model.CapBudgetManage) {
		t.Fatal("viewer + budgeter should hold budget:manage")
	}
	if err := viewer.RequireGrantRole(budgeterRole); err != nil {
		t.Fatalf("budgeter holder should grant the special role: %v", err)
	}
	if err := viewer.RequireGrantRole(model.VirtualRole{Name: "worker"}); err == nil {
		t.Fatal("viewer without project:manage must not grant an ordinary role")
	}
}

func TestCreateTicketRequiresCapability(t *testing.T) {
	caller := Caller{
		Principal: model.Principal{ID: "p_rev", TrustTier: model.TrustInternal},
		Role: model.VirtualRole{
			Name:                  "reviewer",
			AllowedCreateStatuses: model.AllStatuses,
		},
		ProjectScope: []string{"infrastructure"},
	}
	err := caller.ValidateCreateTicket("infrastructure", model.StatusTriage)
	if err == nil || !strings.Contains(err.Error(), `lacks capability "ticket:create"`) {
		t.Fatalf("role without ticket:create: got %v", err)
	}
}

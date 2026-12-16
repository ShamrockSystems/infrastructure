package discord

import (
	"strings"
	"testing"

	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/model"
)

func TestOperatorRoleAuth(t *testing.T) {
	b := New(config.Config{DiscordOperatorRoleID: "1582681391366152343"}, nil)
	if b.isOperatorActor("user-1", []string{"111111"}) {
		t.Fatalf("expected user without Shamrock Wrangler role to be denied")
	}
	if !b.isOperatorActor("user-1", []string{"111111", "1582681391366152343"}) {
		t.Fatalf("expected user with Shamrock Wrangler role to be allowed")
	}
}

func TestResolveTargetRunZeroOneMany(t *testing.T) {
	if _, err := ResolveTargetRun(nil, ""); err == nil {
		t.Fatalf("expected error for 0 runs")
	}

	one := []model.AgentRun{{ID: "run-11112222", HCAddr: "t14", AssumedRole: "worker", Backend: "qwen:low", Status: model.RunWorking}}
	got, err := ResolveTargetRun(one, "")
	if err != nil || got.ID != "run-11112222" {
		t.Fatalf("expected single run to auto-select, got=%+v err=%v", got, err)
	}

	two := append(one, model.AgentRun{ID: "run-33334444", HCAddr: "t19", AssumedRole: "orchestrator", Backend: "qwen4:low", Status: model.RunIdle})
	if _, err := ResolveTargetRun(two, ""); err == nil || !strings.Contains(err.Error(), "2 active sessions") {
		t.Fatalf("expected ambiguity error for 2 runs without selector, got %v", err)
	}

	got2, err := ResolveTargetRun(two, "t19")
	if err != nil || got2.ID != "run-33334444" {
		t.Fatalf("expected t19 selector to resolve, got=%+v err=%v", got2, err)
	}
}

func TestDeadChannelName(t *testing.T) {
	n := DeadChannelName("1234567890", "Infra_Fix BGP!!")
	if !strings.HasPrefix(n, "dead-") || len(n) > 100 {
		t.Fatalf("unexpected dead channel name: %q", n)
	}
	if strings.Contains(n, " ") || strings.Contains(n, "!") {
		t.Fatalf("dead channel name not sanitized: %q", n)
	}
}

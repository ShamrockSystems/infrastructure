package discord

import (
	"context"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/model"
)

func TestPresenceStatus(t *testing.T) {
	active := func(role string, status model.RunStatus) model.AgentRun {
		return model.AgentRun{AssumedRole: role, Status: status}
	}
	cases := []struct {
		name string
		runs []model.AgentRun
		want string
	}{
		{"nothing running", nil, "Idle"},
		{"only terminal runs", []model.AgentRun{
			active("worker", model.RunFinished),
			active("orchestrator", model.RunAbandoned),
			active("worker", model.RunFailed),
			active("worker", model.RunLost),
		}, "Idle"},
		{"one agent working", []model.AgentRun{active("worker", model.RunWorking)}, "Running 1 agent"},
		{"one agent queued", []model.AgentRun{active("worker", model.RunQueued)}, "Running 1 agent"},
		{"one reviewer active", []model.AgentRun{active("reviewer", model.RunIdle)}, "Running 1 agent"},
		{"three agents", []model.AgentRun{
			active("worker", model.RunWorking),
			active("worker", model.RunBooting),
			active("reviewer", model.RunBlocked),
		}, "Running 3 agents"},
		{"terminal runs do not count", []model.AgentRun{
			active("worker", model.RunWorking),
			active("worker", model.RunFinished),
			active("worker", model.RunAbandoned),
		}, "Running 1 agent"},
		{"orchestrator wins over agents", []model.AgentRun{
			active("worker", model.RunWorking),
			active("worker", model.RunWorking),
			active("orchestrator", model.RunWorking),
		}, "Orchestrating"},
		{"queued orchestrator", []model.AgentRun{active("orchestrator", model.RunQueued)}, "Orchestrating"},
		{"orchestrator alone", []model.AgentRun{active("worker", model.RunIdle), active("orchestrator", model.RunBlocked)}, "Orchestrating"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := PresenceStatus(tc.runs); got != tc.want {
				t.Fatalf("PresenceStatus(%+v) = %q, want %q", tc.runs, got, tc.want)
			}
		})
	}
}

func TestStartWithoutTokenDoesNotConnect(t *testing.T) {
	b := New(config.Config{}, nil)
	done := make(chan struct{})
	go func() {
		b.Start(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Start blocked with Discord disabled (no token file)")
	}
	if b.Enabled() {
		t.Fatal("expected bot to be disabled without a token file")
	}
}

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

func TestSessionAvatarURL(t *testing.T) {
	a := SessionAvatarURL("run-11112222")
	if a == "" || !strings.HasPrefix(a, "https://api.dicebear.com/11.x/landscape/png?") {
		t.Fatalf("unexpected avatar URL %q", a)
	}
	if !strings.Contains(a, "seed=run-11112222") {
		t.Fatalf("avatar URL %q is not seeded by the session", a)
	}
	if again := SessionAvatarURL("run-11112222"); again != a {
		t.Fatalf("not deterministic: %q != %q", a, again)
	}
	if b := SessionAvatarURL("run-33334444"); b == a {
		t.Fatalf("different sessions share avatar %q", a)
	}
	for _, empty := range []string{"", "  "} {
		if got := SessionAvatarURL(empty); got != "" {
			t.Fatalf("empty session %q should keep the default icon, got %q", empty, got)
		}
	}
	if got := SessionAvatarURL("a b&c=d"); !strings.Contains(got, "seed=a+b%26c%3Dd") {
		t.Fatalf("seed not query-escaped: %q", got)
	}
}

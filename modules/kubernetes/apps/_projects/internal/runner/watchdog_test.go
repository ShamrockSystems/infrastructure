package runner

import (
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/workspace"
)

func testRunner() *Runner {
	return &Runner{cfg: config.Config{
		IdleNudgeAfter:         90 * time.Second,
		NudgeInterval:          4 * time.Minute,
		MaxNudges:              2,
		BlockedTimeout:         15 * time.Minute,
		WorkerMaxRuntime:       2 * time.Hour,
		OrchestratorMaxRuntime: 30 * time.Minute,
		StaleAdoptIdle:         30 * time.Minute,
	}}
}

func TestWatchdogNudgesThenAbandons(t *testing.T) {
	r := testRunner()
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	started := t0.Add(-10 * time.Minute)
	ar := &activeRun{run: model.AgentRun{AssumedRole: "worker", StartedAt: &started}, idleSince: t0}

	if d := r.decide(ar, model.RunIdle, "", t0.Add(60*time.Second)); d.act != actNone {
		t.Fatalf("idle 60s: got %v, want none", d.act)
	}
	if d := r.decide(ar, model.RunIdle, "", t0.Add(91*time.Second)); d.act != actNudge {
		t.Fatalf("idle 91s: got %v, want nudge", d.act)
	}
	ar.nudges, ar.lastNudge = 1, t0.Add(91*time.Second)
	// The agent answered the nudge with a plain message and idled again.
	ar.idleSince = t0.Add(2 * time.Minute)
	if d := r.decide(ar, model.RunIdle, "", t0.Add(4*time.Minute)); d.act != actNone {
		t.Fatalf("2m after second idle: got %v, want none", d.act)
	}
	if d := r.decide(ar, model.RunIdle, "", t0.Add(6*time.Minute)); d.act != actNudge {
		t.Fatalf("4m after second idle: got %v, want nudge", d.act)
	}
	ar.nudges, ar.lastNudge = 2, t0.Add(6*time.Minute)
	d := r.decide(ar, model.RunIdle, "", t0.Add(10*time.Minute))
	if d.act != actAbandon || d.status != model.RunAbandoned {
		t.Fatalf("after max nudges: got %+v, want abandon", d)
	}
}

func TestWatchdogWorkingIsLeftAlone(t *testing.T) {
	r := testRunner()
	now := time.Now()
	started := now.Add(-time.Hour)
	ar := &activeRun{run: model.AgentRun{AssumedRole: "worker", StartedAt: &started}}
	if d := r.decide(ar, model.RunWorking, "", now); d.act != actNone {
		t.Fatalf("working: got %v", d.act)
	}
}

func TestWatchdogExitAndError(t *testing.T) {
	r := testRunner()
	ar := &activeRun{run: model.AgentRun{AssumedRole: "worker"}}
	if d := r.decide(ar, model.RunFinished, "", time.Now()); d.act != actAbandon || d.status != model.RunAbandoned {
		t.Fatalf("finished: %+v", d)
	}
	if d := r.decide(ar, model.RunFailed, "boom", time.Now()); d.act != actAbandon || d.status != model.RunFailed || !strings.Contains(d.reason, "boom") {
		t.Fatalf("error: %+v", d)
	}
}

func TestWatchdogLostNeedsStreak(t *testing.T) {
	r := testRunner()
	ar := &activeRun{run: model.AgentRun{AssumedRole: "worker"}, lostStreak: 1}
	if d := r.decide(ar, model.RunLost, "", time.Now()); d.act != actNone {
		t.Fatalf("one failed hc get: got %v, want none", d.act)
	}
	ar.lostStreak = lostAfter
	if d := r.decide(ar, model.RunLost, "", time.Now()); d.act != actAbandon || d.status != model.RunLost {
		t.Fatalf("lost streak: %+v", d)
	}
}

func TestWatchdogOvertime(t *testing.T) {
	r := testRunner()
	now := time.Now()
	started := now.Add(-31 * time.Minute)
	ar := &activeRun{run: model.AgentRun{AssumedRole: "orchestrator", StartedAt: &started}}
	if d := r.decide(ar, model.RunWorking, "", now); d.act != actOvertime {
		t.Fatalf("orchestrator past 30m: got %v, want overtime", d.act)
	}
	ar.overtimeAt = now
	if d := r.decide(ar, model.RunWorking, "", now.Add(time.Minute)); d.act != actNone {
		t.Fatalf("just told: got %v, want none", d.act)
	}
	if d := r.decide(ar, model.RunWorking, "", now.Add(5*time.Minute)); d.act != actAbandon {
		t.Fatalf("ignored overtime: got %v, want abandon", d.act)
	}
}

func TestWatchdogBlockedTimeout(t *testing.T) {
	r := testRunner()
	now := time.Now()
	ar := &activeRun{run: model.AgentRun{AssumedRole: "worker"}, idleSince: now.Add(-16 * time.Minute)}
	if d := r.decide(ar, model.RunBlocked, "", now); d.act != actAbandon {
		t.Fatalf("blocked 16m: got %v, want abandon", d.act)
	}
}

func TestWatchdogStaleAdoption(t *testing.T) {
	r := testRunner()
	now := time.Now()
	ar := &activeRun{run: model.AgentRun{AssumedRole: "worker"}, adopted: true, idleSince: now.Add(-9 * time.Hour)}
	d := r.decide(ar, model.RunIdle, "", now)
	if d.act != actAbandon || !strings.Contains(d.reason, "runner restarted") {
		t.Fatalf("stale adopted run: %+v", d)
	}
	ar.adopted = false
	ar.idleSince = now.Add(-2 * time.Minute)
	if d := r.decide(ar, model.RunIdle, "", now); d.act != actNudge {
		t.Fatalf("recently idle: got %v, want nudge", d.act)
	}
}

func TestMapHCState(t *testing.T) {
	for in, want := range map[string]model.RunStatus{
		"working": model.RunWorking, "idle": model.RunIdle, "done": model.RunIdle, "": model.RunIdle,
		"blocked": model.RunBlocked, "error": model.RunFailed, "finished": model.RunFinished,
	} {
		if got := mapHCState(in); got != want {
			t.Fatalf("mapHCState(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseHCGet(t *testing.T) {
	// A real reading: pi at the end of its turn reports "done".
	raw := `{"address":"t22","name":"proj-b9db94b8","state":"live","status":{"app":"pi","state":"done"},"status_ms":1797415085352,"turn":1}`
	hs, err := parseHCGet([]byte(raw))
	if err != nil || hs.State != "done" || hs.Turn != 1 || hs.Name != "proj-b9db94b8" || hs.StatusAt.UnixMilli() != 1797415085352 {
		t.Fatalf("parseHCGet = %+v, %v", hs, err)
	}
	hs, _ = parseHCGet([]byte(`{"state":"finished","status":{"state":"idle"},"turn":3}`))
	if hs.State != "finished" {
		t.Fatalf("finished terminal parsed as %q", hs.State)
	}
}

func TestLaneCapacity(t *testing.T) {
	prefixes := []string{"qwen", "local", "qwen4", "qwen9b", "go:", "pi:", "claude", "agy"}
	got := PrefixesWithCapacity(prefixes, []string{"qwen:high", "pi:claude-bridge/claude-opus-5-5:high"},
		map[Lane]int{LaneStrata: 1, LaneP4000: 1, LaneCloud: 3})
	if strings.Contains(strings.Join(got, ","), "local") || !strings.Contains(strings.Join(got, ","), "qwen4") {
		t.Fatalf("strata full, p4000 free: got %v", got)
	}
	// "qwen" is a prefix of "qwen4:low", which is the P4000's.
	if BackendAllowed("qwen4:low", []string{"qwen", "local"}) {
		t.Fatalf("strata prefixes admitted a P4000 backend")
	}
	if !BackendAllowed("qwen:high", []string{"qwen"}) || !BackendAllowed("go:deepseek-v4.1-flash:high", []string{"go:"}) {
		t.Fatalf("expected backends admitted")
	}
}

func TestRedact(t *testing.T) {
	in := "Authorization: Bearer abcdefghijklmnopqrstuvwxyz123\n" +
		"export GH_TOKEN=ghp_abcdefghijklmnopqrstuvwxyz0123\n" +
		"token: eyJhbGciOiJIUzI1.eyJzdWIiOiIxMjM0.SflKxwRJSMeKKF2QT4\n" +
		"AGE-SECRET-KEY-1QQQQQQQQQQQQQQQ\n" +
		"password=hunter2hunter2\n" +
		"-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXk\n-----END OPENSSH PRIVATE KEY-----\n" +
		"git push origin agent/INFRA-2"
	out := Redact(in)
	for _, leak := range []string{"abcdefghijklmnopqrstuvwxyz123", "ghp_abc", "eyJhbGci", "AGE-SECRET-KEY-1Q", "hunter2", "b3BlbnNzaC1rZXk"} {
		if strings.Contains(out, leak) {
			t.Fatalf("Redact leaked %q:\n%s", leak, out)
		}
	}
	if !strings.Contains(out, "git push origin agent/INFRA-2") {
		t.Fatalf("Redact ate ordinary output:\n%s", out)
	}
}

func TestTaskPromptCarriesContract(t *testing.T) {
	ws := workspace.Workspace{Dir: "/w/infrastructure/wt/INFRA-2", Repo: "https://github.com/ShamrockSystems/infrastructure.git", Branch: "agent/infra-2", Base: "main"}
	p := TaskPrompt(model.AgentRun{ID: "b9db94b8aa947580e60a5a85", ProjectSlug: "infrastructure", AssumedRole: "worker", TicketKey: "INFRA-2", Prompt: "Do the thing."}, ws)
	for _, want := range []string{"INFRA-2", "Do the thing.", "finish_run", "project-mcp finish", "/w/infrastructure/wt/INFRA-2", "git push -u origin agent/infra-2", "origin/main"} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt lacks %q:\n%s", want, p)
		}
	}
}

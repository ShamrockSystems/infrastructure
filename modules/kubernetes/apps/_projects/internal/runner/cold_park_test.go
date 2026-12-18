package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/runner/observe"
	"shamrock.systems/projects/internal/workspace"
)

// coldFakeHC records every hc operation for cold parking/resume tests.
type coldFakeHC struct {
	mu        sync.Mutex
	calls     []string
	runBGArgs []string
	runBG     []byte
	runBGErr  error
	get       observe.Terminal
	getErr    error
	list      []observe.Terminal
	listErr   error
	read      string
}

func (f *coldFakeHC) record(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}

func (f *coldFakeHC) snapshotCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *coldFakeHC) RunBG(_ context.Context, args []string) ([]byte, error) {
	f.mu.Lock()
	f.runBGArgs = append([]string(nil), args...)
	f.mu.Unlock()
	f.record("runbg")
	return f.runBG, f.runBGErr
}

func (f *coldFakeHC) Get(context.Context, string) (hcStatus, error) {
	f.record("get")
	return f.get, f.getErr
}

func (f *coldFakeHC) List(context.Context) ([]hcTerminal, error) {
	f.record("ls")
	return f.list, f.listErr
}

func (f *coldFakeHC) Send(_ context.Context, addr, text string) error {
	f.record("send " + addr + " " + text)
	return nil
}

func (f *coldFakeHC) Keys(_ context.Context, addr string, keys ...string) error {
	f.record("keys " + addr + " " + strings.Join(keys, " "))
	return nil
}

func (f *coldFakeHC) Interrupt(_ context.Context, addr string) error {
	f.record("interrupt " + addr)
	return nil
}

func (f *coldFakeHC) Wait(_ context.Context, addr string, _ int) error {
	f.record("wait " + addr)
	return nil
}

func (f *coldFakeHC) Read(_ context.Context, addr string, _ int) (string, error) {
	f.record("read " + addr)
	return f.read, nil
}

func (f *coldFakeHC) Kill(_ context.Context, addr string) error {
	f.record("kill " + addr)
	return nil
}

func (f *coldFakeHC) Rm(_ context.Context, addr string) error {
	f.record("rm " + addr)
	return nil
}

func fillJSON(dst any, v any) (int, error) {
	if dst == nil {
		return 200, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return 200, err
	}
	return 200, json.Unmarshal(raw, dst)
}

func writeFakePi(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "pi"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func writeTestPiAgentDir(t *testing.T) string {
	t.Helper()
	base := filepath.Join(t.TempDir(), "agent")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "mcp.json"), []byte(samplePiMCP), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", base)
	return base
}

func newTestWorktree(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "w")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "KEEP"), []byte("worktree stays"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestColdParkAfterLongWait drives a warm-parked pi run past ColdParkAfter:
// it compacts with /pi-vcc, waits for idle, exits pi, removes the terminal,
// reports cold to the server, and keeps the worktree.
func TestColdParkAfterLongWait(t *testing.T) {
	clock := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	cfg := testActivityConfig()
	cfg.ColdParkAfter = 30 * time.Minute
	cfg.WakeCompactTimeout = 5 * time.Second
	hc := &coldFakeHC{}
	wsRoot := t.TempDir()
	r := &Runner{
		cfg:    cfg,
		hc:     hc,
		ws:     workspace.NewManager(wsRoot),
		now:    func() time.Time { return clock },
		active: map[string]*activeRun{},
	}
	var coldCalls []map[string]any
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		if strings.HasSuffix(path, "/cold") {
			m, _ := payload.(map[string]any)
			coldCalls = append(coldCalls, m)
		}
		return fillJSON(dst, map[string]any{"status": "ok", "run_status": "waiting"})
	}
	id := "run-cold-long-1234567890"
	waitStart := clock.Add(-31 * time.Minute)
	started := clock.Add(-2 * time.Hour)
	run := model.AgentRun{
		ID: id, ProjectSlug: "p", AssumedRole: "worker",
		Backend: "pi:claude-bridge/claude-opus-5-5:medium", Status: model.RunWaiting,
		StartedAt: &started, WaitStartedAt: &waitStart,
	}
	worktree := newTestWorktree(t)
	ar := &activeRun{
		run: run, lane: LaneCloud, hcAddr: "t1", hcName: "proj-run-cold",
		launched: true, waiting: true, parkedAt: waitStart, state: model.RunWaiting,
		observer: observe.ForBackend(run, hc), activity: newRunActivity(run.Backend),
		ws:      workspace.Workspace{Dir: worktree, Repo: "https://example/r.git", Branch: "agent/infra-1", Base: "main"},
		workDir: worktree, tokenFile: filepath.Join(t.TempDir(), id+".token"),
	}
	r.active[id] = ar

	r.coldParkDue(context.Background())

	wantCalls := []string{"send t1 " + piVCCCommand, "wait t1", "kill t1", "rm t1"}
	if got := hc.snapshotCalls(); strings.Join(got, "\n") != strings.Join(wantCalls, "\n") {
		t.Fatalf("hc calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantCalls, "\n"))
	}
	if !ar.cold || ar.hcAddr != "" || ar.hcName != "" || !ar.coldCompacted || !ar.coldNotified {
		t.Fatalf("after cold park: %+v", ar)
	}
	if ar.workDir != worktree || ar.tokenFile == "" || ar.ws.Dir != worktree {
		t.Fatalf("cold park did not keep workspace/token: workDir=%q token=%q ws=%q", ar.workDir, ar.tokenFile, ar.ws.Dir)
	}
	if _, err := os.Stat(filepath.Join(worktree, "KEEP")); err != nil {
		t.Fatalf("worktree removed by cold park: %v", err)
	}
	if len(coldCalls) != 1 || coldCalls[0]["compacted"] != true {
		t.Fatalf("cold reports = %+v, want one compacted=true", coldCalls)
	}
}

// TestColdParkAboveWarmCap checks that with more warm parked runs than the
// cap, the oldest pi run is cold parked immediately even inside the time
// limit, bringing the warm count back to the cap.
func TestColdParkAboveWarmCap(t *testing.T) {
	clock := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	cfg := testActivityConfig()
	cfg.ColdParkAfter = 30 * time.Minute
	cfg.WakeCompactTimeout = time.Second
	hc := &coldFakeHC{}
	r := &Runner{
		cfg: cfg, hc: hc, ws: workspace.NewManager(t.TempDir()),
		now: func() time.Time { return clock }, active: map[string]*activeRun{},
	}
	var coldIDs []string
	r.apiPostFn = func(_ context.Context, path string, _ any, dst any) (int, error) {
		if strings.HasSuffix(path, "/cold") {
			parts := strings.Split(path, "/")
			coldIDs = append(coldIDs, parts[len(parts)-2])
		}
		return fillJSON(dst, map[string]any{"status": "ok"})
	}
	for i := 0; i < model.MaxWarmParkedRuns+1; i++ {
		id := "run-cap-" + string(rune('a'+i)) + "-123456"
		// Make run-cap-a oldest so the deterministic pick is visible.
		at := clock.Add(-time.Duration(model.MaxWarmParkedRuns+1-i) * time.Minute)
		run := model.AgentRun{
			ID: id, AssumedRole: "worker", Backend: "pi:antigravity/gemini-helium-high:high",
			Status: model.RunWaiting, WaitStartedAt: &at,
		}
		r.active[id] = &activeRun{
			run: run, lane: LaneCloud, hcAddr: "t" + id[len(id)-1:], launched: true,
			waiting: true, parkedAt: at, state: model.RunWaiting,
			activity: newRunActivity(run.Backend),
		}
	}

	r.coldParkDue(context.Background())

	if len(coldIDs) != 1 || coldIDs[0] != "run-cap-a-123456" {
		t.Fatalf("cold parked = %v, want oldest run-cap-a-123456", coldIDs)
	}
	for id, a := range r.active {
		if id == "run-cap-a-123456" {
			if !a.cold {
				t.Fatalf("oldest run not cold: %+v", a)
			}
		} else if a.cold {
			t.Fatalf("run %s unexpectedly cold within cap/time", id)
		}
	}
}

// TestColdParkSkipsNonPiAndRecent: a non-pi or recent warm run is left alone.
func TestColdParkSkipsNonPiAndRecent(t *testing.T) {
	clock := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	cfg := testActivityConfig()
	cfg.ColdParkAfter = 30 * time.Minute
	hc := &coldFakeHC{}
	r := &Runner{
		cfg: cfg, hc: hc, ws: workspace.NewManager(t.TempDir()),
		now: func() time.Time { return clock }, active: map[string]*activeRun{},
	}
	r.apiPostFn = func(_ context.Context, _ string, _ any, dst any) (int, error) {
		return fillJSON(dst, map[string]any{"status": "ok"})
	}
	old := clock.Add(-time.Hour)
	recent := clock.Add(-time.Minute)
	r.active["run-claude"] = &activeRun{
		run:  model.AgentRun{ID: "run-claude", Backend: "claude:claude-sonnet-5-5", Status: model.RunWaiting, WaitStartedAt: &old},
		lane: LaneCloud, hcAddr: "t1", launched: true, waiting: true, parkedAt: old, state: model.RunWaiting,
		activity: newRunActivity("claude:claude-sonnet-5-5"),
	}
	r.active["run-recent"] = &activeRun{
		run:  model.AgentRun{ID: "run-recent", Backend: "qwen:high", Status: model.RunWaiting, WaitStartedAt: &recent},
		lane: LaneStrata, hcAddr: "t2", launched: true, waiting: true, parkedAt: recent, state: model.RunWaiting,
		activity: newRunActivity("qwen:high"),
	}

	r.coldParkDue(context.Background())

	if len(hc.snapshotCalls()) != 0 {
		t.Fatalf("unexpected hc calls: %v", hc.snapshotCalls())
	}
	for id, a := range r.active {
		if a.cold {
			t.Fatalf("%s unexpectedly cold", id)
		}
	}
}

// TestResumeColdRelaunchesSessionAndDeliversWake exercises a cold wake: the
// runner runs pi with --session <run id> in the kept worktree, reports the
// new hc_addr (clearing the server cold marker), and delivers the pending
// wake with the vcc_recall note without repeating /pi-vcc.
func TestResumeColdRelaunchesSessionAndDeliversWake(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	writeFakePi(t)
	writeTestPiAgentDir(t)
	clock := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	id := "run-resume-cold-1234567890"
	worktree := newTestWorktree(t)
	cfg := testActivityConfig()
	cfg.ColdParkAfter = 30 * time.Minute
	hc := &coldFakeHC{
		runBG: []byte(`{"address":"t9"}`),
		get: observe.Terminal{
			Address: "t9", Name: hcNameFor(id), State: "live", Cwd: worktree,
			Status: observe.Status{App: "pi", State: "idle"},
		},
	}
	r := &Runner{
		cfg: cfg, hc: hc, ws: workspace.NewManager(t.TempDir()),
		now: func() time.Time { return clock }, active: map[string]*activeRun{},
	}
	run := model.AgentRun{
		ID: id, ProjectSlug: "p", AssumedRole: "worker", TicketKey: "INFRA-60",
		Backend: "go:deepseek-v4.1-flash:high", Status: model.RunWorking,
		ColdParkedAt: &clock, ColdCompacted: true,
	}
	ar := &activeRun{
		run: run, lane: LaneCloud, cold: true, coldCompacted: true, coldNotified: true,
		coldResuming: true, launched: true, state: model.RunWorking,
		ws:      workspace.Workspace{Dir: worktree, Repo: "https://example/r.git", Branch: "agent/infra-60", Base: "main"},
		workDir: worktree, tokenFile: r.tokenPath(id),
		observer: observe.ForBackend(run, hc), activity: newRunActivity(run.Backend),
	}
	r.active[id] = ar

	wakeText := "[event seq 42] github.check_suite.completed on INFRA-60: conclusion=success. Continue your task."
	var statusPayload map[string]any
	acks := 0
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		switch {
		case path == "/v1/sts/assume":
			return fillJSON(dst, map[string]any{"token": "tok", "expires_at": clock.Add(time.Hour).Format(time.RFC3339)})
		case path == "/v1/runner/runs/"+id+"/status":
			statusPayload, _ = payload.(map[string]any)
			return fillJSON(dst, map[string]any{"status": "ok", "run_status": "working"})
		case path == "/v1/runner/steering/poll":
			return fillJSON(dst, []model.SteeringMessage{{
				ID: "wake-1", RunID: id, Mode: model.SteerImmediate,
				Kind: model.SteeringKindWake, Message: wakeText,
			}})
		case path == "/v1/runner/steering/wake-1/ack":
			acks++
			return 200, nil
		}
		return 200, nil
	}

	r.resumeCold(context.Background(), ar)

	args := strings.Join(hc.runBGArgs, " ")
	if !strings.Contains(args, "--session "+id) || strings.Contains(args, "--session-id") {
		t.Fatalf("resume argv = %s, want --session %s and no --session-id", args, id)
	}
	if !strings.Contains(args, "--cwd "+worktree) || !strings.Contains(args, "--name "+hcNameFor(id)) {
		t.Fatalf("resume argv missing cwd/name: %s", args)
	}
	if !strings.Contains(args, "--model opencode-go/deepseek-v4.1-flash") {
		t.Fatalf("resume argv lost backend command: %s", args)
	}
	wantSend := "send t9 " + wakeText + wakeRecallNote
	calls := hc.snapshotCalls()
	foundSend := false
	for _, c := range calls {
		if strings.Contains(c, piVCCCommand) {
			t.Fatalf("wake after cold compaction sent /pi-vcc again: %v", calls)
		}
		if c == wantSend {
			foundSend = true
		}
	}
	if !foundSend {
		t.Fatalf("wake not delivered after cold resume:\ncalls=%v\nwant %q", calls, wantSend)
	}
	if acks != 1 {
		t.Fatalf("wake acks = %d, want 1", acks)
	}
	if ar.cold || ar.coldResuming || ar.hcAddr != "t9" || ar.hcName != hcNameFor(id) {
		t.Fatalf("after resume: cold=%v resuming=%v addr=%q name=%q", ar.cold, ar.coldResuming, ar.hcAddr, ar.hcName)
	}
	if statusPayload["hc_addr"] != "t9" || statusPayload["hc_name"] != hcNameFor(id) {
		t.Fatalf("resume status payload = %+v", statusPayload)
	}
	if _, err := os.Stat(filepath.Join(worktree, "KEEP")); err != nil {
		t.Fatalf("kept worktree gone after resume: %v", err)
	}
}

// TestReconcileAdoptsColdAndConvertsLostWaitingRuns covers a herdr restart:
// a run already cold is adopted without a terminal; a warm waiting run whose
// terminal vanished is converted to cold instead of abandoned; only a
// non-waiting lost run still goes through abandon.
func TestReconcileAdoptsColdAndConvertsLostWaitingRuns(t *testing.T) {
	clock := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	wsRoot := t.TempDir()
	// Existing worktrees for both waiting runs so Locate finds them.
	for _, key := range []string{"INFRA-1", "INFRA-2"} {
		if err := os.MkdirAll(filepath.Join(wsRoot, "p", "wt", key), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	hc := &coldFakeHC{}
	r := &Runner{
		cfg: testActivityConfig(), hc: hc, ws: workspace.NewManager(wsRoot),
		now: func() time.Time { return clock }, active: map[string]*activeRun{},
	}
	coldRun := model.AgentRun{
		ID: "run-cold-reconcile-1", ProjectSlug: "p", TicketKey: "INFRA-1",
		AssumedRole: "worker", Backend: "pi:claude-bridge/claude-opus-5-5:medium",
		RepoURL: "https://github.com/ShamrockSystems/infrastructure.git", BaseBranch: "main",
		Status: model.RunWaiting, ColdParkedAt: &clock, ColdCompacted: true,
		WaitStartedAt: &clock,
	}
	lostWaiting := model.AgentRun{
		ID: "run-lost-wait-1", ProjectSlug: "p", TicketKey: "INFRA-2",
		AssumedRole: "worker", Backend: "pi:antigravity/gemini-helium-high:high",
		RepoURL: "https://github.com/ShamrockSystems/infrastructure.git", BaseBranch: "main",
		Status: model.RunWaiting, HCAddr: "t-old", HCName: "proj-run-lost", WaitStartedAt: &clock,
	}
	lostWorking := model.AgentRun{
		ID: "run-lost-work-1", ProjectSlug: "p",
		AssumedRole: "worker", Backend: "qwen:high", Status: model.RunWorking,
		HCAddr: "t-gone", HCName: "proj-run-work",
	}
	var coldReports []map[string]any
	var abandoned []string
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		switch {
		case path == "/v1/runner/heartbeat":
			return fillJSON(dst, map[string]any{"runs": []model.AgentRun{coldRun, lostWaiting, lostWorking}})
		case strings.HasSuffix(path, "/cold"):
			m, _ := payload.(map[string]any)
			coldReports = append(coldReports, m)
			return fillJSON(dst, map[string]any{"status": "ok", "run_status": "waiting"})
		case strings.HasSuffix(path, "/abandon"):
			abandoned = append(abandoned, path)
			return 200, nil
		}
		return 200, nil
	}

	if err := r.reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}

	aCold := r.active[coldRun.ID]
	if aCold == nil || !aCold.cold || !aCold.coldCompacted || aCold.hcAddr != "" ||
		aCold.workDir != filepath.Join(wsRoot, "p", "wt", "INFRA-1") {
		t.Fatalf("cold run not adopted cold: %+v", aCold)
	}
	aWait := r.active[lostWaiting.ID]
	if aWait == nil || !aWait.cold || aWait.coldCompacted || aWait.hcAddr != "" ||
		aWait.workDir != filepath.Join(wsRoot, "p", "wt", "INFRA-2") {
		t.Fatalf("terminal-less waiting run not converted cold: %+v", aWait)
	}
	if r.active[lostWorking.ID] != nil {
		t.Fatal("non-waiting lost run was not abandoned")
	}
	if len(abandoned) != 1 || !strings.Contains(abandoned[0], lostWorking.ID) {
		t.Fatalf("abandoned = %v, want only working run", abandoned)
	}
	if len(coldReports) != 1 || coldReports[0]["compacted"] != false {
		t.Fatalf("cold reports = %+v, want one uncompacted report for terminal-less wait", coldReports)
	}
}

// TestStepClaimsColdWakeAndResumes drives the real step loop: a cold waking
// run is served by /v1/runner/claim as working, the claim handler relaunches
// pi --session in the background and the pending wake reaches the new hc
// terminal.
func TestStepClaimsColdWakeAndResumes(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	writeFakePi(t)
	writeTestPiAgentDir(t)
	clock := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	id := "run-step-cold-1234567890"
	worktree := newTestWorktree(t)
	cfg := testActivityConfig()
	cfg.ColdParkAfter = 30 * time.Minute
	cfg.CloudMaxConcurrent = 3
	hc := &coldFakeHC{
		runBG: []byte(`{"address":"t9"}`),
		get: observe.Terminal{
			Address: "t9", Name: hcNameFor(id), State: "live", Cwd: worktree,
			Status: observe.Status{App: "pi", State: "idle"},
		},
	}
	r := &Runner{
		cfg: cfg, hc: hc, ws: workspace.NewManager(t.TempDir()),
		now: func() time.Time { return clock }, active: map[string]*activeRun{},
	}
	waitStart := clock.Add(-5 * time.Minute)
	run := model.AgentRun{
		ID: id, ProjectSlug: "p", AssumedRole: "worker", TicketKey: "INFRA-60",
		Backend: "pi:antigravity/gemini-helium-high:high", Status: model.RunWaking,
		ColdParkedAt: &clock, ColdCompacted: true, WaitedSeconds: 300, WaitStartedAt: &waitStart,
	}
	ar := &activeRun{
		run: run, lane: LaneCloud, cold: true, coldCompacted: true, coldNotified: true,
		waking: true, launched: true, state: model.RunWaking,
		ws:      workspace.Workspace{Dir: worktree, Repo: "https://example/r.git", Branch: "agent/infra-60", Base: "main"},
		workDir: worktree, tokenFile: r.tokenPath(id),
		observer: observe.ForBackend(run, hc), activity: newRunActivity(run.Backend),
	}
	r.active[id] = ar
	r.reconciled = true
	r.lastHeartbeat = clock
	r.lastSweep = clock

	wakeText := "[event seq 7] github.check_suite.completed on INFRA-60: conclusion=success. Continue your task."
	var mu sync.Mutex
	acks := 0
	claimed := false
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		switch {
		case path == "/v1/sts/assume":
			return fillJSON(dst, map[string]any{"token": "tok", "expires_at": clock.Add(time.Hour).Format(time.RFC3339)})
		case path == "/v1/runner/claim":
			mu.Lock()
			first := !claimed
			if first {
				claimed = true
			}
			mu.Unlock()
			if !first {
				return 204, nil
			}
			w := run
			w.Status = model.RunWorking
			w.WaitStartedAt = nil
			return fillJSON(dst, w)
		case path == "/v1/runner/steering/poll":
			return fillJSON(dst, []model.SteeringMessage{{
				ID: "wake-1", RunID: id, Mode: model.SteerImmediate,
				Kind: model.SteeringKindWake, Message: wakeText,
			}})
		case path == "/v1/runner/steering/wake-1/ack":
			mu.Lock()
			acks++
			mu.Unlock()
			return 200, nil
		case strings.HasSuffix(path, "/status"):
			return fillJSON(dst, map[string]any{"status": "ok", "run_status": "working"})
		}
		return 200, nil
	}

	r.step(context.Background())

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		addr := ar.hcAddr
		r.mu.Unlock()
		mu.Lock()
		n := acks
		mu.Unlock()
		if addr == "t9" && n > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.mu.Lock()
	addr := ar.hcAddr
	r.mu.Unlock()
	mu.Lock()
	n := acks
	mu.Unlock()
	if addr != "t9" || n != 1 {
		t.Fatalf("after step claim: addr=%q acks=%d, want t9/1", addr, n)
	}
	args := strings.Join(hc.runBGArgs, " ")
	if !strings.Contains(args, "--session "+id) || strings.Contains(args, "--session-id") {
		t.Fatalf("cold wake used wrong resume argv: %s", args)
	}
	wantSend := "send t9 " + wakeText + wakeRecallNote
	found := false
	for _, c := range hc.snapshotCalls() {
		if c == wantSend {
			found = true
		}
		if strings.Contains(c, piVCCCommand) {
			t.Fatalf("cold wake compacted twice: %v", hc.snapshotCalls())
		}
	}
	if !found {
		t.Fatalf("wake not delivered on cold wake: %v", hc.snapshotCalls())
	}
}

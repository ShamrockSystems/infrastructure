package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/runner/observe"
	"shamrock.systems/projects/internal/workspace"
)

// TestSyncRetriesStatusUntilAck drives syncActiveRuns with a status POST
// that fails once: state/turns stay put until the retried POST succeeds, and
// every attempt carries hc_addr/hc_name so a lost boot report heals itself.
func TestSyncRetriesStatusUntilAck(t *testing.T) {
	clock := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	hc := &fakeRunnerHC{get: observe.Terminal{
		Address: "t1", Name: "proj-run-stat", State: "live", Cwd: "/w", Turn: 3,
		Status: observe.Status{App: "pi", State: "working"},
	}}
	r := &Runner{
		cfg:    testActivityConfig(),
		hc:     hc,
		ws:     workspace.NewManager(t.TempDir()),
		now:    func() time.Time { return clock },
		active: map[string]*activeRun{},
	}
	started := clock.Add(-time.Minute)
	ar := &activeRun{
		run:      model.AgentRun{ID: "run-status1", Backend: "qwen:high", AssumedRole: "worker", StartedAt: &started, Status: model.RunBooting},
		lane:     LaneStrata,
		hcAddr:   "t1",
		hcName:   "proj-run-stat",
		launched: true,
		state:    model.RunBooting,
		observer: observe.ForBackend(model.AgentRun{ID: "run-status1", Backend: "qwen:high"}),
		activity: newRunActivity("qwen:high"),
	}
	r.active["run-status1"] = ar

	var statusCalls []map[string]any
	fail := true
	r.apiPostFn = func(_ context.Context, path string, payload any, _ any) (int, error) {
		if path == "/v1/runner/runs/run-status1/status" {
			m, _ := payload.(map[string]any)
			cp := map[string]any{}
			for k, v := range m {
				cp[k] = v
			}
			statusCalls = append(statusCalls, cp)
			if fail {
				fail = false
				return 503, errors.New("server restarting")
			}
		}
		return 200, nil
	}
	ctx := context.Background()

	r.syncActiveRuns(ctx)
	if len(statusCalls) != 1 {
		t.Fatalf("first sync status calls = %d, want 1", len(statusCalls))
	}
	if ar.state != model.RunBooting || ar.turns != 0 {
		t.Fatalf("state advanced before ack: %s turns=%d", ar.state, ar.turns)
	}

	r.syncActiveRuns(ctx)
	if len(statusCalls) != 2 {
		t.Fatalf("retry status calls = %d, want 2", len(statusCalls))
	}
	for i, c := range statusCalls {
		if c["hc_addr"] != "t1" || c["hc_name"] != "proj-run-stat" {
			t.Fatalf("status attempt %d lacks hc fields: %+v", i, c)
		}
	}
	if statusCalls[1]["status"] != model.RunWorking || statusCalls[1]["turn_count"] != 3 {
		t.Fatalf("retry payload = %+v", statusCalls[1])
	}
	if ar.state != model.RunWorking || ar.turns != 3 {
		t.Fatalf("ack did not advance state: %s turns=%d", ar.state, ar.turns)
	}

	r.syncActiveRuns(ctx)
	if len(statusCalls) != 2 {
		t.Fatalf("acked status was reposted: %d calls", len(statusCalls))
	}
}

// TestLaunchRunRetriesBootStatus makes the launch-time booting/hc_addr POST
// fail once and checks launchRun retries until acked, carrying hc_addr and
// hc_name on every attempt, and only then advances its state.
func TestLaunchRunRetriesBootStatus(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	writeTestPiAgentDir(t) // not the real ~/.pi/agent: CI has none
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "pi"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	hc := &fakeRunnerHC{
		runBG: []byte(`{"address":"t1"}`),
		get: observe.Terminal{
			Address: "t1", Name: "proj-run-laun", State: "live", Cwd: "/w", Turn: 1,
			Status: observe.Status{App: "pi", State: "working"},
		},
	}
	r := &Runner{
		cfg:              testActivityConfig(),
		hc:               hc,
		ws:               workspace.NewManager(t.TempDir()),
		now:              time.Now,
		active:           map[string]*activeRun{},
		statusRetryEvery: time.Millisecond,
	}
	run := model.AgentRun{
		ID: "run-launch-123456", ProjectSlug: "p", Backend: "qwen:high",
		AssumedRole: "worker", Prompt: "do the thing",
	}
	ar := &activeRun{
		run:       run,
		lane:      ClassifyLane(run.Backend),
		state:     model.RunBooting,
		tokenFile: r.tokenPath(run.ID),
		observer:  observe.ForBackend(run),
		activity:  newRunActivity(run.Backend),
	}
	r.active[run.ID] = ar

	var statusCalls []map[string]any
	attempts := 0
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		switch path {
		case "/v1/sts/assume":
			body, _ := json.Marshal(map[string]any{
				"token":      "tok",
				"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
			})
			if dst != nil {
				if err := json.Unmarshal(body, dst); err != nil {
					return 0, err
				}
			}
			return 200, nil
		case "/v1/runner/runs/" + run.ID + "/status":
			m, _ := payload.(map[string]any)
			cp := map[string]any{}
			for k, v := range m {
				cp[k] = v
			}
			statusCalls = append(statusCalls, cp)
			attempts++
			if attempts == 1 {
				if ar.addrPosted {
					t.Error("addrPosted set before the status POST was acked")
				}
				return 503, errors.New("server restarting")
			}
		}
		return 200, nil
	}

	r.launchRun(context.Background(), ar)

	if len(statusCalls) < 2 {
		t.Fatalf("boot status attempts = %d, want at least 2", len(statusCalls))
	}
	wantName := "proj-" + run.ID[:8]
	for i, c := range statusCalls {
		if c["status"] != model.RunBooting || c["hc_addr"] != "t1" || c["hc_name"] != wantName {
			t.Fatalf("boot status attempt %d = %+v", i, c)
		}
	}
	if !ar.addrPosted || ar.state != model.RunBooting || !ar.launched {
		t.Fatalf("launch state after ack: addrPosted=%v state=%s launched=%v", ar.addrPosted, ar.state, ar.launched)
	}
}

// TestKillSteeringAcksAfterAbandon makes the abandon POST fail once: the
// __kill__ steering row must stay pending (no ack) while abandon fails, and
// only be acked after a later abandon succeeds.
func TestKillSteeringAcksAfterAbandon(t *testing.T) {
	clock := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	hc := &fakeRunnerHC{
		get: observe.Terminal{
			Address: "t1", Name: "proj-kill-run", State: "live", Cwd: "/w", Turn: 1,
			Status: observe.Status{App: "pi", State: "idle"},
		},
	}
	r := &Runner{
		cfg:    testActivityConfig(),
		hc:     hc,
		ws:     workspace.NewManager(t.TempDir()),
		now:    func() time.Time { return clock },
		active: map[string]*activeRun{},
	}
	started := clock.Add(-time.Minute)
	ar := &activeRun{
		run:      model.AgentRun{ID: "run-kill-1", Backend: "qwen:high", AssumedRole: "worker", StartedAt: &started, Status: model.RunIdle},
		lane:     LaneStrata,
		hcAddr:   "t1",
		hcName:   "proj-kill-run",
		launched: true,
		state:    model.RunIdle,
		app:      "pi",
		observer: observe.ForBackend(model.AgentRun{ID: "run-kill-1", Backend: "qwen:high"}),
		activity: newRunActivity("qwen:high"),
	}
	r.active["run-kill-1"] = ar

	abandons := 0
	acks := 0
	var events []string
	var ackPayload map[string]any
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		switch path {
		case "/v1/runner/steering/poll":
			if p, ok := dst.(*[]model.SteeringMessage); ok {
				*p = []model.SteeringMessage{{
					ID: "steer-1", RunID: "run-kill-1", Mode: model.SteerQueue, Message: "__kill__",
				}}
			}
			return 200, nil
		case "/v1/runner/runs/run-kill-1/abandon":
			abandons++
			if abandons == 1 {
				events = append(events, "abandon-failed")
				return 503, errors.New("server restarting")
			}
			events = append(events, "abandon-acked")
			return 200, nil
		case "/v1/runner/steering/steer-1/ack":
			acks++
			if m, ok := payload.(map[string]any); ok {
				ackPayload = m
			}
			events = append(events, "steering-ack")
			return 200, nil
		}
		return 200, nil
	}
	ctx := context.Background()

	r.processSteering(ctx)
	if abandons != 1 || acks != 0 {
		t.Fatalf("after failed abandon: abandons=%d acks=%d", abandons, acks)
	}
	if r.active["run-kill-1"] == nil {
		t.Fatal("run was dropped from active after failed abandon")
	}

	r.processSteering(ctx)
	if abandons != 2 || acks != 1 {
		t.Fatalf("after retry: abandons=%d acks=%d", abandons, acks)
	}
	if r.active["run-kill-1"] != nil {
		t.Fatal("run still active after abandoned and acked")
	}
	if ackPayload["status"] != "delivered" {
		t.Fatalf("ack payload = %+v", ackPayload)
	}
	if len(events) != 3 || events[0] != "abandon-failed" || events[1] != "abandon-acked" || events[2] != "steering-ack" {
		t.Fatalf("ack was not after successful abandon: %v", events)
	}
}

// A run that can't be launched (here: its CLI isn't installed) is closed
// through /abandon as failed, retried until acked, never with a bare
// failed status that leaves its ticket leased.
func TestLaunchFailureAbandons(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	r := &Runner{
		cfg:              testActivityConfig(),
		hc:               &fakeRunnerHC{},
		ws:               workspace.NewManager(t.TempDir()),
		now:              time.Now,
		active:           map[string]*activeRun{},
		statusRetryEvery: time.Millisecond,
	}
	run := model.AgentRun{ID: "run-nolaunch-1234", ProjectSlug: "p", Backend: "qwen:high", AssumedRole: "worker", Prompt: "x"}
	ar := &activeRun{run: run, lane: ClassifyLane(run.Backend), state: model.RunBooting, tokenFile: r.tokenPath(run.ID)}
	r.active[run.ID] = ar

	var paths []string
	var abandon map[string]any
	r.apiPostFn = func(_ context.Context, path string, payload any, _ any) (int, error) {
		paths = append(paths, path)
		if path == "/v1/runner/runs/"+run.ID+"/abandon" {
			abandon, _ = payload.(map[string]any)
			if len(paths) == 1 {
				return 503, errors.New("server restarting")
			}
		}
		return 200, nil
	}
	r.launchRun(context.Background(), ar)

	for _, p := range paths {
		if strings.HasSuffix(p, "/status") {
			t.Fatalf("launch failure posted a status: %v", paths)
		}
	}
	if len(paths) != 2 || abandon["status"] != model.RunFailed || !strings.Contains(abandon["reason"].(string), "could not be launched") {
		t.Fatalf("abandon calls %v, payload %+v", paths, abandon)
	}
	if _, ok := r.active[run.ID]; ok {
		t.Fatal("failed run still tracked")
	}
}

package runner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/runner/observe"
	"shamrock.systems/projects/internal/workspace"
)

// recordingHC is the fake hc with its sends, waits and interrupts logged in
// order, for the compaction-on-wake tests (INFRA-37-D).
type recordingHC struct {
	fakeRunnerHC
	calls []string
}

func (f *recordingHC) Send(_ context.Context, addr, text string) error {
	f.calls = append(f.calls, "send "+addr+" "+text)
	return nil
}

func (f *recordingHC) Wait(_ context.Context, addr string, timeoutSec int) error {
	f.calls = append(f.calls, "wait "+addr)
	return nil
}

func (f *recordingHC) Interrupt(_ context.Context, addr string) error {
	f.calls = append(f.calls, "interrupt "+addr)
	return nil
}

// tokensObserver stands in for the pi observer: it reports a context size.
type tokensObserver struct{ tokens int64 }

func (tokensObserver) Prepare(model.AgentRun, workspace.Workspace) ([]string, map[string]string) {
	return nil, nil
}

func (o tokensObserver) Poll(_ context.Context, _ observe.Terminal, snap *model.RunActivity) error {
	snap.Counters.ContextTokens = o.tokens
	return nil
}

func ttlSeconds(d time.Duration) *int64 { s := int64(d / time.Second); return &s }

const wakeText = "[event seq 7] github.check_suite.completed on INFRA-54: conclusion=success. Continue your task."

// TestWakeCompactsAfterLongWait drives a parked pi run through the real
// heartbeat, claim and steering paths: it parks, waits 10 minutes (past its
// 5-minute cache_ttl) with 50K tokens of context, and is woken. The runner
// must send /pi-vcc keep:1, wait for idle, then send the wake with the
// vcc_recall note, in that order, and ack the wake once.
func TestWakeCompactsAfterLongWait(t *testing.T) {
	clock := time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC)
	hc := &recordingHC{fakeRunnerHC: fakeRunnerHC{get: observe.Terminal{
		Address: "t9", Name: "proj-wake", State: "live", Cwd: "/w", Turn: 4,
		Status: observe.Status{App: "pi", State: "idle"},
	}}}
	cfg := testActivityConfig()
	cfg.CloudMaxConcurrent = 3
	r := &Runner{
		cfg:    cfg,
		hc:     hc,
		ws:     workspace.NewManager(t.TempDir()),
		now:    func() time.Time { return clock },
		active: map[string]*activeRun{},
	}
	r.reconciled = true
	r.lastSweep = clock.Add(time.Hour)
	started := clock.Add(-30 * time.Minute)
	backend := "pi:claude-bridge/claude-opus-5-5:medium"
	ar := &activeRun{
		run:      model.AgentRun{ID: "run-wake", Backend: backend, AssumedRole: "worker", StartedAt: &started, Status: model.RunWorking, CacheTTLSeconds: ttlSeconds(5 * time.Minute)},
		lane:     LaneCloud,
		hcAddr:   "t9",
		hcName:   "proj-wake",
		launched: true,
		state:    model.RunIdle,
		app:      "pi",
		observer: tokensObserver{tokens: 50000},
		activity: newRunActivity(backend),
	}
	r.active["run-wake"] = ar

	// The server's view of the run, advanced by the test.
	serverRun := ar.run
	waitStart := clock
	serverRun.Status = model.RunWaiting
	serverRun.WaitStartedAt = &waitStart
	woken, acked := false, 0
	var ack map[string]any
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		fill := func(v any) (int, error) {
			b, _ := json.Marshal(v)
			return 200, json.Unmarshal(b, dst)
		}
		switch path {
		case "/v1/runner/heartbeat":
			return fill(map[string]any{"runs": []model.AgentRun{serverRun}})
		case "/v1/runner/claim":
			if !woken || serverRun.Status != model.RunWaking {
				return 204, nil
			}
			serverRun.Status = model.RunWorking
			return fill(serverRun)
		case "/v1/runner/steering/poll":
			if !woken || acked > 0 {
				return fill([]model.SteeringMessage{})
			}
			return fill([]model.SteeringMessage{{ID: "wake-1", RunID: "run-wake", Mode: model.SteerImmediate, Kind: model.SteeringKindWake, Message: wakeText}})
		case "/v1/runner/steering/wake-1/ack":
			acked++
			ack, _ = payload.(map[string]any)
		}
		return 200, nil
	}
	ctx := context.Background()

	// Parked: the heartbeat brings the wait's start.
	if err := r.heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	if !ar.waiting || !ar.parkedAt.Equal(waitStart) {
		t.Fatalf("after parking: waiting=%v parkedAt=%v", ar.waiting, ar.parkedAt)
	}

	// Ten minutes later the event lands: the server moves the run to
	// waking and clears wait_started_at before the runner claims it.
	clock = clock.Add(10 * time.Minute)
	woken = true
	serverRun.Status = model.RunWaking
	serverRun.WaitStartedAt = nil
	serverRun.WaitedSeconds = 600
	if err := r.heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	r.lastHeartbeat = clock
	r.step(ctx)

	want := []string{
		"send t9 " + piVCCCommand,
		"wait t9",
		"send t9 " + wakeText + wakeRecallNote,
	}
	if strings.Join(hc.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("hc calls:\n%s\nwant:\n%s", strings.Join(hc.calls, "\n"), strings.Join(want, "\n"))
	}
	if !strings.Contains(want[2], "vcc_recall") {
		t.Fatal("wake text after compaction must mention vcc_recall")
	}
	if acked != 1 || ack["status"] != "delivered" {
		t.Fatalf("wake acks = %d, last %+v", acked, ack)
	}
	if ar.wakeClaimed || ar.wakeWaited != 0 || !ar.parkedAt.IsZero() {
		t.Fatalf("wake state not consumed: claimed=%v waited=%v parkedAt=%v", ar.wakeClaimed, ar.wakeWaited, ar.parkedAt)
	}
}

// TestWakeCompactionSkips covers each condition that delivers the wake
// alone, without /pi-vcc or the vcc_recall note.
func TestWakeCompactionSkips(t *testing.T) {
	const pi = "pi:claude-bridge/claude-opus-5-5:medium"
	cases := []struct {
		name    string
		backend string
		ttl     *int64
		waited  time.Duration
		claimed bool
		tokens  int64
		why     string
	}{
		{"claude backend", "claude:claude-opus-5-5", ttlSeconds(5 * time.Minute), time.Hour, true, 90000, "does not run pi"},
		{"agy backend", "agy:gemini-helium-high", ttlSeconds(5 * time.Minute), time.Hour, true, 90000, "does not run pi"},
		{"not parked", pi, ttlSeconds(5 * time.Minute), 0, false, 90000, "not parked"},
		{"no cache_ttl", pi, nil, time.Hour, true, 90000, "no cache_ttl"},
		{"within cache_ttl", pi, ttlSeconds(5 * time.Minute), 4 * time.Minute, true, 90000, "within cache_ttl"},
		{"at cache_ttl", pi, ttlSeconds(30 * time.Minute), 30 * time.Minute, true, 90000, "within cache_ttl"},
		{"context unknown", pi, ttlSeconds(5 * time.Minute), time.Hour, true, 0, "context size unknown"},
		{"small context", pi, ttlSeconds(5 * time.Minute), time.Hour, true, 19999, "below 20000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hc := &recordingHC{}
			r := &Runner{cfg: testActivityConfig(), hc: hc, now: time.Now, active: map[string]*activeRun{}}
			ar := &activeRun{
				run:         model.AgentRun{ID: "run-skip", Backend: tc.backend, CacheTTLSeconds: tc.ttl},
				hcAddr:      "t3",
				wakeClaimed: tc.claimed,
				wakeWaited:  tc.waited,
				activity:    newRunActivity(tc.backend),
			}
			ar.activity.Counters.ContextTokens = tc.tokens
			if err := r.deliverWake(context.Background(), ar, wakeText); err != nil {
				t.Fatal(err)
			}
			if len(hc.calls) != 1 || hc.calls[0] != "send t3 "+wakeText {
				t.Fatalf("hc calls = %q, want the wake alone", hc.calls)
			}
			compact, why := wakeCompaction(tc.backend, tc.ttl, tc.waited, tc.claimed, tc.tokens, defaultWakeCompactMinTokens)
			if compact || !strings.Contains(why, tc.why) {
				t.Fatalf("wakeCompaction = %v %q, want skip with %q", compact, why, tc.why)
			}
		})
	}
}

// Every backend in today's catalog runs pi, and Strata's cache_ttl of 0
// compacts after any wait; go: (OpenCode Go) and qwen: (local) runs are pi
// runs too, so they compact like pi: specs.
func TestWakeCompactionPiBackends(t *testing.T) {
	for _, b := range []string{"qwen:high", "go:deepseek-v4.1-flash:high", "pi:commandcode/deepseek/deepseek-v4.1-flash:high", "pi:antigravity/gemini-helium-high:high"} {
		ttl := ttlSeconds(30 * time.Minute)
		waited := 31 * time.Minute
		if strings.HasPrefix(b, "qwen") {
			ttl, waited = ttlSeconds(0), time.Second
		}
		if ok, why := wakeCompaction(b, ttl, waited, true, 20000, defaultWakeCompactMinTokens); !ok {
			t.Fatalf("%s: no compaction: %s", b, why)
		}
	}
}

// takeWaited measures the last wait from the remembered start, or from the
// growth of waited_seconds when the runner never saw the wait.
func TestTakeWaited(t *testing.T) {
	now := time.Date(2026, 12, 18, 2, 0, 0, 0, time.UTC)
	a := &activeRun{parkedAt: now.Add(-7 * time.Minute)}
	takeWaited(a, model.AgentRun{WaitedSeconds: 999}, now)
	if a.wakeWaited != 7*time.Minute || !a.wakeClaimed || !a.parkedAt.IsZero() {
		t.Fatalf("from parkedAt: %+v", a)
	}
	b := &activeRun{run: model.AgentRun{WaitedSeconds: 100}}
	takeWaited(b, model.AgentRun{WaitedSeconds: 160}, now)
	if b.wakeWaited != time.Minute {
		t.Fatalf("from waited_seconds: %v", b.wakeWaited)
	}
}

// TestSteeringAckRetriedNotResent: a message delivered whose ack failed
// comes back pending on the next poll. The runner acks it again instead
// of sending it a second time (each resend was a full model turn), and
// forgets it once the server stops returning it.
func TestSteeringAckRetriedNotResent(t *testing.T) {
	hc := &recordingHC{}
	r := &Runner{cfg: testActivityConfig(), hc: hc, now: time.Now, active: map[string]*activeRun{}}
	r.active["run-s"] = &activeRun{
		run:    model.AgentRun{ID: "run-s", Backend: "qwen:high", AssumedRole: "worker", Status: model.RunWorking},
		hcAddr: "t1", launched: true, state: model.RunIdle,
	}
	pending := true
	acks, ackFails := 0, 1
	r.apiPostFn = func(_ context.Context, path string, _ any, dst any) (int, error) {
		switch path {
		case "/v1/runner/steering/poll":
			msgs := []model.SteeringMessage{}
			if pending {
				msgs = append(msgs, model.SteeringMessage{ID: "s-1", RunID: "run-s", Mode: model.SteerQueue, Message: "look at the thread"})
			}
			b, _ := json.Marshal(msgs)
			return 200, json.Unmarshal(b, dst)
		case "/v1/runner/steering/s-1/ack":
			acks++
			if ackFails > 0 {
				ackFails--
				return 502, nil
			}
			pending = false
			return 200, nil
		}
		return 200, nil
	}
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		r.processSteering(ctx)
	}
	sends := 0
	for _, c := range hc.calls {
		if strings.HasPrefix(c, "send ") {
			sends++
		}
	}
	if sends != 1 || acks != 2 {
		t.Fatalf("sends=%d acks=%d, want 1 send and 2 acks (calls %v)", sends, acks, hc.calls)
	}
	if len(r.unacked) != 0 {
		t.Fatalf("unacked not forgotten: %v", r.unacked)
	}
}

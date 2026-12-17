package runner

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/runner/observe"
	"shamrock.systems/projects/internal/workspace"
)

func TestActivityGate(t *testing.T) {
	now := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	a := model.RunActivity{
		V: 1, State: model.ActivityWorking, StatusMsg: "one",
		Children: []model.ActivityChild{}, Recent: []model.ActivityRecent{},
	}
	var g activityGate
	if !g.shouldPost(a, now, false) {
		t.Fatal("first snapshot must post")
	}
	g.postedActivity(a, now)
	if g.shouldPost(a, now.Add(time.Second), false) {
		t.Fatal("unchanged snapshot must not post")
	}
	b := cloneActivity(a)
	b.StatusMsg = "two"
	if g.shouldPost(b, now.Add(time.Second), false) {
		t.Fatal("changed snapshot within 5s must wait")
	}
	if !g.shouldPost(b, now.Add(5*time.Second), false) {
		t.Fatal("changed snapshot after 5s must post")
	}
	g.postedActivity(b, now.Add(5*time.Second))
	if g.shouldPost(b, now.Add(6*time.Second), false) {
		t.Fatal("unchanged snapshot must not repost")
	}
	if g.shouldPost(b, now.Add(5*time.Minute), false) {
		t.Fatal("unchanged snapshot must not repost after the interval either")
	}
	c := cloneActivity(b)
	c.State = model.ActivityBlocked
	if !g.shouldPost(c, now.Add(6*time.Second), false) {
		t.Fatal("state change must post immediately inside the window")
	}
	if !g.shouldPost(b, now.Add(6*time.Second), true) {
		t.Fatal("forced post (abandon/nudge) must bypass change and interval")
	}
}

func TestNormalizeActivity(t *testing.T) {
	at := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	var recent []model.ActivityRecent
	for i := 0; i < 25; i++ {
		recent = append(recent, model.ActivityRecent{At: at, Kind: model.RecentTool, Summary: "n" + string(rune('a'+i)), OK: true})
	}
	a := model.RunActivity{
		State:     model.ActivityWorking,
		StatusMsg: "token=ghp_abcdefghijklmnopqrstuvwxyz0123 " + strings.Repeat("s", 250),
		Current:   model.ActivityCurrent{Kind: model.CurrentTool, Tool: "bash", Summary: "https://user:sup3rs3cret@db.example.com/x"},
		Children: []model.ActivityChild{
			{Kind: model.ChildHC, ID: "t2c", Name: "qual"},
			{Kind: model.ChildBackground, ID: "bg1", Name: "tests"},
		},
		Recent:   recent,
		LastText: "sk-abcdefghijklmnopqrstuvwx " + strings.Repeat("l", 450),
	}
	normalizeActivity(&a)
	if a.V != model.RunActivityVersion || len(a.Recent) != 20 || len([]rune(a.StatusMsg)) > 200 || len([]rune(a.LastText)) > 400 {
		t.Fatalf("normalize failed: v=%d recent=%d status=%d last=%d", a.V, len(a.Recent), len([]rune(a.StatusMsg)), len([]rune(a.LastText)))
	}
	if a.Children[0].ID != "bg1" || a.Children[1].ID != "t2c" {
		t.Fatalf("children not sorted: %+v", a.Children)
	}
	flat := a.StatusMsg + a.Current.Summary + a.LastText
	for _, leak := range []string{"ghp_abcdefghijklmnopqrstuvwxyz0123", "sup3rs3cret", "sk-abcdefghijklmnopqrstuvwx"} {
		if strings.Contains(flat, leak) {
			t.Fatalf("runner-side redaction leaked %q:\n%s", leak, flat)
		}
	}
	// A snapshot with nil slices becomes arrays.
	empty := model.RunActivity{}
	normalizeActivity(&empty)
	if empty.Children == nil || empty.Recent == nil {
		t.Fatalf("nil slices not normalized: %+v", empty)
	}
}

func TestShellQuote(t *testing.T) {
	if got := shellQuote("a'b"); got != "'a'\\''b'" {
		t.Fatalf("shellQuote = %q", got)
	}
	if got := shellQuote("/tmp/x"); got != "'/tmp/x'" {
		t.Fatalf("shellQuote plain = %q", got)
	}
}

func TestSortedEnvKeys(t *testing.T) {
	env := map[string]string{"B": "2", "A": "1", "BAD-KEY": "x", "1LEAD": "y", "_OK": "z"}
	got := strings.Join(sortedEnvKeys(env), ",")
	if got != "A,B,_OK" {
		t.Fatalf("sortedEnvKeys = %q", got)
	}
	if sortedEnvKeys(nil) != nil {
		t.Fatal("nil env should return nil")
	}
}

// fakeRunnerHC implements the runner's hcClient against canned readings.
type fakeRunnerHC struct {
	get     observe.Terminal
	getErr  error
	list    []observe.Terminal
	listErr error
	gets    int
	lists   int
	read    string
	runBG   []byte
}

func (f *fakeRunnerHC) RunBG(context.Context, []string) ([]byte, error) { return f.runBG, nil }
func (f *fakeRunnerHC) Get(context.Context, string) (hcStatus, error) {
	f.gets++
	return f.get, f.getErr
}
func (f *fakeRunnerHC) List(context.Context) ([]hcTerminal, error) {
	f.lists++
	return f.list, f.listErr
}
func (f *fakeRunnerHC) Send(context.Context, string, string) error        { return nil }
func (f *fakeRunnerHC) Keys(context.Context, string, ...string) error     { return nil }
func (f *fakeRunnerHC) Interrupt(context.Context, string) error           { return nil }
func (f *fakeRunnerHC) Wait(context.Context, string, int) error           { return nil }
func (f *fakeRunnerHC) Read(context.Context, string, int) (string, error) { return f.read, nil }
func (f *fakeRunnerHC) Kill(context.Context, string) error                { return nil }
func (f *fakeRunnerHC) Rm(context.Context, string) error                  { return nil }

func testActivityConfig() config.Config {
	return config.Config{
		IdleNudgeAfter:         90 * time.Second,
		NudgeInterval:          4 * time.Minute,
		MaxNudges:              2,
		BlockedTimeout:         15 * time.Minute,
		WorkerMaxRuntime:       2 * time.Hour,
		OrchestratorMaxRuntime: 30 * time.Minute,
		StaleAdoptIdle:         30 * time.Minute,
	}
}

// TestSyncPostsActivityOnChange exercises the runner's real sync loop with a
// fake hcClient: first post, 5s throttle, state-change bypass and abandon.
func TestSyncPostsActivityOnChange(t *testing.T) {
	clock := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	hc := &fakeRunnerHC{get: observe.Terminal{
		Address: "t1", Name: "proj-run1", State: "live", Cwd: "/w", Turn: 1,
		Status: observe.Status{App: "pi", State: "working", Msg: "first"},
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
		run:          model.AgentRun{ID: "run1", Backend: "qwen:high", AssumedRole: "worker", StartedAt: &started, Status: model.RunWorking},
		lane:         LaneStrata,
		hcAddr:       "t1",
		launched:     true,
		state:        model.RunWorking,
		observer:     observe.ForBackend(model.AgentRun{ID: "run1", Backend: "qwen:high"}, hc),
		activity:     newRunActivity("qwen:high"),
		activityGate: activityGate{},
	}
	r.active["run1"] = ar

	var posts []model.RunActivity
	var calls []string
	r.apiPostFn = func(_ context.Context, path string, payload any, _ any) (int, error) {
		calls = append(calls, path)
		if path == "/v1/runner/runs/run1/activity" {
			a, ok := payload.(model.RunActivity)
			if !ok {
				t.Errorf("activity payload type %T", payload)
			}
			posts = append(posts, a)
		}
		return 200, nil
	}

	ctx := context.Background()
	r.syncActiveRuns(ctx)
	if len(posts) != 1 {
		t.Fatalf("first sync posts=%d, want 1", len(posts))
	}
	if p := posts[0]; p.V != model.RunActivityVersion || p.State != model.ActivityWorking ||
		p.StatusMsg != "first" || p.Turn != 1 || p.Source.CLI != "pi" ||
		p.Source.Confidence != model.ConfidenceStatus || p.Children == nil || p.Recent == nil {
		t.Fatalf("first activity snapshot: %+v", p)
	}

	// A change inside the 5s window is held back.
	clock = clock.Add(time.Second)
	hc.get.Status.Msg = "second"
	r.syncActiveRuns(ctx)
	if len(posts) != 1 {
		t.Fatalf("changed snapshot within 5s posted: %d", len(posts))
	}

	// Once the window passes, the held change is posted.
	clock = clock.Add(4 * time.Second)
	r.syncActiveRuns(ctx)
	if len(posts) != 2 || posts[1].StatusMsg != "second" {
		t.Fatalf("after 5s posts=%d last=%+v", len(posts), posts)
	}

	// A state change posts immediately, inside the window.
	clock = clock.Add(time.Second)
	hc.get.Status = observe.Status{App: "pi", State: "blocked", Msg: "approve?", Kind: "permission"}
	r.syncActiveRuns(ctx)
	if len(posts) != 3 || posts[2].State != model.ActivityBlocked || posts[2].BlockedKind != model.BlockedPermission {
		t.Fatalf("state change not posted immediately: posts=%d last=%+v", len(posts), posts[len(posts)-1])
	}

	// Abandon forces one final post before closing the run, even though the
	// snapshot is unchanged.
	clock = clock.Add(time.Second)
	r.abandon(ctx, ar, model.RunAbandoned, "stopped")
	if len(posts) != 4 {
		t.Fatalf("abandon did not force final activity post: posts=%d", len(posts))
	}
	if len(calls) < 2 || calls[len(calls)-2] != "/v1/runner/runs/run1/activity" || calls[len(calls)-1] != "/v1/runner/runs/run1/abandon" {
		t.Fatalf("activity must be posted before abandon: %v", calls)
	}
}

// TestAdoptionStartsObserverAndPosts proves a restarted runner re-adopts a
// live run from the server, creates a fresh observer, and starts posting its
// activity again without any pre-restart observer state.
func TestAdoptionStartsObserverAndPosts(t *testing.T) {
	clock := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	hc := &fakeRunnerHC{
		list: []observe.Terminal{{Address: "t1", Name: "proj-adopt", State: "live", Status: observe.Status{State: "working"}}},
		get: observe.Terminal{
			Address: "t1", Name: "proj-adopt", State: "live", Cwd: "/w", Turn: 2,
			Status: observe.Status{App: "pi", State: "working", Msg: "adopted"},
		},
	}
	r := &Runner{
		cfg:    testActivityConfig(),
		hc:     hc,
		ws:     workspace.NewManager(t.TempDir()),
		now:    func() time.Time { return clock },
		active: map[string]*activeRun{},
	}
	adoptRun := model.AgentRun{
		ID: "run-adopt", Backend: "qwen:high", AssumedRole: "worker", Status: model.RunWorking,
		HCAddr: "t1", HCName: "proj-adopt",
	}
	var posts []model.RunActivity
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		if path == "/v1/runner/heartbeat" {
			if dst != nil {
				body, _ := json.Marshal(map[string]any{"runs": []model.AgentRun{adoptRun}})
				if err := json.Unmarshal(body, dst); err != nil {
					return 0, err
				}
			}
			return 200, nil
		}
		if path == "/v1/runner/runs/run-adopt/activity" {
			if a, ok := payload.(model.RunActivity); ok {
				posts = append(posts, a)
			}
		}
		return 200, nil
	}

	ctx := context.Background()
	if err := r.reconcile(ctx); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	ar := r.active["run-adopt"]
	if ar == nil {
		t.Fatal("run was not adopted")
	}
	if ar.observer == nil || ar.activity.V != model.RunActivityVersion || !ar.adopted {
		t.Fatalf("adopted run not initialised: observer=%v activity=%+v adopted=%v", ar.observer, ar.activity, ar.adopted)
	}
	r.syncActiveRuns(ctx)
	if len(posts) != 1 || posts[0].StatusMsg != "adopted" || posts[0].State != model.ActivityWorking || posts[0].Source.CLI != "pi" {
		t.Fatalf("activity after adoption: %+v", posts)
	}
	if ar.adopted {
		t.Fatal("adopted flag should clear after first evaluation")
	}
}

// TestWatchdogRecordsNudgeAndOvertimeInRecent drives the real sync loop
// through an idle nudge and an overtime reminder, then asserts both landed in
// recent[] as kind nudge and that the abandon payload carries the final
// activity snapshot (with a cleaned, footer-only pi screen leaving no tail).
func TestWatchdogRecordsNudgeAndOvertimeInRecent(t *testing.T) {
	clock := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	hc := &fakeRunnerHC{
		get:  observe.Terminal{Address: "t1", Name: "proj-run1", State: "live", Cwd: "/w", Turn: 2, Status: observe.Status{App: "pi", State: "idle"}},
		read: "────────────────────────────────────────\n── ⠏ Working ──────────────────────────\n~/work/infrastructure (main)\n↑101k ↓9.8k R818k CH90.5% $0.024 11.6%/1.0M (auto) model • high\n⚡ TPS: 26.3 tok/s\n",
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
		run:          model.AgentRun{ID: "run1", Backend: "qwen:high", AssumedRole: "worker", StartedAt: &started, Status: model.RunWorking},
		lane:         LaneStrata,
		hcAddr:       "t1",
		launched:     true,
		state:        model.RunIdle,
		app:          "pi",
		observer:     observe.ForBackend(model.AgentRun{ID: "run1", Backend: "qwen:high"}, hc),
		activity:     newRunActivity("qwen:high"),
		activityGate: activityGate{},
	}
	r.active["run1"] = ar

	var posts []model.RunActivity
	var abandonPayload map[string]any
	r.apiPostFn = func(_ context.Context, path string, payload any, _ any) (int, error) {
		switch path {
		case "/v1/runner/runs/run1/activity":
			if a, ok := payload.(model.RunActivity); ok {
				posts = append(posts, a)
			}
		case "/v1/runner/runs/run1/abandon":
			if m, ok := payload.(map[string]any); ok {
				abandonPayload = m
			}
		}
		return 200, nil
	}
	ctx := context.Background()

	// First idle tick only records idleSince; past IdleNudgeAfter it nudges.
	r.syncActiveRuns(ctx)
	clock = clock.Add(91 * time.Second)
	r.syncActiveRuns(ctx)
	if ar.nudges != 1 {
		t.Fatalf("nudges = %d, want 1", ar.nudges)
	}
	if len(posts) == 0 {
		t.Fatal("no activity posted on nudge")
	}
	var foundNudge bool
	for _, rec := range posts[len(posts)-1].Recent {
		if rec.Kind == model.RecentNudge && strings.Contains(rec.Summary, "nudge 1/2: idle without finish_run") {
			foundNudge = true
		}
	}
	if !foundNudge {
		t.Fatalf("nudge entry missing from recent[]: %+v", posts[len(posts)-1].Recent)
	}

	// Overtime: a run past its max runtime gets a reminder entry too.
	hc.get.Status = observe.Status{App: "pi", State: "working"}
	clock = clock.Add(time.Second)
	r.syncActiveRuns(ctx) // clears idleSince (working)
	if ar.idleSince.IsZero() == false {
		t.Fatalf("idleSince not cleared while working")
	}
	oldStart := clock.Add(-3 * time.Hour)
	ar.run.StartedAt = &oldStart
	clock = clock.Add(time.Second)
	r.syncActiveRuns(ctx)
	if ar.overtimeAt.IsZero() {
		t.Fatal("overtime reminder not recorded")
	}
	if len(posts) == 0 {
		t.Fatal("no activity posted on overtime")
	}
	var foundOvertime bool
	for _, rec := range posts[len(posts)-1].Recent {
		if rec.Kind == model.RecentNudge && strings.Contains(rec.Summary, "overtime: past its 2h0m0s limit") {
			foundOvertime = true
		}
	}
	if !foundOvertime {
		t.Fatalf("overtime entry missing from recent[]: %+v", posts[len(posts)-1].Recent)
	}

	// Abandon carries the final snapshot and the cleaned screen tail.
	r.abandon(ctx, ar, model.RunAbandoned, "stopped")
	if abandonPayload == nil {
		t.Fatal("no abandon payload")
	}
	act, ok := abandonPayload["activity"].(model.RunActivity)
	if !ok {
		t.Fatalf("abandon activity type = %T, want model.RunActivity", abandonPayload["activity"])
	}
	if act.V != model.RunActivityVersion || len(act.Recent) == 0 {
		t.Fatalf("abandon activity snapshot: %+v", act)
	}
	if got := abandonPayload["transcript_tail"]; got != "" {
		t.Fatalf("footer-only pi screen left a tail: %q", got)
	}
}

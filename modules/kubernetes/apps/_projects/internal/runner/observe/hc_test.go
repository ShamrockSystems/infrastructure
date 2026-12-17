package observe

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/workspace"
)

// fakeHC is the hcClient fake the hc-layer tests use: only List matters to
// the shared layer (the runner passes the terminal reading to Poll).
type fakeHC struct {
	terminals []Terminal
	err       error
	lists     int
}

func (f *fakeHC) List(context.Context) ([]Terminal, error) {
	f.lists++
	if f.err != nil {
		return nil, f.err
	}
	return f.terminals, nil
}

// fakeProc substitutes /proc so the foreground leaf command is deterministic.
type fakeProc map[int]Process

func (f fakeProc) NewestLeaf(pid int) (Process, bool) {
	p, ok := f[pid]
	return p, ok
}

func findChild(t *testing.T, kids []model.ActivityChild, id string) model.ActivityChild {
	t.Helper()
	for _, c := range kids {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("child %q not in %+v", id, kids)
	return model.ActivityChild{}
}

func TestHCLayerSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	statusAt := now.Add(-45 * time.Second)
	leafStart := now.Add(-10 * time.Second)

	hc := &fakeHC{terminals: []Terminal{
		{Address: "t2y", Name: "proj-b3cc0261", State: "live", Parent: ""},
		{Address: "t2c", Parent: "t2y", Name: "qual", Agent: "pi", State: "live", Status: Status{State: "working"}},
		{Address: "t2d", Parent: "t999", Name: "other", Agent: "pi", State: "live"},
		{Address: "t2e", Parent: "t2y", Name: "old", Agent: "pi", State: "finished"},
	}}
	layer := NewHCLayer("pi", hc)
	layer.Now = func() time.Time { return now }
	layer.Proc = fakeProc{100: {
		PID: 101, Name: "bash", Argv: []string{"bash", "-c", "go test ./...\nsecond line"},
		Cwd: "/w", StartedAt: leafStart,
	}}

	term := Terminal{
		Address: "t2y", Name: "proj-b3cc0261", State: "live", Cwd: "/w", Turn: 7,
		Status:   Status{App: "pi", State: "working", Msg: "building INFRA-24"},
		StatusMS: statusAt.UnixMilli(),
		Records: map[string]Status{
			"bg1": {App: "claude", State: "working", Msg: "running tests", Title: "tests"},
		},
		Foreground: &Foreground{PID: 100, Name: "pi", Argv: []string{"pi"}, Cwd: "/w"},
	}
	snap := &model.RunActivity{}
	if err := layer.Poll(context.Background(), term, snap); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if snap.V != model.RunActivityVersion || !snap.ObservedAt.Equal(now) {
		t.Fatalf("v/observed: %+v", snap)
	}
	if snap.Source.CLI != "pi" || snap.Source.Confidence != model.ConfidenceStatus {
		t.Fatalf("source: %+v", snap.Source)
	}
	if snap.State != model.ActivityWorking || snap.StatusMsg != "building INFRA-24" || snap.Turn != 7 {
		t.Fatalf("root status: %+v", snap)
	}
	if snap.StateSince == nil || !snap.StateSince.Equal(statusAt) {
		t.Fatalf("state_since: %v", snap.StateSince)
	}
	if snap.BlockedKind != "" {
		t.Fatalf("blocked_kind set while working: %q", snap.BlockedKind)
	}
	if snap.Current.Kind != model.CurrentTool || snap.Current.Tool != "bash" || snap.Current.Summary != "go test ./..." ||
		snap.Current.StartedAt == nil || !snap.Current.StartedAt.Equal(leafStart) {
		t.Fatalf("current: %+v", snap.Current)
	}
	// Children are only the terminals parented to this one plus our records;
	// the current terminal and another run's child are excluded.
	if len(snap.Children) != 3 {
		t.Fatalf("children len=%d: %+v", len(snap.Children), snap.Children)
	}
	if snap.Children[0].ID != "bg1" || snap.Children[1].ID != "t2c" || snap.Children[2].ID != "t2e" {
		t.Fatalf("children order: %+v", snap.Children)
	}
	hcChild := findChild(t, snap.Children, "t2c")
	if hcChild.Kind != model.ChildHC || hcChild.Name != "qual" || hcChild.Agent != "pi" || hcChild.State != "working" {
		t.Fatalf("hc child: %+v", hcChild)
	}
	doneChild := findChild(t, snap.Children, "t2e")
	if doneChild.Kind != model.ChildHC || doneChild.State != "finished" {
		t.Fatalf("finished hc child: %+v", doneChild)
	}
	recChild := findChild(t, snap.Children, "bg1")
	if recChild.Kind != model.ChildBackground || recChild.Name != "tests" || recChild.Agent != "claude" ||
		recChild.State != "working" || recChild.Summary != "running tests" {
		t.Fatalf("record child: %+v", recChild)
	}
}

func TestHCLayerBlockedAndExited(t *testing.T) {
	now := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	layer := NewHCLayer("", &fakeHC{})
	layer.Now = func() time.Time { return now }

	snap := &model.RunActivity{}
	term := Terminal{
		Address: "t1", State: "live", Turn: 2,
		Status: Status{App: "claude", State: "blocked", Msg: "Allow Bash?", Kind: "permission"},
	}
	if err := layer.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.State != model.ActivityBlocked || snap.BlockedKind != model.BlockedPermission || snap.StatusMsg != "Allow Bash?" {
		t.Fatalf("blocked snapshot: %+v", snap)
	}
	if snap.Current.Kind != model.CurrentBlocked {
		t.Fatalf("blocked current: %+v", snap.Current)
	}
	// With no backend CLI hint, status.app supplies the source CLI.
	if snap.Source.CLI != "claude" {
		t.Fatalf("source cli fallback: %+v", snap.Source)
	}

	finished := Terminal{
		Address: "t1", State: "finished", Turn: 3,
		Status: Status{App: "claude", State: "blocked", Kind: "permission"},
	}
	if err := layer.Poll(context.Background(), finished, snap); err != nil {
		t.Fatal(err)
	}
	if snap.State != model.ActivityExited || snap.BlockedKind != "" || snap.Current.Kind != model.CurrentIdle {
		t.Fatalf("exited snapshot: %+v current=%+v", snap, snap.Current)
	}
}

func TestHCLayerFinishedChildExpires(t *testing.T) {
	now := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	hc := &fakeHC{terminals: []Terminal{{Address: "t1", Parent: "t2y", State: "finished"}}}
	layer := NewHCLayer("pi", hc)
	layer.Now = func() time.Time { return now }
	term := Terminal{Address: "t2y", State: "live", Status: Status{App: "pi", State: "working"}}
	snap := &model.RunActivity{}

	if err := layer.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Children) != 1 {
		t.Fatalf("fresh finished child missing: %+v", snap.Children)
	}
	now = now.Add(finishedChildTTL + time.Second)
	if err := layer.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Children) != 0 {
		t.Fatalf("finished child did not expire: %+v", snap.Children)
	}
}

func TestHCLayerListErrorStillFillsBase(t *testing.T) {
	now := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	hc := &fakeHC{err: errors.New("hc ls failed")}
	layer := NewHCLayer("pi", hc)
	layer.Now = func() time.Time { return now }
	snap := &model.RunActivity{}
	term := Terminal{
		Address: "t2y", State: "live", Turn: 4,
		Status: Status{App: "pi", State: "working", Msg: "still here"},
	}
	err := layer.Poll(context.Background(), term, snap)
	if err == nil || !strings.Contains(err.Error(), "hc ls failed") {
		t.Fatalf("expected list error, got %v", err)
	}
	if snap.State != model.ActivityWorking || snap.StatusMsg != "still here" || snap.Turn != 4 ||
		snap.Current.Kind != model.CurrentResponding {
		t.Fatalf("hc layer did not fill base on list error: %+v current=%+v", snap, snap.Current)
	}
	if snap.Children == nil || len(snap.Children) != 0 {
		t.Fatalf("children should be an empty array: %#v", snap.Children)
	}
}

func TestHCLayerChildActiveWaits(t *testing.T) {
	now := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	hc := &fakeHC{terminals: []Terminal{{Address: "t1", Parent: "t2y", State: "live", Status: Status{State: "working"}}}}
	layer := NewHCLayer("pi", hc)
	layer.Now = func() time.Time { return now }
	snap := &model.RunActivity{}
	term := Terminal{Address: "t2y", State: "live", Status: Status{App: "pi", State: "working"}}
	if err := layer.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.Current.Kind != model.CurrentWaitingChildren {
		t.Fatalf("expected waiting_children, got %+v", snap.Current)
	}
}

func TestHCLayerPrepareIsNoOp(t *testing.T) {
	argv, env := NewHCLayer("pi", nil).Prepare(model.AgentRun{}, workspace.Workspace{})
	if len(argv) != 0 || len(env) != 0 {
		t.Fatalf("Prepare = %v %v, want nil,nil", argv, env)
	}
}

func TestParseTerminalFixtures(t *testing.T) {
	// Shape of `hc get --json` from hc 0.1.20.
	rawGet := `{
		"address":"t2y","name":"proj-b3cc0261","state":"live","cwd":"/w","turn":7,
		"status":{"app":"pi","state":"working","msg":"building","progress":40,"title":"π"},
		"status_ms":1797415085352,
		"records":{"bg1":{"app":"claude","state":"working","msg":"tests"}},
		"foreground":{"pid":100,"name":"pi","argv":["pi"],"cwd":"/w"},
		"parent":null,"labels":{},"title":"π - INFRA-24"
	}`
	tm, err := ParseTerminal([]byte(rawGet))
	if err != nil {
		t.Fatal(err)
	}
	if tm.RunState() != "working" || tm.Turn != 7 || tm.Status.App != "pi" || tm.Status.Msg != "building" ||
		tm.StatusTime().UnixMilli() != 1797415085352 || tm.Foreground == nil || tm.Foreground.PID != 100 ||
		tm.Records["bg1"].Msg != "tests" || tm.Parent != "" {
		t.Fatalf("parsed get: %+v", tm)
	}

	// Shape of `hc ls --all --json`: status is a bare string, parent is set.
	var ls struct {
		Terminals []Terminal `json:"terminals"`
	}
	rawLS := `{"terminals":[
		{"address":"t2c","agent":"pi","name":"qual","parent":"t2y","state":"live","status":"working","turn":1},
		{"address":"t2d","agent":"bash","state":"finished","exit_code":0,"turn":3}
	]}`
	if err := json.Unmarshal([]byte(rawLS), &ls); err != nil {
		t.Fatal(err)
	}
	if len(ls.Terminals) != 2 {
		t.Fatalf("ls terminals: %+v", ls.Terminals)
	}
	child := ls.Terminals[0]
	if child.Status.State != "working" || child.Parent != "t2y" || child.Agent != "pi" || child.Name != "qual" {
		t.Fatalf("ls child: %+v", child)
	}
	if ls.Terminals[1].RunState() != "finished" {
		t.Fatalf("ls finished run state: %q", ls.Terminals[1].RunState())
	}

	// A finished terminal still carrying an old status reads finished.
	fin, _ := ParseTerminal([]byte(`{"state":"finished","status":{"state":"idle"},"turn":3}`))
	if fin.RunState() != "finished" {
		t.Fatalf("finished terminal parsed as %q", fin.RunState())
	}
}

func TestProcessSummary(t *testing.T) {
	cases := []struct {
		p    Process
		want string
	}{
		{Process{Name: "bash", Argv: []string{"/bin/bash", "-c", "nix build .#checks\nnext"}}, "nix build .#checks"},
		{Process{Name: "go", Argv: []string{"/usr/bin/go", "test", "./..."}}, "test ./..."},
		{Process{Name: "nix", Argv: []string{"nix", "build", ".#checks"}}, "build .#checks"},
		{Process{Name: "claude", Argv: []string{"/usr/bin/claude"}}, "claude"},
		{Process{Name: "bash", Argv: []string{"bash", "-c", strings.Repeat("x", 300)}}, strings.Repeat("x", 160)},
	}
	for _, c := range cases {
		if got := processSummary(c.p); got != c.want {
			t.Fatalf("processSummary(%+v) = %q, want %q", c.p, got, c.want)
		}
	}
}

type stubObserver struct {
	argv    []string
	env     map[string]string
	prepare int
	polled  *[]string
	name    string
	err     error
}

func (s *stubObserver) Prepare(model.AgentRun, workspace.Workspace) ([]string, map[string]string) {
	s.prepare++
	return s.argv, s.env
}

func (s *stubObserver) Poll(_ context.Context, _ Terminal, _ *model.RunActivity) error {
	if s.polled != nil {
		*s.polled = append(*s.polled, s.name)
	}
	return s.err
}

func TestCompose(t *testing.T) {
	var order []string
	base := &stubObserver{name: "base", env: map[string]string{"A": "1", "B": "base"}, polled: &order}
	adapter := &stubObserver{name: "adapter", argv: []string{"--session-id", "s1"}, env: map[string]string{"B": "adapter"}, polled: &order}
	c := Compose(base, adapter, nil)
	argv, env := c.Prepare(model.AgentRun{}, workspace.Workspace{})
	if !reflect.DeepEqual(argv, []string{"--session-id", "s1"}) || env["A"] != "1" || env["B"] != "adapter" {
		t.Fatalf("Prepare = %v %v", argv, env)
	}
	if base.prepare != 1 || adapter.prepare != 1 {
		t.Fatalf("prepare counts: %d %d", base.prepare, adapter.prepare)
	}
	if err := c.Poll(context.Background(), Terminal{}, &model.RunActivity{}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(order, []string{"base", "adapter"}) {
		t.Fatalf("Poll order = %v", order)
	}
}

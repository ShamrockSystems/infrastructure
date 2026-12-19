package observe

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/workspace"
)

func TestHCLayerSnapshot(t *testing.T) {
	now := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	statusAt := now.Add(-45 * time.Second)
	layer := NewHCLayer("pi")
	layer.Now = func() time.Time { return now }

	term := Terminal{
		Address: "t2y", Name: "proj-b3cc0261", State: "live", Cwd: "/w", Turn: 7,
		Status:   Status{App: "pi", State: "working", Msg: "building INFRA-24"},
		StatusMS: statusAt.UnixMilli(),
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
	// Without a transcript adapter a working agent is "responding"; the pi
	// layer refines it to the tool in flight.
	if snap.Current.Kind != model.CurrentResponding {
		t.Fatalf("current: %+v", snap.Current)
	}
}

func TestHCLayerBlockedAndExited(t *testing.T) {
	now := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	layer := NewHCLayer("")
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

func TestHCLayerPrepareIsNoOp(t *testing.T) {
	argv, env := NewHCLayer("pi").Prepare(model.AgentRun{}, workspace.Workspace{})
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
		tm.StatusTime().UnixMilli() != 1797415085352 {
		t.Fatalf("parsed get: %+v", tm)
	}

	// Shape of `hc ls --all --json`: status is a bare string.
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
	if child.Status.State != "working" || child.Name != "qual" {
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

package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/runner/observe"
	"shamrock.systems/projects/internal/workspace"
)

// TestAdoptionReadsAgyStatusLine proves a restarted runner re-adopts an agy
// run and reads only its per-run statusLine JSON file under
// $XDG_RUNTIME_DIR/projects-runner/<run>.agy.json (the payload written by
// `projects agy-statusline <run>`), never agy's conversation databases.
func TestAdoptionReadsAgyStatusLine(t *testing.T) {
	const (
		runID = "f746044b0253b8154d39decc"
		cwd   = "/work/infrastructure/wt/INFRA-27"
	)
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	// The golden fixture is historical agy 1.5.13 output; its captured model
	// text passes through unchanged, so the assertion below matches it.
	raw, err := os.ReadFile(filepath.Join("observe", "testdata", "agy-1.5.13-golden", "working.json"))
	if err != nil {
		t.Fatalf("read golden fixture: %v", err)
	}
	path := observe.AgyStatusLinePath(runID)
	if path == "" {
		t.Fatal("empty statusLine path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	clock := time.Date(2026, 12, 17, 4, 30, 0, 0, time.UTC)
	hc := &fakeRunnerHC{
		list: []observe.Terminal{{Address: "t1", Name: "proj-agy", State: "live", Cwd: cwd}},
		get: observe.Terminal{
			Address: "t1", Name: "proj-agy", State: "live", Cwd: cwd, Turn: 2,
			Status:     observe.Status{App: "agy", State: "working"},
			Foreground: &observe.Foreground{PID: 100, Name: "agy", Cwd: cwd},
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
		ID: runID, Backend: "agy:Gemini Helium (High)",
		AssumedRole: "worker", Status: model.RunWorking, HCAddr: "t1", HCName: "proj-agy",
	}
	var posts []model.RunActivity
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		if path == "/v1/runner/heartbeat" && dst != nil {
			body, _ := json.Marshal(map[string]any{"runs": []model.AgentRun{adoptRun}})
			if err := json.Unmarshal(body, dst); err != nil {
				return 0, err
			}
		}
		if path == "/v1/runner/runs/"+runID+"/activity" {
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
	if r.active[runID] == nil {
		t.Fatal("agy run was not adopted")
	}
	r.syncActiveRuns(ctx)
	if len(posts) != 1 {
		t.Fatalf("activity posts = %d, want 1", len(posts))
	}
	a := posts[0]
	if a.Source.CLI != "agy" || a.Source.Version != "1.5.13" ||
		a.Source.SessionID != "0b5c7a1e-2f4d-4a6b-9c8e-7d1f3a5b6c8e" ||
		a.Source.Confidence != model.ConfidenceStatus {
		t.Fatalf("adopted activity source: %+v", a.Source)
	}
	if a.Model != "Gemini 4 Hydrogen (High)" || a.Counters.ContextPct != 1.9 {
		t.Fatalf("adopted model/counters: %q %+v", a.Model, a.Counters)
	}
	if len(a.Children) != 2 {
		t.Fatalf("adopted children = %+v", a.Children)
	}
	states := map[string]bool{}
	for _, c := range a.Children {
		if c.Kind != model.ChildSubagent {
			t.Fatalf("child kind: %+v", c)
		}
		states[c.State] = true
	}
	if !states["running"] || !states["waiting"] {
		t.Fatalf("adopted child states = %+v", a.Children)
	}
}

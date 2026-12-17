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

// TestAdoptionReadsPiTranscript proves a restarted runner re-adopts a pi run
// and finds the transcript deterministically from the run id pinned at
// launch, even for a claude-bridge model, without counting the bridge's own
// Claude files. The golden fixture is the redacted pi 1.6 session from the
// observer tests.
func TestAdoptionReadsPiTranscript(t *testing.T) {
	const (
		sessionID = "pi-1.6-golden"
		cwd       = "/work/infrastructure/wt/INFRA-25"
		lastText  = "Pushed the branch; opening the PR next."
	)
	sessionDir := t.TempDir()
	raw, err := os.ReadFile(filepath.Join("observe", "testdata", "2026-12-17T03-04-00-243Z_"+sessionID+".jsonl"))
	if err != nil {
		t.Fatalf("read golden fixture: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sessionDir, "2026-12-17T03-04-00-243Z_"+sessionID+".jsonl"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", sessionDir)

	// A claude-bridge run also leaves Claude Code's own transcript and live
	// session file under ~/.claude; they must be ignored.
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeDir := filepath.Join(home, ".claude", "projects", "-w")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeLine := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"bash","input":{"command":"duplicate"}}]}}`
	if err := os.WriteFile(filepath.Join(claudeDir, "bridge.jsonl"), []byte(claudeLine+"\n"+claudeLine+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	clock := time.Date(2026, 12, 17, 3, 10, 0, 0, time.UTC)
	hc := &fakeRunnerHC{
		list: []observe.Terminal{{Address: "t1", Name: "proj-pi", State: "live", Cwd: cwd}},
		get: observe.Terminal{
			Address: "t1", Name: "proj-pi", State: "live", Cwd: cwd, Turn: 3,
			Status: observe.Status{App: "pi", State: "working", Msg: "INFRA-25"},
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
		ID: sessionID, Backend: "pi:claude-bridge/claude-opus-5-5:high",
		AssumedRole: "worker", Status: model.RunWorking, HCAddr: "t1", HCName: "proj-pi",
	}
	var posts []model.RunActivity
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		if path == "/v1/runner/heartbeat" && dst != nil {
			body, _ := json.Marshal(map[string]any{"runs": []model.AgentRun{adoptRun}})
			if err := json.Unmarshal(body, dst); err != nil {
				return 0, err
			}
		}
		if path == "/v1/runner/runs/"+sessionID+"/activity" {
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
	if r.active[sessionID] == nil {
		t.Fatal("pi run was not adopted")
	}
	r.syncActiveRuns(ctx)
	if len(posts) != 1 {
		t.Fatalf("activity posts = %d, want 1", len(posts))
	}
	a := posts[0]
	if a.Source.CLI != "pi" || a.Source.SessionID != sessionID || a.Source.Confidence != model.ConfidenceTranscript {
		t.Fatalf("adopted activity source: %+v", a.Source)
	}
	if a.Counters.ToolCalls != 5 || a.Counters.AssistantMessages != 3 || a.Counters.ToolErrors != 1 {
		t.Fatalf("adopted counters (bridge counted twice?): %+v", a.Counters)
	}
	if a.LastText != lastText {
		t.Fatalf("adopted last_text = %q", a.LastText)
	}
	if a.Current.Kind != model.CurrentResponding || a.Current.Tool != "" {
		t.Fatalf("adopted current: %+v", a.Current)
	}
}

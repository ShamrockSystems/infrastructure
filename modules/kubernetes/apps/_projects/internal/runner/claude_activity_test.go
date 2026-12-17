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

// TestAdoptionReadsClaudeTranscript proves a restarted runner re-adopts a
// Claude Code run and finds its transcript deterministically from the run id
// pinned at launch (the run id is already a UUID here, so it is the session
// id), plus the subagent metadata and the live session file that turns hc's
// idle into working. The golden fixture is the redacted Claude Code 2.1.329
// excerpt from the observer tests.
func TestAdoptionReadsClaudeTranscript(t *testing.T) {
	const (
		sessionID = "3f7c2d9e-8b4a-4e6f-9a1c-5d2b7e6f8a90"
		cwd       = "/work/infrastructure/wt/INFRA-26"
		lastText  = "Pushed the branch; opening the PR next."
	)
	fixtureDir := filepath.Join("observe", "testdata", "claude-2.1.329-golden")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	projDir := filepath.Join(home, ".claude", "projects", "-work-infrastructure-wt-INFRA-26")
	if err := os.MkdirAll(filepath.Join(projDir, sessionID, "subagents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude", "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustCopy := func(src, dst string) {
		t.Helper()
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Fatalf("read fixture %s: %v", src, err)
		}
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustCopy(
		filepath.Join(fixtureDir, "-work-infrastructure-wt-INFRA-26", sessionID+".jsonl"),
		filepath.Join(projDir, sessionID+".jsonl"),
	)
	for _, name := range []string{"agent-a1b2c3d4e5f60718.meta.json", "agent-acafd9d017e1b7fda.meta.json"} {
		mustCopy(
			filepath.Join(fixtureDir, "-work-infrastructure-wt-INFRA-26", sessionID, "subagents", name),
			filepath.Join(projDir, sessionID, "subagents", name),
		)
	}
	mustCopy(
		filepath.Join(fixtureDir, "sessions", "100.json"),
		filepath.Join(home, ".claude", "sessions", "100.json"),
	)

	clock := time.Date(2026, 12, 17, 2, 10, 0, 0, time.UTC)
	hc := &fakeRunnerHC{
		list: []observe.Terminal{{Address: "t1", Name: "proj-claude", State: "live", Cwd: cwd}},
		get: observe.Terminal{
			Address: "t1", Name: "proj-claude", State: "live", Cwd: cwd, Turn: 3,
			Status:     observe.Status{App: "claude-code", State: "idle"},
			Foreground: &observe.Foreground{PID: 100, Name: "claude", Cwd: cwd},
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
		ID: sessionID, Backend: "claude:claude-opus-5-5",
		AssumedRole: "worker", Status: model.RunWorking, HCAddr: "t1", HCName: "proj-claude",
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
		t.Fatal("claude run was not adopted")
	}
	r.syncActiveRuns(ctx)
	if len(posts) != 1 {
		t.Fatalf("activity posts = %d, want 1", len(posts))
	}
	a := posts[0]
	if a.Source.CLI != "claude" || a.Source.SessionID != sessionID ||
		a.Source.Version != "2.1.329" || a.Source.Confidence != model.ConfidenceTranscript {
		t.Fatalf("adopted activity source: %+v", a.Source)
	}
	if a.State != model.ActivityWorking || a.Turn != 3 {
		t.Fatalf("adopted state/turn: %q/%d (session busy should override hc idle)", a.State, a.Turn)
	}
	if a.Counters.ToolCalls != 4 || a.Counters.AssistantMessages != 3 || a.Counters.ToolErrors != 1 ||
		a.Counters.InputTokens != 6 || a.Counters.OutputTokens != 1456 || a.Counters.CacheReadTokens != 115686 {
		t.Fatalf("adopted counters: %+v", a.Counters)
	}
	if a.Counters.CostUSD != 0.0123 || a.Counters.ContextPct != 0 {
		t.Fatalf("adopted cost/context: %+v", a.Counters)
	}
	if a.LastText != lastText {
		t.Fatalf("adopted last_text = %q", a.LastText)
	}
	if len(a.Children) != 2 {
		t.Fatalf("adopted children = %+v", a.Children)
	}
	byID := map[string]model.ActivityChild{}
	for _, c := range a.Children {
		byID[c.ID] = c
	}
	if c := byID["agent-a1b2c3d4e5f60718"]; c.Kind != model.ChildSubagent || c.State != "running" || c.Name != "Fetch docs" || c.Agent != "web-fetch" {
		t.Fatalf("running subagent child: %+v", c)
	}
	if c := byID["agent-acafd9d017e1b7fda"]; c.Kind != model.ChildSubagent || c.State != "finished" || c.Name != "Search the code" {
		t.Fatalf("finished subagent child: %+v", c)
	}
	if a.Current.Kind != model.CurrentWaitingChildren {
		t.Fatalf("adopted current: %+v", a.Current)
	}
}

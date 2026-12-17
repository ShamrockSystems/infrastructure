package observe

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/workspace"
)

// The golden fixture is a redacted excerpt of a real Claude Code 2.1.329 run:
// record shapes, version fields, per-block assistant lines (shared message.id
// and usage), tool names/arguments, subagent metadata and live session file
// are Claude Code's; prompts, attachment/system text, thinking, tool inputs
// (beyond the safe keys a derived summary uses), tool results and MCP content
// were replaced with placeholders, and usage numbers, timestamps and costs are
// synthetic. No real transcript text or secret is committed.
const (
	claudeGoldenSessionID = "3f7c2d9e-8b4a-4e6f-9a1c-5d2b7e6f8a90"
	claudeGoldenCwd       = "/work/infrastructure/wt/INFRA-26"
	claudeGoldenEncoded   = "-work-infrastructure-wt-INFRA-26"
	claudeGoldenProjects  = "testdata/claude-2.1.329-golden"
	claudeGoldenSessions  = "testdata/claude-2.1.329-golden/sessions"
	claudeGoldenPID       = 100
	claudeGoldenLastText  = "Pushed the branch; opening the PR next."
	claudeGoldenWindow    = 200000
)

func claudeGoldenTranscriptPath() string {
	return filepath.Join(claudeGoldenProjects, claudeGoldenEncoded, claudeGoldenSessionID+".jsonl")
}

func claudeGoldenLines(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(claudeGoldenTranscriptPath())
	if err != nil {
		t.Fatalf("read claude fixture: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) < 20 {
		t.Fatalf("claude fixture has only %d lines", len(lines))
	}
	return lines
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func copyFixtureFile(t *testing.T, src, dst string) {
	t.Helper()
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read fixture %s: %v", src, err)
	}
	writeFile(t, dst, string(raw))
}

func writeClaudeTranscript(t *testing.T, projectsDir, cwd, sessionID string, lines ...string) string {
	t.Helper()
	path := filepath.Join(projectsDir, claudeEncodeCwd(cwd), sessionID+".jsonl")
	writeFile(t, path, strings.Join(lines, "\n")+"\n")
	return path
}

func newClaudeTestLayer(sessionID, projectsDir, sessionsDir, cwd string) *ClaudeLayer {
	layer := NewClaudeLayer(model.AgentRun{ID: sessionID})
	layer.SessionID = sessionID
	layer.Cwd = cwd
	layer.ProjectsDir = projectsDir
	layer.SessionsDir = sessionsDir
	return layer
}

func claudeTerminal(state string) Terminal {
	return Terminal{
		Address:    "t-claude",
		Name:       "proj-claude",
		State:      "live",
		Cwd:        claudeGoldenCwd,
		Turn:       4,
		Status:     Status{App: "claude-code", State: state, Msg: "INFRA-26"},
		Foreground: &Foreground{PID: claudeGoldenPID, Name: "claude", Cwd: claudeGoldenCwd},
	}
}

func writeClaudeLiveSession(t *testing.T, sessionsDir string, pid int, sessionID, status string, updatedAt time.Time, version string) {
	t.Helper()
	body := map[string]any{
		"pid":             pid,
		"sessionId":       sessionID,
		"cwd":             claudeGoldenCwd,
		"status":          status,
		"statusUpdatedAt": updatedAt.UnixMilli(),
		"name":            "golden-26",
		"version":         version,
		"entrypoint":      "cli",
		"kind":            "interactive",
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(sessionsDir, fmt.Sprintf("%d.json", pid)), string(raw)+"\n")
}

func claudeTextLine(n int, ts, text string, input, output int64) string {
	body := map[string]any{
		"type":        "assistant",
		"uuid":        fmt.Sprintf("22222222-2222-4222-8222-%012d", n),
		"parentUuid":  nil,
		"sessionId":   claudeGoldenSessionID,
		"version":     "2.1.329",
		"timestamp":   ts,
		"cwd":         claudeGoldenCwd,
		"isSidechain": false,
		"userType":    "external",
		"entrypoint":  "cli",
		"effort":      "medium",
		"message": map[string]any{
			"id":          fmt.Sprintf("msg_test_%d", n),
			"role":        "assistant",
			"model":       "claude-opus-5-5",
			"content":     []map[string]any{{"type": "text", "text": text}},
			"stop_reason": "end_turn",
			"usage": map[string]any{
				"input_tokens":                input,
				"output_tokens":               output,
				"cache_creation_input_tokens": 0,
				"cache_read_input_tokens":     0,
			},
		},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// TestClaudeGoldenFixture checks the transcript, subagent and session-file
// fields derived from the redacted real Claude Code 2.1.329 fixtures:
// counters (each assistant message counted once across its per-block lines),
// context %, model/thinking, recent entries with derived summaries (never
// tool content/prompts/thinking), last_text, children and the responding
// current state.
func TestClaudeGoldenFixture(t *testing.T) {
	layer := newClaudeTestLayer(claudeGoldenSessionID, claudeGoldenProjects, claudeGoldenSessions, claudeGoldenCwd)
	layer.ContextWindow = func(model string) int {
		if model != "claude-opus-5-5" {
			t.Errorf("ContextWindow(%q) called", model)
		}
		return claudeGoldenWindow
	}
	base := NewHCLayer("claude", &fakeHC{})
	now := time.Date(2026, 12, 17, 2, 10, 0, 0, time.UTC)
	base.Now = func() time.Time { return now }
	base.Proc = fakeProc{claudeGoldenPID: {PID: claudeGoldenPID, Name: "claude", Argv: []string{"claude"}, Cwd: claudeGoldenCwd}}
	obs := Compose(base, layer)

	snap := &model.RunActivity{Children: []model.ActivityChild{}, Recent: []model.ActivityRecent{}}
	if err := obs.Poll(context.Background(), claudeTerminal("working"), snap); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if snap.Source.CLI != "claude" || snap.Source.SessionID != claudeGoldenSessionID ||
		snap.Source.Version != "2.1.329" || snap.Source.Confidence != model.ConfidenceTranscript {
		t.Fatalf("source: %+v", snap.Source)
	}
	if snap.State != model.ActivityWorking || snap.Turn != 4 || snap.StatusMsg != "INFRA-26" {
		t.Fatalf("hc fields: %+v", snap)
	}
	if snap.Model != "claude-opus-5-5" || snap.Thinking != "medium" {
		t.Fatalf("model/thinking: %q/%q", snap.Model, snap.Thinking)
	}
	want := model.ActivityCounters{
		ToolCalls:         4,
		ToolErrors:        1,
		AssistantMessages: 3,
		InputTokens:       6,
		OutputTokens:      1456,
		CacheReadTokens:   115686,
		ContextPct:        23.7,
		CostUSD:           0.0123,
	}
	got := snap.Counters
	if got.ToolCalls != want.ToolCalls || got.ToolErrors != want.ToolErrors ||
		got.AssistantMessages != want.AssistantMessages || got.InputTokens != want.InputTokens ||
		got.OutputTokens != want.OutputTokens || got.CacheReadTokens != want.CacheReadTokens {
		t.Fatalf("counters: %+v, want %+v", got, want)
	}
	if math.Abs(got.CostUSD-want.CostUSD) > 1e-9 || math.Abs(got.ContextPct-want.ContextPct) > 0.001 {
		t.Fatalf("cost/context: %+v, want %+v", got, want)
	}
	if snap.LastText != claudeGoldenLastText {
		t.Fatalf("last_text: %q", snap.LastText)
	}
	// No unmatched tool_use, but a subagent is still running
	// (agent-a1b2c3d4e5f60718 has finished:false): waiting on children.
	if snap.Current.Kind != model.CurrentWaitingChildren {
		t.Fatalf("current: %+v", snap.Current)
	}
	wantRecent := []struct {
		kind    model.RecentKind
		tool    string
		summary string
		ok      bool
		at      string
	}{
		{model.RecentTool, "Bash", "go test ./...", true, "2026-12-17T02:00:03.5Z"},
		{model.RecentError, "Read", "modules/kubernetes/apps/_projects/internal/runner/observe/observe.go", false, "2026-12-17T02:00:03.6Z"},
		{model.RecentTool, "Agent", "Fetch docs", true, "2026-12-17T02:00:11Z"},
		{model.RecentTool, "mcp__shamrock_projects__claim_ticket", "key: INFRA-26", true, "2026-12-17T02:00:11.1Z"},
		{model.RecentText, "", claudeGoldenLastText, true, "2026-12-17T02:00:30Z"},
	}
	if len(snap.Recent) != len(wantRecent) {
		t.Fatalf("recent len=%d: %+v", len(snap.Recent), snap.Recent)
	}
	for i, w := range wantRecent {
		r := snap.Recent[i]
		at, _ := time.Parse(time.RFC3339Nano, w.at)
		if r.Kind != w.kind || r.Tool != w.tool || r.Summary != w.summary || r.OK != w.ok || !r.At.Equal(at) {
			t.Fatalf("recent[%d] = %+v, want %+v", i, r, w)
		}
	}
	if len(snap.Children) != 2 {
		t.Fatalf("children = %+v", snap.Children)
	}
	running := findChild(t, snap.Children, "agent-a1b2c3d4e5f60718")
	if running.Kind != model.ChildSubagent || running.Name != "Fetch docs" || running.Agent != "web-fetch" || running.State != "running" {
		t.Fatalf("running subagent child: %+v", running)
	}
	finished := findChild(t, snap.Children, "agent-acafd9d017e1b7fda")
	if finished.Kind != model.ChildSubagent || finished.Name != "Search the code" || finished.Agent != "Explore" || finished.State != "finished" {
		t.Fatalf("finished subagent child: %+v", finished)
	}
	// Never ship prompts, thinking, tool results, attachment/system text or
	// subagent prompts from the fixture (all appear as placeholders).
	encoded, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{
		"[redacted prompt]", "[redacted thinking]", "[redacted tool output]",
		"[redacted system prompt]", "[redacted attachment]", "[redacted subagent prompt]",
		"[redacted signature]", "[redacted description]", "redacted account", "redacted org",
	} {
		if strings.Contains(string(encoded), leak) {
			t.Fatalf("snapshot leaked %q:\n%s", leak, encoded)
		}
	}
}

func TestClaudePreparePinsUUID(t *testing.T) {
	run := model.AgentRun{ID: "42a59fd8db8bc782e3d4c4bb", Backend: "claude:claude-opus-5-5"}
	layer := NewClaudeLayer(run)
	argv, env := layer.Prepare(run, workspace.Workspace{Dir: claudeGoldenCwd})
	if len(argv) != 2 || argv[0] != "--session-id" || !validUUID(argv[1]) {
		t.Fatalf("Prepare argv = %v, want --session-id <uuid>", argv)
	}
	if len(env) != 0 {
		t.Fatalf("Prepare env = %v", env)
	}
	if layer.SessionID != argv[1] || layer.Cwd != claudeGoldenCwd {
		t.Fatalf("Prepare state = %q %q", layer.SessionID, layer.Cwd)
	}
	// Deterministic from the run id, so adoption pins the same session file.
	if again := claudeSessionID(run.ID); again != argv[1] {
		t.Fatalf("session id not deterministic: %q vs %q", again, argv[1])
	}
	if other := claudeSessionID("another-run"); other == argv[1] || !validUUID(other) {
		t.Fatalf("different run id must yield a different UUID, got %q", other)
	}
	// A run id that is already a UUID is used as is.
	if got := claudeSessionID(claudeGoldenSessionID); got != claudeGoldenSessionID {
		t.Fatalf("UUID run id = %q", got)
	}
	if argv, _ := NewClaudeLayer(model.AgentRun{}).Prepare(model.AgentRun{}, workspace.Workspace{}); argv != nil {
		t.Fatalf("empty run id must not pin a session: %v", argv)
	}

	// ForBackend gives a claude run the Claude adapter and its --session-id.
	obs := ForBackend(run, &fakeHC{})
	argv2, _ := obs.Prepare(run, workspace.Workspace{Dir: claudeGoldenCwd})
	if len(argv2) != 2 || argv2[0] != "--session-id" || !validUUID(argv2[1]) {
		t.Fatalf("ForBackend(claude) Prepare = %v", argv2)
	}
}

func TestClaudeEncodeCwdAndDiscovery(t *testing.T) {
	cases := map[string]string{
		claudeGoldenCwd:                                           "-work-infrastructure-wt-INFRA-26",
		"/home/shamrock/work/dungeon_forge":                       "-home-shamrock-work-dungeon-forge",
		"/home/shamrock/work/.projects/infrastructure/wt/INFRA-4": "-home-shamrock-work--projects-infrastructure-wt-INFRA-4",
	}
	for cwd, want := range cases {
		if got := claudeEncodeCwd(cwd); got != want {
			t.Fatalf("claudeEncodeCwd(%q) = %q, want %q", cwd, got, want)
		}
	}

	claudeDir := t.TempDir()
	projDir := filepath.Join(claudeDir, "projects", claudeGoldenEncoded)
	copyFixtureFile(t, claudeGoldenTranscriptPath(), filepath.Join(projDir, claudeGoldenSessionID+".jsonl"))
	copyFixtureFile(t, filepath.Join(claudeGoldenProjects, claudeGoldenEncoded, claudeGoldenSessionID, "subagents", "agent-a1b2c3d4e5f60718.meta.json"),
		filepath.Join(projDir, claudeGoldenSessionID, "subagents", "agent-a1b2c3d4e5f60718.meta.json"))
	sessDir := filepath.Join(claudeDir, "sessions")
	copyFixtureFile(t, filepath.Join(claudeGoldenSessions, "100.json"), filepath.Join(sessDir, "100.json"))

	layer := NewClaudeLayer(model.AgentRun{ID: claudeGoldenSessionID, Backend: "claude"})
	layer.ClaudeDir = claudeDir
	layer.Cwd = claudeGoldenCwd
	snap := &model.RunActivity{}
	if err := layer.Poll(context.Background(), claudeTerminal("idle"), snap); err != nil {
		t.Fatal(err)
	}
	if snap.Source.Confidence != model.ConfidenceTranscript || snap.Source.Version != "2.1.329" ||
		snap.Counters.ToolCalls != 4 || snap.LastText != claudeGoldenLastText {
		t.Fatalf("session not found deterministically: %+v last=%q", snap, snap.LastText)
	}
	// The live session file (busy) turns hc's idle into working.
	if snap.State != model.ActivityWorking {
		t.Fatalf("session status not applied: %+v", snap.State)
	}
	if len(snap.Children) != 1 || snap.Children[0].ID != "agent-a1b2c3d4e5f60718" {
		t.Fatalf("subagent dir not found through ClaudeDir: %+v", snap.Children)
	}
}

// TestClaudeCurrentToolIsUnmatchedToolUse writes the fixture up to the two
// unmatched tool_use blocks of message 1, then appends their tool_results and
// checks the current tool flips to responding since the last entry. It also
// proves the per-block lines of one assistant message count once.
func TestClaudeCurrentToolIsUnmatchedToolUse(t *testing.T) {
	lines := claudeGoldenLines(t)
	dir := t.TempDir()
	path := writeClaudeTranscript(t, dir, claudeGoldenCwd, claudeGoldenSessionID, lines[:9]...)
	layer := newClaudeTestLayer(claudeGoldenSessionID, dir, t.TempDir(), claudeGoldenCwd)
	snap := &model.RunActivity{}

	if err := layer.Poll(context.Background(), claudeTerminal("working"), snap); err != nil {
		t.Fatal(err)
	}
	// Lines 6..8 are thinking, Bash and Read blocks of the same message:
	// one assistant message, one usage contribution, two tool calls.
	if snap.Counters.AssistantMessages != 1 || snap.Counters.ToolCalls != 2 || snap.Counters.ToolErrors != 0 {
		t.Fatalf("prefix counters: %+v", snap.Counters)
	}
	if snap.Counters.InputTokens != 2 || snap.Counters.OutputTokens != 115 || snap.Counters.CacheReadTokens != 25686 {
		t.Fatalf("prefix usage doubled: %+v", snap.Counters)
	}
	if snap.Current.Kind != model.CurrentTool || snap.Current.Tool != "Bash" || snap.Current.Summary != "go test ./..." {
		t.Fatalf("current while tool running: %+v", snap.Current)
	}
	start, _ := time.Parse(time.RFC3339Nano, "2026-12-17T02:00:03.1Z")
	if snap.Current.StartedAt == nil || !snap.Current.StartedAt.Equal(start) {
		t.Fatalf("tool start = %v", snap.Current.StartedAt)
	}
	if len(snap.Recent) != 0 || snap.LastText != "" {
		t.Fatalf("unexpected fields before results: %+v", snap)
	}

	appendFile(t, path, strings.Join(lines[9:11], "\n")+"\n")
	if err := layer.Poll(context.Background(), claudeTerminal("working"), snap); err != nil {
		t.Fatal(err)
	}
	if snap.Counters.AssistantMessages != 1 || snap.Counters.ToolCalls != 2 || snap.Counters.ToolErrors != 1 {
		t.Fatalf("incremental counters doubled or lost: %+v", snap.Counters)
	}
	if snap.Current.Kind != model.CurrentResponding || snap.Current.Tool != "" || snap.Current.Summary != "" {
		t.Fatalf("current after results: %+v", snap.Current)
	}
	last, _ := time.Parse(time.RFC3339Nano, "2026-12-17T02:00:03.6Z")
	if snap.Current.StartedAt == nil || !snap.Current.StartedAt.Equal(last) {
		t.Fatalf("responding start = %v", snap.Current.StartedAt)
	}
	if len(snap.Recent) != 2 || snap.Recent[0].Tool != "Bash" || snap.Recent[1].Tool != "Read" ||
		snap.Recent[0].Kind != model.RecentTool || snap.Recent[1].Kind != model.RecentError {
		t.Fatalf("recent after results: %+v", snap.Recent)
	}
}

// TestClaudeIncrementalReadCap appends more than 1 MiB and proves one Poll
// reads at most 1 MiB: the entry after the padding arrives only on the next
// tick, and nothing is counted twice.
func TestClaudeIncrementalReadCap(t *testing.T) {
	dir := t.TempDir()
	first := `{"type":"user","sessionId":"` + claudeGoldenSessionID + `","version":"2.1.329","timestamp":"2026-12-17T02:00:00Z","message":{"role":"user","content":"[redacted prompt]"}}`
	path := writeClaudeTranscript(t, dir, claudeGoldenCwd, claudeGoldenSessionID, first)
	layer := newClaudeTestLayer(claudeGoldenSessionID, dir, t.TempDir(), claudeGoldenCwd)
	snap := &model.RunActivity{}
	if err := layer.Poll(context.Background(), claudeTerminal("working"), snap); err != nil {
		t.Fatal(err)
	}
	if !layer.ready || !layer.opened || layer.offset == 0 {
		t.Fatalf("layer did not adopt the small transcript: %+v", layer)
	}

	var lines []string
	pad := strings.Repeat("x", 20_000)
	for i := 0; i < 60; i++ {
		lines = append(lines, fmt.Sprintf(`{"type":"api-request-blob","sessionId":%q,"hash":"[redacted]","blob":%q}`, claudeGoldenSessionID, pad))
	}
	late := `{"type":"assistant","uuid":"33333333-3333-4333-8333-000000000001","sessionId":"` + claudeGoldenSessionID + `","version":"2.1.329","timestamp":"2026-12-17T02:05:00Z","effort":"high","message":{"id":"msg_late","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"late text"}],"usage":{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`
	lines = append(lines, late)
	appendFile(t, path, strings.Join(lines, "\n")+"\n")
	before := layer.offset

	if err := layer.Poll(context.Background(), claudeTerminal("working"), snap); err != nil {
		t.Fatal(err)
	}
	if layer.offset-before > claudeMaxReadPerTick {
		t.Fatalf("one poll read %d bytes (cap %d)", layer.offset-before, claudeMaxReadPerTick)
	}
	if snap.LastText != "" || snap.Counters.AssistantMessages != 0 {
		t.Fatalf("read past the 1 MiB cap in one tick: %+v last=%q", snap.Counters, snap.LastText)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if layer.offset >= fi.Size() {
		t.Fatalf("expected unread bytes after one tick (offset %d, size %d)", layer.offset, fi.Size())
	}
	if layer.degraded {
		t.Fatal("unknown api-request-blob records must not degrade the transcript")
	}

	if err := layer.Poll(context.Background(), claudeTerminal("working"), snap); err != nil {
		t.Fatal(err)
	}
	if snap.LastText != "late text" || snap.Counters.AssistantMessages != 1 || snap.Counters.InputTokens != 10 ||
		snap.Model != "claude-opus-5-5" || snap.Thinking != "high" {
		t.Fatalf("late entry not picked up on second tick: %+v last=%q", snap.Counters, snap.LastText)
	}
	if layer.offset != fi.Size() {
		t.Fatalf("offset = %d, want size %d", layer.offset, fi.Size())
	}
	if snap.Counters.ToolCalls != 0 || snap.Counters.ToolErrors != 0 {
		t.Fatalf("padding should not add counters: %+v", snap.Counters)
	}
}

// TestClaudeAdoptionTailRebuildsFromLast256KiB puts an early assistant text
// before a >256 KiB gap and a late assistant text at the end; a fresh observer
// (runner restart) must only see the tail.
func TestClaudeAdoptionTailRebuildsFromLast256KiB(t *testing.T) {
	dir := t.TempDir()
	early := claudeTextLine(1, "2026-12-17T02:00:01Z", "early text", 999, 99)
	var lines []string
	lines = append(lines, early)
	pad := strings.Repeat("x", 20_000)
	for i := 0; i < 16; i++ {
		lines = append(lines, fmt.Sprintf(`{"type":"api-request-blob","sessionId":%q,"blob":%q}`, claudeGoldenSessionID, pad))
	}
	late := claudeTextLine(2, "2026-12-17T02:05:00Z", "late text", 20, 10)
	lines = append(lines, late)
	path := writeClaudeTranscript(t, dir, claudeGoldenCwd, claudeGoldenSessionID, lines...)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() <= claudeAdoptionTail+1024 {
		t.Fatalf("test file too small for adoption tail: %d bytes", fi.Size())
	}

	layer := newClaudeTestLayer(claudeGoldenSessionID, dir, t.TempDir(), claudeGoldenCwd)
	snap := &model.RunActivity{}
	if err := layer.Poll(context.Background(), claudeTerminal("working"), snap); err != nil {
		t.Fatal(err)
	}
	if snap.Counters.AssistantMessages != 1 || snap.Counters.ToolCalls != 0 || snap.Counters.InputTokens != 20 {
		t.Fatalf("adoption counted pre-tail entries: %+v", snap.Counters)
	}
	if snap.LastText != "late text" {
		t.Fatalf("adoption last_text = %q", snap.LastText)
	}
	if strings.Contains(snap.LastText, "early") {
		t.Fatalf("adoption read before tail: %q", snap.LastText)
	}
	if layer.offset != fi.Size() {
		t.Fatalf("offset after adoption = %d, size = %d", layer.offset, fi.Size())
	}
}

func TestClaudeUnknownVersionDegrades(t *testing.T) {
	dir := t.TempDir()
	first := claudeTextLine(1, "2026-12-17T02:00:01Z", "hello", 5, 3)
	path := writeClaudeTranscript(t, dir, claudeGoldenCwd, claudeGoldenSessionID, first)
	subDir := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents")
	writeFile(t, filepath.Join(subDir, "agent-run1.meta.json"),
		`{"agentType":"web-fetch","description":"Fetch docs","model":"claude-haiku-5-5","toolUseId":"toolu_1","spawnDepth":1,"finished":false}`)
	sessionsDir := t.TempDir()
	writeClaudeLiveSession(t, sessionsDir, claudeGoldenPID, claudeGoldenSessionID, "busy", time.Date(2026, 12, 17, 2, 0, 0, 0, time.UTC), "2.1.329")

	layer := newClaudeTestLayer(claudeGoldenSessionID, dir, sessionsDir, claudeGoldenCwd)
	base := NewHCLayer("claude", &fakeHC{})
	now := time.Date(2026, 12, 17, 2, 10, 0, 0, time.UTC)
	base.Now = func() time.Time { return now }
	base.Proc = fakeProc{claudeGoldenPID: {PID: 101, Name: "bash", Argv: []string{"bash", "-c", "go test ./..."}, Cwd: claudeGoldenCwd, StartedAt: now.Add(-5 * time.Second)}}
	obs := Compose(base, layer)
	term := claudeTerminal("working")

	snap := &model.RunActivity{}
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if snap.Source.Confidence != model.ConfidenceTranscript || snap.Counters.AssistantMessages != 1 ||
		snap.LastText != "hello" || !hasSubagentChild(snap.Children) {
		t.Fatalf("valid prefix not adopted: %+v children=%+v", snap, snap.Children)
	}

	// A record with an unsupported version degrades to the hc layer.
	future := `{"type":"assistant","uuid":"44444444-4444-4444-8444-000000000001","sessionId":"` + claudeGoldenSessionID + `","version":"3.0.0","timestamp":"2026-12-17T02:01:00Z","message":{"id":"msg_future","role":"assistant","model":"claude-opus-6","content":[{"type":"text","text":"future format text"}],"usage":{"input_tokens":100,"output_tokens":100}}}`
	appendFile(t, path, future+"\n")
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatalf("unknown version must not fail Poll: %v", err)
	}
	if snap.Source.Confidence != model.ConfidenceStatus {
		t.Fatalf("confidence = %q, want status on unknown version", snap.Source.Confidence)
	}
	if snap.Counters != (model.ActivityCounters{}) || snap.LastText != "" || snap.Model != "" || snap.Thinking != "" {
		t.Fatalf("transcript fields leaked on degrade: %+v last=%q model=%q", snap.Counters, snap.LastText, snap.Model)
	}
	if len(snap.Recent) != 0 {
		t.Fatalf("transcript recent rows survived on degrade: %+v", snap.Recent)
	}
	if hasSubagentChild(snap.Children) {
		t.Fatalf("subagent children not withdrawn on degrade: %+v", snap.Children)
	}
	// The session file state and the hc layer's fields remain.
	if snap.State != model.ActivityWorking || snap.StatusMsg != "INFRA-26" ||
		snap.Current.Kind != model.CurrentTool || snap.Current.Tool != "bash" {
		t.Fatalf("hc layer / session state lost on degrade: state=%q current=%+v", snap.State, snap.Current)
	}

	// Degraded stays degraded even when valid records follow.
	appendFile(t, path, claudeTextLine(2, "2026-12-17T02:02:00Z", "restored?", 1, 1)+"\n")
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.Source.Confidence != model.ConfidenceStatus || snap.LastText != "" || snap.Counters.AssistantMessages != 0 {
		t.Fatalf("degraded layer recovered unexpectedly: %+v last=%q", snap.Counters, snap.LastText)
	}
}

func TestClaudeUnknownVersionVariants(t *testing.T) {
	for _, tc := range []struct {
		version  string
		accepted bool
	}{
		{"2.1.329", true},
		{"2.1", true},
		{"3.0.0", false},
		{"2.2.0", false},
		{"1.99.1", false},
		{"garbage", false},
		{"", false},
	} {
		dir := t.TempDir()
		line := fmt.Sprintf(`{"type":"assistant","uuid":"55555555-5555-4555-8555-000000000001","sessionId":%q,%s"timestamp":"2026-12-17T02:00:00Z","message":{"id":"msg_v","role":"assistant","model":"m","content":[{"type":"text","text":"future text"}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
			claudeGoldenSessionID, versionField(tc.version))
		writeClaudeTranscript(t, dir, claudeGoldenCwd, claudeGoldenSessionID, line)
		layer := newClaudeTestLayer(claudeGoldenSessionID, dir, t.TempDir(), claudeGoldenCwd)
		snap := &model.RunActivity{}
		if err := layer.Poll(context.Background(), claudeTerminal("working"), snap); err != nil {
			t.Fatalf("version %q: Poll: %v", tc.version, err)
		}
		gotAccepted := snap.Source.Confidence == model.ConfidenceTranscript && snap.LastText == "future text"
		if gotAccepted != tc.accepted {
			t.Fatalf("version %q accepted=%v (confidence=%q last=%q), want %v", tc.version, gotAccepted, snap.Source.Confidence, snap.LastText, tc.accepted)
		}
		if !tc.accepted && (snap.Counters != (model.ActivityCounters{}) || snap.LastText != "") {
			t.Fatalf("version %q leaked fields on degrade: %+v last=%q", tc.version, snap.Counters, snap.LastText)
		}
	}
}

func versionField(v string) string {
	if v == "" {
		return ""
	}
	return fmt.Sprintf(`"version":%q,`, v)
}

func TestClaudeMissingAndMalformedFilesNeverFail(t *testing.T) {
	layer := newClaudeTestLayer(claudeGoldenSessionID, filepath.Join(t.TempDir(), "missing"), filepath.Join(t.TempDir(), "missing"), claudeGoldenCwd)
	snap := &model.RunActivity{}
	if err := layer.Poll(context.Background(), claudeTerminal("working"), snap); err != nil {
		t.Fatalf("missing files Poll: %v", err)
	}
	if snap.Source.Confidence != "" && snap.Source.Confidence != model.ConfidenceStatus {
		t.Fatalf("missing files confidence = %q", snap.Source.Confidence)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, claudeGoldenEncoded, claudeGoldenSessionID+".jsonl")
	lines := []string{
		`{not json at all`,
		`{"type":"future_record","sessionId":"` + claudeGoldenSessionID + `","payload":{"anything":true}}`,
		`{"type":"attachment","sessionId":"` + claudeGoldenSessionID + `","version":"2.1.329","attachment":{"type":"prompt_snapshot","systemPrompt":"[redacted system prompt]"}}`,
		`{"type":"user","sessionId":"` + claudeGoldenSessionID + `","version":"2.1.329","message":{"role":"user","content":"[redacted prompt]"}}`,
	}
	writeFile(t, path, strings.Join(lines, "\n")+"\n")
	// A malformed subagent meta and a malformed session file are skipped too.
	subDir := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents")
	writeFile(t, filepath.Join(subDir, "agent-bad.meta.json"), `{not json`)
	sessionsDir := t.TempDir()
	writeFile(t, filepath.Join(sessionsDir, fmt.Sprintf("%d.json", claudeGoldenPID)), `{not json`)

	layer = newClaudeTestLayer(claudeGoldenSessionID, dir, sessionsDir, claudeGoldenCwd)
	snap = &model.RunActivity{}
	if err := layer.Poll(context.Background(), claudeTerminal("working"), snap); err != nil {
		t.Fatalf("malformed/unknown records Poll: %v", err)
	}
	if snap.Source.Confidence != model.ConfidenceTranscript {
		t.Fatalf("confidence = %q", snap.Source.Confidence)
	}
	if snap.Counters != (model.ActivityCounters{}) || len(snap.Recent) != 0 || len(snap.Children) != 0 {
		t.Fatalf("prompts/unknown records leaked: %+v recent=%+v children=%+v", snap.Counters, snap.Recent, snap.Children)
	}

	// A partial trailing line waits for its newline and is then processed.
	half := claudeTextLine(1, "2026-12-17T02:05:00Z", "split text", 5, 3)
	appendFile(t, path, half[:40])
	if err := layer.Poll(context.Background(), claudeTerminal("working"), snap); err != nil {
		t.Fatal(err)
	}
	if snap.LastText != "" {
		t.Fatalf("partial line processed early: %q", snap.LastText)
	}
	appendFile(t, path, half[40:]+"\n")
	if err := layer.Poll(context.Background(), claudeTerminal("working"), snap); err != nil {
		t.Fatal(err)
	}
	if snap.LastText != "split text" || snap.Counters.AssistantMessages != 1 {
		t.Fatalf("completed partial line missed: %+v last=%q", snap.Counters, snap.LastText)
	}
	encoded, _ := json.Marshal(snap)
	for _, leak := range []string{"[redacted prompt]", "[redacted system prompt]"} {
		if strings.Contains(string(encoded), leak) {
			t.Fatalf("snapshot leaked %q: %s", leak, encoded)
		}
	}
}

func TestClaudeRedactionSensitiveCommandsAndCaps(t *testing.T) {
	dir := t.TempDir()
	secret := "sk-abcdefghijklmnopqrstuvwx"
	longText := "token " + secret + " " + strings.Repeat("word ", 140)
	lines := []string{
		`{"type":"user","sessionId":"` + claudeGoldenSessionID + `","version":"2.1.329","timestamp":"2026-12-17T03:00:00Z","message":{"role":"user","content":"[redacted prompt]"}}`,
	}
	// Five blocks of one assistant message (same message.id, usage once).
	addTool := func(n int, ts, name, input string) {
		line := fmt.Sprintf(`{"type":"assistant","uuid":"66666666-6666-4666-8666-%012d","sessionId":%q,"version":"2.1.329","timestamp":%q,"effort":"high","message":{"id":"msg_redaction_1","role":"assistant","model":"claude-opus-5-5","content":[{"type":"tool_use","id":%q,"name":%q,"input":%s}],"usage":{"input_tokens":10,"output_tokens":5,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`,
			n, claudeGoldenSessionID, ts, fmt.Sprintf("toolu_red_%d", n), name, input)
		lines = append(lines, line)
	}
	addTool(1, "2026-12-17T03:00:01Z", "Bash", `{"command":"just secrets-show foo\nsecond line"}`)
	addTool(2, "2026-12-17T03:00:02Z", "Bash", `{"command":"nix build .#checks\nsecond line"}`)
	addTool(3, "2026-12-17T03:00:03Z", "Edit", `{"file_path":"a/b.go","old_string":"old","new_string":"new"}`)
	longPath := strings.Repeat("p", 300)
	addTool(4, "2026-12-17T03:00:04Z", "Read", fmt.Sprintf(`{"file_path":%q,"limit":10}`, longPath))
	addTool(5, "2026-12-17T03:00:05Z", "mcp__shamrock_projects__finish_run", `{"outcome":"pr_opened","pr_url":"https://example.com/x","summary":"never copy"}`)
	addResult := func(n int, ts, tool, isErr string) {
		line := fmt.Sprintf(`{"type":"user","uuid":"77777777-7777-4777-8777-%012d","sessionId":%q,"version":"2.1.329","timestamp":%q,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"is_error":%s,"content":"[redacted tool output]"}]}}`,
			n, claudeGoldenSessionID, ts, tool, isErr)
		lines = append(lines, line)
	}
	addResult(1, "2026-12-17T03:00:01.500Z", "toolu_red_1", "false")
	addResult(2, "2026-12-17T03:00:02.500Z", "toolu_red_2", "true")
	addResult(3, "2026-12-17T03:00:03.500Z", "toolu_red_3", "false")
	addResult(4, "2026-12-17T03:00:04.500Z", "toolu_red_4", "false")
	addResult(5, "2026-12-17T03:00:05.500Z", "toolu_red_5", "false")
	lines = append(lines, fmt.Sprintf(`{"type":"assistant","uuid":"66666666-6666-4666-8666-000000000099","sessionId":%q,"version":"2.1.329","timestamp":"2026-12-17T03:05:00Z","effort":"high","message":{"id":"msg_redaction_2","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":%q}],"usage":{"input_tokens":5,"output_tokens":4,"cache_creation_input_tokens":0,"cache_read_input_tokens":0},"stop_reason":"end_turn"}}`, claudeGoldenSessionID, longText))
	writeClaudeTranscript(t, dir, claudeGoldenCwd, claudeGoldenSessionID, lines...)

	layer := newClaudeTestLayer(claudeGoldenSessionID, dir, t.TempDir(), claudeGoldenCwd)
	snap := &model.RunActivity{}
	if err := layer.Poll(context.Background(), claudeTerminal("working"), snap); err != nil {
		t.Fatal(err)
	}
	if snap.Counters.ToolCalls != 5 || snap.Counters.ToolErrors != 1 || snap.Counters.AssistantMessages != 2 {
		t.Fatalf("counters: %+v", snap.Counters)
	}
	if strings.Contains(snap.LastText, secret) || !strings.Contains(snap.LastText, "[redacted api key]") {
		t.Fatalf("last_text not redacted: %q", snap.LastText)
	}
	if len([]rune(snap.LastText)) > claudeLastTextMax {
		t.Fatalf("last_text len = %d", len([]rune(snap.LastText)))
	}
	if len(snap.Recent) != 6 {
		t.Fatalf("recent = %+v", snap.Recent)
	}
	if snap.Recent[0].Summary != "[sensitive command]" || snap.Recent[0].Kind != model.RecentTool {
		t.Fatalf("sensitive command summary = %+v", snap.Recent[0])
	}
	if snap.Recent[1].Summary != "nix build .#checks" || snap.Recent[1].Kind != model.RecentError || snap.Recent[1].OK {
		t.Fatalf("nix command summary = %+v", snap.Recent[1])
	}
	if snap.Recent[2].Summary != "a/b.go" || snap.Recent[2].Tool != "Edit" {
		t.Fatalf("edit summary = %+v", snap.Recent[2])
	}
	if len([]rune(snap.Recent[3].Summary)) != claudeSummaryMax || strings.Trim(snap.Recent[3].Summary, "p") != "" {
		t.Fatalf("long path not capped: len=%d", len([]rune(snap.Recent[3].Summary)))
	}
	if snap.Recent[4].Summary != "outcome: pr_opened" || snap.Recent[4].Tool != "mcp__shamrock_projects__finish_run" {
		t.Fatalf("mcp summary = %+v", snap.Recent[4])
	}
	if strings.Contains(snap.Recent[5].Summary, secret) || len([]rune(snap.Recent[5].Summary)) > claudeSummaryMax {
		t.Fatalf("recent text summary not redacted/capped: %q", snap.Recent[5].Summary)
	}
	encoded, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{secret, "never copy", "[redacted prompt]", "[redacted tool output]", "new_string"} {
		if strings.Contains(string(encoded), leak) {
			t.Fatalf("snapshot leaked %q:\n%s", leak, encoded)
		}
	}
}

func TestClaudeToolSummary(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"Bash", map[string]any{"command": "go test ./...\nignored"}, "go test ./..."},
		{"Bash", map[string]any{"command": "sops -d secrets/x.yaml"}, "[sensitive command]"},
		{"Bash", map[string]any{"command": "just secrets-show foo"}, "[sensitive command]"},
		{"Bash", map[string]any{"command": "cat /run/secrets/foo"}, "[sensitive command]"},
		{"Bash", map[string]any{"command": "bao kv get kv/x"}, "[sensitive command]"},
		{"Bash", map[string]any{"command": "printenv"}, "[sensitive command]"},
		{"Bash", map[string]any{"command": "env"}, "[sensitive command]"},
		{"mcp__custom-tools__bash", map[string]any{"command": "go test ./..."}, "go test ./..."},
		{"Read", map[string]any{"file_path": "a/b.go", "limit": 10}, "a/b.go"},
		{"Edit", map[string]any{"file_path": "a/b.go", "old_string": "old", "new_string": "new"}, "a/b.go"},
		{"Write", map[string]any{"file_path": "a/b.go", "content": "secret"}, "a/b.go"},
		{"MultiEdit", map[string]any{"file_path": "a/b.go", "edits": []any{}}, "a/b.go"},
		{"mcp__custom-tools__read", map[string]any{"path": "a/b.go"}, "a/b.go"},
		{"mcp__custom-tools__edit", map[string]any{"path": "a/b.go", "edits": []any{}}, "a/b.go"},
		{"Agent", map[string]any{"subagent_type": "web-fetch", "description": "Fetch docs", "prompt": "never copy"}, "Fetch docs"},
		{"Task", map[string]any{"description": "Search the code", "prompt": "never copy"}, "Search the code"},
		{"Agent", map[string]any{"subagent_type": "web-fetch", "prompt": "never copy"}, "web-fetch"},
		{"Monitor", map[string]any{"command": "tail -f x", "description": "watch logs"}, "watch logs"},
		{"Monitor", map[string]any{"command": "tail -f x"}, "tail -f x"},
		{"Monitor", map[string]any{"command": "cat /run/secrets/x"}, "[sensitive command]"},
		{"mcp__shamrock_projects__get_ticket", map[string]any{"key": "INFRA-26"}, "key: INFRA-26"},
		{"mcp__shamrock_projects__post_message", map[string]any{"target_type": "ticket", "target_id": "INFRA-26", "content": "never copy"}, "target_id: INFRA-26"},
		{"mcp__shamrock_projects__finish_run", map[string]any{"outcome": "pr_opened", "pr_url": "https://x", "summary": "never copy"}, "outcome: pr_opened"},
		{"WebFetch", map[string]any{"url": "https://example.com", "prompt": "never copy"}, ""},
		{"WebSearch", map[string]any{"query": "never copy"}, ""},
		{"AskUserQuestion", map[string]any{"questions": []any{"never copy"}}, ""},
		{"ExitPlanMode", map[string]any{"plan": "never copy"}, ""},
		{"Bash", map[string]any{"command": "cmd https://user:pass@example.com/x"}, "cmd https://[redacted]@example.com/x"},
		{"Bash", map[string]any{"command": strings.Repeat("a", 300)}, strings.Repeat("a", claudeSummaryMax)},
	}
	for _, c := range cases {
		if got := claudeToolSummary(c.name, rawArgs(c.args)); got != c.want {
			t.Fatalf("claudeToolSummary(%s, %v) = %q, want %q", c.name, c.args, got, c.want)
		}
	}
}

func TestClaudeSubagentChildren(t *testing.T) {
	dir := t.TempDir()
	path := writeClaudeTranscript(t, dir, claudeGoldenCwd, claudeGoldenSessionID,
		claudeTextLine(1, "2026-12-17T02:00:01Z", "hi", 5, 3))
	subDir := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents")
	writeFile(t, filepath.Join(subDir, "agent-aaa.meta.json"),
		`{"agentType":"Explore","description":"Search the code","finished":false}`)
	writeFile(t, filepath.Join(subDir, "agent-bbb.meta.json"),
		`{"agentType":"web-fetch","description":"Fetch token sk-abcdefghijklmnopqrstuvwx docs","finished":true}`)
	writeFile(t, filepath.Join(subDir, "agent-ccc.meta.json"),
		`{"agentType":"general-purpose","finished":false}`)
	writeFile(t, filepath.Join(subDir, "agent-bad.meta.json"), `{not json`)
	writeFile(t, filepath.Join(subDir, "agent-ddd.jsonl"), `{}`)
	if err := os.MkdirAll(filepath.Join(subDir, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}

	layer := newClaudeTestLayer(claudeGoldenSessionID, dir, t.TempDir(), claudeGoldenCwd)
	base := NewHCLayer("claude", &fakeHC{})
	now := time.Date(2026, 12, 17, 2, 10, 0, 0, time.UTC)
	base.Now = func() time.Time { return now }
	base.Proc = fakeProc{}
	obs := Compose(base, layer)
	term := claudeTerminal("working")
	term.Records = map[string]Status{
		"bg1": {App: "claude", State: "working", Msg: "running tests", Title: "tests"},
	}
	snap := &model.RunActivity{}
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Children) != 4 {
		t.Fatalf("children = %+v", snap.Children)
	}
	// Deterministic order with the hc/7501 background child preserved.
	wantOrder := []string{"agent-aaa", "agent-bbb", "agent-ccc", "bg1"}
	for i, id := range wantOrder {
		if snap.Children[i].ID != id {
			t.Fatalf("children order[%d] = %q, want %q (%+v)", i, snap.Children[i].ID, id, snap.Children)
		}
	}
	aaa := findChild(t, snap.Children, "agent-aaa")
	if aaa.Kind != model.ChildSubagent || aaa.Name != "Search the code" || aaa.Agent != "Explore" || aaa.State != "running" {
		t.Fatalf("running child: %+v", aaa)
	}
	bbb := findChild(t, snap.Children, "agent-bbb")
	if bbb.Kind != model.ChildSubagent || bbb.State != "finished" ||
		strings.Contains(bbb.Name, "sk-abcdefghijklmnopqrstuvwx") || !strings.Contains(bbb.Name, "[redacted api key]") {
		t.Fatalf("finished child not redacted: %+v", bbb)
	}
	ccc := findChild(t, snap.Children, "agent-ccc")
	if ccc.Name != "general-purpose" || ccc.State != "running" {
		t.Fatalf("fallback name child: %+v", ccc)
	}
	bg := findChild(t, snap.Children, "bg1")
	if bg.Kind != model.ChildBackground || bg.Name != "tests" || bg.Agent != "claude" ||
		bg.State != "working" || bg.Summary != "running tests" {
		t.Fatalf("7501 record child: %+v", bg)
	}
	if snap.Current.Kind != model.CurrentWaitingChildren {
		t.Fatalf("current with running children = %+v", snap.Current)
	}

	// A child that finishes flips to finished, and a removed meta disappears.
	writeFile(t, filepath.Join(subDir, "agent-aaa.meta.json"),
		`{"agentType":"Explore","description":"Search the code","finished":true}`)
	if err := os.Remove(filepath.Join(subDir, "agent-bbb.meta.json")); err != nil {
		t.Fatal(err)
	}
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Children) != 3 {
		t.Fatalf("children after updates = %+v", snap.Children)
	}
	if findChild(t, snap.Children, "agent-aaa").State != "finished" {
		t.Fatalf("finished transition not seen: %+v", snap.Children)
	}
	if findChild(t, snap.Children, "agent-ccc").State != "running" {
		t.Fatalf("still-running child changed: %+v", snap.Children)
	}

	// With no subagents left the background record child remains alone.
	if err := os.Remove(filepath.Join(subDir, "agent-aaa.meta.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(subDir, "agent-ccc.meta.json")); err != nil {
		t.Fatal(err)
	}
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Children) != 1 || snap.Children[0].ID != "bg1" {
		t.Fatalf("children after removing subagents = %+v", snap.Children)
	}
}

// TestClaudeSessionBusyIdleAndCadence drives the live process file through
// busy -> idle -> waiting -> busy and blocked transitions, checks state_since
// follows statusUpdatedAt only on real transitions, that hc's blocked/hc-only
// fields are never overwritten, and that repeated polls are idempotent.
func TestClaudeSessionBusyIdleAndCadence(t *testing.T) {
	claudeDir := t.TempDir()
	projDir := filepath.Join(claudeDir, "projects")
	sessionsDir := filepath.Join(claudeDir, "sessions")
	writeClaudeTranscript(t, projDir, claudeGoldenCwd, claudeGoldenSessionID,
		claudeTextLine(1, "2026-12-17T04:00:00Z", "working on it", 10, 2))
	layer := NewClaudeLayer(model.AgentRun{ID: claudeGoldenSessionID, Backend: "claude"})
	layer.ClaudeDir = claudeDir
	layer.Cwd = claudeGoldenCwd

	base := NewHCLayer("claude", &fakeHC{})
	now := time.Date(2026, 12, 17, 4, 10, 0, 0, time.UTC)
	base.Now = func() time.Time { return now }
	base.Proc = fakeProc{}
	obs := Compose(base, layer)
	term := claudeTerminal("idle")
	snap := &model.RunActivity{}

	t0 := time.Date(2026, 12, 17, 4, 0, 10, 0, time.UTC)
	writeClaudeLiveSession(t, sessionsDir, claudeGoldenPID, claudeGoldenSessionID, "busy", t0, "2.1.329")
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.State != model.ActivityWorking || snap.StateSince == nil || !snap.StateSince.Equal(t0) {
		t.Fatalf("busy state: state=%q since=%v", snap.State, snap.StateSince)
	}
	if snap.Source.Version != "2.1.329" || snap.Source.Confidence != model.ConfidenceTranscript {
		t.Fatalf("source: %+v", snap.Source)
	}
	if snap.Counters.AssistantMessages != 1 || snap.LastText != "working on it" {
		t.Fatalf("transcript fields: %+v last=%q", snap.Counters, snap.LastText)
	}
	if snap.Current.Kind != model.CurrentResponding || snap.Current.StartedAt == nil ||
		!snap.Current.StartedAt.Equal(time.Date(2026, 12, 17, 4, 0, 0, 0, time.UTC)) {
		t.Fatalf("current while busy: %+v", snap.Current)
	}

	// Repeated polls without file changes are idempotent: no doubled
	// counters, no extra recent rows, no duplicated children.
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.Counters.AssistantMessages != 1 || snap.Counters.InputTokens != 10 ||
		len(snap.Recent) != 1 || len(snap.Children) != 0 || !snap.StateSince.Equal(t0) {
		t.Fatalf("poll not idempotent: counters=%+v recent=%d children=%d since=%v", snap.Counters, len(snap.Recent), len(snap.Children), snap.StateSince)
	}

	// idle: state_since moves to the session file's statusUpdatedAt.
	t1 := t0.Add(20 * time.Second)
	writeClaudeLiveSession(t, sessionsDir, claudeGoldenPID, claudeGoldenSessionID, "idle", t1, "2.1.329")
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.State != model.ActivityIdle || snap.StateSince == nil || !snap.StateSince.Equal(t1) {
		t.Fatalf("idle state: state=%q since=%v", snap.State, snap.StateSince)
	}
	if snap.Current.Kind != model.CurrentIdle || snap.Current.Tool != "" {
		t.Fatalf("idle current: %+v", snap.Current)
	}
	if snap.Counters.AssistantMessages != 1 || snap.LastText != "working on it" {
		t.Fatalf("transcript fields lost on idle: %+v", snap.Counters)
	}

	// waiting is Claude Code 2.1.329's interactive-at-the-prompt status: idle,
	// and since the mapped state did not change, state_since stays t1.
	t2 := t1.Add(10 * time.Second)
	writeClaudeLiveSession(t, sessionsDir, claudeGoldenPID, claudeGoldenSessionID, "waiting", t2, "2.1.329")
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.State != model.ActivityIdle || snap.StateSince == nil || !snap.StateSince.Equal(t1) {
		t.Fatalf("waiting state: state=%q since=%v", snap.State, snap.StateSince)
	}

	// busy again: a real transition, so state_since moves to t3.
	t3 := t2.Add(10 * time.Second)
	writeClaudeLiveSession(t, sessionsDir, claudeGoldenPID, claudeGoldenSessionID, "busy", t3, "2.1.329")
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.State != model.ActivityWorking || snap.StateSince == nil || !snap.StateSince.Equal(t3) {
		t.Fatalf("busy again: state=%q since=%v", snap.State, snap.StateSince)
	}
	if snap.Current.Kind != model.CurrentResponding {
		t.Fatalf("current after busy again: %+v", snap.Current)
	}

	// hc's blocked state (a permission dialog) is never overridden by the
	// session file's busy.
	term.Status = Status{App: "claude-code", State: "blocked", Msg: "Allow Bash?", Kind: "permission"}
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.State != model.ActivityBlocked || snap.BlockedKind != model.BlockedPermission ||
		snap.Current.Kind != model.CurrentBlocked || snap.StatusMsg != "Allow Bash?" {
		t.Fatalf("blocked overridden: state=%q kind=%q current=%+v", snap.State, snap.BlockedKind, snap.Current)
	}

	// With the session file gone, hc's 7501 state (and status_ms) is used.
	if err := os.Remove(filepath.Join(sessionsDir, fmt.Sprintf("%d.json", claudeGoldenPID))); err != nil {
		t.Fatal(err)
	}
	t4 := t3.Add(15 * time.Second)
	term.Status = Status{App: "claude-code", State: "working", Msg: "back"}
	term.StatusMS = t4.UnixMilli()
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.State != model.ActivityWorking || snap.StateSince == nil || !snap.StateSince.Equal(t4) {
		t.Fatalf("hc state fallback: state=%q since=%v", snap.State, snap.StateSince)
	}

	// A session file for another session id is ignored.
	writeClaudeLiveSession(t, sessionsDir, claudeGoldenPID, "another-session", "idle", t4.Add(time.Second), "2.1.329")
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.State != model.ActivityWorking {
		t.Fatalf("foreign session file applied: %q", snap.State)
	}

	// If the foreground pid's file is missing, a matching session id in
	// another file is found by scanning the sessions directory.
	if err := os.Remove(filepath.Join(sessionsDir, fmt.Sprintf("%d.json", claudeGoldenPID))); err != nil {
		t.Fatal(err)
	}
	t5 := t4.Add(5 * time.Second)
	writeClaudeLiveSession(t, sessionsDir, 777, claudeGoldenSessionID, "busy", t5, "2.1.329")
	term.Foreground = &Foreground{PID: 999, Name: "claude", Cwd: claudeGoldenCwd}
	term.Status = Status{App: "claude-code", State: "idle"}
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.State != model.ActivityWorking || snap.StateSince == nil || !snap.StateSince.Equal(t5) {
		t.Fatalf("sessions scan fallback: state=%q since=%v", snap.State, snap.StateSince)
	}

	// An unknown status leaves hc's state alone.
	t6 := t5.Add(5 * time.Second)
	writeClaudeLiveSession(t, sessionsDir, 777, claudeGoldenSessionID, "teleporting", t6, "2.1.329")
	term.Status = Status{App: "claude-code", State: "idle"}
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.State != model.ActivityIdle {
		t.Fatalf("unknown session status overrode hc: %q", snap.State)
	}
}

package observe

import (
	"context"
	"encoding/json"
	"errors"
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

// The golden fixture is a redacted excerpt of a real pi 1.6.0 session: record
// shapes, roles, content block types, usage fields and timestamps are pi's;
// prompts, system sections, thinking, tool arguments/output and file contents
// were replaced with placeholders, and no real secret or transcript text is
// committed.
const (
	piGoldenID       = "pi-1.6-golden"
	piGoldenFile     = "testdata/2026-12-17T03-04-00-243Z_pi-1.6-golden.jsonl"
	piGoldenCwd      = "/work/infrastructure/wt/INFRA-25"
	piGoldenWindow   = 32768
	piGoldenLastText = "Pushed the branch; opening the PR next."
)

func piFixtureLines(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(piGoldenFile)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) < 10 {
		t.Fatalf("fixture has only %d lines", len(lines))
	}
	return lines
}

// writePiSession writes lines to a session file with pi's naming scheme in dir.
func writePiSession(t *testing.T, dir, id string, lines ...string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "2026-12-17T03-04-00-243Z_"+id+".jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func appendFile(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func newPiTestLayer(id, sessionDir, cwd string) *PiLayer {
	layer := NewPiLayer(model.AgentRun{ID: id})
	layer.SessionDir = sessionDir
	layer.Cwd = cwd
	layer.ContextWindow = func(string, string) int { return piGoldenWindow }
	return layer
}

func piTerminal(state string) Terminal {
	return Terminal{
		Address: "t-pi",
		Name:    "proj-pi",
		State:   "live",
		Cwd:     piGoldenCwd,
		Turn:    3,
		Status:  Status{App: "pi", State: state, Msg: "INFRA-25"},
	}
}

func piWorking() Terminal {
	term := piTerminal("working")
	return term
}

// TestPiGoldenFixture checks the transcript fields derived from the redacted
// real pi session: counters, context %, model/thinking, recent entries with
// derived summaries (never tool content/prompts/thinking), last_text and the
// responding current state.
func TestPiGoldenFixture(t *testing.T) {
	layer := newPiTestLayer(piGoldenID, "testdata", piGoldenCwd)
	layer.ContextWindow = func(provider, model string) int {
		if provider != "opencode-go" || model != "deepseek-v4.1-flash" {
			t.Errorf("ContextWindow(%q, %q) called", provider, model)
		}
		return piGoldenWindow
	}
	base := NewHCLayer("pi")
	now := time.Date(2026, 12, 17, 3, 10, 0, 0, time.UTC)
	base.Now = func() time.Time { return now }
	obs := Compose(base, layer)

	snap := &model.RunActivity{Recent: []model.ActivityRecent{}}
	if err := obs.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if snap.Source.CLI != "pi" || snap.Source.SessionID != piGoldenID || snap.Source.Confidence != model.ConfidenceTranscript {
		t.Fatalf("source: %+v", snap.Source)
	}
	if snap.State != model.ActivityWorking || snap.Turn != 3 || snap.StatusMsg != "INFRA-25" {
		t.Fatalf("hc fields: %+v", snap)
	}
	if snap.Model != "deepseek-v4.1-flash" || snap.Thinking != "high" {
		t.Fatalf("model/thinking: %q/%q", snap.Model, snap.Thinking)
	}
	want := model.ActivityCounters{
		ToolCalls:         5,
		ToolErrors:        1,
		AssistantMessages: 3,
		InputTokens:       1700,
		OutputTokens:      190,
		CacheReadTokens:   8500,
		ContextPct:        11.4,
		CostUSD:           0.07725,
	}
	if snap.Counters.ToolCalls != want.ToolCalls || snap.Counters.ToolErrors != want.ToolErrors ||
		snap.Counters.AssistantMessages != want.AssistantMessages || snap.Counters.InputTokens != want.InputTokens ||
		snap.Counters.OutputTokens != want.OutputTokens || snap.Counters.CacheReadTokens != want.CacheReadTokens {
		t.Fatalf("counters: %+v, want %+v", snap.Counters, want)
	}
	if math.Abs(snap.Counters.CostUSD-want.CostUSD) > 1e-9 || math.Abs(snap.Counters.ContextPct-want.ContextPct) > 0.001 {
		t.Fatalf("cost/context: %+v, want %+v", snap.Counters, want)
	}
	// The runner's compaction on wake (INFRA-37-D) reads the size itself.
	if snap.Counters.ContextTokens <= 0 {
		t.Fatalf("context_tokens unset: %+v", snap.Counters)
	}
	if snap.LastText != piGoldenLastText {
		t.Fatalf("last_text: %q", snap.LastText)
	}
	if snap.Current.Kind != model.CurrentResponding || snap.Current.Tool != "" ||
		snap.Current.StartedAt == nil || !snap.Current.StartedAt.Equal(time.Date(2026, 12, 17, 3, 6, 5, 0, time.UTC)) {
		t.Fatalf("current: %+v", snap.Current)
	}
	wantRecent := []struct {
		kind    model.RecentKind
		tool    string
		summary string
		ok      bool
		ms      int64
		at      string
	}{
		{model.RecentTool, "bash", "go test ./...", true, 25, "2026-12-17T03:04:03.5Z"},
		{model.RecentTool, "read", "modules/kubernetes/apps/_projects/internal/runner/observe/pi.go", true, 12, "2026-12-17T03:04:03.6Z"},
		{model.RecentError, "edit", "modules/kubernetes/apps/_projects/internal/runner/activity.go", false, 41, "2026-12-17T03:05:01Z"},
		{model.RecentTool, "mcp__shamrock_projects__get_ticket", "key: INFRA-25", true, 30, "2026-12-17T03:05:01.1Z"},
		{model.RecentTool, "mcp__shamrock_projects__post_message", "target_id: INFRA-25", true, 60, "2026-12-17T03:05:01.2Z"},
		{model.RecentCompaction, "", "compacted context (50000 tokens)", true, 0, "2026-12-17T03:05:04Z"},
		{model.RecentText, "", piGoldenLastText, true, 0, "2026-12-17T03:06:05Z"},
	}
	if len(snap.Recent) != len(wantRecent) {
		t.Fatalf("recent len=%d: %+v", len(snap.Recent), snap.Recent)
	}
	for i, w := range wantRecent {
		got := snap.Recent[i]
		at, _ := time.Parse(time.RFC3339Nano, w.at)
		if got.Kind != w.kind || got.Tool != w.tool || got.Summary != w.summary || got.OK != w.ok || got.MS != w.ms || !got.At.Equal(at) {
			t.Fatalf("recent[%d] = %+v, want %+v", i, got, w)
		}
	}
	// Never ship prompts, thinking, tool results or MCP content from the
	// fixture (all appear there as [redacted ...] placeholders).
	encoded, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"redacted prompt", "redacted thinking", "redacted tool output", "redacted content", "redacted system prompt", "redacted compaction summary"} {
		if strings.Contains(string(encoded), leak) {
			t.Fatalf("snapshot leaked %q:\n%s", leak, encoded)
		}
	}
}

func TestPiPreparePinsSession(t *testing.T) {
	run := model.AgentRun{ID: "fd198798c07ea7c7e09bf0bb", Backend: "qwen:high"}
	layer := NewPiLayer(run)
	argv, env := layer.Prepare(run, workspace.Workspace{Dir: "/home/shamrock/work/.projects/infrastructure/wt/INFRA-25"})
	wantArgv := []string{"--session-id", "fd198798c07ea7c7e09bf0bb", "--tui-mode", "regular"}
	if len(argv) != len(wantArgv) {
		t.Fatalf("Prepare argv = %v, want %v", argv, wantArgv)
	}
	for i := range wantArgv {
		if argv[i] != wantArgv[i] {
			t.Fatalf("Prepare argv = %v, want %v", argv, wantArgv)
		}
	}
	if len(env) != 0 {
		t.Fatalf("Prepare env = %v", env)
	}
	if layer.SessionID != run.ID || layer.Cwd != "/home/shamrock/work/.projects/infrastructure/wt/INFRA-25" {
		t.Fatalf("Prepare state = %q %q", layer.SessionID, layer.Cwd)
	}
	if argv, _ := NewPiLayer(model.AgentRun{}).Prepare(model.AgentRun{}, workspace.Workspace{}); argv != nil {
		t.Fatalf("empty run id must not pin a session: %v", argv)
	}
}

func TestPiPrepareResumeUsesSession(t *testing.T) {
	run := model.AgentRun{ID: "fd198798c07ea7c7e09bf0bb", Backend: "go:deepseek-v4.1-flash:high"}
	layer := NewPiLayer(run)
	argv, env := PrepareArgs(layer, run, workspace.Workspace{Dir: "/work/wt/INFRA-60"}, true)
	want := []string{"--session", "fd198798c07ea7c7e09bf0bb", "--tui-mode", "regular"}
	if len(argv) != len(want) {
		t.Fatalf("PrepareResume argv = %v, want %v", argv, want)
	}
	for i := range want {
		if argv[i] != want[i] {
			t.Fatalf("PrepareResume argv = %v, want %v", argv, want)
		}
	}
	if len(env) != 0 || layer.SessionID != run.ID || layer.Cwd != "/work/wt/INFRA-60" {
		t.Fatalf("PrepareResume env=%v state=%q %q", env, layer.SessionID, layer.Cwd)
	}
	// The full observer chain (hc layer + pi adapter) keeps resume mode through
	// ForBackend, which is what the runner uses when relaunching.
	obs := ForBackend(run)
	argv2, _ := PrepareArgs(obs, run, workspace.Workspace{Dir: "/work/wt/INFRA-60"}, true)
	if len(argv2) < 2 || argv2[0] != "--session" || argv2[1] != run.ID {
		t.Fatalf("ForBackend resume argv = %v, want --session %s", argv2, run.ID)
	}
	argv3, _ := PrepareArgs(obs, run, workspace.Workspace{Dir: "/work/wt/INFRA-60"}, false)
	if len(argv3) < 2 || argv3[0] != "--session-id" || argv3[1] != run.ID {
		t.Fatalf("ForBackend launch argv = %v, want --session-id %s", argv3, run.ID)
	}
}

func TestPiEncodeCwdAndDiscovery(t *testing.T) {
	if got := piEncodeCwd("/home/shamrock/work/.projects/infrastructure/wt/INFRA-25"); got != "--home-shamrock-work-.projects-infrastructure-wt-INFRA-25--" {
		t.Fatalf("piEncodeCwd = %q", got)
	}
	agentDir := t.TempDir()
	sessionDir := filepath.Join(agentDir, "sessions", piEncodeCwd(piGoldenCwd))
	writePiSession(t, sessionDir, piGoldenID, piFixtureLines(t)...)

	layer := NewPiLayer(model.AgentRun{ID: piGoldenID})
	layer.AgentDir = agentDir
	layer.ContextWindow = func(string, string) int { return piGoldenWindow }
	snap := &model.RunActivity{}
	if err := layer.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if snap.Source.Confidence != model.ConfidenceTranscript || snap.Counters.ToolCalls != 5 || snap.LastText != piGoldenLastText {
		t.Fatalf("session not found deterministically: %+v", snap)
	}
}

// TestPiCurrentToolIsUnmatchedToolCall writes the fixture up to the first
// assistant message (two unmatched toolCalls), then appends their results and
// checks the current tool flips to responding since the last entry.
func TestPiCurrentToolIsUnmatchedToolCall(t *testing.T) {
	lines := piFixtureLines(t)
	dir := t.TempDir()
	path := writePiSession(t, dir, piGoldenID, lines[:6]...)
	layer := newPiTestLayer(piGoldenID, dir, piGoldenCwd)
	base := NewHCLayer("pi")
	base.Now = func() time.Time { return time.Date(2026, 12, 17, 3, 10, 0, 0, time.UTC) }
	obs := Compose(base, layer)

	snap := &model.RunActivity{}
	if err := obs.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if snap.Counters.ToolCalls != 2 || snap.Counters.ToolErrors != 0 || snap.Counters.AssistantMessages != 1 {
		t.Fatalf("prefix counters: %+v", snap.Counters)
	}
	if snap.Current.Kind != model.CurrentTool || snap.Current.Tool != "bash" || snap.Current.Summary != "go test ./..." {
		t.Fatalf("current while tool running: %+v", snap.Current)
	}
	start, _ := time.Parse(time.RFC3339Nano, "2026-12-17T03:04:03Z")
	if snap.Current.StartedAt == nil || !snap.Current.StartedAt.Equal(start) {
		t.Fatalf("tool start = %v", snap.Current.StartedAt)
	}
	if len(snap.Recent) != 0 || snap.LastText != "" {
		t.Fatalf("unexpected fields before results: %+v", snap)
	}

	// Append the two toolResults: the toolCalls are matched and the current
	// state becomes responding since the last entry's timestamp.
	appendFile(t, path, strings.Join(lines[6:8], "\n")+"\n")
	if err := obs.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if snap.Counters.ToolCalls != 2 || snap.Counters.ToolErrors != 0 {
		t.Fatalf("incremental counters doubled or lost: %+v", snap.Counters)
	}
	if snap.Current.Kind != model.CurrentResponding || snap.Current.Tool != "" || snap.Current.Summary != "" {
		t.Fatalf("current after results: %+v", snap.Current)
	}
	last, _ := time.Parse(time.RFC3339Nano, "2026-12-17T03:04:03.6Z")
	if snap.Current.StartedAt == nil || !snap.Current.StartedAt.Equal(last) {
		t.Fatalf("responding start = %v", snap.Current.StartedAt)
	}
	if len(snap.Recent) != 2 || snap.Recent[0].Tool != "bash" || snap.Recent[1].Tool != "read" {
		t.Fatalf("recent after results: %+v", snap.Recent)
	}
}

// TestPiIncrementalReadCap appends more than 1 MiB and proves one Poll reads
// at most 1 MiB: the entry after the padding arrives only on the next tick,
// and nothing is counted twice.
func TestPiIncrementalReadCap(t *testing.T) {
	dir := t.TempDir()
	header := `{"type":"session","version":3,"id":"pi-1.6-golden","timestamp":"2026-12-17T03:04:00.243Z","cwd":"/w"}`
	path := writePiSession(t, dir, piGoldenID, header)
	layer := newPiTestLayer(piGoldenID, dir, piGoldenCwd)
	snap := &model.RunActivity{}
	if err := layer.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if !layer.headerDone || layer.offset != layer.headerLen {
		t.Fatalf("layer did not adopt the empty session: %+v", layer)
	}

	var lines []string
	pad := strings.Repeat("x", 20_000)
	for i := 0; i < 60; i++ {
		lines = append(lines, fmt.Sprintf(`{"type":"custom","customType":"pad","data":{"i":%d,"pad":%q},"id":"p%d","timestamp":"2026-12-17T03:04:10Z"}`, i, pad, i))
	}
	late := `{"type":"message","id":"late","parentId":null,"timestamp":"2026-12-17T03:05:00Z","message":{"role":"assistant","content":[{"type":"text","text":"late text"}],"provider":"opencode-go","model":"deepseek-v4.1-flash","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"totalTokens":15,"cost":{"total":0.001}},"stopReason":"stop","timestamp":1797476700000}}`
	lines = append(lines, late)
	appendFile(t, path, strings.Join(lines, "\n")+"\n")
	before := layer.offset

	if err := layer.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if layer.offset-before > piMaxReadPerTick {
		t.Fatalf("one poll read %d bytes (cap %d)", layer.offset-before, piMaxReadPerTick)
	}
	if snap.LastText != "" || snap.Counters.AssistantMessages != 0 {
		t.Fatalf("read past the 1 MiB cap in one tick: %+v", snap.Counters)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if layer.offset >= fi.Size() {
		t.Fatalf("expected unread bytes after one tick (offset %d, size %d)", layer.offset, fi.Size())
	}

	if err := layer.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if snap.LastText != "late text" || snap.Counters.AssistantMessages != 1 || snap.Counters.InputTokens != 10 {
		t.Fatalf("late entry not picked up on second tick: %+v last=%q", snap.Counters, snap.LastText)
	}
	if layer.offset != fi.Size() {
		t.Fatalf("offset = %d, want size %d", layer.offset, fi.Size())
	}
	if snap.Counters.ToolCalls != 0 || snap.Counters.ToolErrors != 0 {
		t.Fatalf("padding should not add counters: %+v", snap.Counters)
	}
}

// TestPiAdoptionTailRebuildsFromLast256KiB puts an early assistant message
// (with a toolCall and text) before a >256 KiB gap and a late message at the
// end; a fresh observer (runner restart) must only see the tail.
func TestPiAdoptionTailRebuildsFromLast256KiB(t *testing.T) {
	dir := t.TempDir()
	var lines []string
	lines = append(lines, `{"type":"session","version":3,"id":"pi-1.6-golden","timestamp":"2026-12-17T03:04:00.243Z","cwd":"/w"}`)
	early := `{"type":"message","id":"early","parentId":null,"timestamp":"2026-12-17T03:04:01Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"early_call","name":"bash","arguments":{"command":"echo early"}},{"type":"text","text":"early text"}],"provider":"opencode-go","model":"deepseek-v4.1-flash","usage":{"input":999,"output":99,"cacheRead":0,"cacheWrite":0,"totalTokens":1098,"cost":{"total":0.01}},"stopReason":"toolUse","timestamp":1797476641000}}`
	lines = append(lines, early)
	pad := strings.Repeat("x", 20_000)
	for i := 0; i < 16; i++ {
		lines = append(lines, fmt.Sprintf(`{"type":"custom","customType":"pad","data":{"pad":%q},"id":"p%d","timestamp":"2026-12-17T03:04:10Z"}`, pad, i))
	}
	late := `{"type":"message","id":"late","parentId":null,"timestamp":"2026-12-17T03:05:00Z","message":{"role":"assistant","content":[{"type":"text","text":"late text"}],"provider":"opencode-go","model":"deepseek-v4.1-flash","usage":{"input":20,"output":10,"cacheRead":0,"cacheWrite":0,"totalTokens":30,"cost":{"total":0.002}},"stopReason":"stop","timestamp":1797476700000}}`
	lines = append(lines, late)
	path := writePiSession(t, dir, piGoldenID, lines...)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() <= piAdoptionTail+1024 {
		t.Fatalf("test file too small for adoption tail: %d bytes", fi.Size())
	}

	layer := newPiTestLayer(piGoldenID, dir, piGoldenCwd)
	snap := &model.RunActivity{}
	if err := layer.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if snap.Counters.AssistantMessages != 1 || snap.Counters.ToolCalls != 0 || snap.Counters.InputTokens != 20 {
		t.Fatalf("adoption counted pre-tail entries: %+v", snap.Counters)
	}
	if snap.LastText != "late text" {
		t.Fatalf("adoption last_text = %q", snap.LastText)
	}
	if layer.offset != fi.Size() {
		t.Fatalf("offset after adoption = %d, size = %d", layer.offset, fi.Size())
	}
}

func TestPiUnknownHeaderVersionDegrades(t *testing.T) {
	dir := t.TempDir()
	writePiSession(t, dir, piGoldenID,
		`{"type":"session","version":99,"id":"pi-1.6-golden","timestamp":"2026-12-17T03:04:00.243Z","cwd":"/w"}`,
		`{"type":"message","id":"a1","parentId":null,"timestamp":"2026-12-17T03:04:03Z","message":{"role":"assistant","content":[{"type":"text","text":"future format text"}],"usage":{"input":1,"output":1,"totalTokens":2},"stopReason":"stop"}}`,
	)
	layer := newPiTestLayer(piGoldenID, dir, piGoldenCwd)
	base := NewHCLayer("pi")
	now := time.Date(2026, 12, 17, 3, 10, 0, 0, time.UTC)
	base.Now = func() time.Time { return now }
	obs := Compose(base, layer)

	term := piWorking()
	snap := &model.RunActivity{}
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatalf("unknown header version must not fail Poll: %v", err)
	}
	if snap.Source.Confidence != model.ConfidenceStatus {
		t.Fatalf("confidence = %q, want status on unknown header version", snap.Source.Confidence)
	}
	if snap.Counters != (model.ActivityCounters{}) || snap.LastText != "" || snap.Model != "" || snap.Thinking != "" {
		t.Fatalf("transcript fields leaked on degrade: %+v last=%q", snap.Counters, snap.LastText)
	}
	// The hc layer's fields remain intact.
	if snap.State != model.ActivityWorking || snap.StatusMsg != "INFRA-25" ||
		snap.Current.Kind != model.CurrentResponding {
		t.Fatalf("hc layer lost on degrade: %+v current=%+v", snap, snap.Current)
	}
}

func TestPiMissingAndMalformedFilesNeverFail(t *testing.T) {
	layer := newPiTestLayer("missing-id", t.TempDir(), piGoldenCwd)
	snap := &model.RunActivity{}
	if err := layer.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatalf("missing file Poll: %v", err)
	}
	if snap.Source.Confidence != "" && snap.Source.Confidence != model.ConfidenceStatus {
		t.Fatalf("missing file confidence = %q", snap.Source.Confidence)
	}

	dir := t.TempDir()
	path := writePiSession(t, dir, piGoldenID,
		`{"type":"session","version":3,"id":"pi-1.6-golden","timestamp":"2026-12-17T03:04:00.243Z","cwd":"/w"}`,
		`{not json at all`,
		`{"type":"future_record","id":"f1","timestamp":"2026-12-17T03:04:02Z","payload":{"anything":true}}`,
		`{"type":"message","id":"u1","parentId":null,"timestamp":"2026-12-17T03:04:03Z","message":{"role":"user","content":"[redacted prompt]","timestamp":1797476643000}}`,
	)
	layer = newPiTestLayer(piGoldenID, dir, piGoldenCwd)
	if err := layer.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatalf("malformed/unknown records Poll: %v", err)
	}
	if snap.Source.Confidence != model.ConfidenceTranscript {
		t.Fatalf("confidence = %q", snap.Source.Confidence)
	}
	if snap.Counters != (model.ActivityCounters{}) || len(snap.Recent) != 0 {
		t.Fatalf("user/unknown records leaked: %+v %+v", snap.Counters, snap.Recent)
	}

	// A partial trailing line waits for its newline and is then processed.
	half := `{"type":"message","id":"a1","parentId":null,"timestamp":"2026-12-17T03:05:00Z","message":{"role":"assistant","content":[{"type":"text","text":"split text"}],"usage":{"input":5,"output":3,"cacheRead":0,"cacheWrite":0,"totalTokens":8,"cost":{"total":0.001}},"stopReason":"stop","timestamp":1797476700000}}`
	appendFile(t, path, half[:40])
	if err := layer.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if snap.LastText != "" {
		t.Fatalf("partial line processed early: %q", snap.LastText)
	}
	appendFile(t, path, half[40:]+"\n")
	if err := layer.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if snap.LastText != "split text" || snap.Counters.AssistantMessages != 1 {
		t.Fatalf("completed partial line missed: %+v last=%q", snap.Counters, snap.LastText)
	}
}

func TestPiRedactionSensitiveCommandsAndCaps(t *testing.T) {
	dir := t.TempDir()
	secret := "sk-abcdefghijklmnopqrstuvwx"
	longText := "token " + secret + " " + strings.Repeat("word ", 140)
	writePiSession(t, dir, piGoldenID,
		`{"type":"session","version":3,"id":"pi-1.6-golden","timestamp":"2026-12-17T03:04:00.243Z","cwd":"/w"}`,
		`{"type":"message","id":"a1","parentId":null,"timestamp":"2026-12-17T03:04:01Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"just secrets-show foo\nsecond line"}},{"type":"toolCall","id":"c2","name":"bash","arguments":{"command":"nix build .#checks\nsecond line"}}],"provider":"opencode-go","model":"deepseek-v4.1-flash","usage":{"input":10,"output":5,"cacheRead":0,"cacheWrite":0,"totalTokens":15,"cost":{"total":0.001}},"stopReason":"toolUse","timestamp":1797476641000}}`,
	)
	path := filepath.Join(dir, "2026-12-17T03-04-00-243Z_"+piGoldenID+".jsonl")
	appendFile(t, path, `{"type":"message","id":"r1","parentId":"a1","timestamp":"2026-12-17T03:04:02Z","message":{"role":"toolResult","toolCallId":"c1","toolName":"bash","content":[{"type":"text","text":"[redacted tool output]"}],"isError":false,"durationMs":5,"timestamp":1797476642000}}`+"\n")
	appendFile(t, path, `{"type":"message","id":"r2","parentId":"r1","timestamp":"2026-12-17T03:04:03Z","message":{"role":"toolResult","toolCallId":"c2","toolName":"bash","content":[{"type":"text","text":"[redacted tool output]"}],"isError":false,"durationMs":7,"timestamp":1797476643000}}`+"\n")
	appendFile(t, path, fmt.Sprintf(`{"type":"message","id":"a2","parentId":"r2","timestamp":"2026-12-17T03:05:00Z","message":{"role":"assistant","content":[{"type":"text","text":%q}],"provider":"opencode-go","model":"deepseek-v4.1-flash","usage":{"input":5,"output":4,"cacheRead":0,"cacheWrite":0,"totalTokens":9,"cost":{"total":0.001}},"stopReason":"stop","timestamp":1797476700000}}`+"\n", longText))

	layer := newPiTestLayer(piGoldenID, dir, piGoldenCwd)
	snap := &model.RunActivity{}
	if err := layer.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(snap.LastText, secret) || !strings.Contains(snap.LastText, "[redacted api key]") {
		t.Fatalf("last_text not redacted: %q", snap.LastText)
	}
	if len([]rune(snap.LastText)) > piLastTextMax {
		t.Fatalf("last_text len = %d", len([]rune(snap.LastText)))
	}
	if len(snap.Recent) != 3 {
		t.Fatalf("recent = %+v", snap.Recent)
	}
	if snap.Recent[0].Summary != "[sensitive command]" || snap.Recent[1].Summary != "nix build .#checks" {
		t.Fatalf("tool summaries = %+v", snap.Recent[:2])
	}
	if strings.Contains(snap.Recent[2].Summary, secret) || len([]rune(snap.Recent[2].Summary)) > piSummaryMax {
		t.Fatalf("recent text summary not redacted/capped: %q", snap.Recent[2].Summary)
	}
}

func rawArgs(m map[string]any) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		b, _ := json.Marshal(v)
		out[k] = b
	}
	return out
}

func TestPiToolSummary(t *testing.T) {
	cases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"bash", map[string]any{"command": "go test ./...\nignored"}, "go test ./..."},
		{"bash", map[string]any{"command": "sops -d secrets/x.yaml"}, "[sensitive command]"},
		{"bash", map[string]any{"command": "cat /run/secrets/foo"}, "[sensitive command]"},
		{"bash", map[string]any{"command": "bao kv get kv/x"}, "[sensitive command]"},
		{"bash", map[string]any{"command": "printenv"}, "[sensitive command]"},
		{"read", map[string]any{"path": "a/b.go", "limit": 10}, "a/b.go"},
		{"edit", map[string]any{"path": "a/b.go", "edits": []any{}}, "a/b.go"},
		{"write", map[string]any{"path": "a/b.go", "content": "secret"}, "a/b.go"},
		{"mcp__shamrock_projects__post_message", map[string]any{"target_type": "ticket", "target_id": "INFRA-25", "content": "never copy"}, "target_id: INFRA-25"},
		{"mcp__shamrock_projects__finish_run", map[string]any{"outcome": "pr_opened", "pr_url": "https://x", "summary": "never copy"}, "outcome: pr_opened"},
		{"mcp__shamrock_projects__get_ticket", map[string]any{"key": "INFRA-25"}, "key: INFRA-25"},
		{"mcp__shamrock_projects__finish_run", map[string]any{"outcome": "pr_opened", "pr_url": "https://x", "summary": "never copy"}, "outcome: pr_opened"},
		{"fetch_content", map[string]any{"url": "https://example.com", "prompt": "never copy"}, ""},
		{"web_search", map[string]any{"query": "never copy"}, ""},
		{"bash", map[string]any{"command": strings.Repeat("a", 300)}, strings.Repeat("a", piSummaryMax)},
	}
	for _, c := range cases {
		if got := piToolSummary(c.name, rawArgs(c.args)); got != c.want {
			t.Fatalf("piToolSummary(%s, %v) = %q, want %q", c.name, c.args, got, c.want)
		}
	}
}

func TestPiClaudeBridgeFollowsTopLevelCLI(t *testing.T) {
	if cli := CLIForBackend("pi:claude-bridge/claude-opus-5-5:high"); cli != "pi" {
		t.Fatalf("CLIForBackend(claude-bridge) = %q", cli)
	}
	// Pi transcript on disk, plus fake Claude bridge transcripts that must
	// never be counted.
	dir := t.TempDir()
	writePiSession(t, dir, piGoldenID, piFixtureLines(t)...)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_SESSION_DIR", dir)
	claudeDir := filepath.Join(home, ".claude", "projects", "-w")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeLine := `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"x","name":"bash","input":{"command":"duplicate"}}]}}`
	if err := os.WriteFile(filepath.Join(claudeDir, "session.jsonl"), []byte(strings.Repeat(claudeLine+"\n", 10)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".claude", "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude", "sessions", "100.json"), []byte(`{"sessionId":"x","status":"busy"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	run := model.AgentRun{ID: piGoldenID, Backend: "pi:claude-bridge/claude-opus-5-5:high"}
	obs := ForBackend(run)
	snap := &model.RunActivity{}
	if err := obs.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if snap.Source.CLI != "pi" || snap.Source.Confidence != model.ConfidenceTranscript {
		t.Fatalf("pi bridge source: %+v", snap.Source)
	}
	if snap.Counters.ToolCalls != 5 || snap.Counters.AssistantMessages != 3 {
		t.Fatalf("claude bridge counted twice: %+v", snap.Counters)
	}
	// A plain claude backend does not get the pi adapter.
	claudeRun := model.AgentRun{ID: piGoldenID, Backend: "claude"}
	claudeObs := ForBackend(claudeRun)
	claudeSnap := &model.RunActivity{}
	if err := claudeObs.Poll(context.Background(), piWorking(), claudeSnap); err != nil {
		t.Fatal(err)
	}
	if claudeSnap.Source.Confidence != model.ConfidenceStatus || claudeSnap.Counters.ToolCalls != 0 || claudeSnap.LastText != "" {
		t.Fatalf("claude backend read the pi transcript: %+v", claudeSnap)
	}
}

func TestPiRecentPreservesNudgeAndSteer(t *testing.T) {
	layer := newPiTestLayer(piGoldenID, "testdata", piGoldenCwd)
	base := NewHCLayer("pi")
	base.Now = func() time.Time { return time.Date(2026, 12, 17, 3, 10, 0, 0, time.UTC) }
	obs := Compose(base, layer)
	at := time.Date(2026, 12, 17, 3, 7, 0, 0, time.UTC)
	snap := &model.RunActivity{Recent: []model.ActivityRecent{{At: at, Kind: model.RecentNudge, Summary: "idle reminder"}}}
	if err := obs.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Recent) != 8 || snap.Recent[7].Kind != model.RecentNudge || snap.Recent[7].Summary != "idle reminder" {
		t.Fatalf("nudge entry lost: %+v", snap.Recent)
	}
}

func TestPiModelContextCatalogParse(t *testing.T) {
	out := `provider       model                         context  max-out  thinking  images
antigravity    gemini-helium-high            1M       65.5K    yes       yes
claude-bridge  claude-opus-5-5               1M       128K     yes       yes
dandelion0     Qwen3.8-Flash-Next-UD-IQ4_XS-Strata  524.3K  32.8K  yes     no
opencode-go    deepseek-v4.1-flash           1.0M     384K     yes       yes
commandcode    deepseek/deepseek-v4.1-flash  1M       65.5K    yes       yes
`
	m := parsePiListModels(out)
	if m["claude-bridge\x00claude-opus-5-5"] != 1_000_000 || m["gemini-helium-high"] != 1_000_000 ||
		m["Qwen3.8-Flash-Next-UD-IQ4_XS-Strata"] != 524_300 || m["opencode-go\x00deepseek-v4.1-flash"] != 1_000_000 ||
		m["commandcode\x00deepseek/deepseek-v4.1-flash"] != 1_000_000 {
		t.Fatalf("parsed context windows: %+v", m)
	}
	if got := parsePiTokenCount("32.8K"); got != 32_800 {
		t.Fatalf("parsePiTokenCount(32.8K) = %d", got)
	}
	if got := parsePiTokenCount("nope"); got != 0 {
		t.Fatalf("parsePiTokenCount(nope) = %d", got)
	}
}

// TestPiOrphanToolCallExpires: a toolCall whose result never arrives (an
// aborted turn) stops being the current tool once a user message follows,
// instead of showing as running forever.
func TestPiOrphanToolCallExpires(t *testing.T) {
	lines := piFixtureLines(t)
	dir := t.TempDir()
	path := writePiSession(t, dir, piGoldenID, lines[:6]...)
	layer := newPiTestLayer(piGoldenID, dir, piGoldenCwd)
	base := NewHCLayer("pi")
	base.Now = func() time.Time { return time.Date(2026, 12, 17, 3, 10, 0, 0, time.UTC) }
	obs := Compose(base, layer)

	snap := &model.RunActivity{}
	if err := obs.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if snap.Current.Kind != model.CurrentTool {
		t.Fatalf("current before the abort: %+v", snap.Current)
	}
	appendFile(t, path, `{"type":"message","id":"u9","parentId":null,"timestamp":"2026-12-17T03:05:00Z","message":{"role":"user","content":[{"type":"text","text":"placeholder"}]}}`+"\n")
	if err := obs.Poll(context.Background(), piWorking(), snap); err != nil {
		t.Fatal(err)
	}
	if snap.Current.Kind != model.CurrentResponding || snap.Current.Tool != "" {
		t.Fatalf("orphan tool call still current: %+v", snap.Current)
	}
}

// TestPiContextWindowRetriesAfterFailure: a failed `pi --list-models` is
// retried after piModelsRetry instead of leaving context_pct at 0 for the
// runner's lifetime.
func TestPiContextWindowRetriesAfterFailure(t *testing.T) {
	piModelsMu.Lock()
	oldLoad, oldModels, oldTried := loadPiModels, piModels, piModelsTriedAt
	piModels, piModelsTriedAt = nil, time.Time{}
	piModelsMu.Unlock()
	t.Cleanup(func() {
		piModelsMu.Lock()
		loadPiModels, piModels, piModelsTriedAt = oldLoad, oldModels, oldTried
		piModelsMu.Unlock()
	})
	calls := 0
	fail := true
	loadPiModels = func() (map[string]int, error) {
		calls++
		if fail {
			return nil, errors.New("pi: not found")
		}
		return map[string]int{"m": 1000}, nil
	}
	if w := piContextWindow("p", "m"); w != 0 || calls != 1 {
		t.Fatalf("after failure: window=%d calls=%d", w, calls)
	}
	// Within the retry window: no new attempt.
	fail = false
	if w := piContextWindow("p", "m"); w != 0 || calls != 1 {
		t.Fatalf("retried too soon: window=%d calls=%d", w, calls)
	}
	piModelsMu.Lock()
	piModelsTriedAt = time.Now().Add(-piModelsRetry)
	piModelsMu.Unlock()
	if w := piContextWindow("p", "m"); w != 1000 || calls != 2 {
		t.Fatalf("after retry: window=%d calls=%d", w, calls)
	}
	// A success is cached.
	if w := piContextWindow("p", "m"); w != 1000 || calls != 2 {
		t.Fatalf("success not cached: window=%d calls=%d", w, calls)
	}
}

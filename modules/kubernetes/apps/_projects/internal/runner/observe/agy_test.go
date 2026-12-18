package observe

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/workspace"
)

// The agy-1.5.13-golden fixtures are real captured statusLine payloads whose
// model text is historical: agyModelName passes model.display_name through
// unchanged, so the tests assert the fixture's captured model string.
const (
	agyGoldenID    = "0b5c7a1e-2f4d-4a6b-9c8e-7d1f3a5b6c8e"
	agyPendingID   = "c35609ed-8d9c-4c7d-9386-f763ccd9a0e2"
	agyGoldenCwd   = "/work/infrastructure/wt/INFRA-27"
	agyGoldenFile  = "testdata/agy-1.5.13-golden/working.json"
	agyPendingFile = "testdata/agy-1.5.13-golden/pending.json"
)

func agyFixture(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return raw
}

func writeAgyFile(t *testing.T, dir, name string, raw []byte, mtime time.Time) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return path
}

func agyTerminal(state, kind, msg string) Terminal {
	return Terminal{
		Address:    "t-agy",
		Name:       "proj-agy",
		State:      "live",
		Cwd:        agyGoldenCwd,
		Turn:       2,
		Status:     Status{App: "agy", State: state, Kind: kind, Msg: msg},
		Foreground: &Foreground{PID: 100, Name: "agy"},
	}
}

func agyBaseHC(now time.Time, kids []Terminal) *HCLayer {
	base := NewHCLayer("agy", &fakeHC{terminals: kids})
	base.Now = func() time.Time { return now }
	return base
}

func TestAgyGoldenFixture(t *testing.T) {
	now := time.Date(2026, 12, 17, 4, 30, 0, 0, time.UTC)
	raw := agyFixture(t, agyGoldenFile)
	// Unknown extra fields must be tolerated (forward-compatible parser).
	raw = append([]byte(`{"future_field":{"nested":true},`), strings.TrimSpace(string(raw))[1:]...)
	path := writeAgyFile(t, t.TempDir(), "run.agy.json", raw, now)

	term := agyTerminal("working", "", "INFRA-27")
	hcKids := []Terminal{{Address: "t-hc-kid", Name: "helper", Parent: "t-agy", Agent: "agy", State: "live", Status: Status{State: "working"}}}
	base := agyBaseHC(now, hcKids)
	layer := NewAgyLayer(model.AgentRun{ID: agyGoldenID})
	layer.Path = path
	layer.Now = func() time.Time { return now }
	obs := Compose(base, layer)

	snap := &model.RunActivity{Children: []model.ActivityChild{}, Recent: []model.ActivityRecent{}}
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if snap.Source.CLI != "agy" || snap.Source.Version != "1.5.13" || snap.Source.SessionID != agyGoldenID ||
		snap.Source.Confidence != model.ConfidenceStatus {
		t.Fatalf("source: %+v", snap.Source)
	}
	if snap.Model != "Gemini 4 Hydrogen (High)" {
		t.Fatalf("model: %q", snap.Model)
	}
	if snap.Counters.InputTokens != 18687 || snap.Counters.OutputTokens != 73 || snap.Counters.ContextPct != 1.9 {
		t.Fatalf("counters: %+v", snap.Counters)
	}
	if snap.State != model.ActivityWorking || snap.StatusMsg != "INFRA-27" || snap.BlockedKind != "" {
		t.Fatalf("hc state: state=%q msg=%q blocked=%q", snap.State, snap.StatusMsg, snap.BlockedKind)
	}
	if snap.Current.Kind != model.CurrentWaitingChildren {
		t.Fatalf("current: %+v", snap.Current)
	}
	// The hc child stays; the two agy subagents become children with status.
	if len(snap.Children) != 3 {
		t.Fatalf("children: %+v", snap.Children)
	}
	findChild(t, snap.Children, "t-hc-kid")
	run := findChild(t, snap.Children, "self")
	if run.Kind != model.ChildSubagent || run.Name != "self" || run.Agent != "Gemini 4 Hydrogen (High)" || run.State != "running" {
		t.Fatalf("running subagent: %+v", run)
	}
	wait := findChild(t, snap.Children, "reviewer")
	if wait.Kind != model.ChildSubagent || wait.State != "waiting" || wait.Agent != "Gemini 4 Carbon (High)" {
		t.Fatalf("waiting subagent: %+v", wait)
	}

	// Prompts (subagent role), email and transcript paths never enter snap.
	encoded, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"redacted subagent prompt", "agent@example.invalid", "transcript.jsonl"} {
		if strings.Contains(string(encoded), leak) {
			t.Fatalf("snapshot leaked %q:\n%s", leak, encoded)
		}
	}
}

func TestAgyPendingConfirmationBlocksAndClears(t *testing.T) {
	now := time.Date(2026, 12, 17, 4, 30, 0, 0, time.UTC)
	dir := t.TempDir()
	path := writeAgyFile(t, dir, "run.agy.json", agyFixture(t, agyPendingFile), now)

	term := agyTerminal("working", "", "working")
	base := agyBaseHC(now, nil)
	layer := NewAgyLayer(model.AgentRun{ID: agyPendingID})
	layer.Path = path
	layer.Now = func() time.Time { return now }
	obs := Compose(base, layer)

	snap := &model.RunActivity{}
	if err := obs.Poll(context.Background(), term, snap); err != nil {
		t.Fatal(err)
	}
	if snap.State != model.ActivityBlocked || snap.BlockedKind != model.BlockedPermission || snap.Current.Kind != model.CurrentBlocked {
		t.Fatalf("pending confirmation: state=%q blocked=%q current=%+v", snap.State, snap.BlockedKind, snap.Current)
	}
	if snap.StateSince == nil || !snap.StateSince.Equal(now) {
		t.Fatalf("state_since: %v", snap.StateSince)
	}
	if snap.Source.SessionID != agyPendingID || snap.Model != "Gemini 4 Hydrogen (High)" || snap.Counters.ContextPct != 1.8 {
		t.Fatalf("pending payload fields: source=%+v model=%q counters=%+v", snap.Source, snap.Model, snap.Counters)
	}

	// Once the confirmation clears, hc's working state comes back.
	cleared := strings.Replace(string(agyFixture(t, agyPendingFile)), `"tool_confirmation_pending": true`, `"tool_confirmation_pending": false`, 1)
	if err := os.WriteFile(path, []byte(cleared), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, now.Add(2*time.Second), now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	snap2 := &model.RunActivity{}
	term2 := agyTerminal("working", "", "working")
	if err := obs.Poll(context.Background(), term2, snap2); err != nil {
		t.Fatal(err)
	}
	if snap2.State != model.ActivityWorking || snap2.BlockedKind != "" {
		t.Fatalf("after clear: state=%q blocked=%q", snap2.State, snap2.BlockedKind)
	}

	// A question dialog reported by hc (not a tool confirmation) is not
	// overwritten by a non-pending payload.
	snap3 := &model.RunActivity{}
	term3 := agyTerminal("blocked", "question", "which target?")
	if err := obs.Poll(context.Background(), term3, snap3); err != nil {
		t.Fatal(err)
	}
	if snap3.State != model.ActivityBlocked || snap3.BlockedKind != model.BlockedQuestion {
		t.Fatalf("question blocked: state=%q blocked=%q", snap3.State, snap3.BlockedKind)
	}
}

func TestAgyPrepareAndForBackend(t *testing.T) {
	run := model.AgentRun{ID: "f746044b0253b8154d39decc", Backend: "agy:Gemini Helium (High)"}
	layer := NewAgyLayer(run)
	layer.Executable = "/nix/store/abc/bin/projects"
	argv, env := layer.Prepare(run, workspace.Workspace{Dir: agyGoldenCwd})
	if len(argv) != 2 || argv[0] != "--settings" {
		t.Fatalf("Prepare argv = %v", argv)
	}
	var settings struct {
		StatusLine struct {
			Command          string `json:"command"`
			StackWithDefault bool   `json:"stack_with_default"`
		} `json:"statusLine"`
	}
	if err := json.Unmarshal([]byte(argv[1]), &settings); err != nil {
		t.Fatalf("--settings json: %v (%s)", err, argv[1])
	}
	wantCmd := "'/nix/store/abc/bin/projects' agy-statusline 'f746044b0253b8154d39decc'"
	if settings.StatusLine.Command != wantCmd || !settings.StatusLine.StackWithDefault {
		t.Fatalf("settings: %+v", settings)
	}
	if env["AGY_CLI_OSC7501_MESSAGES"] != "brief" || len(env) != 1 {
		t.Fatalf("env = %v", env)
	}
	if argv, env := NewAgyLayer(model.AgentRun{}).Prepare(model.AgentRun{}, workspace.Workspace{}); argv != nil || env != nil {
		t.Fatalf("empty run id must not wire settings: %v %v", argv, env)
	}

	// ForBackend(agy) composes the statusLine adapter over hc and wires Prepare.
	obs := ForBackend(run, &fakeHC{})
	argv, env = obs.Prepare(run, workspace.Workspace{Dir: agyGoldenCwd})
	if len(argv) != 2 || argv[0] != "--settings" || env["AGY_CLI_OSC7501_MESSAGES"] != "brief" {
		t.Fatalf("ForBackend agy Prepare = %v %v", argv, env)
	}
	if !strings.Contains(argv[1], "agy-statusline") || !strings.Contains(argv[1], run.ID) {
		t.Fatalf("ForBackend agy --settings = %s", argv[1])
	}
	// Non-agy backends don't get agy settings.
	piRun := model.AgentRun{ID: "abc", Backend: "qwen:high"}
	piArgv, piEnv := ForBackend(piRun, &fakeHC{}).Prepare(piRun, workspace.Workspace{})
	for _, a := range piArgv {
		if a == "--settings" {
			t.Fatalf("pi backend got agy settings: %v", piArgv)
		}
	}
	if piEnv["AGY_CLI_OSC7501_MESSAGES"] != "" {
		t.Fatalf("pi backend got agy env: %v", piEnv)
	}
}

func TestAgyFallbackOnMissingStaleMalformedAndUnknown(t *testing.T) {
	now := time.Date(2026, 12, 17, 4, 30, 0, 0, time.UTC)
	working := agyFixture(t, agyGoldenFile)
	pending := agyFixture(t, agyPendingFile)
	badVersion := strings.Replace(string(working), `"version": "1.5.13"`, `"version": "9.9.9"`, 1)
	noVersion := strings.Replace(string(working), `"version": "1.5.13",`, ``, 1)
	truncated := string(working[:len(working)/2])

	cases := []struct {
		name string
		path func(dir string) string
	}{
		{"missing", func(dir string) string { return filepath.Join(dir, "missing.json") }},
		{"empty", func(dir string) string { return writeAgyFile(t, dir, "empty.json", nil, now) }},
		{"malformed", func(dir string) string { return writeAgyFile(t, dir, "bad.json", []byte(`{"version":`), now) }},
		{"truncated", func(dir string) string { return writeAgyFile(t, dir, "trunc.json", []byte(truncated), now) }},
		{"array", func(dir string) string { return writeAgyFile(t, dir, "array.json", []byte(`[]`), now) }},
		{"unknown version", func(dir string) string { return writeAgyFile(t, dir, "v9.json", []byte(badVersion), now) }},
		{"missing version", func(dir string) string { return writeAgyFile(t, dir, "nov.json", []byte(noVersion), now) }},
		{"stale", func(dir string) string {
			return writeAgyFile(t, dir, "stale.json", []byte(pending), now.Add(-2*time.Minute))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path(t.TempDir())
			term := agyTerminal("working", "", "hc msg")
			base := agyBaseHC(now, []Terminal{{Address: "t-hc-kid", Name: "helper", Parent: "t-agy", Agent: "agy", State: "live"}})
			layer := NewAgyLayer(model.AgentRun{ID: agyGoldenID})
			layer.Path = path
			layer.Now = func() time.Time { return now }
			obs := Compose(base, layer)

			snap := &model.RunActivity{}
			if err := obs.Poll(context.Background(), term, snap); err != nil {
				t.Fatalf("Poll returned error: %v", err)
			}
			if snap.Source.CLI != "agy" || snap.Source.Confidence != model.ConfidenceStatus {
				t.Fatalf("source = %+v", snap.Source)
			}
			if snap.State != model.ActivityWorking || snap.StatusMsg != "hc msg" || snap.BlockedKind != "" {
				t.Fatalf("hc fields not preserved: state=%q msg=%q blocked=%q", snap.State, snap.StatusMsg, snap.BlockedKind)
			}
			if snap.Model != "" || snap.Counters != (model.ActivityCounters{}) {
				t.Fatalf("agy-derived fields not withdrawn: model=%q counters=%+v", snap.Model, snap.Counters)
			}
			if len(snap.Children) != 1 || snap.Children[0].ID != "t-hc-kid" {
				t.Fatalf("children = %+v", snap.Children)
			}
		})
	}
}

func TestAgyStalenessWithdrawsPayloadAndRecovers(t *testing.T) {
	now := time.Date(2026, 12, 17, 4, 30, 0, 0, time.UTC)
	path := writeAgyFile(t, t.TempDir(), "run.agy.json", agyFixture(t, agyGoldenFile), now)
	base := agyBaseHC(now, nil)
	layer := NewAgyLayer(model.AgentRun{ID: agyGoldenID})
	layer.Path = path
	layer.Now = func() time.Time { return now }
	layer.StaleAfter = 10 * time.Second
	obs := Compose(base, layer)

	poll := func(term Terminal) *model.RunActivity {
		t.Helper()
		snap := &model.RunActivity{}
		if err := obs.Poll(context.Background(), term, snap); err != nil {
			t.Fatal(err)
		}
		return snap
	}

	snap := poll(agyTerminal("working", "", ""))
	if len(snap.Children) != 2 || snap.Model == "" {
		t.Fatalf("fresh payload not applied: %+v", snap)
	}
	// File ages past StaleAfter: agy rows and counters withdraw, hc stays.
	if err := os.Chtimes(path, now.Add(-15*time.Second), now.Add(-15*time.Second)); err != nil {
		t.Fatal(err)
	}
	stale := poll(agyTerminal("working", "", "hc"))
	if len(stale.Children) != 0 || stale.Model != "" || stale.Source.Confidence != model.ConfidenceStatus || stale.State != model.ActivityWorking {
		t.Fatalf("stale payload not degraded: %+v", stale)
	}
	// Fresh again: payload is re-applied.
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}
	again := poll(agyTerminal("working", "", ""))
	if len(again.Children) != 2 || again.Model != "Gemini 4 Hydrogen (High)" {
		t.Fatalf("recovered payload: %+v", again)
	}
}

func TestAgySubagentStatusAndNoPromptCopy(t *testing.T) {
	now := time.Date(2026, 12, 17, 4, 30, 0, 0, time.UTC)
	raw := []byte(`{
		"version":"1.5.13",
		"conversation_id":"conv-1",
		"model":{"id":"M","display_name":"Model M"},
		"agent_state":"working",
		"subagents":[
			{"name":"self","role":"SECRET PROMPT ONE","model":"Model M","status":"running"},
			{"name":"self","role":"SECRET PROMPT TWO","model":"Model N","status":"finished"},
			{"name":"","role":"SECRET PROMPT THREE","model":"Model O","status":"waiting"},
			{"name":"fourth","status":""}
		]
	}`)
	path := writeAgyFile(t, t.TempDir(), "run.agy.json", raw, now)
	layer := NewAgyLayer(model.AgentRun{ID: "run-sub"})
	layer.Path = path
	layer.Now = func() time.Time { return now }
	obs := Compose(agyBaseHC(now, nil), layer)
	snap := &model.RunActivity{}
	if err := obs.Poll(context.Background(), agyTerminal("working", "", ""), snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Children) != 4 {
		t.Fatalf("subagent children: %+v", snap.Children)
	}
	states := map[string]int{}
	for _, c := range snap.Children {
		if c.Kind != model.ChildSubagent {
			t.Fatalf("child kind: %+v", c)
		}
		states[c.State]++
		if strings.Contains(c.Name+c.Summary+c.Agent, "SECRET PROMPT") {
			t.Fatalf("role prompt leaked into child: %+v", c)
		}
	}
	if states["running"] != 2 || states["finished"] != 1 || states["waiting"] != 1 {
		t.Fatalf("subagent states: %+v (%+v)", states, snap.Children)
	}
	seen := map[string]bool{}
	for _, c := range snap.Children {
		if seen[c.ID] {
			t.Fatalf("duplicate child id %q", c.ID)
		}
		seen[c.ID] = true
	}
	findChild(t, snap.Children, "subagent")
}

func TestAgyNeverReadsConversationDB(t *testing.T) {
	now := time.Date(2026, 12, 17, 4, 30, 0, 0, time.UTC)
	home := t.TempDir()
	t.Setenv("HOME", home)
	convDir := filepath.Join(home, ".gemini", "antigravity-cli", "conversations")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A decoy database that would produce a child if the adapter ever
	// scanned ~/.gemini/antigravity-cli/conversations/*.db.
	decoy := filepath.Join(convDir, "decoy.db")
	if err := os.WriteFile(decoy, []byte(`SQLite format 3`+"\x00"+`{"version":"1.5.13","subagents":[{"name":"from-db","status":"running"}]}`), 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(decoy, 0o600)

	path := writeAgyFile(t, t.TempDir(), "run.agy.json", agyFixture(t, agyGoldenFile), now)
	layer := NewAgyLayer(model.AgentRun{ID: agyGoldenID})
	layer.Path = path
	layer.Now = func() time.Time { return now }
	obs := Compose(agyBaseHC(now, nil), layer)
	snap := &model.RunActivity{}
	if err := obs.Poll(context.Background(), agyTerminal("working", "", ""), snap); err != nil {
		t.Fatal(err)
	}
	for _, c := range snap.Children {
		if c.Name == "from-db" {
			t.Fatalf("adapter read the conversation database: %+v", snap.Children)
		}
	}
	if len(snap.Children) != 2 {
		t.Fatalf("children from statusLine file: %+v", snap.Children)
	}

	// Even if a path is pointed at a conversation database, the adapter
	// refuses it and falls back to hc instead of opening SQLite.
	guard := NewAgyLayer(model.AgentRun{ID: agyGoldenID})
	guard.Path = decoy
	guard.Now = func() time.Time { return now }
	guardSnap := &model.RunActivity{}
	if err := Compose(agyBaseHC(now, nil), guard).Poll(context.Background(), agyTerminal("working", "", "hc"), guardSnap); err != nil {
		t.Fatal(err)
	}
	if len(guardSnap.Children) != 0 || guardSnap.StatusMsg != "hc" || guardSnap.Model != "" {
		t.Fatalf("db path was not refused: %+v", guardSnap)
	}
}

func TestAgyStatusLineWriter(t *testing.T) {
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	now := time.Now().UTC()
	working := agyFixture(t, agyGoldenFile)
	pending := agyFixture(t, agyPendingFile)

	path := AgyStatusLinePath("run-writer")
	wantPath := filepath.Join(runtime, "projects-runner", "run-writer.agy.json")
	if path != wantPath {
		t.Fatalf("path = %q, want %q", path, wantPath)
	}
	if AgyStatusLinePath("../escape") != "" || AgyStatusLinePath("") != "" {
		t.Fatal("unsafe run id accepted")
	}

	wrote, err := WriteAgyStatusLine("run-writer", working, now)
	if err != nil || !wrote {
		t.Fatalf("first write = %v, %v", wrote, err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("file mode = %o", st.Mode().Perm())
	}
	dirSt, err := os.Stat(filepath.Dir(path))
	if err != nil || dirSt.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode = %v %v", dirSt, err)
	}
	got, _ := os.ReadFile(path)
	if strings.TrimSpace(string(got)) != strings.TrimSpace(string(working)) {
		t.Fatalf("written payload differs")
	}
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}

	// Same structured payload inside the throttle window: no rewrite.
	wrote, err = WriteAgyStatusLine("run-writer", working, now.Add(200*time.Millisecond))
	if err != nil || wrote {
		t.Fatalf("throttled write = %v, %v", wrote, err)
	}
	if st2, _ := os.Stat(path); !st2.ModTime().Equal(now) {
		t.Fatalf("throttled write changed mtime: %v", st2.ModTime())
	}

	// A changed signature (pending confirmation) writes immediately even
	// inside the throttle window.
	wrote, err = WriteAgyStatusLine("run-writer", pending, now.Add(300*time.Millisecond))
	if err != nil || !wrote {
		t.Fatalf("changed-signature write = %v, %v", wrote, err)
	}
	got, _ = os.ReadFile(path)
	if !strings.Contains(string(got), `"tool_confirmation_pending": true`) {
		t.Fatalf("pending payload not written: %s", got)
	}

	// Same signature after the throttle window refreshes mtime.
	if err := os.Chtimes(path, now.Add(500*time.Millisecond), now.Add(500*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	wrote, err = WriteAgyStatusLine("run-writer", pending, now.Add(2*time.Second))
	if err != nil || !wrote {
		t.Fatalf("refresh write = %v, %v", wrote, err)
	}

	// Malformed payload is dropped and leaves the last good file intact.
	before, _ := os.ReadFile(path)
	wrote, err = WriteAgyStatusLine("run-writer", []byte(`{"version":`), now.Add(5*time.Second))
	if err == nil || wrote {
		t.Fatalf("malformed write = %v, %v", wrote, err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Fatalf("malformed payload overwrote file")
	}
}

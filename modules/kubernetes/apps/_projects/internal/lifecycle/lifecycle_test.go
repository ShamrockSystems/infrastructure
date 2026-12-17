package lifecycle

import (
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
)

func TestEffectFor(t *testing.T) {
	cases := map[model.RunOutcome]ticketEffect{
		model.OutcomePROpened:   {to: model.StatusInReview},
		model.OutcomeDone:       {to: model.StatusInReview},
		model.OutcomeNoChange:   {to: model.StatusInReview},
		model.OutcomeNeedsInfo:  {to: model.StatusBlocked, label: "needs-info"},
		model.OutcomeBlocked:    {to: model.StatusBlocked, label: "agent-blocked"},
		model.OutcomeFailed:     {to: model.StatusBlocked, label: "agent-failed"},
		model.OutcomeUnreported: {to: model.StatusBlocked, label: "needs-triage"},
	}
	for o, want := range cases {
		if got := effectFor(o); got != want {
			t.Fatalf("effectFor(%s) = %+v, want %+v", o, got, want)
		}
	}
}

func TestMovableFrom(t *testing.T) {
	for _, s := range []model.TicketStatus{model.StatusInReview, model.StatusDone, model.StatusWontFix} {
		if movableFrom(s) {
			t.Fatalf("an outcome must not move a ticket out of %s", s)
		}
	}
	if !movableFrom(model.StatusInProgress) || !movableFrom(model.StatusReady) {
		t.Fatalf("in_progress and ready must be movable")
	}
}

func TestValidPRURL(t *testing.T) {
	if !ValidPRURL("https://github.com/ShamrockSystems/infrastructure/pull/112") {
		t.Fatal("rejected a PR URL")
	}
	for _, u := range []string{"", "https://github.com/ShamrockSystems/infrastructure", "http://example.com/pull/1"} {
		if ValidPRURL(u) {
			t.Fatalf("accepted %q", u)
		}
	}
}

func TestRunSessionRef(t *testing.T) {
	id := "b9db94b8aa947580e60a5a85"
	if got := model.RunIDFromSessionRef(model.RunSessionRef(id)); got != id {
		t.Fatalf("round trip: %q", got)
	}
	if model.RunIDFromSessionRef("run:b9db94b8") != "" || model.RunIDFromSessionRef("hc:t14") != "" {
		t.Fatal("short or foreign refs must not map to a run")
	}
}

func testActivity() *model.RunActivity {
	since := time.Date(2026, 12, 17, 1, 42, 0, 0, time.UTC)
	return &model.RunActivity{
		V:          model.RunActivityVersion,
		ObservedAt: since,
		Source:     model.ActivitySource{CLI: "pi", Confidence: model.ConfidenceTranscript},
		State:      model.ActivityIdle,
		StateSince: &since,
		Turn:       12,
		Recent: []model.ActivityRecent{
			{At: since.Add(-4 * time.Minute), Kind: model.RecentTool, Tool: "edit", Summary: "runner.go", OK: true},
			{At: since.Add(-3 * time.Minute), Kind: model.RecentError, Tool: "bash", Summary: "go test ./...", OK: false},
			{At: since.Add(-2 * time.Minute), Kind: model.RecentNudge, Summary: "nudge 1/2: idle without finish_run", OK: true},
			{At: since.Add(-time.Minute), Kind: model.RecentTool, Tool: "bash", Summary: "git push -u origin agent/infra-28", OK: true},
		},
		LastText: "Pushed the branch; opening the PR next…",
		Children: []model.ActivityChild{
			{Kind: model.ChildHC, ID: "t2c", Name: "qual", Agent: "pi", State: "working"},
			{Kind: model.ChildBackground, ID: "bg1", Name: "tests", Agent: "bash", State: "finished"},
		},
	}
}

func TestActivityBlock(t *testing.T) {
	block := activityBlock(testActivity())
	for _, want := range []string{
		"State: idle since 01:42 (turn 12) · last tool: bash `git push -u origin agent/infra-28` ✓",
		"Recent: edit runner.go ✓ · bash go test ./... ✗ · nudge 1/2: idle without finish_run · bash git push -u origin agent/infra-28 ✓",
		`Last text: "Pushed the branch; opening the PR next…"`,
		"Helpers still running: t2c (pi, qual) working",
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("block missing %q:\n%s", want, block)
		}
	}
	if strings.Contains(block, "bg1") {
		t.Fatalf("finished helper listed as running:\n%s", block)
	}
}

func TestActivityBlockCurrentToolAndCaps(t *testing.T) {
	since := time.Date(2026, 12, 17, 1, 42, 0, 0, time.UTC)
	a := &model.RunActivity{
		V:          1,
		State:      model.ActivityWorking,
		StateSince: &since,
		Turn:       3,
		Current:    model.ActivityCurrent{Kind: model.CurrentTool, Tool: "bash", Summary: "nix build .#checks.x86_64-linux.projects"},
		LastText:   strings.Repeat("word ", 120), // 600 chars; rendered excerpt is capped at 400
	}
	block := activityBlock(a)
	if !strings.Contains(block, "State: working since 01:42 (turn 3) · last tool: bash `nix build .#checks.x86_64-linux.projects`") {
		t.Fatalf("current tool not the last tool:\n%s", block)
	}
	if len([]rune(block)) > abandonBlockMax {
		t.Fatalf("block is %d runes, want <= %d", len([]rune(block)), abandonBlockMax)
	}
	lastLine := block[strings.Index(block, "Last text:"):]
	if len([]rune(strings.TrimPrefix(lastLine, `Last text: "`))) > abandonTextMax+1 {
		t.Fatalf("last text excerpt exceeds %d chars:\n%s", abandonTextMax, lastLine)
	}

	// Long recent entries, text and helpers are cut to the 1500-char cap.
	b := &model.RunActivity{V: 1, State: model.ActivityWorking, LastText: strings.Repeat("x", 5000)}
	for i := 0; i < 20; i++ {
		b.Recent = append(b.Recent, model.ActivityRecent{
			At: since.Add(time.Duration(i) * time.Second), Kind: model.RecentTool,
			Tool: "bash", Summary: strings.Repeat("y", 400), OK: true,
		})
	}
	long := activityBlock(b)
	if len([]rune(long)) != abandonBlockMax || !strings.HasSuffix(long, "…") {
		t.Fatalf("long block is %d runes (suffix %q), want capped at %d:\n%s", len([]rune(long)), long[len(long)-3:], abandonBlockMax, long)
	}
}

func TestAbandonMessageLastActivityAndFallback(t *testing.T) {
	run := model.AgentRun{ID: "b9db94b8aa947580e60a5a85", Backend: "qwen:high", NudgeCount: 2}
	act := testActivity()

	msg := abandonMessage(run, model.RunAbandoned, "it went idle", "", "cleaned screen tail", act)
	if !strings.Contains(msg, "Last activity:") || strings.Contains(msg, "Last terminal output:") {
		t.Fatalf("activity present: must render Last activity, not the tail:\n%s", msg)
	}
	if !strings.Contains(msg, "**Run abandoned without reporting:** it went idle (`qwen:high`, run `b9db94b8`, nudged 2×)") {
		t.Fatalf("header changed:\n%s", msg)
	}

	// No activity: the cleaned screen tail is the fallback.
	msg = abandonMessage(run, model.RunAbandoned, "it went idle", "", "cleaned screen tail", nil)
	if !strings.Contains(msg, "Last terminal output:\n```\ncleaned screen tail\n```") || strings.Contains(msg, "Last activity:") {
		t.Fatalf("no activity: must render the tail:\n%s", msg)
	}

	// A screen-confidence snapshot is not trusted; the tail wins.
	screen := *act
	screen.Source.Confidence = model.ConfidenceScreen
	msg = abandonMessage(run, model.RunAbandoned, "it went idle", "", "cleaned screen tail", &screen)
	if !strings.Contains(msg, "Last terminal output:") || strings.Contains(msg, "Last activity:") {
		t.Fatalf("screen confidence: must render the tail:\n%s", msg)
	}
	// Without a tail the block is still better than nothing.
	msg = abandonMessage(run, model.RunAbandoned, "it went idle", "", "", &screen)
	if !strings.Contains(msg, "Last activity:") {
		t.Fatalf("screen confidence with no tail: must render the block:\n%s", msg)
	}

	// The rendered block stays within 1500 characters.
	big := *act
	big.LastText = strings.Repeat("z", 400)
	for i := 0; i < 15; i++ {
		big.Children = append(big.Children, model.ActivityChild{ID: strings.Repeat("c", 20), Name: strings.Repeat("n", 20), Agent: "pi", State: "working"})
	}
	msg = abandonMessage(run, model.RunAbandoned, "it went idle", "", "", &big)
	if i := strings.Index(msg, "Last activity:\n```\n"); i >= 0 {
		body := strings.TrimSuffix(strings.TrimPrefix(msg[i:], "Last activity:\n```\n"), "\n```")
		if len([]rune(body)) > abandonBlockMax {
			t.Fatalf("rendered block is %d runes, want <= %d", len([]rune(body)), abandonBlockMax)
		}
	} else {
		t.Fatalf("no Last activity block:\n%s", msg)
	}
}

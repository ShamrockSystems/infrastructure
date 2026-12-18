package orchestration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shamrock.systems/projects/internal/model"
)

func TestOrchestratorPrompt(t *testing.T) {
	p := RenderOrchestratorPrompt(DefaultOrchestratorPrompt, "infrastructure", 6, 2)
	if strings.Contains(p, "{{") {
		t.Fatal("unfilled placeholder")
	}
	for _, want := range []string{"get_capacity", "get_orchestration_brief infrastructure", "request_clarification", "dispatch_review", "dispatch_conflict_fix", "queued 6 runs", "trivial=true", "finish_run"} {
		if !strings.Contains(p, want) {
			t.Fatalf("orchestrator prompt lacks %q", want)
		}
	}
	// Tiers, not models: the catalog decides which model a tier is.
	for _, model := range []string{"opus", "Opus", "hydrogen", "Hydrogen", "deepseek", "DeepSeek", "qwen", "Qwen", "sonnet"} {
		if strings.Contains(p, model) {
			t.Fatalf("orchestrator prompt names a model: %q", model)
		}
	}
}

func TestOrchestratorPromptCanCreateSubTickets(t *testing.T) {
	p := RenderOrchestratorPrompt(DefaultOrchestratorPrompt, "infrastructure", 6, 2)
	if strings.Contains(p, "Don't create the sub-tickets yourself") {
		t.Fatal("orchestrator prompt still forbids creating sub-tickets")
	}
	for _, want := range []string{
		"When the plan comes back, create the sub-tickets yourself with create_ticket",
		"triage or backlog (never ready)",
		"Never use create_ticket to bypass triage",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("orchestrator prompt lacks %q", want)
		}
	}
}

func TestOrchestratorPromptBacklogMaintenance(t *testing.T) {
	p := RenderOrchestratorPrompt(DefaultOrchestratorPrompt, "infrastructure", 6, 2)
	if strings.Contains(p, "only when idle") {
		t.Fatal("backlog step must not be restricted to fully idle passes")
	}
	iBacklog := strings.Index(p, "I. backlog (whenever the pass has spare capacity)")
	iFinish := strings.Index(p, "## 3. Finish")
	if iBacklog < 0 || iFinish < 0 || iBacklog > iFinish {
		t.Fatal("backlog step must sit after the brief steps and before Finish")
	}
	for _, earlier := range []string{"## 2. Work the brief", "A. answered:", "C. conflicted:", "E. changes_requested:", "F. queue_failed:", "G. ready:", "H. unreported:"} {
		if i := strings.Index(p, earlier); i < 0 || i > iBacklog {
			t.Fatalf("%q must precede the backlog step", earlier)
		}
	}
	section := p[iBacklog:iFinish]
	for _, want := range []string{
		"spare capacity",
		// INFRA-118: spare capacity is dispatch slots left plus a tier with
		// budget, so a pass that already dispatched some runs still looks.
		"dispatch slots left: you have queued fewer than 6 runs in this pass",
		"is not a reason to skip this step while slots remain",
		"a tier with budget: get_capacity shows at least one tier with budget that a backlog ticket could fit",
		"Skip this step only when the dispatch limit is used or no tier has budget",
		"Never skip A-H to get here",
		"never leave a dispatchable ready ticket behind for a backlog one",
		"reported no budget at the tier they need",
		"fits a tier that has budget",
		"dispatch it now as step G would",
		"never lower tier_min to force it to fit",
		"get_board infrastructure",
		"columns.backlog",
		"at most 3 backlog tickets",
		"Goal / Acceptance criteria / Notes",
		"transition_ticket it to ready",
		"Prune candidate",
		"post_message to the project",
		"Never close or wontfix it yourself",
		"nothing in the backlog fits the available capacity, say so in your summary and move on",
	} {
		if !strings.Contains(section, want) {
			t.Fatalf("backlog step lacks %q", want)
		}
	}
	// The old definition only allowed idle or budget-deferred passes.
	for _, gone := range []string{"you dispatched no runs", "is not spare capacity"} {
		if strings.Contains(section, gone) {
			t.Fatalf("backlog step still restricts spare capacity: %q", gone)
		}
	}
	for _, want := range []string{"Backlog promoted", "whether it was dispatched now or left ready", "Prune candidates", "If you skipped the backlog step", "the dispatch limit was used, or no tier had budget"} {
		if !strings.Contains(p, want) {
			t.Fatalf("finish summary lacks %q", want)
		}
	}
	// Hard rules unchanged: still never closes, merges, approves or deploys.
	if !strings.Contains(p, "Never move a ticket to done or wontfix, merge, approve, or deploy.") {
		t.Fatal("hard rules missing")
	}
}

// TestOrchestratorPromptReportsOnce covers INFRA-90: the Finish step reports
// through finish_run alone (it posts the summary to the project channel), and
// no longer asks for a project post_message with the same summary first.
func TestOrchestratorPromptReportsOnce(t *testing.T) {
	p := RenderOrchestratorPrompt(DefaultOrchestratorPrompt, "infrastructure", 6, 2)
	iFinish := strings.Index(p, "## 3. Finish")
	iRules := strings.Index(p, "## Rules")
	if iFinish < 0 || iRules < iFinish {
		t.Fatal("Finish section not found")
	}
	finish := p[iFinish:iRules]
	var steps []string
	for _, line := range strings.Split(finish, "\n") {
		if strings.HasPrefix(line, "- ") {
			steps = append(steps, line)
		}
	}
	for _, s := range steps {
		if strings.HasPrefix(s, "- post_message") {
			t.Fatalf("Finish still asks for a post_message: %q", s)
		}
	}
	if len(steps) == 0 || !strings.HasPrefix(steps[0], "- finish_run with outcome done and a short summary in this shape:") {
		t.Fatalf("Finish must start with finish_run carrying the summary: %q", steps)
	}
	for _, gone := range []string{"same summary", "post_message to the project (infrastructure)"} {
		if strings.Contains(finish, gone) {
			t.Fatalf("Finish still has the duplicate report: %q", gone)
		}
	}
	if strings.Count(finish, "finish_run") != 2 || !strings.Contains(finish, "finish_run posts this summary to the project channel (infrastructure)") {
		t.Fatalf("Finish must say finish_run is the pass's one report to the project channel:\n%s", finish)
	}
}

func TestReviewPrompt(t *testing.T) {
	p := ReviewPrompt(model.Ticket{Key: "INFRA-9", Title: "x", PRURL: "https://github.com/o/r/pull/12"}, "12")
	for _, want := range []string{"gh pr diff 12", "gh pr review 12 --comment", "Never --approve", "verdict"} {
		if !strings.Contains(p, want) {
			t.Fatalf("review prompt lacks %q", want)
		}
	}
}

func TestWorkerPromptExplainsWaiting(t *testing.T) {
	p := WorkerPrompt(model.Ticket{Key: "INFRA-9", Title: "x"})
	for _, want := range []string{"wait_for_event", "parked", "end your turn", "waiting", "wait.timeout", "cancel_wait"} {
		if !strings.Contains(p, want) {
			t.Fatalf("worker prompt lacks waiting explanation %q:\n%s", want, p)
		}
	}
}

// TestOrchestratorPromptGolden pins the orchestrator prompt, including the
// INFRA-75 conflict step and its place in the lettering. Regenerate with
// go test ./internal/orchestration -run OrchestratorPromptGolden -update.
// It renders with the production defaults (6 dispatches, 2 conflict fixes)
// so the golden reads like the live prompt; the prompt itself only says
// {{max_dispatches}}, never a fixed number (INFRA-118).
func TestOrchestratorPromptQueueFailedStep(t *testing.T) {
	p := RenderOrchestratorPrompt(DefaultOrchestratorPrompt, "infrastructure", 6, 2)
	iE := strings.Index(p, "E. changes_requested:")
	iF := strings.Index(p, "F. queue_failed:")
	iG := strings.Index(p, "G. ready:")
	if iE < 0 || iF < 0 || iG < 0 || !(iE < iF && iF < iG) {
		t.Fatalf("queue_failed step must sit between changes_requested and ready: E=%d F=%d G=%d", iE, iF, iG)
	}
	section := p[iF:iG]
	for _, want := range []string{
		"in_review tickets carrying queue-failed",
		"CI_FAILURE", "CI_TIMEOUT",
		"dispatch_run a worker fix-up on the same ticket",
		"as in step E",
		"rebase onto origin/main first",
		"nix flake check",
		"failing queue checks",
		"MERGE_CONFLICT",
		"existing conflict path",
		"Do not dispatch a queue fix-up",
		"Needs the operator",
		"no dispatch",
		"MANUAL", "QUEUE_CLEARED", "BRANCH_PROTECTIONS",
		"normal delta review runs",
	} {
		if !strings.Contains(section, want) {
			t.Fatalf("queue_failed step lacks %q:\n%s", want, section)
		}
	}
	for _, want := range []string{"Queue failed:", "needs the operator"} {
		if !strings.Contains(p, want) {
			t.Fatalf("finish summary lacks %q", want)
		}
	}
}

func TestOrchestratorPromptGolden(t *testing.T) {
	p := RenderOrchestratorPrompt(DefaultOrchestratorPrompt, "infrastructure", 6, 2)
	golden := filepath.Join("testdata", "orchestrator_prompt.golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(p), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if p != string(want) {
		t.Fatalf("DefaultOrchestratorPrompt differs from %s (run with -update to accept):\n%s", golden, p)
	}
	if !strings.Contains(DefaultOrchestratorPrompt, "{{max_conflict_fixes}}") {
		t.Fatal("default prompt lacks the max_conflict_fixes placeholder")
	}
	if strings.Contains(p, "{{") {
		t.Fatal("unfilled placeholder")
	}
	iB := strings.Index(p, "B. triage:")
	iC := strings.Index(p, "C. conflicted:")
	iD := strings.Index(p, "D. stale_reviews:")
	if iB < 0 || iC < 0 || iD < 0 || !(iB < iC && iC < iD) {
		t.Fatalf("conflict step must sit between triage and stale reviews: B=%d C=%d D=%d", iB, iC, iD)
	}
	cStep := p[iC:iD]
	for _, must := range []string{
		"dispatch_conflict_fix",
		"at most 2 per pass",
		"conflicts_manual",
	} {
		if !strings.Contains(cStep, must) {
			t.Errorf("conflict step lacks %q", must)
		}
	}
	for _, must := range []string{
		"rebase onto origin/main first",
		"--force-with-lease",
		"conflict:true",
		"step G would",
		"after A-H",
		"Never skip A-H to get here",
		// INFRA-118 dropped the backlog step's "nothing to act on in A-G"
		// list (which named conflicted); it now just follows all of A-H, C
		// included (I after INFRA-124's queue step).
		"Do this step after A-H, in order",
	} {
		if !strings.Contains(p, must) {
			t.Errorf("orchestrator prompt lacks %q", must)
		}
	}
	if strings.Contains(p, "A-F") {
		t.Error("orchestrator prompt still refers to A-F")
	}
	// The conflict-fix cap renders from the argument, and falls back to 2.
	if got := RenderOrchestratorPrompt("{{max_conflict_fixes}}", "p", 3, 5); got != "5" {
		t.Errorf("max_conflict_fixes = %q, want 5", got)
	}
	if got := RenderOrchestratorPrompt("{{max_conflict_fixes}}", "p", 3, 0); got != "2" {
		t.Errorf("default max_conflict_fixes = %q, want 2", got)
	}
}

func TestWorkerPromptRebasesConflictedPRFirst(t *testing.T) {
	p := WorkerPrompt(model.Ticket{Key: "INFRA-9", Title: "x"})
	for _, want := range []string{"rebase onto origin/main first", "--force-with-lease", "AGENTS.md"} {
		if !strings.Contains(p, want) {
			t.Fatalf("worker prompt lacks %q:\n%s", want, p)
		}
	}
}

func TestReviewPromptDelta(t *testing.T) {
	tk := model.Ticket{Key: "INFRA-9", Title: "x", PRURL: "https://github.com/o/r/pull/12"}
	base := ReviewPrompt(tk, "12")
	if strings.Contains(base, "delta re-review") {
		t.Fatal("plain review prompt is in delta mode")
	}
	d := &DeltaReview{
		PreviousReview: "verdict changes_requested: 1. fix the header",
		ReviewedHead:   "1111111111111111111111111111111111111111",
		NewHead:        "2222222222222222222222222222222222222222",
	}
	p := ReviewPrompt(tk, "12", d)
	for _, want := range []string{
		"delta re-review",
		"verdict changes_requested: 1. fix the header",
		"2222222222222222222222222222222222222222",
		"1111111111111111111111111111111111111111",
		"git range-diff 1111111111111111111111111111111111111111...HEAD",
		"every must-fix item from the previous review is addressed",
		"kept both sides' intent",
		"gh pr review 12 --comment",
		"Never --approve",
		"verdict",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("delta review prompt lacks %q:\n%s", want, p)
		}
	}
	// Positional strings work too, and an unknown reviewed head asks the
	// reviewer to find the previous review's commit.
	p = ReviewPrompt(tk, "12", "previous review body", "", "")
	for _, want := range []string{"previous review body", "git range-diff <reviewed-head>...HEAD", "--json reviews", "find the commit of the last review"} {
		if !strings.Contains(p, want) {
			t.Fatalf("delta prompt without reviewed head lacks %q:\n%s", want, p)
		}
	}
	if p2 := DeltaReviewPrompt(tk, "12", "prev", "oldhead"); !strings.Contains(p2, "git range-diff oldhead...HEAD") {
		t.Fatalf("DeltaReviewPrompt: %s", p2)
	}
}

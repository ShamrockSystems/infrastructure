package orchestration

import (
	"strings"
	"testing"

	"shamrock.systems/projects/internal/model"
)

func TestOrchestratorPrompt(t *testing.T) {
	p := RenderOrchestratorPrompt(DefaultOrchestratorPrompt, "infrastructure", 3)
	if strings.Contains(p, "{{") {
		t.Fatal("unfilled placeholder")
	}
	for _, want := range []string{"get_capacity", "get_orchestration_brief infrastructure", "request_clarification", "dispatch_review", "queued 3 runs", "trivial=true", "finish_run"} {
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
	p := RenderOrchestratorPrompt(DefaultOrchestratorPrompt, "infrastructure", 3)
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
	p := RenderOrchestratorPrompt(DefaultOrchestratorPrompt, "infrastructure", 3)
	if strings.Contains(p, "only when idle") {
		t.Fatal("backlog step must not be restricted to fully idle passes")
	}
	iBacklog := strings.Index(p, "G. backlog (when the brief leaves spare capacity)")
	iFinish := strings.Index(p, "## 3. Finish")
	if iBacklog < 0 || iFinish < 0 || iBacklog > iFinish {
		t.Fatal("backlog step must sit after the brief steps and before Finish")
	}
	for _, earlier := range []string{"## 2. Work the brief", "A. answered:", "E. ready:", "F. unreported:"} {
		if i := strings.Index(p, earlier); i < 0 || i > iBacklog {
			t.Fatalf("%q must precede the backlog step", earlier)
		}
	}
	section := p[iBacklog:iFinish]
	for _, want := range []string{
		"spare capacity",
		"Never skip A-F to get here",
		"reported no budget at the tier they need",
		"fits a tier that has budget",
		"dispatch it now as step E would",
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
	for _, want := range []string{"Backlog promoted", "whether it was dispatched now or left ready", "Prune candidates", "If you skipped the backlog step"} {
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
	p := RenderOrchestratorPrompt(DefaultOrchestratorPrompt, "infrastructure", 3)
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

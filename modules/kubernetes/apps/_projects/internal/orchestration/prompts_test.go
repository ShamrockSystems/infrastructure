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

func TestReviewPrompt(t *testing.T) {
	p := ReviewPrompt(model.Ticket{Key: "INFRA-9", Title: "x", PRURL: "https://github.com/o/r/pull/12"}, "12")
	for _, want := range []string{"gh pr diff 12", "gh pr review 12 --comment", "Never --approve", "verdict"} {
		if !strings.Contains(p, want) {
			t.Fatalf("review prompt lacks %q", want)
		}
	}
}

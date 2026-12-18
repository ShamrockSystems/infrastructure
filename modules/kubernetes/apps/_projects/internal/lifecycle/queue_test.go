package lifecycle

import (
	"strings"
	"testing"

	"shamrock.systems/projects/internal/model"
)

func TestQueueFailedMessage(t *testing.T) {
	got := QueueFailedMessage(135, "CI_FAILURE", []string{"nixbot/nix-build", "nixbot/nix-eval"}, "ShamrockSystems/infrastructure")
	for _, want := range []string{
		"PR #135 removed from merge queue",
		"CI_FAILURE",
		"nixbot/nix-build, nixbot/nix-eval",
		"https://nixbot.shamrock.systems/repos/github/ShamrockSystems/infrastructure/builds",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("message lacks %q:\n%s", want, got)
		}
	}
	without := QueueFailedMessage(0, "", nil, "")
	for _, want := range []string{"PR removed from merge queue", "UNKNOWN", "none recorded", NixbotPublicURL} {
		if !strings.Contains(without, want) {
			t.Fatalf("fallback message lacks %q:\n%s", want, without)
		}
	}
}

func TestPRURLHelpers(t *testing.T) {
	const raw = "https://github.com/ShamrockSystems/infrastructure/pull/135"
	if got := prNumberFromPRURL(raw); got != 135 {
		t.Fatalf("prNumberFromPRURL = %d, want 135", got)
	}
	if got := repoFromPRURL(raw); got != "ShamrockSystems/infrastructure" {
		t.Fatalf("repoFromPRURL = %q", got)
	}
	for _, bad := range []string{"", "https://github.com/ShamrockSystems/infrastructure/issues/135", "not a url"} {
		if got := prNumberFromPRURL(bad); got != 0 {
			t.Errorf("prNumberFromPRURL(%q) = %d, want 0", bad, got)
		}
	}
	if got := repoFromPRURL(""); got != "" {
		t.Errorf("repoFromPRURL(empty) = %q", got)
	}
}

func TestQueueStackNote(t *testing.T) {
	if got := QueueStackNote(nil, 221, nil); got != "" {
		t.Fatalf("standalone PR note = %q, want empty", got)
	}
	st := &model.PRStack{Number: 223, Position: 2, Size: 3, BaseRef: "main"}
	got := QueueStackNote(st, 221, []QueueStackLayer{
		{Number: 220, TicketKey: "INFRA-200", Position: 1, FailingChecks: []string{"nixbot/nix-build"}},
		{Number: 221, TicketKey: "INFRA-201", Position: 2, FailingChecks: []string{"ignored-own"}},
		{Number: 222, TicketKey: "INFRA-202", Position: 3},
	})
	for _, want := range []string{
		"Stack #223: this PR is layer 2 of 3 (base main)",
		"#220 INFRA-200 (1), #221 INFRA-201 (2, this PR), #222 INFRA-202 (3)",
		"Failing queue checks on other layers: #220 INFRA-200: nixbot/nix-build",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("note lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "ignored-own") {
		t.Fatalf("own checks repeated in the stack lines:\n%s", got)
	}
}

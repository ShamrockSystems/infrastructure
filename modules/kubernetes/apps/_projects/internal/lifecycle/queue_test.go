package lifecycle

import (
	"strings"
	"testing"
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

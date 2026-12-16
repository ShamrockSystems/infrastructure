package runner

import (
	"errors"
	"strings"
	"testing"
)

func TestClassifyLane(t *testing.T) {
	cases := map[string]Lane{
		"qwen:low":                     LaneStrata,
		"qwen:high":                    LaneStrata,
		"local:low":                    LaneStrata,
		"qwen4:low":                    LaneP4000,
		"qwen9b:low":                   LaneP4000,
		"go:muse-ember-1.1-free:high":  LaneCloud,
		"go:deepseek-v4.1-flash:high":  LaneCloud,
		"pi:claude-sonnet-5-5:medium":  LaneCloud,
		"claude:claude-sonnet-5-5":     LaneCloud,
	}
	for in, want := range cases {
		if got := ClassifyLane(in); got != want {
			t.Fatalf("ClassifyLane(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveBackendCommand(t *testing.T) {
	stub := func(name string) (string, error) {
		if name == "pi" || name == "claude" || name == "agy" {
			return "/nix/store/bin/" + name, nil
		}
		return "", errors.New("missing")
	}

	argv, err := ResolveBackendCommand("qwen:high", stub)
	joined := strings.Join(argv, " ")
	if err != nil || !strings.Contains(joined, "Qwen3.8-Flash-Next-UD-IQ4_XS-Strata") || !strings.Contains(joined, "--thinking high") {
		t.Fatalf("unexpected qwen:high argv: %v err=%v", argv, err)
	}

	if _, err := ResolveBackendCommand("go:forbidden-model:high", stub); err == nil {
		t.Fatalf("expected disallowed opencode-go model error")
	}
}

package runner

import (
	"errors"
	"strings"
	"testing"
)

func TestClassifyLane(t *testing.T) {
	cases := map[string]Lane{
		"qwen:low":                    LaneStrata,
		"qwen:high":                   LaneStrata,
		"local:low":                   LaneStrata,
		"qwen4:low":                   LaneP4000,
		"qwen9b:low":                  LaneP4000,
		"go:muse-ember-1.1-free:high": LaneCloud,
		"go:deepseek-v4.1-flash:high": LaneCloud,
		"pi:claude-sonnet-5-5:medium": LaneCloud,
		"pi:commandcode/deepseek/deepseek-v4.1-flash:high": LaneCloud,
		"claude:claude-sonnet-5-5":                         LaneCloud,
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

	// Command Code allows only DeepSeek V4.1 Flash (with an optional
	// thinking suffix), and defaults its omitted thinking level to high
	// because the model does not support pi's usual medium default.
	for _, tc := range []struct {
		spec string
		want string
	}{
		{"pi:commandcode/deepseek/deepseek-v4.1-flash:high", "--model commandcode/deepseek/deepseek-v4.1-flash --thinking high"},
		{"pi:commandcode/deepseek/deepseek-v4.1-flash", "--model commandcode/deepseek/deepseek-v4.1-flash --thinking high"},
		{"pi:commandcode/deepseek/deepseek-v4.1-flash:max", "--model commandcode/deepseek/deepseek-v4.1-flash --thinking max"},
	} {
		argv, err := ResolveBackendCommand(tc.spec, stub)
		joined := strings.Join(argv, " ")
		if err != nil || !strings.Contains(joined, tc.want) {
			t.Fatalf("%s: unexpected argv %v (want %q) err=%v", tc.spec, argv, tc.want, err)
		}
	}
	for _, spec := range []string{
		"pi:commandcode/other/model:high",
		"pi:commandcode/deepseek/deepseek-v4.1-flash-other:high",
		"pi:CommandCode/deepseek/deepseek-v4.1-flash:high",
	} {
		if _, err := ResolveBackendCommand(spec, stub); err == nil || !strings.Contains(err.Error(), "disallowed commandcode model") {
			t.Fatalf("%s: err=%v, want disallowed commandcode model", spec, err)
		}
	}

	// Non-Command Code pi models keep the medium default.
	argv, err = ResolveBackendCommand("pi:claude-opus-5-5", stub)
	joined = strings.Join(argv, " ")
	if err != nil || !strings.Contains(joined, "--model claude-bridge/claude-opus-5-5 --thinking medium") {
		t.Fatalf("unexpected pi default argv: %v err=%v", argv, err)
	}
}

package runner

import (
	"errors"
	"strings"
	"testing"

	"shamrock.systems/projects/internal/workspace"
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

// TestWorkspaceSectionNonStackedByteIdentical pins the worker prompt for
// ordinary (non-stacked) worktrees: the stacked-base guidance must not change
// one byte of the existing output (INFRA-151).
func TestWorkspaceSectionNonStackedByteIdentical(t *testing.T) {
	const dir = "/w/infrastructure/wt/INFRA-2"
	const repo = "https://github.com/ShamrockSystems/infrastructure.git"
	fresh := "## Workspace\n" +
		"- Your working directory, " + dir + ", is a git worktree of " + repo + " of your own, on branch `agent/infra-2`. It starts from origin/main, fetched just now.\n" +
		"- Commit on `agent/infra-2` and push it (`git push -u origin agent/infra-2`); open the pull request against `main` with `gh pr create`. Never push to `main`, and don't touch other checkouts under ~/work: other agents and the operator work there.\n" +
		"- The worktree stays until the ticket closes or its PR merges, so a later run on this ticket (a fix-up after review) continues from it."
	for _, ws := range []workspace.Workspace{
		{Dir: dir, Repo: repo, Branch: "agent/infra-2", Base: "main", TrunkBranch: "main"},
		{Dir: dir, Repo: repo, Branch: "agent/infra-2", Base: "main"}, // legacy empty TrunkBranch
	} {
		if got := workspaceSection(ws); got != fresh {
			t.Fatalf("non-stacked workspaceSection changed:\n got: %q\nwant: %q", got, fresh)
		}
	}
	// A custom non-stacked trunk stays non-stacked when Base == TrunkBranch.
	ws := workspace.Workspace{Dir: dir, Repo: repo, Branch: "agent/infra-2", Base: "develop", TrunkBranch: "develop"}
	if got := workspaceSection(ws); strings.Contains(got, "stacked layer") || !strings.Contains(got, "open the pull request against `develop` with `gh pr create`.") {
		t.Fatalf("custom trunk prompt:\n%s", got)
	}
	reused := fresh
	reused = strings.Replace(reused, "It starts from origin/main, fetched just now.", "An earlier run on this ticket worked here: read `git status` and `git log` first and continue from where it stopped.", 1)
	if got := workspaceSection(workspace.Workspace{Dir: dir, Repo: repo, Branch: "agent/infra-2", Base: "main", Reused: true, TrunkBranch: "main"}); got != reused {
		t.Fatalf("reused non-stacked workspaceSection changed:\n got: %q\nwant: %q", got, reused)
	}
}

// TestWorkspaceSectionStackedPrompt covers the stacked worker prompt: an
// explicit --base agent/<lower> --head agent/<upper>, no pushing to the base
// or trunk branch, and no worker-run gh stack mutations or gh pr merge.
func TestWorkspaceSectionStackedPrompt(t *testing.T) {
	ws := workspace.Workspace{
		Dir: "/w/infrastructure/wt/INFRA-101", Repo: "https://github.com/ShamrockSystems/infrastructure.git",
		Branch: "agent/infra-101", Base: "agent/infra-100", TrunkBranch: "main", StackedOnKey: "INFRA-100",
	}
	got := workspaceSection(ws)
	for _, want := range []string{
		"It starts from origin/agent/infra-100, fetched just now.",
		"gh pr create --base agent/infra-100 --head agent/infra-101",
		"Never push to `agent/infra-100` or `main`",
		"gh stack link", "gh stack merge", "gh stack submit", "gh stack push", "gh stack sync", "gh stack unstack",
		"gh pr merge", "gh pr review --approve", "arm auto-merge",
		"the runner links the stack and the operator merges",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("stacked prompt lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "open the pull request against `agent/infra-100` with `gh pr create`.") {
		t.Fatalf("stacked prompt still has the non-stacked PR instruction:\n%s", got)
	}
	// A reused stacked worktree still gets the stacked PR base instructions.
	ws.Reused = true
	reused := workspaceSection(ws)
	if !strings.Contains(reused, "An earlier run on this ticket worked here") ||
		!strings.Contains(reused, "gh pr create --base agent/infra-100 --head agent/infra-101") {
		t.Fatalf("reused stacked prompt:\n%s", reused)
	}
}

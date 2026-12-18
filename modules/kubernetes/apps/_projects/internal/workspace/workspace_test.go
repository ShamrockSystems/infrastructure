package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestWorktreeLifecycle(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	tmp := t.TempDir()
	ctx := context.Background()

	// An "origin" with main and an agent branch someone already pushed.
	seed := filepath.Join(tmp, "seed")
	origin := filepath.Join(tmp, "origin.git")
	os.MkdirAll(seed, 0o755)
	git(t, seed, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(seed, "README"), []byte("hello\n"), 0o644)
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "init")
	git(t, seed, "checkout", "-q", "-b", "agent/infra-3")
	os.WriteFile(filepath.Join(seed, "three"), []byte("3\n"), 0o644)
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "three")
	git(t, tmp, "clone", "-q", "--bare", seed, origin)
	// A pull request's head, as GitHub publishes it.
	git(t, seed, "checkout", "-q", "-b", "feature", "main")
	os.WriteFile(filepath.Join(seed, "pr7"), []byte("seven\n"), 0o644)
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "pr 7")
	git(t, seed, "push", "-q", origin, "HEAD:refs/pull/7/head")

	m := NewManager(filepath.Join(tmp, "root"))
	m.allowFileURLs = true
	spec := Spec{Project: "infrastructure", RepoURL: origin, BaseBranch: "main", TicketKey: "INFRA-2", RunID: "aaaaaaaabbbbbbbbcccccccc", Role: "worker"}

	ws, err := m.Prepare(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if ws.Reused || ws.Scratch || ws.Branch != "agent/infra-2" {
		t.Fatalf("fresh worktree: %+v", ws)
	}
	if got := git(t, ws.Dir, "rev-parse", "--abbrev-ref", "HEAD"); got != "agent/infra-2" {
		t.Fatalf("branch %q", got)
	}
	if _, err := os.Stat(filepath.Join(ws.Dir, "README")); err != nil {
		t.Fatal("worktree lacks the base branch's files")
	}

	// A second run on the ticket continues in the same worktree.
	again, err := m.Prepare(ctx, spec)
	if err != nil || !again.Reused || again.Dir != ws.Dir {
		t.Fatalf("second prepare: %+v %v", again, err)
	}

	// A branch already on origin is checked out, tracking it.
	s3 := spec
	s3.TicketKey = "INFRA-3"
	ws3, err := m.Prepare(ctx, s3)
	if err != nil || !ws3.Reused {
		t.Fatalf("remote branch: %+v %v", ws3, err)
	}
	if _, err := os.Stat(filepath.Join(ws3.Dir, "three")); err != nil {
		t.Fatal("remote agent branch not checked out")
	}

	// Orchestrators and repo-less projects get scratch.
	orch := spec
	orch.Role, orch.TicketKey = "orchestrator", ""
	scr, err := m.Prepare(ctx, orch)
	if err != nil || !scr.Scratch {
		t.Fatalf("scratch: %+v %v", scr, err)
	}
	if err := m.Release(ctx, scr); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(scr.Dir); !os.IsNotExist(err) {
		t.Fatal("scratch not removed")
	}

	// Reviewers get a detached checkout of the PR head, gone with the run.
	rev := spec
	rev.Role, rev.PRURL, rev.RunID = "reviewer", "https://github.com/o/r/pull/7", "ddddddddeeeeeeeeffffffff"
	rws, err := m.Prepare(ctx, rev)
	if err != nil || !rws.Review || rws.PR != "7" {
		t.Fatalf("review checkout: %+v %v", rws, err)
	}
	if _, err := os.Stat(filepath.Join(rws.Dir, "pr7")); err != nil {
		t.Fatal("review checkout is not the PR head")
	}
	if got := git(t, rws.Dir, "rev-parse", "--abbrev-ref", "HEAD"); got != "HEAD" {
		t.Fatalf("review checkout not detached: %q", got)
	}
	if err := m.Release(ctx, rws); err != nil {
		t.Fatal(err)
	}
	if out := git(t, filepath.Join(m.Root, "infrastructure", "repo.git"), "worktree", "list"); strings.Contains(out, rws.Dir) {
		t.Fatalf("review worktree still registered:\n%s", out)
	}
	rev.PRURL = ""
	if _, err := m.Prepare(ctx, rev); err == nil {
		t.Fatal("review without a PR accepted")
	}

	wts, _ := m.List()
	if len(wts) != 2 {
		t.Fatalf("List: %+v", wts)
	}

	// Removing a worktree with unpushed work salvages it and keeps the branch.
	os.WriteFile(filepath.Join(ws.Dir, "work"), []byte("unpushed\n"), 0o644)
	var wt2 Worktree
	for _, w := range wts {
		if w.TicketKey == "INFRA-2" {
			wt2 = w
		}
	}
	salvage, err := m.Remove(ctx, wt2, false)
	if err != nil || salvage == "" {
		t.Fatalf("remove with unpushed work: %q %v", salvage, err)
	}
	patch, _ := os.ReadFile(salvage)
	if !strings.Contains(string(patch), "unpushed") {
		t.Fatalf("salvage patch lacks the work:\n%s", patch)
	}
	if _, err := os.Stat(ws.Dir); !os.IsNotExist(err) {
		t.Fatal("worktree not removed")
	}
	repo := filepath.Join(m.Root, "infrastructure", "repo.git")
	git(t, repo, "rev-parse", "--verify", "refs/heads/agent/infra-2")

	// The salvaged branch comes back on the next run of the ticket.
	back, err := m.Prepare(ctx, spec)
	if err != nil || !back.Reused {
		t.Fatalf("prepare after salvage: %+v %v", back, err)
	}
	if _, err := os.Stat(filepath.Join(back.Dir, "work")); err != nil {
		t.Fatal("salvaged work not on the branch")
	}

	// A clean, fully pushed worktree leaves nothing behind.
	for _, w := range wts {
		if w.TicketKey == "INFRA-3" {
			if salvage, err := m.Remove(ctx, w, true); err != nil || salvage != "" {
				t.Fatalf("clean remove: %q %v", salvage, err)
			}
		}
	}
	if _, err := m.Git(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/agent/infra-3"); err == nil {
		t.Fatal("pushed local branch kept")
	}
}

func TestPRNumber(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/ShamrockSystems/infrastructure/pull/113":       "113",
		"https://github.com/ShamrockSystems/infrastructure/pull/113/files": "113",
		"https://github.com/o/r/pull/9#discussion_r1":                      "9",
		"https://github.com/o/r/issues/9":                                  "",
		"https://github.com/o/r/pull/x":                                    "",
	} {
		if got := PRNumber(in); got != want {
			t.Fatalf("PRNumber(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidation(t *testing.T) {
	if ValidRepoURL("https://github.com/ShamrockSystems/infrastructure.git") != nil {
		t.Fatal("rejected a GitHub URL")
	}
	for _, u := range []string{"git@github.com:x/y.git", "https://user:pw@github.com/x/y", "file:///tmp/x"} {
		if ValidRepoURL(u) == nil {
			t.Fatalf("accepted %q", u)
		}
	}
	for _, b := range []string{"main", "release/1.2"} {
		if !ValidBranch(b) {
			t.Fatalf("rejected %q", b)
		}
	}
	for _, b := range []string{"", "-x", "a..b", "x.lock", "a b"} {
		if ValidBranch(b) {
			t.Fatalf("accepted %q", b)
		}
	}
	m := NewManager(t.TempDir())
	if _, err := m.Prepare(context.Background(), Spec{Project: "../etc", RunID: "x"}); err == nil {
		t.Fatal("accepted a path-escaping slug")
	}
	if _, err := m.Prepare(context.Background(), Spec{Project: "p", TicketKey: "../../x", RunID: "x", RepoURL: "https://github.com/x/y"}); err == nil {
		t.Fatal("accepted a path-escaping ticket key")
	}
}

// TestStackedWorktreeLifecycle covers the per-ticket stacked base (INFRA-151):
// a new worktree branches from origin/agent/<lower> (never origin/main), a
// missing lower branch fails closed, existing worktrees are reused without
// resetting when the base or lower branch moves, and reviewer checkouts carry
// the stacked base.
func TestStackedWorktreeLifecycle(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	tmp := t.TempDir()
	ctx := context.Background()

	seed := filepath.Join(tmp, "seed")
	origin := filepath.Join(tmp, "origin.git")
	os.MkdirAll(seed, 0o755)
	git(t, seed, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(seed, "README"), []byte("main\n"), 0o644)
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "main")
	// The lower stacked ticket's PR branch.
	git(t, seed, "checkout", "-q", "-b", "agent/infra-100")
	os.WriteFile(filepath.Join(seed, "lower"), []byte("lower 1\n"), 0o644)
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "lower 1")
	// main moves independently (a main-only file must not appear in the
	// worktree branched from the lower ticket).
	git(t, seed, "checkout", "-q", "main")
	os.WriteFile(filepath.Join(seed, "main-only"), []byte("main only\n"), 0o644)
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "main only")
	// A PR head for the upper ticket, for the reviewer checkout.
	git(t, seed, "checkout", "-q", "-b", "tmp-pr", "agent/infra-100")
	os.WriteFile(filepath.Join(seed, "upper"), []byte("upper pr\n"), 0o644)
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "upper pr")
	git(t, seed, "checkout", "-q", "main")
	git(t, seed, "branch", "-D", "tmp-pr")
	git(t, tmp, "clone", "-q", "--bare", seed, origin)
	// Push the PR head ref to the bare origin.
	git(t, seed, "fetch", "-q", origin)
	// Recreate the PR commit only as refs/pull/101/head (not a branch).
	git(t, seed, "checkout", "-q", "-b", "tmp-pr", "agent/infra-100")
	os.WriteFile(filepath.Join(seed, "upper"), []byte("upper pr\n"), 0o644)
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "upper pr")
	git(t, seed, "push", "-q", origin, "HEAD:refs/pull/101/head")
	git(t, seed, "checkout", "-q", "main")
	git(t, seed, "branch", "-D", "tmp-pr")

	m := NewManager(filepath.Join(tmp, "root"))
	m.allowFileURLs = true
	spec := Spec{
		Project: "infrastructure", RepoURL: origin,
		BaseBranch: "agent/infra-100", TrunkBranch: "main", StackedOnKey: "INFRA-100",
		TicketKey: "INFRA-101", RunID: "aaaaaaaabbbbbbbbcccccccc", Role: "worker",
	}
	ws, err := m.Prepare(ctx, spec)
	if err != nil {
		t.Fatalf("stacked prepare: %v", err)
	}
	if ws.Reused || ws.Branch != "agent/infra-101" || ws.Base != "agent/infra-100" ||
		ws.TrunkBranch != "main" || ws.StackedOnKey != "INFRA-100" {
		t.Fatalf("fresh stacked workspace: %+v", ws)
	}
	if _, err := os.Stat(filepath.Join(ws.Dir, "lower")); err != nil {
		t.Fatal("stacked worktree lacks the lower branch's file")
	}
	if _, err := os.Stat(filepath.Join(ws.Dir, "main-only")); err == nil {
		t.Fatal("stacked worktree branched from origin/main instead of origin/agent/infra-100")
	}
	lowerHead := git(t, seed, "rev-parse", "agent/infra-100")
	if got := git(t, ws.Dir, "rev-parse", "HEAD"); got != lowerHead {
		t.Fatalf("stacked worktree HEAD = %s, want lower head %s", got, lowerHead)
	}

	// A fix-up reuses the existing worktree untouched even when the lower
	// branch advances: local commits are not reset or rebound.
	os.WriteFile(filepath.Join(ws.Dir, "upper-work"), []byte("upper\n"), 0o644)
	git(t, ws.Dir, "add", ".")
	git(t, ws.Dir, "commit", "-q", "-m", "upper work")
	upperHead := git(t, ws.Dir, "rev-parse", "HEAD")
	git(t, seed, "checkout", "-q", "agent/infra-100")
	os.WriteFile(filepath.Join(seed, "lower2"), []byte("lower 2\n"), 0o644)
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "lower 2")
	git(t, seed, "push", "-q", origin, "agent/infra-100")
	git(t, seed, "checkout", "-q", "main")

	again, err := m.Prepare(ctx, spec)
	if err != nil || !again.Reused || again.Dir != ws.Dir || again.Base != "agent/infra-100" {
		t.Fatalf("reuse stacked worktree: %+v %v", again, err)
	}
	if got := git(t, ws.Dir, "rev-parse", "HEAD"); got != upperHead {
		t.Fatalf("reuse reset worktree HEAD to %s, want %s", got, upperHead)
	}
	if _, err := os.Stat(filepath.Join(ws.Dir, "upper-work")); err != nil {
		t.Fatal("reuse lost local work")
	}
	if _, err := os.Stat(filepath.Join(ws.Dir, "lower2")); err == nil {
		t.Fatal("reuse auto-rebased onto the advanced lower branch")
	}

	// A retarget (dependent PR now on main) reuses the worktree, with Base
	// updated to the new direct base, still without resetting it.
	retarget := spec
	retarget.BaseBranch, retarget.StackedOnKey = "main", ""
	retargeted, err := m.Prepare(ctx, retarget)
	if err != nil || !retargeted.Reused || retargeted.Base != "main" || retargeted.StackedOnKey != "" {
		t.Fatalf("retarget reuse: %+v %v", retargeted, err)
	}
	if got := git(t, ws.Dir, "rev-parse", "HEAD"); got != upperHead {
		t.Fatalf("retarget reset worktree HEAD to %s, want %s", got, upperHead)
	}

	// A derived stacked base (BaseBranch omitted) is agent/<lower>.
	derived := spec
	derived.TicketKey, derived.RunID, derived.BaseBranch = "INFRA-103", "ddddddddeeeeeeeeffffffff", ""
	dws, err := m.Prepare(ctx, derived)
	if err != nil || dws.Base != "agent/infra-100" || dws.Branch != "agent/infra-103" {
		t.Fatalf("stacked base derivation: %+v %v", dws, err)
	}

	// Missing lower branch fails closed: never falls back to origin/main.
	missing := spec
	missing.TicketKey, missing.RunID = "INFRA-102", "eeeeeeeeffffffff00000000"
	missing.BaseBranch, missing.StackedOnKey = "agent/infra-999", "INFRA-999"
	if _, err := m.Prepare(ctx, missing); err == nil {
		t.Fatal("accepted a missing stacked base branch")
	} else if !strings.Contains(err.Error(), "agent/infra-999") || !strings.Contains(err.Error(), "no fallback") {
		t.Fatalf("missing stacked base error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.Root, "infrastructure", "wt", "INFRA-102")); !os.IsNotExist(err) {
		t.Fatal("missing stacked base left a worktree behind")
	}
	repo := filepath.Join(m.Root, "infrastructure", "repo.git")
	if _, err := m.Git(ctx, repo, "rev-parse", "--verify", "--quiet", "refs/heads/agent/infra-102"); err == nil {
		t.Fatal("missing stacked base created a branch from main")
	}

	// A mismatched stacked-on key is refused.
	bad := spec
	bad.TicketKey, bad.BaseBranch, bad.StackedOnKey = "INFRA-104", "agent/infra-100", "INFRA-101"
	if _, err := m.Prepare(ctx, bad); err == nil || !strings.Contains(err.Error(), "does not match stacked-on") {
		t.Fatalf("mismatched stacked-on error = %v", err)
	}

	// Reviewer checkouts stay detached on the PR head and carry the stacked
	// base.
	rev := spec
	rev.Role, rev.PRURL, rev.RunID = "reviewer", "https://github.com/ShamrockSystems/infrastructure/pull/101", "ffffffff0000000011111111"
	rws, err := m.Prepare(ctx, rev)
	if err != nil || !rws.Review || rws.PR != "101" || rws.Base != "agent/infra-100" ||
		rws.TrunkBranch != "main" || rws.StackedOnKey != "INFRA-100" {
		t.Fatalf("reviewer stacked checkout: %+v %v", rws, err)
	}
	if _, err := os.Stat(filepath.Join(rws.Dir, "upper")); err != nil {
		t.Fatal("reviewer checkout is not the PR head")
	}
	if got := git(t, rws.Dir, "rev-parse", "--abbrev-ref", "HEAD"); got != "HEAD" {
		t.Fatalf("reviewer checkout not detached: %q", got)
	}
	if err := m.Release(ctx, rws); err != nil {
		t.Fatal(err)
	}
}

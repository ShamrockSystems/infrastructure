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

	// Orchestrators get a detached checkout of origin/main, gone with the
	// run; Locate finds it for a cold resume.
	orch := spec
	orch.Role, orch.TicketKey = "orchestrator", ""
	ows, err := m.Prepare(ctx, orch)
	if err != nil || !ows.Main || ows.Scratch || ows.Branch != "" {
		t.Fatalf("orchestrator checkout: %+v %v", ows, err)
	}
	if got := git(t, ows.Dir, "rev-parse", "--abbrev-ref", "HEAD"); got != "HEAD" {
		t.Fatalf("orchestrator checkout not detached: %q", got)
	}
	if got, want := git(t, ows.Dir, "rev-parse", "HEAD"), git(t, ows.Dir, "rev-parse", "origin/main"); got != want {
		t.Fatalf("orchestrator checkout at %s, want origin/main %s", got, want)
	}
	if loc, ok := m.Locate(orch); !ok || loc.Dir != ows.Dir || !loc.Main {
		t.Fatalf("locate orchestrator checkout: %+v %v", loc, ok)
	}
	if again, err := m.Prepare(ctx, orch); err != nil || again.Dir != ows.Dir {
		t.Fatalf("prepare again: %+v %v", again, err)
	}
	if err := m.Release(ctx, ows); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ows.Dir); !os.IsNotExist(err) {
		t.Fatal("orchestrator checkout not removed")
	}

	// Repo-less projects get scratch.
	noRepo := orch
	noRepo.RepoURL = ""
	scr, err := m.Prepare(ctx, noRepo)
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

	// A clean, fully pushed worktree leaves nothing behind, even though the
	// agent harness left its untracked .pi/ state in it.
	for _, w := range wts {
		if w.TicketKey == "INFRA-3" {
			if err := os.MkdirAll(filepath.Join(w.Dir, ".pi"), 0o755); err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(w.Dir, ".pi", ".gitignore"), []byte("session.json\n"), 0o644)
			os.WriteFile(filepath.Join(w.Dir, ".pi", "session.json"), []byte("{}\n"), 0o644)
			if salvage, err := m.Remove(ctx, w, false); err != nil || salvage != "" {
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

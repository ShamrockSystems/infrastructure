package workspace

// PR probe helpers (INFRA-73): git merge-tree reports the files that conflict
// without touching a worktree, including for a fork's refs/pull/<n>/head, and
// its output parses even when the file names are quoted.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestConflictFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@t")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@t")
	tmp := t.TempDir()
	seed := filepath.Join(tmp, "seed")
	origin := filepath.Join(tmp, "origin.git")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(seed, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "init", "-q", "-b", "main")
	write("shared.txt", "base\n")
	write("both.txt", "base\n")
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "base")

	git(t, seed, "checkout", "-q", "-b", "agent/feature")
	write("shared.txt", "feature\n")
	write("both.txt", "feature\n")
	write("feature.txt", "f\n")
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "feature")

	// A fork's PR head: only shared.txt conflicts with main.
	git(t, seed, "checkout", "-q", "-b", "fork", "main")
	write("shared.txt", "fork\n")
	write("fork.txt", "fork\n")
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "fork")

	git(t, seed, "checkout", "-q", "-b", "clean", "main")
	write("clean.txt", "clean\n")
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "clean")

	git(t, seed, "checkout", "-q", "main")
	write("shared.txt", "main\n")
	write("both.txt", "main\n")
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "main moved")

	git(t, tmp, "clone", "-q", "--bare", seed, origin)
	git(t, seed, "push", "-q", origin, "fork:refs/pull/7/head")

	m := NewManager(filepath.Join(tmp, "root"))
	m.allowFileURLs = true
	ctx := context.Background()
	if err := m.Fetch(ctx, "infrastructure", origin); err != nil {
		t.Fatal(err)
	}

	files, clean, err := m.ConflictFiles(ctx, "infrastructure", "main", "agent/feature", 0)
	slices.Sort(files)
	if err != nil || clean || !slices.Equal(files, []string{"both.txt", "shared.txt"}) {
		t.Fatalf("feature conflicts: files=%v clean=%v err=%v", files, clean, err)
	}

	files, clean, err = m.ConflictFiles(ctx, "infrastructure", "main", "clean", 0)
	if err != nil || !clean || len(files) != 0 {
		t.Fatalf("clean branch: files=%v clean=%v err=%v", files, clean, err)
	}

	// Cross-repo PRs are read from refs/pull/<n>/head, not origin/<head>:
	// a fork's head branch name would otherwise resolve to a local branch.
	if err := m.Fetch(ctx, "infrastructure", origin); err != nil {
		t.Fatal(err)
	}
	files, clean, err = m.ConflictFiles(ctx, "infrastructure", "main", "agent/feature", 7)
	if err != nil || clean || !slices.Equal(files, []string{"shared.txt"}) {
		t.Fatalf("fork PR conflicts: files=%v clean=%v err=%v", files, clean, err)
	}

	if _, _, err := m.ConflictFiles(ctx, "infrastructure", "main", "missing", 0); err == nil ||
		!strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing head branch error = %v", err)
	}
	if err := m.Fetch(ctx, "../etc", origin); err == nil {
		t.Fatal("Fetch accepted a path-escaping project slug")
	}
}

func TestParseMergeTree(t *testing.T) {
	oid := strings.Repeat("a", 40)
	sha256OID := strings.Repeat("b", 64)

	files, ok := ParseMergeTree(oid + "\nboth.txt\nshared.txt\n\nAuto-merging shared.txt\nCONFLICT (content): Merge conflict in shared.txt\n")
	if !ok || !slices.Equal(files, []string{"both.txt", "shared.txt"}) {
		t.Fatalf("conflict output: files=%v ok=%v", files, ok)
	}

	// Quoted names are unquoted; duplicates are listed once; CRLF is fine.
	files, ok = ParseMergeTree("" + sha256OID + "\r\n\"a\\tb.txt\"\r\n\"dir/caf\\303\\251.txt\"\r\n\"a\\tb.txt\"\r\n\r\nmessages\r\n")
	if !ok || !slices.Equal(files, []string{"a\tb.txt", "dir/café.txt"}) {
		t.Fatalf("quoted output: files=%q ok=%v", files, ok)
	}

	for _, out := range []string{oid + "\n\n", oid + "\n"} {
		files, ok = ParseMergeTree(out)
		if !ok || len(files) != 0 {
			t.Fatalf("clean output %q: files=%v ok=%v", out, files, ok)
		}
	}

	for _, out := range []string{"", "fatal: not a valid object name\n", "NaN\n"} {
		if _, ok := ParseMergeTree(out); ok {
			t.Fatalf("failure output %q parsed as a tree", out)
		}
	}
}

// Package workspace gives each dispatched run a directory of its own, so
// parallel agents never share a checkout (until 2026-12-16 every run started
// in the operator's ~/work/infrastructure, whatever branch it was on).
//
// Layout, under Root (~/work/.projects on herdr):
//
//	<project>/repo.git        bare clone of the project's repository,
//	                          fetched before every worktree is made
//	<project>/wt/<TICKET>     a worker's worktree, on branch agent/<ticket>;
//	                          one per ticket, kept across runs, so a fix-up
//	                          after review continues where the last run left
//	<project>/wt/run-<id8>    the same for a run without a ticket
//	<project>/scratch/<id8>   orchestrators, and projects without a repo:
//	                          an empty directory, removed with the run
//	<project>/review/<id8>    a reviewer's detached checkout of the PR head
//	                          (refs/pull/<n>/head), removed with the run
//	<project>/salvage/        patches of work that was never pushed, saved
//	                          before a worktree is removed
//
// A dedicated clone rather than worktrees of the operator's checkout: the
// runner fetching, pruning and deleting branches there would race the
// operator's own work, and agents' branches would clutter it.
//
// Worktrees go when their ticket closes (or its PR merges, which closes it)
// or after StaleAfter untouched; see Sweep.
package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// StaleAfter: a worktree untouched this long, with no run on it, is
// removed (salvaging unpushed work) whatever its ticket's state.
const StaleAfter = 7 * 24 * time.Hour

// Manager prepares and removes workspaces.
type Manager struct {
	Root string
	// Git runs git in dir and returns its stdout; tests replace it.
	Git func(ctx context.Context, dir string, args ...string) (string, error)

	mu    sync.Mutex
	locks map[string]*sync.Mutex

	allowFileURLs bool // tests clone from a local directory
}

func NewManager(root string) *Manager {
	return &Manager{Root: root, Git: runGit}
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// lock serialises git operations on one project's clone.
func (m *Manager) lock(project string) func() {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = map[string]*sync.Mutex{}
	}
	l := m.locks[project]
	if l == nil {
		l = &sync.Mutex{}
		m.locks[project] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// Spec is what a run needs a workspace for.
type Spec struct {
	Project    string // slug
	RepoURL    string // "" for none
	BaseBranch string // default "main"
	TicketKey  string // "" for none
	RunID      string
	Role       string
	PRURL      string // the ticket's PR, for reviewers
}

// Workspace is where a run works.
type Workspace struct {
	Dir     string
	Repo    string // RepoURL, "" for scratch
	Branch  string // "" for scratch
	Base    string // the branch the worktree starts from
	Reused  bool   // an earlier run's worktree on the same ticket
	Scratch bool
	Review  bool   // a detached checkout of a PR head
	PR      string // its number
	// Main is a detached checkout of origin/<Base> for an orchestrator
	// pass, to read the repository, removed when the run ends.
	Main bool
}

var (
	branchRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	slugRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	keyRe    = regexp.MustCompile(`^[A-Z0-9]+-[0-9]+$`)
)

// ValidBranch reports whether b is a plain branch name.
func ValidBranch(b string) bool {
	return branchRe.MatchString(b) && !strings.Contains(b, "..") && !strings.HasSuffix(b, "/") && !strings.HasSuffix(b, ".lock")
}

// ValidRepoURL accepts https URLs (credentials come from git's helper on
// herdr, never from the URL).
func ValidRepoURL(u string) error {
	p, err := url.Parse(u)
	if err != nil {
		return err
	}
	if p.Scheme != "https" || p.Host == "" || p.User != nil {
		return errors.New("must be an https URL without credentials")
	}
	return nil
}

// BranchFor is a ticket's (or ticketless run's) agent branch.
func BranchFor(ticketKey, runID string) string {
	if ticketKey != "" {
		return "agent/" + strings.ToLower(ticketKey)
	}
	return "agent/run-" + short(runID)
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func (m *Manager) projectDir(project string) string { return filepath.Join(m.Root, project) }
func (m *Manager) repoDir(project string) string {
	return filepath.Join(m.projectDir(project), "repo.git")
}

// Prepare makes (or finds) the workspace for a run.
func (m *Manager) Prepare(ctx context.Context, s Spec) (Workspace, error) {
	if !slugRe.MatchString(s.Project) {
		return Workspace{}, fmt.Errorf("invalid project slug %q", s.Project)
	}
	if s.TicketKey != "" && !keyRe.MatchString(s.TicketKey) {
		return Workspace{}, fmt.Errorf("invalid ticket key %q", s.TicketKey)
	}
	if s.RepoURL == "" {
		dir := filepath.Join(m.projectDir(s.Project), "scratch", short(s.RunID))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return Workspace{}, err
		}
		return Workspace{Dir: dir, Scratch: true, Repo: s.RepoURL, Base: s.BaseBranch}, nil
	}
	if err := ValidRepoURL(s.RepoURL); err != nil && !m.allowFileURLs {
		return Workspace{}, fmt.Errorf("project repo_url: %w", err)
	}
	base := strings.TrimSpace(s.BaseBranch)
	if base == "" {
		base = "main"
	}
	if !ValidBranch(base) {
		return Workspace{}, fmt.Errorf("invalid base branch %q", base)
	}

	unlock := m.lock(s.Project)
	defer unlock()
	if err := m.ensureClone(ctx, s.Project, s.RepoURL); err != nil {
		return Workspace{}, err
	}
	repo := m.repoDir(s.Project)

	if s.Role == "orchestrator" {
		// A pass reads the repository to triage and write briefs. With
		// only a scratch directory it fetched tarballs and decoded files
		// through gh api, into GitHub's rate limits.
		dir := filepath.Join(m.projectDir(s.Project), "main", short(s.RunID))
		ws := Workspace{Dir: dir, Repo: s.RepoURL, Base: base, Main: true}
		if _, err := os.Stat(dir); err == nil {
			if _, err := m.Git(ctx, dir, "rev-parse", "--git-dir"); err == nil {
				return ws, nil
			}
		}
		if !m.refExists(ctx, repo, "refs/remotes/origin/"+base) {
			return Workspace{}, fmt.Errorf("base branch origin/%s not found in %s", base, s.RepoURL)
		}
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return Workspace{}, err
		}
		if _, err := m.Git(ctx, repo, "worktree", "add", "--detach", dir, "origin/"+base); err != nil {
			return Workspace{}, err
		}
		return ws, nil
	}

	if s.Role == "reviewer" {
		n := PRNumber(s.PRURL)
		if n == "" {
			return Workspace{}, fmt.Errorf("review run without a pull request (ticket pr_url %q)", s.PRURL)
		}
		ref := "refs/pr/" + n
		if _, err := m.Git(ctx, repo, "fetch", "origin", "+refs/pull/"+n+"/head:"+ref); err != nil {
			return Workspace{}, err
		}
		dir := filepath.Join(m.projectDir(s.Project), "review", short(s.RunID))
		// A cold-parked reviewer keeps its checkout for the wake; reusing it
		// keeps the same cwd and session instead of failing worktree add.
		if _, err := os.Stat(dir); err == nil {
			if _, err := m.Git(ctx, dir, "rev-parse", "--git-dir"); err == nil {
				return Workspace{Dir: dir, Repo: s.RepoURL, Base: base, Review: true, PR: n}, nil
			}
		}
		if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
			return Workspace{}, err
		}
		if _, err := m.Git(ctx, repo, "worktree", "add", "--detach", dir, ref); err != nil {
			return Workspace{}, err
		}
		return Workspace{Dir: dir, Repo: s.RepoURL, Base: base, Review: true, PR: n}, nil
	}

	name := s.TicketKey
	if name == "" {
		name = "run-" + short(s.RunID)
	}
	dir := filepath.Join(m.projectDir(s.Project), "wt", name)
	branch := BranchFor(s.TicketKey, s.RunID)
	ws := Workspace{Dir: dir, Repo: s.RepoURL, Branch: branch, Base: base}

	if _, err := os.Stat(dir); err == nil {
		if _, err := m.Git(ctx, dir, "rev-parse", "--git-dir"); err == nil {
			ws.Reused = true
			return ws, nil
		}
		// A directory git no longer knows: keep its contents aside.
		aside := filepath.Join(m.projectDir(s.Project), "salvage", fmt.Sprintf("%s-broken-%s", name, time.Now().UTC().Format("20060102T150405")))
		if err := os.MkdirAll(filepath.Dir(aside), 0o755); err != nil {
			return Workspace{}, err
		}
		if err := os.Rename(dir, aside); err != nil {
			return Workspace{}, err
		}
		_, _ = m.Git(ctx, repo, "worktree", "prune")
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return Workspace{}, err
	}
	switch {
	case m.refExists(ctx, repo, "refs/heads/"+branch):
		_, err := m.Git(ctx, repo, "worktree", "add", dir, branch)
		if err != nil {
			return Workspace{}, err
		}
		ws.Reused = true
	case m.refExists(ctx, repo, "refs/remotes/origin/"+branch):
		if _, err := m.Git(ctx, repo, "worktree", "add", "--track", "-b", branch, dir, "origin/"+branch); err != nil {
			return Workspace{}, err
		}
		ws.Reused = true
	default:
		if !m.refExists(ctx, repo, "refs/remotes/origin/"+base) {
			return Workspace{}, fmt.Errorf("base branch origin/%s not found in %s", base, s.RepoURL)
		}
		if _, err := m.Git(ctx, repo, "worktree", "add", "--no-track", "-b", branch, dir, "origin/"+base); err != nil {
			return Workspace{}, err
		}
	}
	return ws, nil
}

func (m *Manager) refExists(ctx context.Context, repo, ref string) bool {
	_, err := m.Git(ctx, repo, "rev-parse", "--verify", "--quiet", ref)
	return err == nil
}

// ensureClone makes the project's bare clone and fetches it.
func (m *Manager) ensureClone(ctx context.Context, project, repoURL string) error {
	repo := m.repoDir(project)
	if _, err := os.Stat(filepath.Join(repo, "HEAD")); err != nil {
		if err := os.MkdirAll(m.projectDir(project), 0o755); err != nil {
			return err
		}
		if _, err := m.Git(ctx, m.projectDir(project), "clone", "--bare", repoURL, repo); err != nil {
			return err
		}
		// A bare clone has no remote-tracking refs; worktrees branch from
		// origin/<base>, which must be fresh.
		if _, err := m.Git(ctx, repo, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"); err != nil {
			return err
		}
	} else if cur, _ := m.Git(ctx, repo, "config", "--get", "remote.origin.url"); strings.TrimSpace(cur) != repoURL {
		if _, err := m.Git(ctx, repo, "remote", "set-url", "origin", repoURL); err != nil {
			return err
		}
	}
	_, err := m.Git(ctx, repo, "fetch", "--prune", "origin")
	return err
}

// Release deletes what lives only as long as its run: a scratch directory
// or a review checkout. Worker worktrees stay for the sweep.
func (m *Manager) Release(ctx context.Context, ws Workspace) error {
	if (!ws.Scratch && !ws.Review && !ws.Main) || !strings.HasPrefix(ws.Dir, m.Root+string(os.PathSeparator)) {
		return nil
	}
	err := os.RemoveAll(ws.Dir)
	if ws.Review || ws.Main {
		m.Prune(ctx)
	}
	return err
}

// Locate finds the directory a run's workspace already has, without
// fetching or creating anything. Cold parking (INFRA-37-J) uses it after a
// runner/herdr restart to keep the kept worktree busy for the sweep and to
// relaunch pi in the same cwd.
func (m *Manager) Locate(s Spec) (Workspace, bool) {
	if !slugRe.MatchString(s.Project) {
		return Workspace{}, false
	}
	base := s.BaseBranch
	if base == "" {
		base = "main"
	}
	if s.RepoURL == "" {
		dir := filepath.Join(m.projectDir(s.Project), "scratch", short(s.RunID))
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			return Workspace{Dir: dir, Scratch: true, Repo: s.RepoURL, Base: s.BaseBranch}, true
		}
		return Workspace{}, false
	}
	if s.Role == "orchestrator" {
		dir := filepath.Join(m.projectDir(s.Project), "main", short(s.RunID))
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			return Workspace{Dir: dir, Repo: s.RepoURL, Base: base, Main: true}, true
		}
		return Workspace{}, false
	}
	if s.Role == "reviewer" {
		n := PRNumber(s.PRURL)
		if n == "" {
			return Workspace{}, false
		}
		dir := filepath.Join(m.projectDir(s.Project), "review", short(s.RunID))
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			return Workspace{Dir: dir, Repo: s.RepoURL, Base: base, Review: true, PR: n}, true
		}
		return Workspace{}, false
	}
	name := s.TicketKey
	if name == "" {
		name = "run-" + short(s.RunID)
	}
	dir := filepath.Join(m.projectDir(s.Project), "wt", name)
	if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
		return Workspace{Dir: dir, Repo: s.RepoURL, Branch: BranchFor(s.TicketKey, s.RunID), Base: base, Reused: true}, true
	}
	return Workspace{}, false
}

// Prune drops git's records of worktrees whose directories are gone.
func (m *Manager) Prune(ctx context.Context) {
	projects, _ := os.ReadDir(m.Root)
	for _, p := range projects {
		repo := m.repoDir(p.Name())
		if _, err := os.Stat(filepath.Join(repo, "HEAD")); err == nil {
			unlock := m.lock(p.Name())
			_, _ = m.Git(ctx, repo, "worktree", "prune")
			unlock()
		}
	}
}

// PRNumber extracts the number from a GitHub PR URL, or "".
func PRNumber(u string) string {
	i := strings.LastIndex(u, "/pull/")
	if i < 0 {
		return ""
	}
	n := strings.TrimRight(u[i+len("/pull/"):], "/")
	if j := strings.IndexAny(n, "/#?"); j >= 0 {
		n = n[:j]
	}
	if n == "" {
		return ""
	}
	for _, r := range n {
		if r < '0' || r > '9' {
			return ""
		}
	}
	return n
}

// Worktree is one existing worker worktree, for the sweep.
type Worktree struct {
	Project   string
	Name      string // ticket key, or run-<id8>
	Dir       string
	TicketKey string // "" for a run-<id8> worktree
	Touched   time.Time
}

// List returns the worker worktrees, and the scratch and review directories
// (run-scoped: removable once their run is gone), on disk.
func (m *Manager) List() (worktrees []Worktree, scratch []string) {
	projects, _ := os.ReadDir(m.Root)
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		wts, _ := os.ReadDir(filepath.Join(m.Root, p.Name(), "wt"))
		for _, w := range wts {
			if !w.IsDir() {
				continue
			}
			dir := filepath.Join(m.Root, p.Name(), "wt", w.Name())
			wt := Worktree{Project: p.Name(), Name: w.Name(), Dir: dir, Touched: touched(dir)}
			if keyRe.MatchString(w.Name()) {
				wt.TicketKey = w.Name()
			}
			worktrees = append(worktrees, wt)
		}
		for _, kind := range []string{"scratch", "review", "main"} {
			scr, _ := os.ReadDir(filepath.Join(m.Root, p.Name(), kind))
			for _, d := range scr {
				if d.IsDir() {
					scratch = append(scratch, filepath.Join(m.Root, p.Name(), kind, d.Name()))
				}
			}
		}
	}
	return worktrees, scratch
}

// touched is the latest change to a worktree as git sees it: its index
// (staging, checkouts, commits) or its directory.
func touched(dir string) time.Time {
	var t time.Time
	for _, p := range []string{dir, filepath.Join(dir, ".git")} {
		if fi, err := os.Stat(p); err == nil && fi.ModTime().After(t) {
			t = fi.ModTime()
		}
	}
	// A worktree's .git is a file pointing at its gitdir, whose index moves.
	if raw, err := os.ReadFile(filepath.Join(dir, ".git")); err == nil {
		if gd, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir: "); ok {
			for _, f := range []string{"index", "HEAD", "logs/HEAD"} {
				if fi, err := os.Stat(filepath.Join(gd, f)); err == nil && fi.ModTime().After(t) {
					t = fi.ModTime()
				}
			}
		}
	}
	return t
}

// notAgentState is a pathspec for the worktree minus the agent harness's
// own state: pi writes .pi/ (with a .gitignore) into every worktree it runs
// in, which made every removed worktree look like unpushed work.
var notAgentState = []string{"--", ".", ":(exclude).pi"}

// Remove deletes a worktree. Work that exists nowhere else (uncommitted
// changes, commits on no remote branch) is first committed to the local
// branch and written to salvage/ as a patch; the local branch is then kept,
// so `git -C repo.git log agent/<ticket>` still finds it. merged says the
// branch's PR merged: its commits are then in the base branch (squashed,
// perhaps, and the remote branch deleted), so only uncommitted changes are
// salvaged. It returns the salvage file, or "".
func (m *Manager) Remove(ctx context.Context, wt Worktree, merged bool) (string, error) {
	if !strings.HasPrefix(wt.Dir, m.Root+string(os.PathSeparator)) {
		return "", fmt.Errorf("refusing to remove %s: outside %s", wt.Dir, m.Root)
	}
	unlock := m.lock(wt.Project)
	defer unlock()
	repo := m.repoDir(wt.Project)

	salvage := ""
	branch, _ := m.Git(ctx, wt.Dir, "rev-parse", "--abbrev-ref", "HEAD")
	branch = strings.TrimSpace(branch)
	if status, err := m.Git(ctx, wt.Dir, append([]string{"status", "--porcelain"}, notAgentState...)...); err == nil {
		dirty := strings.TrimSpace(status) != ""
		if dirty {
			_, _ = m.Git(ctx, wt.Dir, append([]string{"add", "-A"}, notAgentState...)...)
			_, _ = m.Git(ctx, wt.Dir, "-c", "user.name=herdr-runner", "-c", "user.email=herdr-runner@localhost",
				"commit", "--no-verify", "-q", "-m", "salvage: uncommitted work when the worktree was removed")
		}
		var patchArgs []string
		if merged {
			if dirty {
				patchArgs = []string{"format-patch", "--stdout", "-1", "HEAD"}
			}
		} else if unpushed, _ := m.Git(ctx, wt.Dir, "rev-list", "--count", "HEAD", "--not", "--remotes=origin"); strings.TrimSpace(unpushed) != "" && strings.TrimSpace(unpushed) != "0" {
			patchArgs = []string{"format-patch", "--stdout", "HEAD", "--not", "--remotes=origin"}
		}
		if patchArgs != nil {
			patch, err := m.Git(ctx, wt.Dir, patchArgs...)
			if err == nil {
				dir := filepath.Join(m.projectDir(wt.Project), "salvage")
				if err := os.MkdirAll(dir, 0o755); err == nil {
					salvage = filepath.Join(dir, fmt.Sprintf("%s-%s.patch", wt.Name, time.Now().UTC().Format("20060102T150405")))
					if err := os.WriteFile(salvage, []byte(patch), 0o644); err != nil {
						salvage = ""
					}
				}
			}
		}
	}

	if _, err := m.Git(ctx, repo, "worktree", "remove", "--force", wt.Dir); err != nil {
		// Not a worktree git knows: remove the directory itself.
		if err := os.RemoveAll(wt.Dir); err != nil {
			return salvage, err
		}
		_, _ = m.Git(ctx, repo, "worktree", "prune")
	}
	if salvage == "" && strings.HasPrefix(branch, "agent/") {
		_, _ = m.Git(ctx, repo, "branch", "-D", branch)
	}
	return salvage, nil
}

// Fetch makes sure the project's bare clone exists and fetches it, for the
// PR probe (INFRA-73), which reads branches without making a worktree.
func (m *Manager) Fetch(ctx context.Context, project, repoURL string) error {
	if !slugRe.MatchString(project) {
		return fmt.Errorf("invalid project slug %q", project)
	}
	if err := ValidRepoURL(repoURL); err != nil && !m.allowFileURLs {
		return fmt.Errorf("project repo_url: %w", err)
	}
	unlock := m.lock(project)
	defer unlock()
	return m.ensureClone(ctx, project, repoURL)
}

// ConflictFiles reports which files conflict when head is merged into base,
// without a worktree: `git merge-tree --write-tree --name-only origin/<base>
// origin/<head>` in the project's bare clone (call Fetch first). Pass
// number > 0 for a PR from a fork: its head is not a branch of origin (a
// branch of the same name there would be another commit), so it is fetched
// from refs/pull/<number>/head instead. clean is true when the merge has no
// conflicts.
// merge-tree writes the merged tree's objects into the clone; they are
// unreachable and go with git's gc.
func (m *Manager) ConflictFiles(ctx context.Context, project, base, head string, number int) (files []string, clean bool, err error) {
	if !slugRe.MatchString(project) {
		return nil, false, fmt.Errorf("invalid project slug %q", project)
	}
	if !ValidBranch(base) || (number <= 0 && !ValidBranch(head)) {
		return nil, false, fmt.Errorf("invalid branch %q or %q", base, head)
	}
	unlock := m.lock(project)
	defer unlock()
	repo := m.repoDir(project)
	if _, err := os.Stat(filepath.Join(repo, "HEAD")); err != nil {
		return nil, false, fmt.Errorf("no clone of %s: %w", project, err)
	}
	headRef := "refs/remotes/origin/" + head
	if number > 0 {
		n := fmt.Sprint(number)
		headRef = "refs/pr/" + n
		if _, err := m.Git(ctx, repo, "fetch", "origin", "+refs/pull/"+n+"/head:"+headRef); err != nil {
			return nil, false, err
		}
	} else if !m.refExists(ctx, repo, headRef) {
		return nil, false, fmt.Errorf("origin/%s not found", head)
	}
	if !m.refExists(ctx, repo, "refs/remotes/origin/"+base) {
		return nil, false, fmt.Errorf("origin/%s not found", base)
	}
	out, gitErr := m.Git(ctx, repo, "-c", "core.quotePath=false", "merge-tree", "--write-tree", "--name-only", "refs/remotes/origin/"+base, headRef)
	// Exit status 1 means "conflicts" and still prints the tree and the
	// files; any real failure prints no tree.
	files, ok := ParseMergeTree(out)
	if !ok {
		if gitErr == nil {
			gitErr = errors.New("git merge-tree: unexpected output")
		}
		return nil, false, gitErr
	}
	return files, gitErr == nil && len(files) == 0, nil
}

var oidRe = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// ParseMergeTree reads the output of `git merge-tree --write-tree
// --name-only`: the merged tree's OID, then one conflicted file per line,
// then (after a blank line) informational messages. ok is false when the
// output doesn't start with a tree OID (git failed). Quoted names (git's
// C-style quoting of unusual characters) are unquoted; files are listed
// once each.
func ParseMergeTree(out string) (files []string, ok bool) {
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	if len(lines) == 0 || !oidRe.MatchString(strings.TrimSpace(lines[0])) {
		return nil, false
	}
	files = []string{}
	for _, l := range lines[1:] {
		if l == "" {
			break
		}
		if len(l) >= 2 && l[0] == '"' && l[len(l)-1] == '"' {
			if u, err := strconv.Unquote(l); err == nil {
				l = u
			}
		}
		if !slices.Contains(files, l) {
			files = append(files, l)
		}
	}
	return files, true
}

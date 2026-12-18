package runner

// Worktree sweep decisions (INFRA-111): merged-PR reconciliation moved to
// the server's MarkMerged path, so the sweep must never call
// /v1/runner/tickets/{key}/merged, while done tickets and closed unmerged
// PRs still lose their worktrees.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/workspace"
)

func TestSweepReason(t *testing.T) {
	now := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	fresh := now.Add(-time.Hour)
	stale := now.Add(-workspace.StaleAfter - time.Hour)
	wt := func(key string, touched time.Time) workspace.Worktree {
		return workspace.Worktree{Project: "p", Name: key, Dir: "/x/" + key, TicketKey: key, Touched: touched}
	}
	prStates := map[string]string{"pr/open": "OPEN", "pr/merged": "MERGED", "pr/closed": "CLOSED"}
	for _, tc := range []struct {
		name   string
		wt     workspace.Worktree
		st     sweepTicket
		known  bool
		remove bool
	}{
		{"done", wt("A-1", fresh), sweepTicket{Status: model.StatusDone}, true, true},
		{"wontfix", wt("A-1", fresh), sweepTicket{Status: model.StatusWontFix}, true, true},
		{"missing ticket", wt("A-1", fresh), sweepTicket{}, false, true},
		{"closed unmerged PR", wt("A-1", fresh), sweepTicket{Status: model.StatusInReview, PRURL: "pr/closed"}, true, true},
		{"merged PR in review", wt("A-1", fresh), sweepTicket{Status: model.StatusInReview, PRURL: "pr/merged"}, true, false},
		{"open PR", wt("A-1", fresh), sweepTicket{Status: model.StatusInReview, PRURL: "pr/open"}, true, false},
		{"merged PR stale", wt("A-1", stale), sweepTicket{Status: model.StatusInReview, PRURL: "pr/merged"}, true, true},
		{"active run", wt("A-1", stale), sweepTicket{Status: model.StatusDone, ActiveRuns: 1}, true, false},
		{"run worktree fresh", workspace.Worktree{Dir: "/x/run-1", Touched: fresh}, sweepTicket{}, false, false},
		{"run worktree old", workspace.Worktree{Dir: "/x/run-1", Touched: now.Add(-25 * time.Hour)}, sweepTicket{}, false, true},
	} {
		got := sweepReason(tc.wt, tc.st, tc.known, now, func(u string) string { return prStates[u] })
		if (got != "") != tc.remove {
			t.Errorf("%s: reason %q, want remove=%v", tc.name, got, tc.remove)
		}
	}
}

// TestSweepWorkspacesNeverMarksMerged runs the real sweep over a workspace
// root with fake API and gh: a merged PR on an in_review ticket makes no
// /merged call (nor any other write) and keeps its worktree; a done ticket's
// and a closed unmerged PR's worktrees are removed.
func TestSweepWorkspacesNeverMarksMerged(t *testing.T) {
	root := t.TempDir()
	// The fake worktrees are plain directories: stop git from finding a
	// repository above the root while Remove inspects them.
	t.Setenv("GIT_CEILING_DIRECTORIES", root)
	dirs := map[string]string{}
	for _, key := range []string{"INFRA-1", "INFRA-2", "INFRA-3"} {
		dirs[key] = filepath.Join(root, "infrastructure", "wt", key)
		if err := os.MkdirAll(dirs[key], 0o755); err != nil {
			t.Fatal(err)
		}
	}
	states := map[string]sweepTicket{
		"INFRA-1": {Status: model.StatusInReview, PRURL: "https://github.com/o/r/pull/1"},
		"INFRA-2": {Status: model.StatusDone, PRURL: "https://github.com/o/r/pull/2"},
		"INFRA-3": {Status: model.StatusInReview, PRURL: "https://github.com/o/r/pull/3"},
	}
	prs := map[string]string{
		"https://github.com/o/r/pull/1": "MERGED",
		"https://github.com/o/r/pull/2": "MERGED",
		"https://github.com/o/r/pull/3": "CLOSED",
	}

	var calls []string
	r := &Runner{
		ws:     workspace.NewManager(root),
		now:    time.Now,
		active: map[string]*activeRun{},
		apiPostFn: func(_ context.Context, path string, _ any, dst any) (int, error) {
			calls = append(calls, path)
			if path == "/v1/runner/tickets/state" {
				raw, _ := json.Marshal(states)
				return 200, json.Unmarshal(raw, dst)
			}
			return 200, nil
		},
		ghFn: func(_ context.Context, args ...string) ([]byte, error) {
			if len(args) < 3 || args[0] != "pr" || args[1] != "view" {
				t.Errorf("unexpected gh call: %v", args)
				return nil, os.ErrInvalid
			}
			return []byte(prs[args[2]] + "\n"), nil
		},
	}

	r.sweepWorkspaces(context.Background())

	for _, c := range calls {
		if strings.HasSuffix(c, "/merged") || c != "/v1/runner/tickets/state" {
			t.Errorf("sweep made API call %s; want only the ticket state read", c)
		}
	}
	if _, err := os.Stat(dirs["INFRA-1"]); err != nil {
		t.Errorf("merged-PR in_review worktree removed: %v", err)
	}
	for _, key := range []string{"INFRA-2", "INFRA-3"} {
		if _, err := os.Stat(dirs[key]); !os.IsNotExist(err) {
			t.Errorf("%s worktree not removed (err %v)", key, err)
		}
	}
}

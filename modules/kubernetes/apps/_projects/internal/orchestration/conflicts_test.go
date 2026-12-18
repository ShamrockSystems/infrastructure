package orchestration

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"shamrock.systems/projects/internal/model"
)

// conflictFixture is a ticket and PR that CheckConflictFix allows; each
// refusal case breaks one rule.
func conflictFixture() (model.Ticket, *model.PullRequest) {
	t := model.Ticket{
		Key: "INFRA-12", Title: "Add a thing", Status: model.StatusInReview,
		PRURL:       "https://github.com/ShamrockSystems/infrastructure/pull/155",
		SourceTrust: model.TrustInternal, Labels: []string{model.LabelMergeConflict},
	}
	pr := &model.PullRequest{
		PRURL: "https://github.com/shamrocksystems/infrastructure/pull/155", Number: 155,
		HeadRef: "agent/infra-12", HeadSHA: "1111111111111111111111111111111111111111",
		BaseRef: "main", BaseSHA: "2222222222222222222222222222222222222222",
		Author: "app/shamrock-agents", Mergeable: model.MergeableConflicting,
		ConflictFiles: []string{"AGENTS.md", "modules/kubernetes/apps/_projects/internal/db/migrations/011_x.sql"},
	}
	return t, pr
}

func TestCheckConflictFixAllows(t *testing.T) {
	tk, pr := conflictFixture()
	plan, err := CheckConflictFix(tk, "", pr) // "" base branch means main
	if err != nil {
		t.Fatal(err)
	}
	if plan.Attempt != 1 || plan.TierMin != 2 || plan.TierPref != 2 {
		t.Fatalf("first attempt: %+v", plan)
	}

	// A retry after main moved: tier 3.
	pr.Attempts, pr.LastAttemptHead, pr.LastAttemptBase, pr.LastAttemptRunID = 1, pr.HeadSHA, "3333333333333333333333333333333333333333", "run1"
	plan, err = CheckConflictFix(tk, "main", pr)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Attempt != 2 || plan.TierMin != 3 || plan.TierPref != 3 {
		t.Fatalf("retry: %+v", plan)
	}

	// Foreign with swarm-eligible, flake.lock, exactly 8 files: allowed.
	tk, pr = conflictFixture()
	tk.SourceTrust = model.TrustForeign
	tk.Labels = append(tk.Labels, LabelSwarmEligible)
	pr.ConflictFiles = []string{"flake.lock", "a", "b", "c", "d", "e", "f", "g"}
	if _, err := CheckConflictFix(tk, "main", pr); err != nil {
		t.Fatal(err)
	}
}

func TestCheckConflictFixRefusals(t *testing.T) {
	cases := []struct {
		name   string
		base   string
		mutate func(*model.Ticket, **model.PullRequest)
		manual bool
		want   string
	}{
		{"not in review", "main", func(t *model.Ticket, _ **model.PullRequest) { t.Status = model.StatusReady }, false, "not in_review"},
		{"no PR", "main", func(t *model.Ticket, _ **model.PullRequest) { t.PRURL = "" }, false, "has no pull request"},
		{"never probed", "main", func(_ *model.Ticket, pr **model.PullRequest) { *pr = nil }, false, "not been probed"},
		{"mergeable", "main", func(_ *model.Ticket, pr **model.PullRequest) { (*pr).Mergeable = model.MergeableMergeable }, false, "MERGEABLE, not CONFLICTING"},
		{"unknown", "main", func(_ *model.Ticket, pr **model.PullRequest) { (*pr).Mergeable = model.MergeableUnknown }, false, "UNKNOWN, not CONFLICTING"},
		{"foreign without swarm-eligible", "main", func(t *model.Ticket, _ **model.PullRequest) { t.SourceTrust = model.TrustForeign }, true, "swarm-eligible"},
		{"other branch", "main", func(_ *model.Ticket, pr **model.PullRequest) { (*pr).HeadRef = "fix-things" }, true, `not "agent/infra-12"`},
		{"another ticket's branch", "main", func(_ *model.Ticket, pr **model.PullRequest) { (*pr).HeadRef = "agent/infra-13" }, true, `not "agent/infra-12"`},
		{"cross repo", "main", func(_ *model.Ticket, pr **model.PullRequest) { (*pr).CrossRepo = true }, true, "another repository"},
		{"stacked PR", "main", func(_ *model.Ticket, pr **model.PullRequest) { (*pr).BaseRef = "agent/infra-11" }, true, "not the project's base branch \"main\" (stacked PRs are resolved manually; use GitHub's Rebase stack or gh stack rebase/push after dequeue)"},
		{"native stack bottom layer", "main", func(_ *model.Ticket, pr **model.PullRequest) {
			(*pr).Stack = &model.PRStack{Number: 223, Position: 1, Size: 3, BaseRef: "main"}
		}, true, "layer 1 of stack #223"},
		{"project base branch", "develop", func(*model.Ticket, **model.PullRequest) {}, true, `base branch "develop"`},
		{"human author", "main", func(_ *model.Ticket, pr **model.PullRequest) { (*pr).Author = "cappy" }, true, `opened by "cappy"`},
		{"manual label", "main", func(t *model.Ticket, _ **model.PullRequest) {
			t.Labels = append(t.Labels, model.LabelMergeConflictManual)
		}, true, "merge-conflict-manual"},
		{"manual reason", "main", func(_ *model.Ticket, pr **model.PullRequest) { (*pr).ManualReason = "fix run failed" }, true, "set aside for a human"},
		{"no file list", "main", func(_ *model.Ticket, pr **model.PullRequest) { (*pr).ConflictFiles = nil }, false, "didn't list"},
		{"secrets", "main", func(_ *model.Ticket, pr **model.PullRequest) {
			(*pr).ConflictFiles = append((*pr).ConflictFiles, "secrets/hosts/greennet.yaml")
		}, true, "off-limits files (sops secrets are merged by hand): secrets/hosts/greennet.yaml"},
		{"sops config", "main", func(_ *model.Ticket, pr **model.PullRequest) {
			(*pr).ConflictFiles = append((*pr).ConflictFiles, ".sops.yaml")
		}, true, "off-limits files"},
		{"nine files", "main", func(_ *model.Ticket, pr **model.PullRequest) {
			(*pr).ConflictFiles = []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}
		}, true, "9 files, more than 8"},
		{"attempts spent", "main", func(_ *model.Ticket, pr **model.PullRequest) {
			(*pr).Attempts, (*pr).LastAttemptHead, (*pr).LastAttemptBase = 2, "old", "old"
		}, true, "2 conflict-fix attempts, the limit"},
		{"same head and base", "main", func(_ *model.Ticket, pr **model.PullRequest) {
			(*pr).Attempts, (*pr).LastAttemptHead, (*pr).LastAttemptBase, (*pr).LastAttemptRunID = 1, (*pr).HeadSHA, (*pr).BaseSHA, "abcdef0123456789"
		}, false, "already attempted at this head and base (run abcdef01)"},
		{"active run", "main", func(t *model.Ticket, _ **model.PullRequest) { t.ActiveRunCount = 1 }, false, "1 active run(s)"},
		{"leased", "main", func(t *model.Ticket, _ **model.PullRequest) {
			t.Lease = &model.TicketLease{HolderLabel: "cappy (operator)"}
		}, false, "leased by cappy (operator)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tk, pr := conflictFixture()
			tc.mutate(&tk, &pr)
			_, err := CheckConflictFix(tk, tc.base, pr)
			var r *Refusal
			if !errors.As(err, &r) {
				t.Fatalf("not refused: %v", err)
			}
			if r.Manual != tc.manual || !strings.Contains(r.Reason, tc.want) {
				t.Fatalf("got manual=%v %q, want manual=%v containing %q", r.Manual, r.Reason, tc.manual, tc.want)
			}
		})
	}
}

func TestOffLimitsFile(t *testing.T) {
	for p, want := range map[string]bool{
		"secrets/common.yaml":            true,
		"secrets/hosts/herdr.yaml":       true,
		"./secrets/tofu.yaml":            true,
		".sops.yaml":                     true,
		"modules/x/.sops.yaml":           true,
		"modules/x/creds.sops.json":      true,
		"flake.lock":                     false,
		"AGENTS.md":                      false,
		"modules/secrets-docs/README.md": false,
		"docs/secrets.md":                false,
	} {
		if got := OffLimitsFile(p); got != want {
			t.Errorf("OffLimitsFile(%q) = %v, want %v", p, got, want)
		}
	}
}

var update = flag.Bool("update", false, "rewrite golden files")

// TestConflictPromptGolden pins the resolver's brief: a change to it shows
// up as a diff in review. Regenerate with go test ./internal/orchestration
// -run Golden -update.
func TestConflictPromptGolden(t *testing.T) {
	tk, pr := conflictFixture()
	pr.Attempts = 1
	got := ConflictPrompt(tk, *pr)
	golden := filepath.Join("testdata", "conflict_prompt.golden")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("ConflictPrompt differs from %s (run with -update to accept):\n%s", golden, got)
	}
	if strings.Contains(got, "{{") {
		t.Fatal("unfilled placeholder")
	}
	// The acceptance criteria's must-haves, independent of wording.
	for _, must := range []string{
		"git rebase origin/main",
		"keeping both sides' intent",
		"renumber the PR's own migration",
		"git checkout origin/main -- flake.lock",
		"nix flake lock",
		"Stop rather than guess",
		"go build ./... && go test ./... && go vet ./...",
		"git range-diff origin/main $OLD HEAD",
		"gh pr comment 155 --body-file",
		"git push --force-with-lease=agent/infra-12:$OLD origin HEAD:agent/infra-12",
		"finish_run pr_opened with pr_url https://github.com/ShamrockSystems/infrastructure/pull/155",
		"attempt 2 of 2",
	} {
		if !strings.Contains(got, must) {
			t.Errorf("conflict prompt lacks %q", must)
		}
	}
}

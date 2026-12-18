package orchestration

// Conflict-fix guardrails (INFRA-74, part B of INFRA-70): when a ticket's
// conflicting PR may be handed to an automatic resolver, and at what tier.
//
// The rules are code, not prompt text: dispatch_conflict_fix enforces them
// on the server whatever the orchestrator asks, and the brief (INFRA-70-C)
// uses the same function to sort PRs into conflicted and conflicts_manual.
// A Refusal says which: Manual means no automatic fix is allowed for the PR
// as it stands (a human resolves it, or the operator clears
// merge-conflict-manual); otherwise a later pass may try again (a run is in
// flight, or a probe is due).
//
// Decisions (operator, INFRA-70 thread, 2026-12-17: "let's follow your
// suggestions"):
//   - Only PRs the agents own: branch agent/<key> (the worker workspace's
//     branch, so the resolver gets the right worktree back), same
//     repository, against the project's base branch (no stacked PRs; since
//     INFRA-142 that includes a native stack's bottom layer, which targets
//     the base branch), opened by the shamrock-agents app. Foreign tickets need
//     swarm-eligible, as for any run.
//   - Stacked PRs are always manual initially (INFRA-145): rebasing one
//     layer ripples through the rest of the stack, and CheckConflictFix has
//     no stack-wide lease or cascade rollback. They go to conflicts_manual
//     for server-side Rebase stack or `gh stack rebase` + `gh stack push`;
//     a cascade-aware follow-up design is recorded in docs/workflows.md.
//   - sops files are always manual: they are encrypted, can't be merged as
//     text, and the age key isn't on herdr. More than 8 conflicting files is
//     past what a mid-tier model should untangle unsupervised. flake.lock is
//     allowed: the prompt takes main's and re-runs `nix flake lock`.
//   - At most 2 attempts per PR, never twice on the same (head, base) pair:
//     the first at tier_min 2 / tier_pref 2, a retry (main or the branch
//     moved since) at tier 3. Attempts reset when the PR stops conflicting
//     (INFRA-70-D).
//   - An empty file list fails closed: without it the sops and size rules
//     can't be checked, so the tool waits for a probe that lists them.

import (
	"fmt"
	"path"
	"strings"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/workspace"
)

const (
	// MaxConflictFixAttempts is the resolver runs one PR gets before it is
	// left to a human.
	MaxConflictFixAttempts = 2
	// MaxConflictFiles is the most conflicting files an automatic fix takes.
	MaxConflictFiles = 8
	// AgentPRAuthor is the PR author `gh pr list --json author` reports for
	// PRs the agents opened (the shamrock-agents GitHub App).
	AgentPRAuthor = "app/shamrock-agents"
)

// Refusal is why a conflict fix may not be queued.
type Refusal struct {
	Reason string
	// Manual: no automatic fix for this PR as it stands; a human must
	// resolve it. Otherwise a later pass may try again.
	Manual bool
}

func (r *Refusal) Error() string { return r.Reason }

func refuse(manual bool, format string, args ...any) *Refusal {
	return &Refusal{Reason: fmt.Sprintf(format, args...), Manual: manual}
}

// ConflictFixPlan is how to run an allowed conflict fix.
type ConflictFixPlan struct {
	// Attempt is this fix's number for the PR, from 1.
	Attempt  int
	TierMin  int
	TierPref int
	Why      string
}

// OffLimitsFile reports whether a conflict in p must be left to a human:
// anything under secrets/ (the repository's sops files) and sops config or
// sops-encrypted files anywhere (.sops.yaml, *.sops.*).
func OffLimitsFile(p string) bool {
	p = strings.TrimPrefix(path.Clean(strings.TrimSpace(p)), "./")
	base := path.Base(p)
	return p == "secrets" || strings.HasPrefix(p, "secrets/") ||
		base == ".sops.yaml" || strings.Contains(base, ".sops.")
}

// CheckConflictFix decides whether ticket t's PR, as the probe recorded it
// (pr, nil if never recorded), may get an automatic conflict fix, for a
// project whose base branch is baseBranch ("" means main). The ticket must
// carry ActiveRunCount and Lease (GetTicketByKey fills both).
func CheckConflictFix(t model.Ticket, baseBranch string, pr *model.PullRequest) (ConflictFixPlan, error) {
	if baseBranch == "" {
		baseBranch = "main"
	}
	// What the PR is now: only an in-review PR known to conflict.
	if t.Status != model.StatusInReview {
		return ConflictFixPlan{}, refuse(false, "%s is %s, not in_review: only a PR waiting for review gets a conflict fix (a ticket sent back for changes rebases in its fix-up run)", t.Key, t.Status)
	}
	if t.PRURL == "" {
		return ConflictFixPlan{}, refuse(false, "%s has no pull request", t.Key)
	}
	if pr == nil {
		return ConflictFixPlan{}, refuse(false, "%s's PR has not been probed yet; wait for the next probe", t.Key)
	}
	if pr.Mergeable != model.MergeableConflicting {
		return ConflictFixPlan{}, refuse(false, "%s's PR is %s, not CONFLICTING: nothing to fix", t.Key, pr.Mergeable)
	}

	// Whose PR it is: only the agents' own, on the ticket's branch.
	if t.SourceTrust == model.TrustForeign && !has(t.Labels, LabelSwarmEligible) {
		return ConflictFixPlan{}, refuse(true, "%s is a foreign ticket without the %s label", t.Key, LabelSwarmEligible)
	}
	if want := workspace.BranchFor(t.Key, ""); pr.HeadRef != want {
		return ConflictFixPlan{}, refuse(true, "%s's PR is on branch %q, not %q: a resolver only gets the ticket's own branch", t.Key, pr.HeadRef, want)
	}
	if pr.CrossRepo {
		return ConflictFixPlan{}, refuse(true, "%s's PR comes from another repository", t.Key)
	}
	if pr.BaseRef != baseBranch {
		return ConflictFixPlan{}, refuse(true, "%s's PR targets %q, not the project's base branch %q (stacked PRs are resolved manually; use GitHub's Rebase stack or gh stack rebase/push after dequeue)", t.Key, pr.BaseRef, baseBranch)
	}
	// The bottom layer of a native stack targets the base branch, but
	// rebasing it alone breaks the linear history of every layer above
	// (INFRA-141 pilot): stacked conflicts are resolved by hand with Rebase
	// stack or gh stack rebase (INFRA-142; automation is INFRA-145's).
	if pr.IsStacked() {
		return ConflictFixPlan{}, refuse(true, "%s's PR is layer %d of stack #%d: stacked PR conflicts are resolved by hand (Rebase stack or gh stack rebase)", t.Key, pr.Stack.Position, pr.Stack.Number)
	}
	if !strings.EqualFold(pr.Author, AgentPRAuthor) {
		return ConflictFixPlan{}, refuse(true, "%s's PR was opened by %q, not %s", t.Key, pr.Author, AgentPRAuthor)
	}
	if has(t.Labels, model.LabelMergeConflictManual) {
		return ConflictFixPlan{}, refuse(true, "%s is labelled %s: a human resolves it (remove the label to allow another attempt)", t.Key, model.LabelMergeConflictManual)
	}
	if pr.ManualReason != "" {
		return ConflictFixPlan{}, refuse(true, "%s's PR was set aside for a human: %s", t.Key, pr.ManualReason)
	}

	// What conflicts.
	if len(pr.ConflictFiles) == 0 {
		return ConflictFixPlan{}, refuse(false, "the probe didn't list %s's conflicting files; wait for the next probe", t.Key)
	}
	var off []string
	for _, f := range pr.ConflictFiles {
		if OffLimitsFile(f) {
			off = append(off, f)
		}
	}
	if len(off) > 0 {
		return ConflictFixPlan{}, refuse(true, "%s's PR conflicts in off-limits files (sops secrets are merged by hand): %s", t.Key, strings.Join(off, ", "))
	}
	if n := len(pr.ConflictFiles); n > MaxConflictFiles {
		return ConflictFixPlan{}, refuse(true, "%s's PR conflicts in %d files, more than %d", t.Key, n, MaxConflictFiles)
	}

	// The attempt budget.
	if pr.Attempts >= MaxConflictFixAttempts {
		return ConflictFixPlan{}, refuse(true, "%s's PR has had %d conflict-fix attempts, the limit", t.Key, pr.Attempts)
	}
	if pr.Attempts > 0 && pr.LastAttemptHead == pr.HeadSHA && pr.LastAttemptBase == pr.BaseSHA {
		return ConflictFixPlan{}, refuse(false, "%s's PR was already attempted at this head and base (run %s); wait until main or the branch moves", t.Key, shortSHA(pr.LastAttemptRunID))
	}

	// Nothing else working on the ticket.
	if t.ActiveRunCount > 0 {
		return ConflictFixPlan{}, refuse(false, "%s already has %d active run(s)", t.Key, t.ActiveRunCount)
	}
	if t.Lease != nil {
		return ConflictFixPlan{}, refuse(false, "%s is leased by %s", t.Key, t.Lease.HolderLabel)
	}

	plan := ConflictFixPlan{Attempt: pr.Attempts + 1, TierMin: 2, TierPref: 2,
		Why: fmt.Sprintf("conflict fix 1 of %d: tier 2", MaxConflictFixAttempts)}
	if pr.Attempts > 0 {
		plan.TierMin, plan.TierPref = 3, 3
		plan.Why = fmt.Sprintf("conflict fix %d of %d: a retry after the head or base moved, at tier 3", plan.Attempt, MaxConflictFixAttempts)
	}
	return plan, nil
}

func shortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

package model

// Pull request mergeability model types (INFRA-73): what the runner's PR probe
// reports, what the server stores per PR, and the server-managed merge-conflict
// label.

import (
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// LabelMergeConflict marks a ticket whose open PR conflicts with its base
// branch. The server owns it (INFRA-73): the PR probe adds and removes it,
// and agents' or the UI's label edits keep it as it was.
const LabelMergeConflict = "merge-conflict"

// LabelMergeConflictManual marks a ticket whose conflicting PR needs a
// human: automatic fixes are spent or it is ineligible. Unlike
// merge-conflict it is an ordinary label (INFRA-70-D sets it; the operator
// removes it to allow another attempt), and dispatch_conflict_fix refuses a
// ticket that carries it.
const LabelMergeConflictManual = "merge-conflict-manual"

// LabelQueueFailed marks a ticket whose PR was removed from the merge queue
// for a failure (INFRA-124). The webhook handler sets it and clears it on a
// new head, enqueue, or a merged close; the orchestrator brief lists
// in_review tickets carrying it.
const LabelQueueFailed = "queue-failed"

// ServerManagedLabels are the labels only the server sets.
var ServerManagedLabels = []string{LabelMergeConflict, LabelQueueFailed}

// IsServerManagedLabel reports whether only the server may add or remove l.
func IsServerManagedLabel(l string) bool {
	return slices.Contains(ServerManagedLabels, l)
}

// Mergeable is GitHub's PullRequest.mergeable.
type Mergeable string

const (
	MergeableMergeable   Mergeable = "MERGEABLE"
	MergeableConflicting Mergeable = "CONFLICTING"
	MergeableUnknown     Mergeable = "UNKNOWN"
)

// Valid reports whether m is one of GitHub's three values.
func (m Mergeable) Valid() bool {
	return m == MergeableMergeable || m == MergeableConflicting || m == MergeableUnknown
}

// PullRequest is the probe's last view of a ticket's open PR (the
// pull_requests table, migration 011).
type PullRequest struct {
	PRURL         string     `json:"pr_url"`
	TicketID      string     `json:"ticket_id"`
	TicketKey     string     `json:"ticket_key,omitempty"`
	Number        int        `json:"number"`
	HeadRef       string     `json:"head_ref"`
	HeadSHA       string     `json:"head_sha"`
	BaseRef       string     `json:"base_ref"`
	BaseSHA       string     `json:"base_sha"`
	CrossRepo     bool       `json:"cross_repo"`
	Author        string     `json:"author"`
	Draft         bool       `json:"draft"`
	Mergeable     Mergeable  `json:"mergeable"`
	GitHubLabels  []string   `json:"github_labels,omitempty"`
	ConflictFiles []string   `json:"conflict_files"`
	ConflictSince *time.Time `json:"conflict_since,omitempty"`
	CheckedAt     *time.Time `json:"checked_at,omitempty"`

	Attempts         int    `json:"attempts"`
	LastAttemptHead  string `json:"last_attempt_head,omitempty"`
	LastAttemptBase  string `json:"last_attempt_base,omitempty"`
	LastAttemptRunID string `json:"last_attempt_run_id,omitempty"`
	ManualReason     string `json:"manual_reason,omitempty"`

	// ArmedHeadSHA is the PR head the Projects runner last enabled
	// merge-queue auto-merge for (or saw armed), and ArmedAt when that was
	// recorded (INFRA-126). QueueState is "ejected" when the probe saw that
	// armed head with no autoMergeRequest (the backstop for a missed
	// dequeue webhook); it is kept per head so the head is never re-armed
	// and the backstop labels/messages once.
	ArmedHeadSHA string     `json:"armed_head_sha,omitempty"`
	ArmedAt      *time.Time `json:"armed_at,omitempty"`
	QueueState   string     `json:"queue_state,omitempty"`

	UpdatedAt time.Time `json:"updated_at"`
}

// PRSummary is the compact stored view of a ticket's open PR the orchestrator
// brief and get_board expose (INFRA-131): the fields needed to decide whether
// to mark a PR near-merge (ci:ready) or post a targeted /refresh comment,
// without any per-PR GitHub call. It comes from the pull_requests row the
// runner's probe wrote, never from a live GitHub query.
type PRSummary struct {
	URL          string     `json:"url,omitempty"`
	Number       int        `json:"number"`
	HeadRef      string     `json:"head_ref,omitempty"`
	HeadSHA      string     `json:"head_sha,omitempty"`
	BaseRef      string     `json:"base_ref,omitempty"`
	BaseSHA      string     `json:"base_sha,omitempty"`
	Draft        bool       `json:"draft"`
	Author       string     `json:"author,omitempty"`
	Mergeable    Mergeable  `json:"mergeable"`
	GitHubLabels []string   `json:"github_labels"`
	CheckedAt    *time.Time `json:"checked_at,omitempty"`
}

// HasGitHubLabel reports whether the PR currently carries l on GitHub
// (according to the stored probe).
func (s PRSummary) HasGitHubLabel(l string) bool {
	return slices.Contains(s.GitHubLabels, l)
}

// Summary returns the compact view of pr for the brief and get_board.
func (pr PullRequest) Summary() *PRSummary {
	labels := append([]string(nil), pr.GitHubLabels...)
	if labels == nil {
		labels = []string{}
	}
	s := &PRSummary{
		URL: pr.PRURL, Number: pr.Number, HeadRef: pr.HeadRef, HeadSHA: pr.HeadSHA,
		BaseRef: pr.BaseRef, BaseSHA: pr.BaseSHA, Draft: pr.Draft, Author: pr.Author,
		Mergeable: pr.Mergeable, GitHubLabels: labels, CheckedAt: pr.CheckedAt,
	}
	return s
}

// CanonicalPRURL normalizes a GitHub pull request URL to
// "https://<host>/<owner>/<repo>/pull/<n>" with host, owner and repo in lower
// case (GitHub treats them case-insensitively), dropping any trailing path
// ("/files"), query or fragment. It returns "" for anything else, so two
// spellings of one PR compare equal and a ticket's pr_url maps to what
// `gh pr list` reports.
func CanonicalPRURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 4 || parts[2] != "pull" || parts[0] == "" || parts[1] == "" {
		return ""
	}
	n, err := strconv.Atoi(parts[3])
	if err != nil || n <= 0 {
		return ""
	}
	return "https://" + strings.ToLower(u.Host) + "/" + strings.ToLower(parts[0]) + "/" +
		strings.ToLower(strings.TrimSuffix(parts[1], ".git")) + "/pull/" + strconv.Itoa(n)
}

// PRProbeTarget is a ticket whose PR the runner's probe checks.
type PRProbeTarget struct {
	Key         string       `json:"key"`
	PRURL       string       `json:"pr_url"`
	Status      TicketStatus `json:"status"`
	SourceTrust TrustTier    `json:"source_trust"`
	Labels      []string     `json:"labels"`
	// ArmedHeadSHA is the stored last armed head for this ticket's PR
	// (INFRA-126). The probe compares it with GitHub's autoMergeRequest:
	// same head and no request reports queue_state=ejected.
	ArmedHeadSHA string `json:"armed_head_sha,omitempty"`
}

// PRProbeProject is a project with a repository, and its probe targets
// (POST /v1/runner/prs/targets).
type PRProbeProject struct {
	Slug       string          `json:"slug"`
	RepoURL    string          `json:"repo_url"`
	BaseBranch string          `json:"base_branch"`
	Targets    []PRProbeTarget `json:"targets"`
}

// PRProbeRequest is the heartbeat's "probe now" flag (INFRA-77): Projects
// got a push to their base branch after the runner's github.push cursor,
// and Seq is the new cursor.
type PRProbeRequest struct {
	Seq      int64    `json:"seq"`
	Projects []string `json:"projects"`
}

// PRObservation is one open PR as the runner's probe saw it: the fields of
// `gh pr list --json` plus the conflicting files from `git merge-tree`.
type PRObservation struct {
	TicketKey        string    `json:"ticket_key"`
	URL              string    `json:"url"`
	Number           int       `json:"number"`
	HeadRef          string    `json:"head_ref"`
	HeadSHA          string    `json:"head_sha"`
	BaseRef          string    `json:"base_ref"`
	BaseSHA          string    `json:"base_sha"`
	CrossRepo        bool      `json:"cross_repo"`
	Author           string    `json:"author"`
	Draft            bool      `json:"draft"`
	Mergeable        Mergeable `json:"mergeable"`
	GitHubLabels     []string  `json:"labels"`
	MergeStateStatus string    `json:"merge_state_status,omitempty"`
	ConflictFiles    []string  `json:"conflict_files,omitempty"`
	// AutoMergeRequested is whether GitHub reports an autoMergeRequest for
	// the PR head (INFRA-126). The probe stores the last armed head from it
	// as a backstop when the runner's arm report was lost.
	AutoMergeRequested bool `json:"auto_merge_requested,omitempty"`
	// QueueState is "ejected" when this is the last armed head and GitHub
	// has no autoMergeRequest for it (INFRA-126, backstop for a missed
	// dequeue webhook). Empty otherwise.
	QueueState string `json:"queue_state,omitempty"`
}

// PRReport is one project's probe result (POST /v1/runner/prs). Closed lists
// target PRs that are no longer open (merged or closed); the runner only
// fills it when its PR list was complete.
type PRReport struct {
	Project string          `json:"project"`
	PRs     []PRObservation `json:"prs"`
	Closed  []string        `json:"closed,omitempty"`
}

// ArmTarget is one reviewed PR the runner may enable merge-queue
// auto-merge for (POST /v1/runner/prs/arm-targets, INFRA-126). HeadSHA is
// the head the latest approving review saw; the runner pins the mutation to
// it with expectedHeadOid after re-checking GitHub's live PR state.
type ArmTarget struct {
	Key     string `json:"key"`
	PRURL   string `json:"pr_url"`
	Number  int    `json:"number"`
	HeadSHA string `json:"head_sha"`
}

// ArmTargetProject is a project with a repository and the reviewed PRs the
// runner may arm.
type ArmTargetProject struct {
	Slug       string      `json:"slug"`
	RepoURL    string      `json:"repo_url"`
	BaseBranch string      `json:"base_branch"`
	Targets    []ArmTarget `json:"targets"`
}

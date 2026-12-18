package model

// Native GitHub stacked-PR groups (INFRA-142, part B of INFRA-140).
//
// A stack is a linear chain of PRs in one repository: the bottom layer
// targets the trunk (main) and each higher layer targets the head branch of
// the layer below. Projects only observes stacks: the runner's probe and
// pull_request webhooks record each ticket PR's layer, and StackGroups
// assembles a project's stored rows into groups for the brief, get_board,
// get_ticket and the UI API. Nothing here dispatches, arms or fixes.
//
// Derived flags, from stored state only (no GitHub call):
//   - needs_stack_rebase: a layer's direct base commit (base_sha, GitHub's
//     baseRefOid, which stays at the commit the PR was last built on) is not
//     the current head of the layer below it. The INFRA-141 pilot showed a
//     push to a lower branch does not update the layers above, and only a
//     Rebase stack (UI) or `gh stack rebase` does. A main move is not
//     observable this way (the bottom's base is the trunk, whose head is
//     not on the PR row); GitHub's own merge box reports that.
//   - stack_conflict: a layer is CONFLICTING. GitHub blocks that layer and
//     every layer above it, so all of them carry the flag.

import (
	"fmt"
	"sort"
	"strings"
)

// StackMember is one known layer of a stack group: a ticket's open PR.
type StackMember struct {
	TicketKey        string    `json:"ticket_key"`
	PRURL            string    `json:"pr_url"`
	Number           int       `json:"number"`
	Position         int       `json:"position"`
	HeadRef          string    `json:"head_ref,omitempty"`
	HeadSHA          string    `json:"head_sha,omitempty"`
	BaseRef          string    `json:"base_ref,omitempty"`
	BaseSHA          string    `json:"base_sha,omitempty"`
	Mergeable        Mergeable `json:"mergeable"`
	QueueState       string    `json:"queue_state,omitempty"`
	NeedsStackRebase bool      `json:"needs_stack_rebase,omitempty"`
	StackConflict    bool      `json:"stack_conflict,omitempty"`
}

// StackGroup is one native GitHub stack with the layers Projects knows (the
// open PRs of the project's tickets), bottom first. Size is GitHub's count,
// so it can exceed len(Members): merged layers and PRs without a ticket are
// not members. Why is a short human-readable line when a flag is set.
type StackGroup struct {
	Number           int           `json:"number"`
	BaseRef          string        `json:"base_ref,omitempty"`
	BaseSHA          string        `json:"base_sha,omitempty"`
	Size             int           `json:"size"`
	Members          []StackMember `json:"members"`
	NeedsStackRebase bool          `json:"needs_stack_rebase,omitempty"`
	StackConflict    bool          `json:"stack_conflict,omitempty"`
	Why              string        `json:"why,omitempty"`
}

// Member returns the group's member for prURL (any spelling).
func (g StackGroup) Member(prURL string) (StackMember, bool) {
	u := CanonicalPRURL(prURL)
	for _, m := range g.Members {
		if CanonicalPRURL(m.PRURL) == u && u != "" {
			return m, true
		}
	}
	return StackMember{}, false
}

// StackGroups groups the stacked rows of prs (one project's stored open
// PRs) by stack number, members by position, and derives the flags.
// Standalone PRs are ignored; the result is ordered by stack number and is
// never nil.
func StackGroups(prs []PullRequest) []StackGroup {
	by := map[int]*StackGroup{}
	for _, pr := range prs {
		if !pr.IsStacked() {
			continue
		}
		s := pr.Stack
		g := by[s.Number]
		if g == nil {
			g = &StackGroup{Number: s.Number, Members: []StackMember{}}
			by[s.Number] = g
		}
		if s.Size > g.Size {
			g.Size = s.Size
		}
		if g.BaseRef == "" {
			g.BaseRef = s.BaseRef
		}
		g.Members = append(g.Members, StackMember{
			TicketKey: pr.TicketKey, PRURL: pr.PRURL, Number: pr.Number, Position: s.Position,
			HeadRef: pr.HeadRef, HeadSHA: pr.HeadSHA, BaseRef: pr.BaseRef, BaseSHA: pr.BaseSHA,
			Mergeable: pr.Mergeable, QueueState: pr.QueueState,
		})
	}
	out := make([]StackGroup, 0, len(by))
	for _, g := range by {
		sort.SliceStable(g.Members, func(i, j int) bool {
			if g.Members[i].Position != g.Members[j].Position {
				return g.Members[i].Position < g.Members[j].Position
			}
			return g.Members[i].Number < g.Members[j].Number
		})
		deriveStackFlags(g)
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out
}

func deriveStackFlags(g *StackGroup) {
	var why []string
	conflictFrom := 0 // lowest conflicting position, 0 for none
	for i := range g.Members {
		m := &g.Members[i]
		// The stack's base commit: the base of its lowest open layer on the
		// trunk.
		if g.BaseSHA == "" && m.BaseRef != "" && m.BaseRef == g.BaseRef {
			g.BaseSHA = m.BaseSHA
		}
		if m.Mergeable == MergeableConflicting && conflictFrom == 0 {
			conflictFrom = m.Position
			why = append(why, fmt.Sprintf("#%d (layer %d) conflicts", m.Number, m.Position))
		}
		if conflictFrom > 0 && m.Position >= conflictFrom {
			m.StackConflict = true
			g.StackConflict = true
		}
		if i == 0 {
			continue
		}
		below := g.Members[i-1]
		// Only adjacent layers on the expected branch say anything: a gap
		// (merged or ticketless layer) or a retarget in flight is unknown.
		if below.Position != m.Position-1 || m.BaseRef == "" || m.BaseRef != below.HeadRef {
			continue
		}
		if m.BaseSHA != "" && below.HeadSHA != "" && m.BaseSHA != below.HeadSHA {
			m.NeedsStackRebase = true
			g.NeedsStackRebase = true
			why = append(why, fmt.Sprintf("#%d (layer %d) is not rebased on #%d's head", m.Number, m.Position, below.Number))
		}
	}
	g.Why = strings.Join(why, "; ")
}

// StackSummaryFor returns the PR summary's stack block for prURL with the
// group flags filled from groups, or the row's own membership without flags
// when the group isn't known.
func StackSummaryFor(groups []StackGroup, pr PullRequest) *PRStackSummary {
	if !pr.IsStacked() {
		return nil
	}
	s := &PRStackSummary{PRStack: *pr.Stack}
	for _, g := range groups {
		if g.Number != pr.Stack.Number {
			continue
		}
		if m, ok := g.Member(pr.PRURL); ok {
			s.NeedsStackRebase = m.NeedsStackRebase
			s.StackConflict = m.StackConflict
		}
		if s.BaseSHA == "" {
			s.BaseSHA = g.BaseSHA
		}
	}
	return s
}

// MaxStackChainLength caps the open stacked-PR chain depth (INFRA-140 /
// INFRA-143): at most this many open PRs in one linear stack.
const MaxStackChainLength = 3

// Stack link outcome methods and per-edge attempt cap (INFRA-151, sub-ticket
// 4 of INFRA-143). The runner links PRs on GitHub with `gh stack link` (or
// the REST stacks API when the extension is unavailable); the server
// records the outcome on the ticket_dependencies row and stops retrying a
// failed link after MaxStackLinkAttempts reports so the thread is not
// spammed forever.
const (
	StackLinkMethodGhStack = "gh-stack"
	StackLinkMethodREST    = "rest"
	MaxStackLinkAttempts   = 3
)

// StackLinkTarget is one stacked dependency edge whose PRs the runner may
// link into a native GitHub stack (POST /v1/runner/stacks/link-targets,
// INFRA-151). Key is the dependent ticket; BlockerKey is the lower ticket
// whose PR is the direct base. BasePRURL/BaseNumber identify the blocker
// PR and BaseRef/HeadRef are the expected head/base refs the runner
// re-checks live before mutating GitHub.
type StackLinkTarget struct {
	Key         string `json:"key"`
	BlockerKey  string `json:"blocker_key"`
	PRURL       string `json:"pr_url"`
	Number      int    `json:"number"`
	BasePRURL   string `json:"base_pr_url"`
	BaseNumber  int    `json:"base_number"`
	BaseRef     string `json:"base_ref,omitempty"`
	HeadRef     string `json:"head_ref,omitempty"`
	StackNumber int    `json:"stack_number,omitempty"`
	// StackLinkStatus is the edge's current status ("" or "pending") and
	// Attempts its failed-link attempt count so far.
	StackLinkStatus string `json:"stack_link_status,omitempty"`
	Attempts        int    `json:"attempts,omitempty"`
}

// StackLinkTargetProject is a project with a repository and the stacked
// dependency edges the runner may link into native GitHub stacks.
type StackLinkTargetProject struct {
	Slug       string            `json:"slug"`
	RepoURL    string            `json:"repo_url"`
	BaseBranch string            `json:"base_branch"`
	Targets    []StackLinkTarget `json:"targets"`
}

// StackLinkReport is the runner's report for one stacked edge's link attempt
// (POST /v1/runner/stacks/linked): Linked true with StackNumber and Method
// ("gh-stack" or "rest") records success; Linked false with Error counts a
// failed attempt and, after MaxStackLinkAttempts, marks the edge failed and
// posts a thread note.
type StackLinkReport struct {
	Project     string `json:"project"`
	TicketKey   string `json:"ticket_key"`
	BlockerKey  string `json:"blocker_key,omitempty"`
	PRURL       string `json:"pr_url"`
	BasePRURL   string `json:"base_pr_url,omitempty"`
	Linked      bool   `json:"linked"`
	StackNumber int    `json:"stack_number,omitempty"`
	Method      string `json:"method,omitempty"`
	Error       string `json:"error,omitempty"`
	// Status is accepted as an alternate success spelling ("linked") for
	// callers that report the recorded status rather than Linked.
	Status string `json:"status,omitempty"`
}

// StackLinkResult is what RecordStackLink reports back to the runner.
type StackLinkResult struct {
	Linked      bool   `json:"linked"`
	Changed     bool   `json:"changed"`
	Status      string `json:"status"`
	Attempts    int    `json:"attempts"`
	StackNumber int    `json:"stack_number,omitempty"`
	Method      string `json:"method,omitempty"`
}

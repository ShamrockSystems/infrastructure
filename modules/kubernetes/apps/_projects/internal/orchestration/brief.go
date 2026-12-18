// Package orchestration prepares an orchestrator pass: the brief (the board
// sorted by what needs doing, by rules rather than judgement, so the model
// only makes the calls that need one) and the prompts for orchestrator and
// review runs.
package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"shamrock.systems/projects/internal/ci"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/workspace"
)

// Labels with a meaning to the orchestrator. finish_run and the watchdog
// set the agent ones (internal/lifecycle); request_clarification sets
// needs-info.
const (
	LabelNeedsInfo        = "needs-info"
	LabelNeedsTriage      = "needs-triage"
	LabelAgentFailed      = "agent-failed"
	LabelAgentBlocked     = "agent-blocked"
	LabelChangesRequested = "changes-requested"
	LabelReviewApproved   = "review-approved"
	LabelSwarmEligible    = "swarm-eligible"
	// LabelNearMerge is nixbot's near-merge GitHub PR label (INFRA-130/131):
	// the orchestrator adds it to an approved ticket's open non-draft PR so
	// nixbot's automatic refresh picks the PR up after a green main build, and
	// removes it on changes-requested. It is a PR label, not a ticket label.
	LabelNearMerge = "ci:ready"
	// LabelQueueFailed marks a ticket whose PR was removed from the merge
	// queue for a failure (INFRA-124). The store constant is the one home;
	// the orchestrator brief and prompt use this name.
	LabelQueueFailed = model.LabelQueueFailed
	// LabelCIMain marks main-CI tickets; its reserved-label rules live in the
	// store and its fingerprint parser/coverage helper in model/store
	// (INFRA-71-C), shared with the brief and get_ticket (INFRA-136).
	LabelCIMain = model.LabelCIMain
)

// Conflict is the block a conflicted or conflicts_manual item carries: what
// the probe saw and why the brief put the PR where it did. A changes_requested
// item only carries the short form, which marshals as `"conflict": true`.
type Conflict struct {
	PRNumber        int      `json:"pr_number"`
	HeadSHA         string   `json:"head_sha"`
	BaseSHA         string   `json:"base_sha"`
	Files           []string `json:"files"`
	HoursConflicted int      `json:"hours_conflicted"`
	Attempts        int      `json:"attempts"`
	Why             string   `json:"why"`

	// flag marks the short changes_requested marker rather than a full block.
	flag bool
}

// IsFlag reports whether c is the short changes_requested conflict marker.
func (c *Conflict) IsFlag() bool { return c != nil && c.flag }

// MarshalJSON writes true for the changes_requested marker and the full block
// otherwise.
func (c Conflict) MarshalJSON() ([]byte, error) {
	if c.flag {
		return []byte("true"), nil
	}
	type block Conflict
	return json.Marshal(block(c))
}

func conflictFlag() *Conflict { return &Conflict{flag: true} }

// Blocker is one unfinished dependency of a brief item: enough for the
// orchestrator to see what a dependency_blocked ticket is waiting on without
// loading the ticket. Done/wontfix blockers are resolved and never listed.
// InFlight marks a blocker with an active run; it still blocks. The Stack*
// fields are set only on a stacked dependency edge (INFRA-152): an
// invalidated stacked edge still blocks and carries the stored base ref/PR
// so the orchestrator can re-stack or unstack it; ordinary hard edges omit
// them and stay compact.
type Blocker struct {
	Key               string             `json:"key"`
	Title             string             `json:"title"`
	Status            model.TicketStatus `json:"status"`
	InFlight          bool               `json:"in_flight"`
	Stacked           bool               `json:"stacked,omitempty"`
	StackSatisfied    bool               `json:"stack_satisfied,omitempty"`
	StackBaseRef      string             `json:"stack_base_ref,omitempty"`
	StackBasePRNumber int                `json:"stack_base_pr_number,omitempty"`
}

// StackedOn is the compact summary a satisfied stacked dependent carries when
// it flows out of dependency_blocked into its normal list (INFRA-152): the
// lower ticket and PR branch it builds on, the runner's link state, and
// whether the lower PR moved since this layer was built on it.
type StackedOn struct {
	Key              string `json:"key"`
	PRNumber         int    `json:"pr_number"`
	BaseRef          string `json:"base_ref"`
	LinkStatus       string `json:"link_status"`
	NeedsStackRebase bool   `json:"needs_stack_rebase,omitempty"`
}

type Item struct {
	Key           string             `json:"key"`
	Title         string             `json:"title"`
	Status        model.TicketStatus `json:"status"`
	Priority      string             `json:"priority"`
	Labels        []string           `json:"labels,omitempty"`
	AgeHours      int                `json:"age_hours"`
	PRURL         string             `json:"pr_url,omitempty"`
	PR            *model.PRSummary   `json:"pr,omitempty"`
	BodyChars     int                `json:"body_chars"`
	Foreign       bool               `json:"foreign,omitempty"`
	Conflict      *Conflict          `json:"conflict,omitempty"`
	ParentKey     string             `json:"parent_key,omitempty"`
	SubtaskTotal  int                `json:"subtask_total,omitempty"`
	SubtaskDone   int                `json:"subtask_done,omitempty"`
	BlockedBy     []Blocker          `json:"blocked_by,omitempty"`
	StackEligible bool               `json:"stack_eligible,omitempty"`
	StackedOn     *StackedOn         `json:"stacked_on,omitempty"`
	LastMessage   string             `json:"last_message,omitempty"`
	Why           string             `json:"why,omitempty"`

	// createdAt is the ticket's creation time, kept for ordering the conflict
	// lists without exposing another JSON field.
	createdAt time.Time
}

type RunItem struct {
	RunID     string     `json:"run_id"`
	Ticket    string     `json:"ticket,omitempty"`
	Role      string     `json:"role"`
	Backend   string     `json:"backend"`
	Status    string     `json:"status"`
	Minutes   int        `json:"minutes"`
	WaitingOn string     `json:"waiting_on,omitempty"`
	WaitUntil *time.Time `json:"wait_until,omitempty"`
	// ActivityLine and ChildrenActive are the INFRA-23 list projection
	// (roughly current.summary and the count of running children) so an
	// orchestrator can spot a stuck run from the brief or get_ticket
	// (INFRA-30). They are always present, empty and 0 for a run that has
	// not posted a snapshot yet; ActivityAt stays omitted until it has.
	ActivityLine   string     `json:"activity_line"`
	ChildrenActive int        `json:"children_active"`
	ActivityAt     *time.Time `json:"activity_at,omitempty"`
}

// RunItemFromRun projects a run to the brief's in_flight entry and
// get_ticket's active-run entry. The activity fields come from the stored
// snapshot's list projection only, never the full activity JSON (no prompts,
// thinking, tool results or file contents).
func RunItemFromRun(r model.AgentRun, now time.Time) RunItem {
	started := r.CreatedAt
	if r.StartedAt != nil {
		started = *r.StartedAt
	}
	return RunItem{
		RunID: r.ID, Ticket: r.TicketKey, Role: r.AssumedRole, Backend: r.Backend,
		Status: string(r.Status), Minutes: int(now.Sub(started).Minutes()),
		WaitingOn: r.WaitingOn, WaitUntil: r.WaitUntil,
		ActivityLine: r.ActivityLine, ChildrenActive: r.ChildrenActive, ActivityAt: r.ActivityAt,
	}
}

// RunItemsFromRuns projects runs in order, returning an empty (never nil)
// slice when there are none so JSON renders [] rather than null.
func RunItemsFromRuns(runs []model.AgentRun, now time.Time) []RunItem {
	out := make([]RunItem, 0, len(runs))
	for _, r := range runs {
		out = append(out, RunItemFromRun(r, now))
	}
	return out
}

// CIFailureItem is one confirmed actionable main-CI failure (or the stuck
// item) in the brief. Only confirmed items appear here: a running/provisional
// failure stays in the CI section's why so a scheduled pass cannot file an
// unconfirmed failure. CoveredBy is the open or recent-wontfix ci-main ticket
// that already covers the fingerprint (INFRA-135's helper).
type CIFailureItem struct {
	Fingerprint   string     `json:"fingerprint"`
	Kind          string     `json:"kind"`
	Name          string     `json:"name"`
	Conclusion    string     `json:"conclusion"`
	DetailsURL    string     `json:"details_url"`
	HeadSHA       string     `json:"head_sha"`
	FirstBadSHA   string     `json:"first_bad_sha"`
	FirstSeenAt   *time.Time `json:"first_seen_at"`
	Confirmed     bool       `json:"confirmed"`
	CulpritPR     int        `json:"culprit_pr"`
	CulpritTicket string     `json:"culprit_ticket"`
	CoveredBy     string     `json:"covered_by"`
}

// BriefCI is the main-branch CI section of the brief (INFRA-136). It is
// read-only derived state from ci_status/ci_failures plus ticket coverage;
// no check output ever enters it, and with no ci_status row it shows unknown
// with unknown_reason (no backfill). INFRA-137 adds event freshness: the
// age since the project last received a push/check_run/check_suite webhook
// (last_event_at/last_event_age_min), with stale/stale_warning once it is
// older than the configured threshold.
type BriefCI struct {
	Branch          string          `json:"branch"`
	HeadSHA         string          `json:"head_sha"`
	HeadAgeMin      int             `json:"head_age_min"`
	State           string          `json:"state"`
	Why             string          `json:"why"`
	RedSince        *time.Time      `json:"red_since"`
	LastGreenSHA    string          `json:"last_green_sha"`
	LastFinishedSHA string          `json:"last_finished_sha"`
	StuckSince      *time.Time      `json:"stuck_since"`
	UpdatedAt       *time.Time      `json:"updated_at"`
	UnknownReason   string          `json:"unknown_reason"`
	LastEventAt     *time.Time      `json:"last_event_at,omitempty"`
	LastEventAgeMin int             `json:"last_event_age_min"`
	Stale           bool            `json:"stale,omitempty"`
	StaleWarning    string          `json:"stale_warning,omitempty"`
	Items           []CIFailureItem `json:"items"`
}

type Brief struct {
	Project           string    `json:"project"`
	GeneratedAt       time.Time `json:"generated_at"`
	ReviewStaleAfter  string    `json:"review_stale_after"`
	CI                *BriefCI  `json:"ci,omitempty"`
	Answered          []Item    `json:"answered"`
	AwaitingOperator  []Item    `json:"awaiting_operator"`
	Triage            []Item    `json:"triage"`
	DependencyBlocked []Item    `json:"dependency_blocked"`
	Conflicted        []Item    `json:"conflicted"`
	ConflictsManual   []Item    `json:"conflicts_manual"`
	QueueFailed       []Item    `json:"queue_failed"`
	NearMerge         []Item    `json:"near_merge,omitempty"`
	StaleReviews      []Item    `json:"stale_reviews"`
	ChangesRequested  []Item    `json:"changes_requested"`
	Ready             []Item    `json:"ready"`
	Unreported        []Item    `json:"unreported"`
	InFlight          []RunItem `json:"in_flight"`
	Skipped           []Item    `json:"skipped,omitempty"`
	// Stacks lists the native GitHub stacked-PR groups among the project's
	// stored ticket PRs (INFRA-142), bottom layer first, with
	// needs_stack_rebase and stack_conflict where the stored state shows
	// them. It is information only: no list above routes on it, and
	// stacked PRs are never conflict-fixed or armed automatically.
	Stacks []model.StackGroup `json:"stacks,omitempty"`
}

func has(labels []string, l string) bool {
	for _, x := range labels {
		if x == l {
			return true
		}
	}
	return false
}

var priorityRank = map[string]int{"urgent": 0, "high": 1, "medium": 2, "low": 3}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// DefaultConflictSettleAfter is how long a freshly detected conflict waits
// for a burst of merges to settle before the brief offers it for an automatic
// fix (INFRA-70 plan: 30 minutes).
const DefaultConflictSettleAfter = 30 * time.Minute

// DefaultCIEventStaleAfter is how long brief.ci tolerates no recorded GitHub
// CI webhook event (push, check_run or check_suite) before marking the CI
// feed stale (INFRA-137). Overridable with PROJECTS_CI_EVENT_STALE_AFTER.
const DefaultCIEventStaleAfter = 24 * time.Hour

// BriefSource is the slice of the store the brief reads. It is an interface
// so the filters and ordering can be tested without a database.
type BriefSource interface {
	GetProjectBySlug(ctx context.Context, slug string) (model.Project, error)
	ListTickets(ctx context.Context, projectSlug, status, label, query string, includeClosed bool) ([]model.Ticket, error)
	ListMessages(ctx context.Context, ownerType model.ChannelOwnerType, ownerID string, limit int) ([]model.ChannelMessage, error)
	LastTransitionTo(ctx context.Context, ticketID string, to model.TicketStatus) (*time.Time, error)
	LastRunAt(ctx context.Context, ticketID, role string) (*time.Time, error)
	GetPullRequestForTicket(ctx context.Context, ticketID string) (model.PullRequest, error)
	LastConflictFixEndedAt(ctx context.Context, ticketID string) (*time.Time, error)
	ListUnresolvedTicketBlockers(ctx context.Context, ticketID string) ([]model.TicketDependency, error)
	ListRuns(ctx context.Context, projectSlug string, activeOnly bool, limit int) ([]model.AgentRun, error)
}

// briefStackSource is the optional project-wide PR read the stacks section
// and the per-item stack flags use (INFRA-142). Optional so existing
// BriefSource test doubles keep working: without it items carry their own
// stack layer but no group flags, and the brief has no stacks list.
type briefStackSource interface {
	ListPullRequestsForProject(ctx context.Context, projectSlug string) (map[string]model.PullRequest, error)
}

// briefCISource is the optional slice of the store the CI section reads. It
// is optional so existing BriefSource test doubles keep working: a source
// without it gets no ci section.
type briefCISource interface {
	LoadCISnapshot(ctx context.Context, projectID, branch string) (store.CISnapshot, bool, error)
}

// briefCoverageSource is the optional coverage lookup (store.FingerprintCoverage)
// used to fill items[].covered_by.
type briefCoverageSource interface {
	FingerprintCoverage(ctx context.Context, projectSlug string, now time.Time) (map[string]model.FingerprintCoverage, error)
}

// briefStackState is the open tickets, stacked dependency edges and stored PR
// rows assembled once per brief, so stack_eligible checks and stacked_on
// summaries cost no per-ticket queries (INFRA-152). Eligibility mirrors
// store.SetDependencyStacked from stored state only; the store still
// enforces every rule when the orchestrator calls stack_dependency.
type briefStackState struct {
	proj         model.Project
	baseBranch   string
	tickets      map[string]model.Ticket
	byID         map[string]model.Ticket
	prsByTicket  map[string]model.PullRequest
	prsByURL     map[string]model.PullRequest
	stackAdj     map[string][]string
	stackedOut   map[string][]string
	stackedIn    map[string][]string
	stackMembers map[int]map[string]bool
}

func newBriefStackState(proj model.Project, baseBranch string, tickets []model.Ticket, prsByTicket map[string]model.PullRequest) *briefStackState {
	s := &briefStackState{
		proj: proj, baseBranch: baseBranch,
		tickets:     make(map[string]model.Ticket, len(tickets)),
		byID:        make(map[string]model.Ticket, len(tickets)),
		prsByTicket: prsByTicket, prsByURL: map[string]model.PullRequest{},
		stackAdj: map[string][]string{}, stackedOut: map[string][]string{},
		stackedIn: map[string][]string{}, stackMembers: map[int]map[string]bool{},
	}
	for _, t := range tickets {
		s.tickets[t.Key] = t
		s.byID[t.ID] = t
	}
	for id, pr := range prsByTicket {
		if u := model.CanonicalPRURL(pr.PRURL); u != "" {
			s.prsByURL[u] = pr
		}
		if t, ok := s.byID[id]; ok && pr.IsStacked() {
			if s.stackMembers[pr.Stack.Number] == nil {
				s.stackMembers[pr.Stack.Number] = map[string]bool{}
			}
			s.stackMembers[pr.Stack.Number][t.Key] = true
		}
	}
	for _, t := range tickets {
		for _, d := range t.BlockedBy {
			if !d.Stacked || d.Status.SatisfiesDependency() {
				continue
			}
			s.stackedOut[t.Key] = append(s.stackedOut[t.Key], d.Key)
			s.stackedIn[d.Key] = append(s.stackedIn[d.Key], t.Key)
			s.stackAdj[t.Key] = append(s.stackAdj[t.Key], d.Key)
			s.stackAdj[d.Key] = append(s.stackAdj[d.Key], t.Key)
		}
	}
	return s
}

func (s *briefStackState) prForTicket(ctx context.Context, st BriefSource, ticketID string) (model.PullRequest, bool, error) {
	if s != nil {
		if pr, ok := s.prsByTicket[ticketID]; ok {
			return pr, true, nil
		}
	}
	if st == nil {
		return model.PullRequest{}, false, nil
	}
	pr, err := st.GetPullRequestForTicket(ctx, ticketID)
	if errors.Is(err, store.ErrNotFound) {
		return model.PullRequest{}, false, nil
	}
	if err != nil {
		return model.PullRequest{}, false, err
	}
	return pr, true, nil
}

func (s *briefStackState) prNumberForURL(u string) int {
	if s != nil {
		if pr, ok := s.prsByURL[model.CanonicalPRURL(u)]; ok && pr.Number > 0 {
			return pr.Number
		}
	}
	n, _ := strconv.Atoi(workspace.PRNumber(u))
	return n
}

// canStack reports whether dep -> blockerKey currently satisfies the opt-in
// stacking rules from stored state (single blocker checked by the caller).
func (s *briefStackState) canStack(ctx context.Context, st BriefSource, dep model.Ticket, blockerKey string) (bool, error) {
	blocker, ok := s.tickets[blockerKey]
	if !ok || strings.TrimSpace(s.proj.RepoURL) == "" {
		return false, nil
	}
	if blocker.Status != model.StatusInReview || has(blocker.Labels, LabelChangesRequested) {
		return false, nil
	}
	trusted := func(t model.Ticket) bool {
		return t.SourceTrust != model.TrustForeign || has(t.Labels, LabelSwarmEligible)
	}
	if !trusted(dep) || !trusted(blocker) {
		return false, nil
	}
	for _, b := range s.stackedOut[dep.Key] {
		if b != blockerKey {
			return false, nil
		}
	}
	for _, d := range s.stackedIn[blockerKey] {
		if d != dep.Key {
			return false, nil
		}
	}
	blockerPRURL := model.CanonicalPRURL(blocker.PRURL)
	if blockerPRURL == "" {
		return false, nil
	}
	pr, ok, err := s.prForTicket(ctx, st, blocker.ID)
	if err != nil || !ok {
		return false, err
	}
	if model.CanonicalPRURL(pr.PRURL) != blockerPRURL || pr.TicketID != blocker.ID {
		return false, nil
	}
	if pr.Draft || pr.CrossRepo || !strings.EqualFold(pr.Author, AgentPRAuthor) {
		return false, nil
	}
	if pr.HeadRef != workspace.BranchFor(blocker.Key, "") || pr.Mergeable == model.MergeableConflicting {
		return false, nil
	}
	parentBase := ""
	for _, d := range blocker.BlockedBy {
		if d.Stacked && !d.Status.SatisfiesDependency() && d.StackBaseRef != "" {
			parentBase = d.StackBaseRef
			break
		}
	}
	expectedBase := s.baseBranch
	if parentBase != "" {
		expectedBase = parentBase
	}
	isGHUpper := parentBase == "" && pr.IsStacked() && pr.Stack.Position > 1 && pr.BaseRef != ""
	if !isGHUpper && pr.BaseRef != expectedBase {
		return false, nil
	}
	if pr.IsStacked() && pr.Stack.BaseRef != "" && pr.Stack.BaseRef != s.baseBranch {
		return false, nil
	}
	if model.CanonicalPRURL(dep.PRURL) != "" {
		depPR, ok, err := s.prForTicket(ctx, st, dep.ID)
		if err != nil {
			return false, err
		}
		if ok && (depPR.BaseRef == "" || depPR.BaseRef == s.baseBranch) {
			return false, nil
		}
	}
	members := map[string]bool{dep.Key: true, blockerKey: true}
	queue := []string{dep.Key, blockerKey}
	for len(queue) > 0 {
		k := queue[0]
		queue = queue[1:]
		for _, other := range s.stackAdj[k] {
			if !members[other] {
				members[other] = true
				queue = append(queue, other)
			}
		}
	}
	stackNums := map[int]bool{}
	for k := range members {
		if t, ok := s.tickets[k]; ok {
			if pr, ok := s.prsByTicket[t.ID]; ok && pr.IsStacked() {
				stackNums[pr.Stack.Number] = true
			}
		}
	}
	for n := range stackNums {
		for k := range s.stackMembers[n] {
			members[k] = true
		}
	}
	if len(members) > model.MaxStackChainLength {
		return false, nil
	}
	return true, nil
}

// stackedOn returns the compact summary of t's satisfied stacked edge, if any.
// A satisfied stacked edge no longer blocks the dependent, so the item flows
// into its normal list instead of dependency_blocked.
func (s *briefStackState) stackedOn(t model.Ticket, itemPR *model.PRSummary, groups []model.StackGroup) *StackedOn {
	for _, d := range t.BlockedBy {
		if !d.Stacked || !d.StackSatisfied || d.Status.SatisfiesDependency() {
			continue
		}
		so := &StackedOn{
			Key: d.Key, PRNumber: s.prNumberForURL(d.StackBasePRURL),
			BaseRef: d.StackBaseRef, LinkStatus: d.StackLinkStatus,
		}
		if itemPR != nil && itemPR.Stack != nil && itemPR.Stack.NeedsStackRebase {
			so.NeedsStackRebase = true
		} else {
			for _, g := range groups {
				if !g.NeedsStackRebase {
					continue
				}
				if _, ok := g.Member(t.PRURL); ok {
					so.NeedsStackRebase = true
					break
				}
				if _, ok := g.Member(d.StackBasePRURL); ok {
					so.NeedsStackRebase = true
					break
				}
			}
		}
		return so
	}
	return nil
}

type conflictPlacement int

const (
	conflictNone conflictPlacement = iota
	conflictAuto
	conflictManualList
	conflictWait
)

// placeConflict decides whether ticket t's probed PR belongs in conflicted
// (an automatic fix now), conflicts_manual (a human must resolve it), or
// neither (not conflicting, or a later pass should look again). It reuses
// CheckConflictFix for the eligibility and attempt rules and adds the brief's
// own settle-time and probe-freshness gates. The returned block carries the
// probed shape and the why, including for refusals a later pass may retry.
func placeConflict(t model.Ticket, baseBranch string, pr *model.PullRequest, lastFixEnd *time.Time, now time.Time, settleAfter time.Duration) (Conflict, conflictPlacement) {
	if pr == nil || pr.Mergeable != model.MergeableConflicting {
		return Conflict{}, conflictNone
	}
	if settleAfter <= 0 {
		settleAfter = DefaultConflictSettleAfter
	}
	block := Conflict{
		PRNumber: pr.Number, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA,
		Files: append([]string{}, pr.ConflictFiles...), Attempts: pr.Attempts,
	}
	if pr.ConflictSince != nil {
		if h := int(now.Sub(*pr.ConflictSince).Hours()); h > 0 {
			block.HoursConflicted = h
		}
	}
	// A needs-info ticket is held back in answered/awaiting_operator; the
	// operator's answer comes before any conflict decision.
	if has(t.Labels, LabelNeedsInfo) {
		block.Why = "waiting for the operator's answer"
		return block, conflictNone
	}
	plan, err := CheckConflictFix(t, baseBranch, pr)
	if err != nil {
		var r *Refusal
		if errors.As(err, &r) && r.Manual {
			block.Why = r.Reason
			return block, conflictManualList
		}
		block.Why = err.Error()
		if lastFixEnd != nil && (pr.CheckedAt == nil || !pr.CheckedAt.After(*lastFixEnd)) {
			block.Why = "resolution pushed; waiting for the next probe"
		}
		return block, conflictWait
	}
	if pr.ConflictSince == nil || now.Sub(*pr.ConflictSince) < settleAfter {
		block.Why = "conflict is still settling; wait " + settleAfter.String()
		return block, conflictWait
	}
	if lastFixEnd != nil && (pr.CheckedAt == nil || !pr.CheckedAt.After(*lastFixEnd)) {
		block.Why = "resolution pushed; waiting for the next probe"
		return block, conflictWait
	}
	block.Why = plan.Why
	return block, conflictAuto
}

func sortConflictItems(items []Item) {
	sort.SliceStable(items, func(i, j int) bool {
		ai, aj := has(items[i].Labels, LabelReviewApproved), has(items[j].Labels, LabelReviewApproved)
		if ai != aj {
			return ai
		}
		pi, pj := priorityRank[items[i].Priority], priorityRank[items[j].Priority]
		if pi != pj {
			return pi < pj
		}
		return items[i].createdAt.Before(items[j].createdAt)
	})
}

// lastWorkSource is the store method the brief uses for the timestamp of a
// ticket's latest PR-changing work run (a pr_opened worker or conflict fix).
// It is optional on BriefSource so older test doubles keep working; when a
// source lacks it, BuildBrief falls back to scanning ListRuns.
type lastWorkSource interface {
	LastWorkEndedAt(ctx context.Context, ticketID string) (*time.Time, error)
}

// lastWorkEndedAt reads the ticket's latest work-run end from src, trying the
// store's dedicated query first and otherwise scanning the project's runs.
func lastWorkEndedAt(ctx context.Context, st BriefSource, projectSlug, ticketID, ticketKey string) (*time.Time, error) {
	if src, ok := st.(lastWorkSource); ok {
		return src.LastWorkEndedAt(ctx, ticketID)
	}
	var latest *time.Time
	maxOf := func(at *time.Time) {
		if at != nil && (latest == nil || at.After(*latest)) {
			v := *at
			latest = &v
		}
	}
	combined := false
	if src, ok := st.(interface {
		LastDeliveryEndedAt(context.Context, string) (*time.Time, error)
	}); ok {
		at, err := src.LastDeliveryEndedAt(ctx, ticketID)
		if err != nil {
			return nil, err
		}
		maxOf(at)
		combined = true
	}
	if src, ok := st.(interface {
		LastDeliveryAt(context.Context, string) (*time.Time, error)
	}); ok {
		at, err := src.LastDeliveryAt(ctx, ticketID)
		if err != nil {
			return nil, err
		}
		maxOf(at)
		combined = true
	}
	if src, ok := st.(interface {
		LastWorkAt(context.Context, string) (*time.Time, error)
	}); ok {
		at, err := src.LastWorkAt(ctx, ticketID)
		if err != nil {
			return nil, err
		}
		maxOf(at)
		combined = true
	}
	if src, ok := st.(interface {
		LastPROpenedEndedAt(context.Context, string) (*time.Time, error)
	}); ok {
		at, err := src.LastPROpenedEndedAt(ctx, ticketID)
		if err != nil {
			return nil, err
		}
		maxOf(at)
		combined = true
	}
	if src, ok := st.(interface {
		LastPROpenedAt(context.Context, string) (*time.Time, error)
	}); ok {
		at, err := src.LastPROpenedAt(ctx, ticketID)
		if err != nil {
			return nil, err
		}
		maxOf(at)
		combined = true
	}
	if combined {
		if fix, err := st.LastConflictFixEndedAt(ctx, ticketID); err != nil {
			return nil, err
		} else {
			maxOf(fix)
		}
		return latest, nil
	}
	// Fall back to the runs the source already exposes for in_flight.
	runs, err := st.ListRuns(ctx, projectSlug, false, 200)
	if err != nil {
		return nil, err
	}
	for _, r := range runs {
		if r.Status.IsActive() || !isWorkRun(r) {
			continue
		}
		matches := (r.TicketID != nil && *r.TicketID == ticketID) || (r.TicketID == nil && r.TicketKey == ticketKey)
		if !matches {
			continue
		}
		at := runEndedAt(r)
		maxOf(&at)
	}
	return latest, nil
}

// isWorkRun reports whether r is a PR-changing work run for delta re-review:
// a worker's pr_opened delivery or any conflict-fix run.
func isWorkRun(r model.AgentRun) bool {
	if r.Purpose == model.PurposeConflictFix {
		return true
	}
	return r.AssumedRole == "worker" && r.Purpose == model.PurposeDefault && r.Outcome == model.OutcomePROpened
}

func runEndedAt(r model.AgentRun) time.Time {
	if r.FinishedAt != nil && !r.FinishedAt.IsZero() {
		return *r.FinishedAt
	}
	if r.ReportedAt != nil && !r.ReportedAt.IsZero() {
		return *r.ReportedAt
	}
	if r.CreatedAt.IsZero() {
		return time.Time{}
	}
	return r.CreatedAt
}

// BuildBrief sorts a project's open tickets for an orchestrator pass.
func BuildBrief(ctx context.Context, st BriefSource, projectSlug string, reviewStaleAfter, conflictSettleAfter time.Duration, now time.Time) (Brief, error) {
	return BuildBriefWithCIStaleAfter(ctx, st, projectSlug, reviewStaleAfter, conflictSettleAfter, now, DefaultCIEventStaleAfter)
}

// BuildBriefWithCIStaleAfter is BuildBrief with an explicit CI event
// freshness threshold (0 uses DefaultCIEventStaleAfter), so the MCP server
// can honor PROJECTS_CI_EVENT_STALE_AFTER (INFRA-137) without changing the
// existing BuildBrief call sites.
func BuildBriefWithCIStaleAfter(ctx context.Context, st BriefSource, projectSlug string, reviewStaleAfter, conflictSettleAfter time.Duration, now time.Time, ciEventStaleAfter time.Duration) (Brief, error) {
	b := Brief{Project: projectSlug, GeneratedAt: now, ReviewStaleAfter: reviewStaleAfter.String()}
	if conflictSettleAfter <= 0 {
		conflictSettleAfter = DefaultConflictSettleAfter
	}
	if ciEventStaleAfter <= 0 {
		ciEventStaleAfter = DefaultCIEventStaleAfter
	}
	baseBranch := "main"
	var proj model.Project
	haveProj := false
	if got, err := st.GetProjectBySlug(ctx, projectSlug); err == nil {
		proj, haveProj = got, true
		if proj.BaseBranch != "" {
			baseBranch = proj.BaseBranch
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return b, err
	}
	tickets, err := st.ListTickets(ctx, projectSlug, "", "", "", false)
	if err != nil {
		return b, err
	}
	var stackGroups []model.StackGroup
	var prsByTicket map[string]model.PullRequest
	if src, ok := st.(briefStackSource); ok {
		prs, err := src.ListPullRequestsForProject(ctx, projectSlug)
		if err != nil {
			return b, err
		}
		prsByTicket = prs
		list := make([]model.PullRequest, 0, len(prs))
		for _, pr := range prs {
			list = append(list, pr)
		}
		stackGroups = model.StackGroups(list)
		if len(stackGroups) > 0 {
			b.Stacks = stackGroups
		}
	}
	sort.SliceStable(tickets, func(i, j int) bool {
		pi, pj := priorityRank[tickets[i].Priority], priorityRank[tickets[j].Priority]
		if pi != pj {
			return pi < pj
		}
		return tickets[i].CreatedAt.Before(tickets[j].CreatedAt)
	})
	stackState := newBriefStackState(proj, baseBranch, tickets, prsByTicket)

	for _, t := range tickets {
		it := Item{
			Key: t.Key, Title: t.Title, Status: t.Status, Priority: t.Priority, Labels: t.Labels,
			AgeHours: int(now.Sub(t.CreatedAt).Hours()), PRURL: t.PRURL, BodyChars: len(t.BodyMD),
			Foreign:   t.SourceTrust == model.TrustForeign,
			ParentKey: t.ParentKey, SubtaskTotal: t.SubtaskTotal, SubtaskDone: t.SubtaskDone,
			createdAt: t.CreatedAt,
		}
		if t.ActiveRunCount > 0 || t.Lease != nil {
			continue // in flight; listed below
		}

		// Needs-info precedence comes before dependency blocking and the
		// conflict/status lists: the operator's answer decides what happens
		// to the ticket, including whether its dependencies still apply.
		if has(t.Labels, LabelNeedsInfo) {
			msgs, _ := st.ListMessages(ctx, model.OwnerTicket, t.ID, 1)
			if len(msgs) > 0 {
				it.LastMessage = clip(msgs[len(msgs)-1].AuthorDisplay+": "+msgs[len(msgs)-1].Content, 400)
			}
			if len(msgs) > 0 && msgs[len(msgs)-1].TrustTier == model.TrustOperator {
				it.Why = "the operator replied last"
				b.Answered = append(b.Answered, it)
			} else {
				it.Why = "waiting for the operator's answer; leave it"
				b.AwaitingOperator = append(b.AwaitingOperator, it)
			}
			continue
		}

		// Read the stored PR row once for tickets whose PR state matters here
		// (in review, or sent back with changes-requested): the brief exposes
		// its summary (number, head/base SHA, mergeable, draft, GitHub labels)
		// from the pull_requests store, and the conflict check uses the same
		// row. No per-PR GitHub call is made.
		var pr *model.PullRequest
		if t.PRURL != "" && (t.Status == model.StatusInReview || (t.Status == model.StatusReady && has(t.Labels, LabelChangesRequested))) {
			got, err := st.GetPullRequestForTicket(ctx, t.ID)
			switch {
			case err == nil:
				pr = &got
				it.PR = got.Summary()
				it.PR.Stack = model.StackSummaryFor(stackGroups, got)
			case !errors.Is(err, store.ErrNotFound):
				return b, err
			}
		}

		// A satisfied stacked dependent is not blocked: it carries the compact
		// stacked_on summary into its normal list (ready, changes_requested,
		// stale_reviews, ...) so the orchestrator can dispatch or review it and
		// spot lower-PR drift (INFRA-152).
		it.StackedOn = stackState.stackedOn(t, it.PR, stackGroups)

		// Probe an in-review PR for conflicts here, but route it below: a
		// conflicting PR that needs a human (foreign, off-limits files,
		// manual label) belongs in conflicts_manual with that reason, while
		// foreign tickets need swarm-eligible and dependency-blocked tickets
		// must not be dispatched as conflict fixes.
		var conflictBlock *Conflict
		where := conflictNone
		if t.Status == model.StatusInReview && pr != nil && pr.Mergeable == model.MergeableConflicting {
			lastFixEnd, err := st.LastConflictFixEndedAt(ctx, t.ID)
			if err != nil {
				return b, err
			}
			block, w := placeConflict(t, baseBranch, pr, lastFixEnd, now, conflictSettleAfter)
			conflictBlock, where = &block, w
		}

		if it.Foreign && !has(t.Labels, LabelSwarmEligible) {
			// Preserve the existing conflict behavior: an in-review
			// conflicting foreign PR is listed in conflicts_manual with the
			// foreign reason, while other foreign tickets without
			// swarm-eligible are skipped before dependency handling.
			if !(t.Status == model.StatusInReview && where == conflictManualList) {
				it.Why = "foreign ticket without " + LabelSwarmEligible
				b.Skipped = append(b.Skipped, it)
				continue
			}
		}

		// Dependency-blocked tickets are routed before the conflict, stale
		// review, changes_requested, queue_failed, ready and triage lists.
		// Only unfinished, unsatisfied blockers count: done/wontfix resolve,
		// a stack-satisfied edge no longer blocks its dependent, and an
		// in-flight blocker stays unfinished and is shown with in_flight true.
		// When exactly one blocker remains and the stored state makes the edge
		// opt-in stackable, annotate stack_eligible so the orchestrator can
		// call stack_dependency at its discretion (INFRA-152).
		if t.DependencyBlocked {
			blockers, err := st.ListUnresolvedTicketBlockers(ctx, t.ID)
			if err != nil {
				return b, err
			}
			var unfinished []Blocker
			for _, d := range blockers {
				if d.Status.SatisfiesDependency() || (d.Stacked && d.StackSatisfied) {
					continue
				}
				bl := Blocker{
					Key: d.Key, Title: d.Title, Status: d.Status, InFlight: d.InFlight,
				}
				if d.Stacked {
					bl.Stacked = true
					bl.StackSatisfied = d.StackSatisfied
					bl.StackBaseRef = d.StackBaseRef
					bl.StackBasePRNumber = stackState.prNumberForURL(d.StackBasePRURL)
				}
				unfinished = append(unfinished, bl)
			}
			if len(unfinished) > 0 {
				it.BlockedBy = unfinished
				keys := make([]string, len(unfinished))
				for i, d := range unfinished {
					keys[i] = d.Key
				}
				it.Why = "blocked by " + strings.Join(keys, ", ")
				if len(unfinished) == 1 {
					eligible, err := stackState.canStack(ctx, st, t, unfinished[0].Key)
					if err != nil {
						return b, err
					}
					it.StackEligible = eligible
				}
				b.DependencyBlocked = append(b.DependencyBlocked, it)
				continue
			}
		}

		if conflictBlock != nil {
			switch where {
			case conflictAuto:
				it.Conflict = conflictBlock
				it.Why = conflictBlock.Why
				b.Conflicted = append(b.Conflicted, it)
				continue
			case conflictManualList:
				it.Conflict = conflictBlock
				it.Why = conflictBlock.Why
				b.ConflictsManual = append(b.ConflictsManual, it)
				continue
			case conflictWait:
				// Conflicting, but not yet: a reviewer shouldn't spend a
				// strong model on a PR that can't merge.
				continue
			}
		}

		switch t.Status {
		case model.StatusTriage:
			b.Triage = append(b.Triage, it)
		case model.StatusReady:
			if has(t.Labels, LabelChangesRequested) {
				it.Why = "a review asked for changes"
				if pr != nil && pr.Mergeable == model.MergeableConflicting {
					it.Conflict = conflictFlag()
				}
				b.ChangesRequested = append(b.ChangesRequested, it)
			} else {
				b.Ready = append(b.Ready, it)
			}
		case model.StatusInReview:
			// A queue-failed ticket is listed for the orchestrator's queue
			// step even when review-approved: the approval/auto-merge no
			// longer stands after an ejection. Its thread's latest message
			// carries the reason and failing queue checks.
			if has(t.Labels, LabelQueueFailed) {
				it.Why = "removed from the merge queue"
				msgs, _ := st.ListMessages(ctx, model.OwnerTicket, t.ID, 1)
				if len(msgs) > 0 {
					it.LastMessage = clip(msgs[len(msgs)-1].Content, 600)
				}
				b.QueueFailed = append(b.QueueFailed, it)
				continue
			}
			if t.PRURL == "" {
				continue
			}
			lastReview, reviewErr := st.LastRunAt(ctx, t.ID, "reviewer")
			lastWork, err := lastWorkEndedAt(ctx, st, projectSlug, t.ID, t.Key)
			if err != nil {
				return b, err
			}
			// Work newer than the last review (a pr_opened worker fix-up or a
			// conflict fix) needs a delta re-review at once, not after the
			// normal wait (INFRA-70-D).
			if lastWork != nil && lastReview != nil && lastWork.After(*lastReview) {
				it.Why = "rebased since its last review"
				b.StaleReviews = append(b.StaleReviews, it)
				continue
			}
			if has(t.Labels, LabelReviewApproved) {
				it.Why = "near-merge: approved; PR not probed yet"
				if pr != nil {
					switch {
					case pr.Draft:
						it.Why = "near-merge: approved; PR is a draft"
					case slices.Contains(pr.GitHubLabels, LabelNearMerge):
						it.Why = "near-merge: PR labelled " + LabelNearMerge
					default:
						it.Why = "near-merge: PR missing " + LabelNearMerge
					}
				}
				b.NearMerge = append(b.NearMerge, it)
				continue
			}
			since := t.UpdatedAt
			if at, err := st.LastTransitionTo(ctx, t.ID, model.StatusInReview); err == nil && at != nil {
				since = *at
			}
			if now.Sub(since) < reviewStaleAfter {
				continue
			}
			if reviewErr == nil && lastReview != nil && lastReview.After(since) {
				continue // reviewed since it last came into review
			}
			it.Why = "in review for " + now.Sub(since).Round(time.Hour).String() + " without a review"
			b.StaleReviews = append(b.StaleReviews, it)
		case model.StatusBlocked:
			for _, l := range []string{LabelAgentFailed, LabelAgentBlocked, LabelNeedsTriage} {
				if has(t.Labels, l) {
					msgs, _ := st.ListMessages(ctx, model.OwnerTicket, t.ID, 1)
					if len(msgs) > 0 {
						it.LastMessage = clip(msgs[len(msgs)-1].Content, 600)
					}
					// An agent-blocked or agent-failed ticket is waiting on
					// the operator; a reply from the operator is its answer,
					// just like a needs-info ticket.
					if l != LabelNeedsTriage && len(msgs) > 0 && msgs[len(msgs)-1].TrustTier == model.TrustOperator {
						it.Why = "the operator replied last"
						b.Answered = append(b.Answered, it)
						break
					}
					it.Why = "last run: " + l
					b.Unreported = append(b.Unreported, it)
					break
				}
			}
		}
	}

	sortConflictItems(b.Conflicted)
	sortConflictItems(b.ConflictsManual)

	runs, err := st.ListRuns(ctx, projectSlug, true, 50)
	if err != nil {
		return b, err
	}
	for _, r := range runs {
		b.InFlight = append(b.InFlight, RunItemFromRun(r, now))
	}
	if src, ok := st.(briefCISource); ok && haveProj {
		summary, err := buildBriefCI(ctx, st, src, proj, baseBranch, now, ciEventStaleAfter)
		if err != nil {
			return b, err
		}
		b.CI = &summary
	}
	return b, nil
}

// buildBriefCI reads the main-branch CI snapshot and coverage for the brief.
// With no ci_status row it reports unknown with the no-backfill reason rather
// than pretending green.
func buildBriefCI(ctx context.Context, st BriefSource, src briefCISource, proj model.Project, baseBranch string, now time.Time, staleAfter time.Duration) (BriefCI, error) {
	snap, ok, err := src.LoadCISnapshot(ctx, proj.ID, baseBranch)
	if err != nil {
		return BriefCI{}, err
	}
	if !ok {
		out := BriefCI{
			Branch: baseBranch, State: ci.StateUnknown, UnknownReason: ci.UnknownNoPush(baseBranch),
			Items: []CIFailureItem{},
		}
		applyBriefCIFreshness(&out, snap.LastEventAt, now, staleAfter)
		return out, nil
	}
	var cov map[string]model.FingerprintCoverage
	if cs, ok := st.(briefCoverageSource); ok {
		cov, err = cs.FingerprintCoverage(ctx, proj.Slug, now)
		if err != nil {
			return BriefCI{}, err
		}
	}
	status := snap.Status
	out := BriefCI{
		Branch:          status.Branch,
		HeadSHA:         status.HeadSHA,
		State:           status.State,
		Why:             status.Why,
		RedSince:        status.RedSince,
		LastGreenSHA:    status.LastGreenSHA,
		LastFinishedSHA: status.LastFinishedSHA,
		StuckSince:      status.StuckSince,
		UpdatedAt:       status.UpdatedAt,
		UnknownReason:   status.UnknownReason,
		Items:           []CIFailureItem{},
	}
	if out.Branch == "" {
		out.Branch = baseBranch
	}
	if status.HeadAt != nil && !status.HeadAt.IsZero() {
		if mins := int(now.Sub(*status.HeadAt).Minutes()); mins > 0 {
			out.HeadAgeMin = mins
		}
	}
	coveredBy := func(fp string) string {
		if cov == nil {
			return ""
		}
		if c, ok := cov[fp]; ok {
			return c.TicketKey
		}
		return ""
	}
	for _, f := range snap.Failures {
		// Provisional failures show only as why; confirmed ones are actionable.
		if f.ConfirmedAt == nil {
			continue
		}
		var seen *time.Time
		if !f.FirstSeenAt.IsZero() {
			t := f.FirstSeenAt
			seen = &t
		}
		item := CIFailureItem{
			Fingerprint:   f.Fingerprint,
			Kind:          f.Kind,
			Name:          f.Name,
			Conclusion:    f.Conclusion,
			DetailsURL:    f.DetailsURL,
			HeadSHA:       f.HeadSHA,
			FirstBadSHA:   f.FirstBadSHA,
			FirstSeenAt:   seen,
			Confirmed:     true,
			CulpritPR:     status.CulpritPR,
			CulpritTicket: status.CulpritTicket,
			CoveredBy:     coveredBy(f.Fingerprint),
		}
		out.Items = append(out.Items, item)
	}
	if status.State == ci.StateStuck {
		name := status.StuckPhase
		if name == "" {
			name = "stuck"
		}
		fp := ci.Fingerprint(status.Repo, out.Branch, "stuck", name)
		for _, candidate := range status.Fingerprints {
			if p, err := model.ParseCIFingerprint(candidate); err == nil && p.Kind == "stuck" {
				fp, name = candidate, p.Name
				break
			}
		}
		item := CIFailureItem{
			Fingerprint:   fp,
			Kind:          "stuck",
			Name:          name,
			HeadSHA:       status.HeadSHA,
			FirstBadSHA:   status.FirstBadSHA,
			FirstSeenAt:   status.StuckSince,
			Confirmed:     true,
			CulpritPR:     status.CulpritPR,
			CulpritTicket: status.CulpritTicket,
			CoveredBy:     coveredBy(fp),
		}
		out.Items = append(out.Items, item)
	}
	sort.SliceStable(out.Items, func(i, j int) bool {
		return out.Items[i].Fingerprint < out.Items[j].Fingerprint
	})
	applyBriefCIFreshness(&out, snap.LastEventAt, now, staleAfter)
	return out, nil
}

// applyBriefCIFreshness fills the last-CI-event age and stale warning on the
// brief's ci section. No last event (none in the event log) leaves the age
// at 0 with no warning: there is no baseline to call stale.
func applyBriefCIFreshness(out *BriefCI, lastEventAt *time.Time, now time.Time, staleAfter time.Duration) {
	if out == nil || lastEventAt == nil || lastEventAt.IsZero() {
		return
	}
	if staleAfter <= 0 {
		staleAfter = DefaultCIEventStaleAfter
	}
	age := now.Sub(*lastEventAt)
	if age < 0 {
		age = 0
	}
	at := *lastEventAt
	out.LastEventAt = &at
	out.LastEventAgeMin = int(age.Minutes())
	if age > staleAfter {
		out.Stale = true
		out.StaleWarning = "stale: no CI event seen for " + age.Round(time.Minute).String() +
			" (threshold " + staleAfter.String() + "); the GitHub webhook feed may be silent"
	}
}

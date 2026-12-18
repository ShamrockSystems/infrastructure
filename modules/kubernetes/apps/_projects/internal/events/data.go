package events

import (
	"fmt"
	"time"

	"shamrock.systems/projects/internal/model"
)

// Event types (first set, from the INFRA-37 plan).
const (
	TypeTicketCreated      = "ticket.created"
	TypeTicketTransitioned = "ticket.transitioned"
	TypeTicketUpdated      = "ticket.updated"

	TypeRunQueued    = "run.queued"
	TypeRunStarted   = "run.started"
	TypeRunWaiting   = "run.waiting"
	TypeRunWoken     = "run.woken"
	TypeRunFinished  = "run.finished"
	TypeRunAbandoned = "run.abandoned"

	TypeMessagePosted = "message.posted"
	// TypeClarificationAnswered: the operator answered a request_clarification
	// question set through the interactive flow (INFRA-61). The answer text
	// lives in the answer message and clarifications.answer_md, not here.
	TypeClarificationAnswered = "clarification.answered"

	TypeGithubPullRequestOpened            = "github.pull_request.opened"
	TypeGithubPullRequestClosed            = "github.pull_request.closed"
	TypeGithubPullRequestReopened          = "github.pull_request.reopened"
	TypeGithubPullRequestSynchronize       = "github.pull_request.synchronize"
	TypeGithubPullRequestReadyForReview    = "github.pull_request.ready_for_review"
	TypeGithubPullRequestEnqueued          = "github.pull_request.enqueued"
	TypeGithubPullRequestDequeued          = "github.pull_request.dequeued"
	TypeGithubPullRequestAutoMergeEnabled  = "github.pull_request.auto_merge_enabled"
	TypeGithubPullRequestAutoMergeDisabled = "github.pull_request.auto_merge_disabled"
	// TypeGithubPullRequestStacked: the PR joined a native GitHub stack
	// (the webhook's "stacked" action, INFRA-142).
	TypeGithubPullRequestStacked = "github.pull_request.stacked"
	// TypeGithubPullRequestEdited is recorded only for a base retarget (the
	// "edited" action with changes.base); title/body edits are ignored and
	// never carried (INFRA-142).
	TypeGithubPullRequestEdited          = "github.pull_request.edited"
	TypeGithubPullRequestReviewSubmitted = "github.pull_request_review.submitted"
	TypeGithubCheckRunCreated            = "github.check_run.created"
	TypeGithubCheckRunCompleted          = "github.check_run.completed"
	TypeGithubCheckSuiteRequested        = "github.check_suite.requested"
	TypeGithubCheckSuiteCompleted        = "github.check_suite.completed"
	TypeGithubIssueCommentCreated        = "github.issue_comment.created"
	TypeGithubPush                       = "github.push"
	// TypeGithubPullRequestMergeability is synthetic: the runner's PR probe
	// (INFRA-73) saw a PR start or stop conflicting with its base, or its
	// conflicting files change. GitHub sends no webhook for that.
	TypeGithubPullRequestMergeability = "github.pull_request.mergeability"

	TypeTimerFired  = "timer.fired"
	TypeWaitTimeout = "wait.timeout"
	// TypeWaitCancelled: the operator cancelled a subscription from the web
	// UI (INFRA-37-I). A run's own cancel_wait emits nothing: it already
	// knows.
	TypeWaitCancelled   = "wait.cancelled"
	TypeCapacityChanged = "capacity.changed"

	// TypeCIMainChanged: a project's base-branch CI state, derived from
	// push/check webhooks by internal/ci (INFRA-134), changed its canonical
	// state or its fingerprint set. Source projects, subject owner/repo.
	TypeCIMainChanged = "ci.main.changed"
)

// Event sources. Store-emitted ticket, run and message events come from
// Projects itself; the other sources arrive in later tickets.
const (
	SourceProjects = "projects"
	SourceGitHub   = "github"
	SourceTimer    = "timer"
	SourceDiscord  = "discord"
)

// TicketCreatedData is the normalized payload of ticket.created.
type TicketCreatedData struct {
	Title    string             `json:"title"`
	Status   model.TicketStatus `json:"status"`
	Priority string             `json:"priority,omitempty"`
	Labels   []string           `json:"labels,omitempty"`
}

// TicketTransitionedData is the payload of ticket.transitioned: the from/to
// statuses and the ticket's PR URL after the transition (empty when it has no
// PR). Server-side rules use pr_url to tell a reviewed ticket from one still
// needing a PR.
type TicketTransitionedData struct {
	From  model.TicketStatus `json:"from"`
	To    model.TicketStatus `json:"to"`
	PRURL string             `json:"pr_url,omitempty"`
}

// TicketUpdatedData is the payload of ticket.updated: the names of the fields
// that changed, labels added/removed, and the ticket's current PR URL.
type TicketUpdatedData struct {
	Fields        []string `json:"fields"`
	LabelsAdded   []string `json:"labels_added,omitempty"`
	LabelsRemoved []string `json:"labels_removed,omitempty"`
	PRURL         string   `json:"pr_url,omitempty"`
}

// RunQueuedData is the payload of run.queued.
type RunQueuedData struct {
	Role       string `json:"role,omitempty"`
	Backend    string `json:"backend,omitempty"`
	ScheduleID string `json:"schedule_id,omitempty"`
	// Purpose is the run's agent_runs.purpose ("" or conflict_fix).
	Purpose string `json:"purpose,omitempty"`
}

// RunStartedData is the payload of run.started.
type RunStartedData struct {
	Role    string `json:"role,omitempty"`
	Backend string `json:"backend,omitempty"`
}

// RunWaitingData is the payload of run.waiting.
type RunWaitingData struct {
	SubscriptionID string `json:"subscription_id,omitempty"`
}

// RunWokenData is the payload of run.woken.
type RunWokenData struct {
	SubscriptionID string `json:"subscription_id,omitempty"`
	EventSeq       int64  `json:"event_seq,omitempty"`
}

// RunFinishedData is the payload of run.finished.
type RunFinishedData struct {
	Outcome model.RunOutcome    `json:"outcome"`
	Verdict model.ReviewVerdict `json:"verdict,omitempty"`
}

// RunAbandonedData is the payload of run.abandoned.
type RunAbandonedData struct {
	Status model.RunStatus `json:"status,omitempty"`
	Reason string          `json:"reason,omitempty"`
}

// MessagePostedData is the payload of message.posted. The message text stays
// in channel_messages; owner is the owner type (project, epic or ticket) and
// owner_id its id.
type MessagePostedData struct {
	Owner     string          `json:"owner"`
	OwnerID   string          `json:"owner_id,omitempty"`
	Source    string          `json:"source"`
	Trust     model.TrustTier `json:"trust"`
	MessageID string          `json:"message_id"`
}

// ClarificationAnsweredData is the payload of clarification.answered.
// ClarificationID identifies the clarifications row; MessageID is the answer
// channel_messages row whose text the wake action quotes.
type ClarificationAnsweredData struct {
	ClarificationID string `json:"clarification_id"`
	MessageID       string `json:"message_id,omitempty"`
}

// PullRequestData is the payload of github.pull_request.*. MergeSHA is the
// merge commit SHA from pull_request.merge_commit_sha under its original
// merge_sha key; MergeCommitSHA carries the same value under GitHub's field
// name (INFRA-133) for best-effort culprit mapping on merged closes. MergedAt
// is pull_request.merged_at on merged PRs. Actor is the webhook sender login
// (falling back to the PR author). Reason is the merge-queue removal reason
// (bounded by normalize, INFRA-124). Reconciled marks a recovered event
// recorded from a reconciler-requested redelivery (INFRA-93/98): merged
// pull_request.closed is recovered by redelivering the original signed
// payload, so merge_sha and actor are preserved and data.reconciled=true.
// Legacy runner-reconciled:<prURL> synthetic events are historical only; no
// producer remains.
//
// BaseRef/BaseSHA are the PR's direct base (a lower layer's branch for a
// stacked PR); PreviousBaseRef/PreviousBaseSHA are set on an edited base
// retarget. Stack is the native GitHub stack membership from
// pull_request.stack (or the stacked action's top-level stack), nil for a
// standalone PR (INFRA-142). They are normalized fields only: no title,
// body or other payload text.
type PullRequestData struct {
	Number         int    `json:"number,omitempty"`
	Merged         bool   `json:"merged,omitempty"`
	HeadSHA        string `json:"head_sha,omitempty"`
	MergeSHA       string `json:"merge_sha,omitempty"`
	MergeCommitSHA string `json:"merge_commit_sha,omitempty"`
	MergedAt       string `json:"merged_at,omitempty"`
	Actor          string `json:"actor,omitempty"`
	Branch         string `json:"branch,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Reconciled     bool   `json:"reconciled,omitempty"`

	BaseRef         string         `json:"base_ref,omitempty"`
	BaseSHA         string         `json:"base_sha,omitempty"`
	PreviousBaseRef string         `json:"previous_base_ref,omitempty"`
	PreviousBaseSHA string         `json:"previous_base_sha,omitempty"`
	Stack           *model.PRStack `json:"stack,omitempty"`
}

// PullRequestMergeabilityData is the payload of
// github.pull_request.mergeability. Reconciled is always true: the event is
// derived from a probe of GitHub's state, not from a webhook delivery.
type PullRequestMergeabilityData struct {
	Number     int    `json:"number"`
	Mergeable  string `json:"mergeable"`
	Previous   string `json:"previous,omitempty"`
	HeadSHA    string `json:"head_sha,omitempty"`
	BaseSHA    string `json:"base_sha,omitempty"`
	FilesCount int    `json:"files_count"`
	Reconciled bool   `json:"reconciled"`
}

// PullRequestReviewData is the payload of github.pull_request_review.submitted.
// Reconciled is true when the event came from a reconciler-requested webhook
// redelivery (INFRA-93-B).
type PullRequestReviewData struct {
	State      string `json:"state"`
	Reconciled bool   `json:"reconciled,omitempty"`
}

// CheckData is the payload of github.check_run.created/completed and
// github.check_suite.requested/completed (INFRA-133). HeadBranch separates
// main from PR and merge-queue checks; AppID is GitHub's app.id (only Shamrock
// CI counts for main CI); Status is queued, in_progress or completed with the
// GitHub timestamps and details_url. QueueBranch is set when the check ran on
// a gh-readonly-queue/<base>/pr-<N>-<sha> merge-group branch (INFRA-124), so
// queue failures can be tied to the PR and its ticket. Build output
// (output.text/summary/title) is never decoded into this data. Reconciled is
// true when the event came from a reconciler-requested webhook redelivery.
type CheckData struct {
	Name        string `json:"name,omitempty"`
	Conclusion  string `json:"conclusion,omitempty"`
	HeadSHA     string `json:"head_sha,omitempty"`
	HeadBranch  string `json:"head_branch,omitempty"`
	AppID       int64  `json:"app_id,omitempty"`
	Status      string `json:"status,omitempty"`
	StartedAt   string `json:"started_at,omitempty"`
	CompletedAt string `json:"completed_at,omitempty"`
	DetailsURL  string `json:"details_url,omitempty"`
	QueueBranch string `json:"queue_branch,omitempty"`
	Reconciled  bool   `json:"reconciled,omitempty"`
}

// IssueCommentData is the payload of github.issue_comment.created. Reconciled
// is true when the event came from a reconciler-requested webhook redelivery.
type IssueCommentData struct {
	Author            string `json:"author,omitempty"`
	AuthorAssociation string `json:"author_association,omitempty"`
	Reconciled        bool   `json:"reconciled,omitempty"`
}

// PushData is the payload of github.push. Reconciled is true when the event
// came from a reconciler-requested webhook redelivery.
type PushData struct {
	Ref        string `json:"ref,omitempty"`
	After      string `json:"after,omitempty"`
	Reconciled bool   `json:"reconciled,omitempty"`
}

// CIMainChangedData is the payload of ci.main.changed (INFRA-134). From and
// To (= State) are canonical states: running, green, failing,
// effects_failing, stuck or unknown. Fingerprints is the full current set
// (confirmed failures plus the stuck phase,
// ci:<owner/repo>:<branch>:<kind>:<name>), Added/Removed the change.
// Why is a short server-written line; no check output (text, summary or
// title) is ever carried. Uncovered is how many of Fingerprints have no open
// or recent-wontfix ci-main ticket covering them (computed when the event is
// emitted; used by the compact agenda line, INFRA-136). FirstBadSHA is the
// head where the red episode began; CulpritPR/CulpritTicket are its merged PR
// and that PR's ticket when the merge_commit_sha is known (best effort, else
// empty). Trigger is what caused the change: push, check_run, check_suite or
// tick (the 60s reconciler). Reconciled is true when the triggering webhook
// was a reconciler-requested redelivery (INFRA-93).
type CIMainChangedData struct {
	Repo            string     `json:"repo"`
	Branch          string     `json:"branch"`
	From            string     `json:"from"`
	To              string     `json:"to"`
	State           string     `json:"state"`
	Why             string     `json:"why,omitempty"`
	UnknownReason   string     `json:"unknown_reason,omitempty"`
	HeadSHA         string     `json:"head_sha,omitempty"`
	StuckPhase      string     `json:"stuck_phase,omitempty"`
	RedSince        *time.Time `json:"red_since,omitempty"`
	StuckSince      *time.Time `json:"stuck_since,omitempty"`
	LastGreenSHA    string     `json:"last_green_sha,omitempty"`
	LastFinishedSHA string     `json:"last_finished_sha,omitempty"`
	FirstBadSHA     string     `json:"first_bad_sha,omitempty"`
	Uncovered       int        `json:"uncovered"`
	CulpritPR       int        `json:"culprit_pr,omitempty"`
	CulpritTicket   string     `json:"culprit_ticket,omitempty"`
	Fingerprints    []string   `json:"fingerprints"`
	Added           []string   `json:"added,omitempty"`
	Removed         []string   `json:"removed,omitempty"`
	Trigger         string     `json:"trigger,omitempty"`
	Reconciled      bool       `json:"reconciled"`
}

// TimerFiredData is the payload of timer.fired. Exactly one of TimerID (a
// row of timers, subject timer:<id>) and ScheduleID (a schedules firing,
// subject schedule:<id>) is set. ScheduledAt is the firing the event is for;
// the envelope's time is when it actually fired (up to one tick later).
type TimerFiredData struct {
	TimerID     string    `json:"timer_id,omitempty"`
	ScheduleID  string    `json:"schedule_id,omitempty"`
	Kind        string    `json:"kind,omitempty"` // once | cron | schedule
	ScheduledAt time.Time `json:"scheduled_at"`
}

// TimerSubject is the event subject of a timer's firings.
func TimerSubject(timerID string) string { return "timer:" + timerID }

// ScheduleSubject is the event subject of a schedule's timer.fired events.
func ScheduleSubject(scheduleID string) string { return "schedule:" + scheduleID }

// TimerDedupeKey dedupes one firing of a timer (one per scheduled time).
func TimerDedupeKey(timerID string, at time.Time) string {
	return fmt.Sprintf("timer:%s:%d", timerID, at.UTC().Unix())
}

// ScheduleDedupeKey dedupes one firing of a schedule.
func ScheduleDedupeKey(scheduleID string, at time.Time) string {
	return fmt.Sprintf("schedule:%s:%d", scheduleID, at.UTC().Unix())
}

// WaitTimeoutData is the payload of wait.timeout.
type WaitTimeoutData struct {
	SubscriptionID string `json:"subscription_id"`
}

// WaitCancelledData is the payload of wait.cancelled.
type WaitCancelledData struct {
	SubscriptionID string `json:"subscription_id"`
	CancelledBy    string `json:"cancelled_by,omitempty"`
}

// CapacityChangedData is the payload of capacity.changed: the model tiers
// with at least one model whose subscription has budget, after and before
// the usage report that changed them (ascending). Concurrency is not part
// of it: a full lane frees up without a usage report.
type CapacityChangedData struct {
	TiersAvailable []int `json:"tiers_available"`
	Previous       []int `json:"previous"`
}

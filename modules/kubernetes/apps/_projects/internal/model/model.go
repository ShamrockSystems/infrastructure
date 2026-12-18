package model

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

type TrustTier string

const (
	TrustOperator TrustTier = "operator"
	TrustInternal TrustTier = "internal"
	TrustForeign  TrustTier = "foreign"
)

type PrincipalKind string

const (
	PrincipalHuman    PrincipalKind = "human"
	PrincipalWorkload PrincipalKind = "workload"
)

type TicketStatus string

const (
	StatusTriage     TicketStatus = "triage"
	StatusBacklog    TicketStatus = "backlog"
	StatusReady      TicketStatus = "ready"
	StatusInProgress TicketStatus = "in_progress"
	StatusInReview   TicketStatus = "in_review"
	StatusBlocked    TicketStatus = "blocked"
	StatusDone       TicketStatus = "done"
	StatusWontFix    TicketStatus = "wontfix"
)

var AllStatuses = []TicketStatus{
	StatusTriage,
	StatusBacklog,
	StatusReady,
	StatusInProgress,
	StatusInReview,
	StatusBlocked,
	StatusDone,
	StatusWontFix,
}

func ValidStatus(s TicketStatus) bool {
	for _, v := range AllStatuses {
		if v == s {
			return true
		}
	}
	return false
}

// SatisfiesDependency reports whether the status satisfies a blocking
// dependency: only done and wontfix are terminal, every other status
// (including an in-flight blocker) still blocks. Reopening a blocker changes
// this answer automatically because blocking is computed from current state.
func (s TicketStatus) SatisfiesDependency() bool {
	return s == StatusDone || s == StatusWontFix
}

// RequiresDependenciesResolved reports whether moving a ticket into s is a
// forward transition that the store refuses while unfinished blockers exist.
// Parking in triage, backlog, blocked or wontfix is always allowed.
func (s TicketStatus) RequiresDependenciesResolved() bool {
	switch s {
	case StatusReady, StatusInProgress, StatusInReview, StatusDone:
		return true
	}
	return false
}

type ChannelOwnerType string

const (
	OwnerProject ChannelOwnerType = "project"
	OwnerEpic    ChannelOwnerType = "epic"
	OwnerTicket  ChannelOwnerType = "ticket"
)

type RunStatus string

const (
	RunQueued  RunStatus = "queued"
	RunBooting RunStatus = "booting"
	RunWorking RunStatus = "working"
	RunIdle    RunStatus = "idle"
	RunBlocked RunStatus = "blocked"
	// RunWaiting is a launched run parked on one or more open event
	// subscriptions. It keeps its process (warm parking) and its ticket
	// lease, but frees its model lane and is exempt from the watchdog.
	RunWaiting RunStatus = "waiting"
	// RunWaking is a waiting run that matched an event and has a pending
	// wake steering row, waiting for a model lane to deliver it.
	RunWaking   RunStatus = "waking"
	RunFinished RunStatus = "finished"
	RunLost     RunStatus = "lost"
	RunFailed   RunStatus = "failed"
	// RunAbandoned: the agent stopped (went idle, exited, or overran its
	// time) without calling finish_run, and the runner closed it.
	RunAbandoned RunStatus = "abandoned"
)

// RunOutcome is what an agent reports through finish_run, or what the
// runner records for it when it never does (OutcomeUnreported).
type RunOutcome string

const (
	OutcomePROpened   RunOutcome = "pr_opened"
	OutcomeDone       RunOutcome = "done"
	OutcomeNoChange   RunOutcome = "no_change"
	OutcomeNeedsInfo  RunOutcome = "needs_info"
	OutcomeBlocked    RunOutcome = "blocked"
	OutcomeFailed     RunOutcome = "failed"
	OutcomeUnreported RunOutcome = "unreported"
)

// RunPurpose is what a run is for beside its role (agent_runs.purpose,
// migration 012): "" for the role's ordinary work, or a special errand the
// lifecycle and the brief treat apart.
type RunPurpose string

const (
	PurposeDefault RunPurpose = ""
	// PurposeConflictFix: a worker queued by dispatch_conflict_fix to rebase
	// a ticket's conflicting PR onto its base branch (INFRA-74).
	PurposeConflictFix RunPurpose = "conflict_fix"
)

// ReviewVerdict is what a review run concludes (finish_run's verdict).
type ReviewVerdict string

const (
	VerdictApprove          ReviewVerdict = "approve"
	VerdictChangesRequested ReviewVerdict = "changes_requested"
	VerdictComment          ReviewVerdict = "comment"
)

// AgentOutcomes are the outcomes an agent may report itself.
var AgentOutcomes = []RunOutcome{
	OutcomePROpened, OutcomeDone, OutcomeNoChange, OutcomeNeedsInfo, OutcomeBlocked, OutcomeFailed,
}

func ValidAgentOutcome(o RunOutcome) bool {
	for _, v := range AgentOutcomes {
		if v == o {
			return true
		}
	}
	return false
}

func (s RunStatus) IsActive() bool {
	switch s {
	case RunQueued, RunBooting, RunWorking, RunIdle, RunBlocked, RunWaiting, RunWaking:
		return true
	default:
		return false
	}
}

// Wait limits (INFRA-37-C, operator decisions 2026-12-17). A wait always has
// a timeout; workers and reviewers may wait at most a day, the orchestrator a
// week, and one run may hold at most three open waits.
const (
	DefaultWaitTimeout         = 2 * time.Hour
	MaxWaitTimeoutWorker       = 24 * time.Hour
	MaxWaitTimeoutOrchestrator = 7 * 24 * time.Hour
	MaxOpenWaitsPerRun         = 3
	// MaxWarmParkedRuns caps the number of warm-parked (waiting/waking)
	// processes herdr holds at once. The runner cold-parks excess warm runs
	// (oldest first) when this cap is exceeded; wait_for_event no longer
	// refuses a wait at the cap (INFRA-37-J).
	MaxWarmParkedRuns = 6
)

// WaitTimeoutLimit returns the longest timeout a run of role may request.
func WaitTimeoutLimit(role string) time.Duration {
	if role == "orchestrator" {
		return MaxWaitTimeoutOrchestrator
	}
	return MaxWaitTimeoutWorker
}

// Steering kinds: ordinary steering (operator or Discord) and a wake written
// by the event matcher when a wait matches or times out.
const (
	SteeringKindMessage = "message"
	SteeringKindWake    = "wake"
)

type SteeringMode string

const (
	SteerQueue     SteeringMode = "queue"
	SteerInterrupt SteeringMode = "interrupt"
	SteerImmediate SteeringMode = "immediate"
)

const (
	CapProjectManage     = "project:manage"
	CapScheduleManage    = "schedule:manage"
	CapEpicManage        = "epic:manage"
	CapTicketCreate      = "ticket:create"
	CapTicketEdit        = "ticket:edit"
	CapTicketTransition  = "ticket:transition"
	CapTicketCloseDone   = "ticket:close_done"
	CapTicketClaim       = "ticket:claim_lease"
	CapRunDispatch       = "run:dispatch"
	CapRunStop           = "run:stop"
	CapDiscordPost       = "discord:post_message"
	CapDiscordPing       = "discord:ping_operator"
	CapDiscordCreateChan = "discord:create_channel"
	CapHerdrSteer        = "herdr:steer"
	CapBudgetManage      = "budget:manage"
)

type Principal struct {
	ID             string        `json:"id"`
	Kind           PrincipalKind `json:"kind"`
	Issuer         string        `json:"issuer"`
	Subject        string        `json:"subject"`
	Azp            string        `json:"azp,omitempty"`
	DiscordActorID string        `json:"discord_actor_id,omitempty"`
	DisplayName    string        `json:"display_name"`
	TrustTier      TrustTier     `json:"trust_tier"`
	CreatedAt      time.Time     `json:"created_at"`
}

type TransitionRule struct {
	From TicketStatus `json:"from"`
	To   TicketStatus `json:"to"`
}

type VirtualRole struct {
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	Capabilities []string `json:"capabilities"`
	// Special marks an additive role: it is never selected as a session's
	// primary role and cannot be assumed through STS; its capabilities are
	// added to a web human's primary role when bound globally.
	Special               bool             `json:"special"`
	AllowedCreateStatuses []TicketStatus   `json:"allowed_create_statuses"`
	AllowedTransitions    []TransitionRule `json:"allowed_transitions"`
	RequireSwarmEligible  bool             `json:"require_swarm_eligible"`
	RequirePRForReview    bool             `json:"require_pr_for_review"`
	MaxTTLSeconds         int              `json:"max_ttl_seconds"`
	PingCooldownSeconds   int              `json:"ping_cooldown_seconds"`
}

type PrincipalRoleBinding struct {
	ID          string    `json:"id"`
	PrincipalID string    `json:"principal_id"`
	RoleName    string    `json:"role_name"`
	ProjectID   *string   `json:"project_id,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

type STSSession struct {
	ID           string     `json:"id"`
	PrincipalID  string     `json:"principal_id"`
	AssumedRole  string     `json:"assumed_role"`
	ProjectScope []string   `json:"project_scope,omitempty"`
	SessionRef   string     `json:"session_ref,omitempty"`
	ExpiresAt    time.Time  `json:"expires_at"`
	RevokedAt    *time.Time `json:"revoked_at,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
}

type Project struct {
	ID                  string     `json:"id"`
	Slug                string     `json:"slug"`
	KeyPrefix           string     `json:"key_prefix"`
	Name                string     `json:"name"`
	Description         string     `json:"description"`
	OrchestratorBackend string     `json:"orchestrator_backend"`
	OrchestratorPrompt  string     `json:"orchestrator_prompt"`
	OrchestrationMode   string     `json:"orchestration_mode"`
	EventRules          []string   `json:"event_rules,omitempty"`
	RepoURL             string     `json:"repo_url"`
	BaseBranch          string     `json:"base_branch"`
	NextTicketNumber    int        `json:"next_ticket_number"`
	CreatedBy           *string    `json:"created_by,omitempty"`
	ArchivedAt          *time.Time `json:"archived_at,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	DiscordChannelID    string     `json:"discord_channel_id,omitempty"`
}

// Orchestration modes (projects.orchestration_mode, migrations 024 and 028).
// Reactive installs trigger subscriptions and coalesces their events into
// passes; scheduled keeps the cron and Orchestrate button only; resident
// keeps one long-lived orchestrator run parked on the orchestration filter
// between event batches (INFRA-37-H).
const (
	OrchestrationModeScheduled = "scheduled"
	OrchestrationModeReactive  = "reactive"
	OrchestrationModeResident  = "resident"
)

func ValidOrchestrationMode(s string) bool {
	return s == OrchestrationModeScheduled || s == OrchestrationModeReactive || s == OrchestrationModeResident
}

// Server-side event rules (projects.event_rules, migration 036): recurring
// event subscriptions whose Action queues work without an orchestrator model.
// EventRuleReviewOnInReview queues a reviewer run when a ticket carrying a PR
// enters in_review. Rules only dispatch review runs; they never approve,
// merge, enqueue or arm anything.
const EventRuleReviewOnInReview = "review_on_in_review"

// KnownEventRules lists the rule ids a project may enable.
var KnownEventRules = []string{EventRuleReviewOnInReview}

func ValidEventRule(s string) bool {
	for _, id := range KnownEventRules {
		if s == id {
			return true
		}
	}
	return false
}

// NormalizeEventRules trims, drops empty entries, rejects unknown rule ids and
// deduplicates preserving first-seen order, returning a non-nil slice.
func NormalizeEventRules(ids []string) ([]string, error) {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if !ValidEventRule(id) {
			return nil, fmt.Errorf("unknown event rule %q", id)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

type Epic struct {
	ID          string     `json:"id"`
	ProjectID   string     `json:"project_id"`
	Slug        string     `json:"slug"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
	Status      string     `json:"status"`
	CreatedBy   *string    `json:"created_by,omitempty"`
	ClosedAt    *time.Time `json:"closed_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

type TicketLease struct {
	TicketID          string    `json:"ticket_id"`
	STSSessionID      *string   `json:"sts_session_id,omitempty"`
	HolderPrincipalID string    `json:"holder_principal_id"`
	HolderLabel       string    `json:"holder_label"`
	ExpiresAt         time.Time `json:"expires_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// TicketRef is the light reference to a related ticket (a direct parent or
// subtask), enough for links, breadcrumbs and progress without loading the
// whole ticket.
type TicketRef struct {
	Key    string       `json:"key"`
	Title  string       `json:"title"`
	Status TicketStatus `json:"status"`
}

// TicketDependency is a ticket on one side of a blocking dependency edge:
// either something this ticket is blocked by (blocked_by) or something it
// blocks (blocks). InFlight marks a related ticket with an active run;
// Resolved is computed from its status and is true only for done/wontfix.
// Stacked and Stack* carry opt-in stacked dependency metadata (INFRA-148):
// StackSatisfied is true only while the blocker is in_review with a matching
// open, non-draft, non-conflicting agent PR on StackBaseRef. The stack
// fields are always present on dependency JSON so surfaces can distinguish a
// hard edge from an invalidated stacked one.
type TicketDependency struct {
	Key             string       `json:"key"`
	Title           string       `json:"title"`
	Status          TicketStatus `json:"status"`
	InFlight        bool         `json:"in_flight"`
	Resolved        bool         `json:"resolved"`
	Stacked         bool         `json:"stacked"`
	StackSatisfied  bool         `json:"stack_satisfied"`
	StackBaseRef    string       `json:"stack_base_ref"`
	StackBasePRURL  string       `json:"stack_base_pr_url"`
	StackLinkStatus string       `json:"stack_link_status"`
}

type Ticket struct {
	ID                  string       `json:"id"`
	ProjectID           string       `json:"project_id"`
	ProjectSlug         string       `json:"project_slug,omitempty"`
	EpicID              *string      `json:"epic_id,omitempty"`
	Number              int          `json:"number"`
	Key                 string       `json:"key"`
	Title               string       `json:"title"`
	BodyMD              string       `json:"body_md"`
	Status              TicketStatus `json:"status"`
	Priority            string       `json:"priority"`
	Labels              []string     `json:"labels"`
	AssigneePrincipalID *string      `json:"assignee_principal_id,omitempty"`
	AssigneeRole        string       `json:"assignee_role,omitempty"`
	PRURL               string       `json:"pr_url,omitempty"`
	CommitSHA           string       `json:"commit_sha,omitempty"`
	SourceTrust         TrustTier    `json:"source_trust"`
	CreatedBy           *string      `json:"created_by,omitempty"`
	CreatedAt           time.Time    `json:"created_at"`
	UpdatedAt           time.Time    `json:"updated_at"`
	ClosedAt            *time.Time   `json:"closed_at,omitempty"`
	Lease               *TicketLease `json:"lease,omitempty"`
	ActiveRunCount      int          `json:"active_run_count,omitempty"`
	DiscordThreadID     string       `json:"discord_thread_id,omitempty"`
	DiscordURL          string       `json:"discord_url,omitempty"`
	// WaitingOn and WaitUntil project the ticket's earliest open run wait.
	WaitingOn string     `json:"waiting_on,omitempty"`
	WaitUntil *time.Time `json:"wait_until,omitempty"`

	// Relationships (INFRA-96): detail reads fill all fields; list reads fill
	// the light summary fields and blocked_by summaries (with stacked
	// dependency metadata), leaving parent, subtasks and blocks empty. Empty
	// lists are omitted in JSON like other optional collections.
	Parent            *TicketRef         `json:"parent,omitempty"`
	ParentKey         string             `json:"parent_key,omitempty"`
	Subtasks          []TicketRef        `json:"subtasks,omitempty"`
	SubtaskTotal      int                `json:"subtask_total,omitempty"`
	SubtaskDone       int                `json:"subtask_done,omitempty"`
	BlockedBy         []TicketDependency `json:"blocked_by,omitempty"`
	Blocks            []TicketDependency `json:"blocks,omitempty"`
	DependencyBlocked bool               `json:"dependency_blocked"`
	BlockedByKeys     []string           `json:"blocked_by_keys,omitempty"`
	BlockedByCount    int                `json:"blocked_by_count,omitempty"`
}

// DiscordChannelURL builds the discord.com link to a guild channel or thread.
// It returns "" unless both ids are present.
func DiscordChannelURL(guildID, channelID string) string {
	guildID = strings.TrimSpace(guildID)
	channelID = strings.TrimSpace(channelID)
	if guildID == "" || channelID == "" {
		return ""
	}
	return "https://discord.com/channels/" + guildID + "/" + channelID
}

type TicketSummary struct {
	Key               string             `json:"key"`
	Title             string             `json:"title"`
	Status            TicketStatus       `json:"status"`
	Priority          string             `json:"priority"`
	Labels            []string           `json:"labels"`
	EpicID            *string            `json:"epic_id,omitempty"`
	AssigneeRole      string             `json:"assignee_role,omitempty"`
	LeaseHolder       string             `json:"lease_holder,omitempty"`
	ActiveRunCount    int                `json:"active_run_count"`
	ParentKey         string             `json:"parent_key,omitempty"`
	SubtaskTotal      int                `json:"subtask_total,omitempty"`
	SubtaskDone       int                `json:"subtask_done,omitempty"`
	DependencyBlocked bool               `json:"dependency_blocked"`
	BlockedBy         []TicketDependency `json:"blocked_by,omitempty"`
	BlockedByKeys     []string           `json:"blocked_by_keys,omitempty"`
	BlockedByCount    int                `json:"blocked_by_count,omitempty"`
	// PR is the stored view of the ticket's open pull request (INFRA-131):
	// number, head/base SHA, draft, mergeable and GitHub labels, from the
	// pull_requests store (no GitHub call). Omitted when the PR was never
	// probed or is closed.
	PR *PRSummary `json:"pr,omitempty"`
}

type TicketEvent struct {
	ID               string          `json:"id"`
	TicketID         string          `json:"ticket_id"`
	ActorPrincipalID *string         `json:"actor_principal_id,omitempty"`
	ActorDisplay     string          `json:"actor_display,omitempty"`
	AssumedRole      string          `json:"assumed_role,omitempty"`
	Kind             string          `json:"kind"`
	Payload          json.RawMessage `json:"payload"`
	CreatedAt        time.Time       `json:"created_at"`
}

const (
	ChannelKindChannel = "channel"
	ChannelKindThread  = "thread"
)

type ChannelBinding struct {
	ID                string           `json:"id"`
	OwnerType         ChannelOwnerType `json:"owner_type"`
	OwnerID           string           `json:"owner_id"`
	DiscordGuildID    string           `json:"discord_guild_id"`
	DiscordChannelID  string           `json:"discord_channel_id"`
	DiscordCategoryID string           `json:"discord_category_id"`
	Kind              string           `json:"kind"`
	ParentChannelID   string           `json:"parent_channel_id,omitempty"`
	State             string           `json:"state"`
	Managed           bool             `json:"managed"`
	Slug              string           `json:"slug"`
	// MetaMessageID is the Discord id of the system meta message posted as
	// the first message of a newly created ticket thread (INFRA-96-G).
	MetaMessageID string     `json:"meta_message_id,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	ArchivedAt    *time.Time `json:"archived_at,omitempty"`
}

type ChannelMessage struct {
	ID               string           `json:"id"`
	BindingID        *string          `json:"binding_id,omitempty"`
	OwnerType        ChannelOwnerType `json:"owner_type"`
	OwnerID          string           `json:"owner_id"`
	Source           string           `json:"source"`
	DiscordMessageID *string          `json:"discord_message_id,omitempty"`
	ActorPrincipalID *string          `json:"actor_principal_id,omitempty"`
	AssumedRole      string           `json:"assumed_role,omitempty"`
	SessionID        *string          `json:"session_id,omitempty"`
	AuthorDisplay    string           `json:"author_display"`
	TrustTier        TrustTier        `json:"trust_tier"`
	Content          string           `json:"content"`
	Attachments      json.RawMessage  `json:"attachments"`
	CreatedAt        time.Time        `json:"created_at"`
	EditedAt         *time.Time       `json:"edited_at,omitempty"`
	DeletedAt        *time.Time       `json:"deleted_at,omitempty"`
}

type NthWeekday struct {
	Weekday int `json:"weekday"` // 0=Sunday .. 6=Saturday
	Nth     int `json:"nth"`     // 1..5 (e.g. 2 = second Tuesday)
}

type Schedule struct {
	ID             string      `json:"id"`
	ProjectID      string      `json:"project_id"`
	ProjectSlug    string      `json:"project_slug,omitempty"`
	Name           string      `json:"name"`
	CronExpr       string      `json:"cron_expr"`
	NthWeekday     *NthWeekday `json:"nth_weekday,omitempty"`
	Timezone       string      `json:"timezone"`
	TargetKind     string      `json:"target_kind"`
	AssumedRole    string      `json:"assumed_role"`
	Backend        string      `json:"backend"`
	PromptTemplate string      `json:"prompt_template"`
	OverlapPolicy  string      `json:"overlap_policy"`
	Enabled        bool        `json:"enabled"`
	LastRunAt      *time.Time  `json:"last_run_at,omitempty"`
	NextRunAt      *time.Time  `json:"next_run_at,omitempty"`
	CreatedAt      time.Time   `json:"created_at"`
}

// Timer kinds and statuses (023_timers.sql, INFRA-37-F).
const (
	TimerOnce = "once"
	TimerCron = "cron"

	TimerActive    = "active"
	TimerDone      = "done"
	TimerCancelled = "cancelled"
)

// Timer is a row of timers: a one-shot or cron timer that emits timer.fired.
// A one-shot timer's `at` or `after` is resolved into NextFireAt when it is
// created; a cron timer's NextFireAt is its next firing, NULL once it ends.
type Timer struct {
	ID          string      `json:"id"`
	ProjectID   string      `json:"project_id"`
	Kind        string      `json:"kind"`
	CronExpr    string      `json:"cron_expr,omitempty"`
	NthWeekday  *NthWeekday `json:"nth_weekday,omitempty"`
	Timezone    string      `json:"timezone,omitempty"`
	NextFireAt  *time.Time  `json:"next_fire_at,omitempty"`
	LastFiredAt *time.Time  `json:"last_fired_at,omitempty"`
	FireCount   int         `json:"fire_count"`
	Status      string      `json:"status"`
	RunID       string      `json:"run_id,omitempty"`
	TicketID    string      `json:"ticket_id,omitempty"`
	Note        string      `json:"note,omitempty"`
	CreatedBy   string      `json:"created_by,omitempty"`
	CreatedAt   time.Time   `json:"created_at"`
}

// ── Run activity (RunActivity v1) ───────────────────────────────────────────
//
// The runner's snapshot of what a run's agent is doing now, shared by the
// runner (which derives it) and the server (which stores, redacts and serves
// it). Summaries are derived, never copied: no tool results or output,
// thinking, user/system prompts or file contents are ever shipped.

// RunActivityVersion is the only schema version this server stores today.
const RunActivityVersion = 1

// MaxRunActivityBytes caps one activity snapshot, both as the runner's POST
// body and as the stored JSONB value (32 KiB).
const MaxRunActivityBytes = 32 << 10

type ActivityConfidence string

const (
	ConfidenceTranscript ActivityConfidence = "transcript"
	ConfidenceStatus     ActivityConfidence = "status"
	ConfidenceScreen     ActivityConfidence = "screen"
)

// ActivityState is the hc/OSC 7501 state of the agent.
type ActivityState string

const (
	ActivityWorking ActivityState = "working"
	ActivityIdle    ActivityState = "idle"
	ActivityDone    ActivityState = "done"
	ActivityBlocked ActivityState = "blocked"
	ActivityError   ActivityState = "error"
	ActivityExited  ActivityState = "exited"
)

// BlockedKind is the kind of interactive dialog blocking the agent, when
// its state is blocked.
type BlockedKind string

const (
	BlockedPermission BlockedKind = "permission"
	BlockedQuestion   BlockedKind = "question"
	BlockedAuth       BlockedKind = "auth"
)

// CurrentKind is what the agent is doing now.
type CurrentKind string

const (
	CurrentTool            CurrentKind = "tool"
	CurrentResponding      CurrentKind = "responding"
	CurrentCompacting      CurrentKind = "compacting"
	CurrentWaitingChildren CurrentKind = "waiting_children"
	CurrentIdle            CurrentKind = "idle"
	CurrentBlocked         CurrentKind = "blocked"
)

// ChildKind is the kind of helper a run has running.
type ChildKind string

const (
	ChildHC         ChildKind = "hc"
	ChildSubagent   ChildKind = "subagent"
	ChildBackground ChildKind = "background"
	ChildJob        ChildKind = "job"
)

// RecentKind is the kind of an entry in the recent-activity ring buffer.
type RecentKind string

const (
	RecentTool       RecentKind = "tool"
	RecentText       RecentKind = "text"
	RecentError      RecentKind = "error"
	RecentCompaction RecentKind = "compaction"
	RecentNudge      RecentKind = "nudge"
	RecentSteer      RecentKind = "steer"
)

type ActivitySource struct {
	CLI        string             `json:"cli,omitempty"`
	Version    string             `json:"version,omitempty"`
	SessionID  string             `json:"session_id,omitempty"`
	Confidence ActivityConfidence `json:"confidence,omitempty"`
}

type ActivityCurrent struct {
	Kind      CurrentKind `json:"kind,omitempty"`
	Tool      string      `json:"tool,omitempty"`
	Summary   string      `json:"summary,omitempty"`
	StartedAt *time.Time  `json:"started_at,omitempty"`
}

type ActivityCounters struct {
	ToolCalls         int     `json:"tool_calls"`
	ToolErrors        int     `json:"tool_errors"`
	AssistantMessages int     `json:"assistant_messages"`
	InputTokens       int64   `json:"input_tokens"`
	OutputTokens      int64   `json:"output_tokens"`
	CacheReadTokens   int64   `json:"cache_read_tokens"`
	ContextPct        float64 `json:"context_pct"`
	// ContextTokens is the context's size in tokens as of the last
	// response (0 when unknown, as right after a compaction). The runner
	// reads it to decide whether to compact a woken run (INFRA-37-D).
	ContextTokens int64   `json:"context_tokens,omitempty"`
	CostUSD       float64 `json:"cost_usd"`
}

type ActivityChild struct {
	Kind      ChildKind  `json:"kind,omitempty"`
	ID        string     `json:"id,omitempty"`
	Name      string     `json:"name,omitempty"`
	Agent     string     `json:"agent,omitempty"`
	State     string     `json:"state,omitempty"`
	Summary   string     `json:"summary,omitempty"`
	StartedAt *time.Time `json:"started_at,omitempty"`
}

type ActivityRecent struct {
	At      time.Time  `json:"at"`
	Kind    RecentKind `json:"kind,omitempty"`
	Tool    string     `json:"tool,omitempty"`
	Summary string     `json:"summary,omitempty"`
	OK      bool       `json:"ok"`
	MS      int64      `json:"ms,omitempty"`
}

// RunActivity is the v1 snapshot posted by the runner to
// POST /v1/runner/runs/{id}/activity and returned with a run. The fields and
// their JSON names are the shared contract (web/src/api.ts mirrors this type).
type RunActivity struct {
	V           int              `json:"v"`
	ObservedAt  time.Time        `json:"observed_at"`
	Source      ActivitySource   `json:"source"`
	State       ActivityState    `json:"state,omitempty"`
	StateSince  *time.Time       `json:"state_since,omitempty"`
	StatusMsg   string           `json:"status_msg,omitempty"`
	BlockedKind BlockedKind      `json:"blocked_kind,omitempty"`
	Turn        int              `json:"turn"`
	Model       string           `json:"model,omitempty"`
	Thinking    string           `json:"thinking,omitempty"`
	Current     ActivityCurrent  `json:"current"`
	Counters    ActivityCounters `json:"counters"`
	Children    []ActivityChild  `json:"children"`
	Recent      []ActivityRecent `json:"recent"`
	LastText    string           `json:"last_text,omitempty"`
}

type AgentRun struct {
	ID                     string     `json:"id"`
	ProjectID              string     `json:"project_id"`
	ProjectSlug            string     `json:"project_slug,omitempty"`
	TicketID               *string    `json:"ticket_id,omitempty"`
	TicketKey              string     `json:"ticket_key,omitempty"`
	ScheduleID             *string    `json:"schedule_id,omitempty"`
	RequestedByPrincipalID *string    `json:"requested_by_principal_id,omitempty"`
	AssumedRole            string     `json:"assumed_role"`
	Backend                string     `json:"backend"`
	Prompt                 string     `json:"prompt"`
	HCAddr                 string     `json:"hc_addr,omitempty"`
	HCName                 string     `json:"hc_name,omitempty"`
	Status                 RunStatus  `json:"status"`
	TurnCount              int        `json:"turn_count"`
	LastError              string     `json:"last_error,omitempty"`
	Outcome                RunOutcome `json:"outcome,omitempty"`
	OutcomeSummary         string     `json:"outcome_summary,omitempty"`
	NudgeCount             int        `json:"nudge_count"`
	CreatedAt              time.Time  `json:"created_at"`
	StartedAt              *time.Time `json:"started_at,omitempty"`
	FinishedAt             *time.Time `json:"finished_at,omitempty"`
	ReportedAt             *time.Time `json:"reported_at,omitempty"`
	RunnerSeenAt           *time.Time `json:"runner_seen_at,omitempty"`
	LastMCPAt              *time.Time `json:"last_mcp_at,omitempty"`
	// The project's repository, for the runner's worktree.
	RepoURL           string `json:"repo_url,omitempty"`
	BaseBranch        string `json:"base_branch,omitempty"`
	StackBlockerKey   string `json:"stack_blocker_key,omitempty"`
	StackBlockerPRURL string `json:"stack_blocker_pr_url,omitempty"`
	// ModelNote says why the run got its model (catalog selection).
	ModelNote string `json:"model_note,omitempty"`
	// ParentRunID is the run (an orchestrator pass) that dispatched it.
	ParentRunID *string `json:"parent_run_id,omitempty"`
	// TicketPRURL is the ticket's PR, which a review run checks out.
	TicketPRURL string `json:"ticket_pr_url,omitempty"`
	// ReviewHeadSHA is the PR head a reviewer run checked out, recorded for a
	// delta re-review's range-diff (INFRA-70-D). Empty for other roles.
	ReviewHeadSHA string `json:"review_head_sha,omitempty"`
	// Purpose tells a conflict fix from the ticket's own work.
	Purpose RunPurpose `json:"purpose,omitempty"`
	// Agenda is the rendered event agenda of a reactive orchestrator pass
	// (INFRA-37-G): the events coalesced into it, filled into {{agenda}} in
	// the prompt and shown on the run.
	Agenda string `json:"agenda,omitempty"`
	// Activity is the run's latest activity snapshot (GET /api/v1/runs/{id}
	// and MCP get_run); the list endpoints return only the projection below.
	Activity *RunActivity `json:"activity,omitempty"`
	// ActivityLine, ChildrenActive and ActivityAt are the small list
	// projection: roughly current.summary, the count of active children, and
	// when the server last stored a snapshot.
	ActivityLine   string     `json:"activity_line,omitempty"`
	ChildrenActive int        `json:"children_active,omitempty"`
	ActivityAt     *time.Time `json:"activity_at,omitempty"`
	// Resident marks a long-lived resident orchestrator run (INFRA-37-H).
	// WakeCount counts the wake/agenda batches delivered to it; ResidentSeq is
	// the event cursor of its last wake, so the next wait/wake carries every
	// orchestration event since then. ResidentSeq is internal and not shown
	// in the API.
	Resident    bool  `json:"resident,omitempty"`
	WakeCount   int   `json:"wake_count,omitempty"`
	ResidentSeq int64 `json:"-"`
	// WaitedSeconds and WaitStartedAt track time spent parked so max runtime
	// excludes it. WaitingOn and WaitUntil project the run's earliest open
	// wait (get_run, get_ticket, the brief): a subscription's note or filter
	// description and its deadline.
	WaitedSeconds int64      `json:"waited_seconds,omitempty"`
	WaitStartedAt *time.Time `json:"wait_started_at,omitempty"`
	WaitingOn     string     `json:"waiting_on,omitempty"`
	WaitUntil     *time.Time `json:"wait_until,omitempty"`
	// ColdParkedAt marks a waiting/waking run whose pi process was exited and
	// whose hc terminal was removed by cold parking (INFRA-37-J); its worktree
	// and pi session stay on disk for `pi --session <run id>` on wake.
	// ColdCompacted records that pi-vcc compacted the session before exit, so
	// the first wake appends the vcc_recall note and skips a second /pi-vcc.
	ColdParkedAt  *time.Time `json:"cold_parked_at,omitempty"`
	ColdCompacted bool       `json:"cold_compacted,omitempty"`
	// CacheTTLSeconds is the run's model's catalog cache_ttl (INFRA-37-D),
	// sent to the runner with claims and heartbeats so it can tell whether
	// a woken run's prompt cache has expired. Nil when the backend isn't in
	// the catalog or its model has no cache_ttl. Not stored.
	CacheTTLSeconds *int64 `json:"cache_ttl_seconds,omitempty"`
}

// RunSessionRef is the STS session_ref of a run's agent; the MCP server
// maps a caller back to its run through it.
func RunSessionRef(runID string) string { return "run:" + runID }

// RunIDFromSessionRef returns the run ID of a run session_ref, or "".
// Pre-lifecycle runs used an 8-character prefix, which is not a run ID.
func RunIDFromSessionRef(ref string) string {
	id, ok := strings.CutPrefix(ref, "run:")
	if !ok || len(id) < 16 {
		return ""
	}
	return id
}

type SteeringMessage struct {
	ID              string       `json:"id"`
	RunID           string       `json:"run_id"`
	SenderDiscordID string       `json:"sender_discord_id,omitempty"`
	Mode            SteeringMode `json:"mode"`
	Kind            string       `json:"kind,omitempty"`
	Compact         bool         `json:"compact,omitempty"`
	Message         string       `json:"message"`
	Status          string       `json:"status"`
	Error           string       `json:"error,omitempty"`
	CreatedAt       time.Time    `json:"created_at"`
	DeliveredAt     *time.Time   `json:"delivered_at,omitempty"`
}

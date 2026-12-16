package model

import (
	"encoding/json"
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

type ChannelOwnerType string

const (
	OwnerProject ChannelOwnerType = "project"
	OwnerEpic    ChannelOwnerType = "epic"
	OwnerTicket  ChannelOwnerType = "ticket"
)

type RunStatus string

const (
	RunQueued   RunStatus = "queued"
	RunBooting  RunStatus = "booting"
	RunWorking  RunStatus = "working"
	RunIdle     RunStatus = "idle"
	RunBlocked  RunStatus = "blocked"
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
	case RunQueued, RunBooting, RunWorking, RunIdle, RunBlocked:
		return true
	default:
		return false
	}
}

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
	Name                  string           `json:"name"`
	Description           string           `json:"description"`
	Capabilities          []string         `json:"capabilities"`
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
	AutoCreateChannel   bool       `json:"auto_create_channel"`
	OrchestratorBackend string     `json:"orchestrator_backend"`
	OrchestratorPrompt  string     `json:"orchestrator_prompt"`
	RepoURL             string     `json:"repo_url"`
	BaseBranch          string     `json:"base_branch"`
	NextTicketNumber    int        `json:"next_ticket_number"`
	CreatedBy           *string    `json:"created_by,omitempty"`
	ArchivedAt          *time.Time `json:"archived_at,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	DiscordChannelID    string     `json:"discord_channel_id,omitempty"`
}

type Epic struct {
	ID               string     `json:"id"`
	ProjectID        string     `json:"project_id"`
	Slug             string     `json:"slug"`
	Title            string     `json:"title"`
	Description      string     `json:"description"`
	Status           string     `json:"status"`
	CreatedBy        *string    `json:"created_by,omitempty"`
	ClosedAt         *time.Time `json:"closed_at,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	DiscordChannelID string     `json:"discord_channel_id,omitempty"`
}

type TicketLease struct {
	TicketID          string    `json:"ticket_id"`
	STSSessionID      *string   `json:"sts_session_id,omitempty"`
	HolderPrincipalID string    `json:"holder_principal_id"`
	HolderLabel       string    `json:"holder_label"`
	ExpiresAt         time.Time `json:"expires_at"`
	UpdatedAt         time.Time `json:"updated_at"`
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
	DiscordChannelID    string       `json:"discord_channel_id,omitempty"`
}

type TicketSummary struct {
	Key            string       `json:"key"`
	Title          string       `json:"title"`
	Status         TicketStatus `json:"status"`
	Priority       string       `json:"priority"`
	Labels         []string     `json:"labels"`
	EpicID         *string      `json:"epic_id,omitempty"`
	AssigneeRole   string       `json:"assignee_role,omitempty"`
	LeaseHolder    string       `json:"lease_holder,omitempty"`
	ActiveRunCount int          `json:"active_run_count"`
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

type ChannelBinding struct {
	ID                string           `json:"id"`
	OwnerType         ChannelOwnerType `json:"owner_type"`
	OwnerID           string           `json:"owner_id"`
	DiscordGuildID    string           `json:"discord_guild_id"`
	DiscordChannelID  string           `json:"discord_channel_id"`
	DiscordCategoryID string           `json:"discord_category_id"`
	State             string           `json:"state"`
	Managed           bool             `json:"managed"`
	Slug              string           `json:"slug"`
	CreatedAt         time.Time        `json:"created_at"`
	ArchivedAt        *time.Time       `json:"archived_at,omitempty"`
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

type AgentRun struct {
	ID                     string     `json:"id"`
	ProjectID              string     `json:"project_id"`
	ProjectSlug            string     `json:"project_slug,omitempty"`
	TicketID               *string    `json:"ticket_id,omitempty"`
	TicketKey              string     `json:"ticket_key,omitempty"`
	BindingID              *string    `json:"binding_id,omitempty"`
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
	RepoURL    string `json:"repo_url,omitempty"`
	BaseBranch string `json:"base_branch,omitempty"`
	// ModelNote says why the run got its model (catalog selection).
	ModelNote string `json:"model_note,omitempty"`
	// ParentRunID is the run (an orchestrator pass) that dispatched it.
	ParentRunID *string `json:"parent_run_id,omitempty"`
	// TicketPRURL is the ticket's PR, which a review run checks out.
	TicketPRURL string `json:"ticket_pr_url,omitempty"`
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
	Message         string       `json:"message"`
	Status          string       `json:"status"`
	Error           string       `json:"error,omitempty"`
	CreatedAt       time.Time    `json:"created_at"`
	DeliveredAt     *time.Time   `json:"delivered_at,omitempty"`
}

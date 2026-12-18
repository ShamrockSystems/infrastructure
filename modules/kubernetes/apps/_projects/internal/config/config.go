package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	UIListen         string
	APIListen        string
	PublicURL        string
	DatabaseURL      string
	Issuer           string
	KeycloakInternal string
	ClientID         string
	ClientSecretFile string
	OperatorSub      string

	// Discord (Phase 3; optional until bot token file exists)
	DiscordBotTokenFile   string
	DiscordAppID          string
	DiscordGuildID        string
	DiscordActiveCategory string
	DiscordOperatorRoleID string
	DiscordOperatorIDs    []string

	// GitHub webhook source (INFRA-37-E). SecretFile is the mounted sops
	// secret path (never its value); OperatorLogin is the operator's GitHub
	// login from keys/default.nix for operator trust.
	GitHubWebhookSecretFile string
	GitHubOperatorLogin     string
	// WebhookRecoveryMaxAttempts caps scheduled redeliveries of a failed
	// GitHub webhook delivery before it is abandoned (INFRA-93-A); default 5.
	WebhookRecoveryMaxAttempts int
	// ArmAutoMerge lets the runner enable merge-queue auto-merge on
	// reviewed agent PRs (INFRA-126), from PROJECTS_ARM_AUTO_MERGE, default
	// false. Dormant until the operator turns it on after INFRA-121's merge
	// queue and ruleset are live.
	ArmAutoMerge bool
	// StackedDispatch enables opt-in stacked dependency dispatch
	// (INFRA-148), from PROJECTS_STACKED_DISPATCH, default false (off).
	// Unstacking/detaching remains allowed when false for clean rollback.
	StackedDispatch bool

	// Main-branch CI state from webhooks (INFRA-134). CIAppID is the
	// Shamrock CI GitHub App id (keys/default.nix via PROJECTS_CI_APP_ID);
	// 0 disables the reducer. CIFailureConfirm is the grace before a seen
	// failure counts (a rerun that goes green inside it never reports);
	// CINoChecksAfter, CIBuildStuckAfter and CIEffectsStuckAfter are the
	// stuck rules; CIReconcileInterval is the confirmation/stuck ticker;
	// CIHistoryRetention prunes old heads, runs and cleared failures;
	// CIMaxRunsPerHead caps recorded check runs per head; CIEventStaleAfter
	// is how long brief.ci tolerates no CI webhook event before warning the
	// feed may be silent (INFRA-137, default 24h).
	CIAppID             int64
	CIFailureConfirm    time.Duration
	CINoChecksAfter     time.Duration
	CIBuildStuckAfter   time.Duration
	CIEffectsStuckAfter time.Duration
	CIReconcileInterval time.Duration
	CIHistoryRetention  time.Duration
	CIMaxRunsPerHead    int
	CIEventStaleAfter   time.Duration

	// ModelCatalog is the JSON model catalog (internal/catalog), from Nix.
	ModelCatalog string
	// ReviewStaleAfter: a PR in review this long without a review is
	// listed for one. OrchestratorMaxDispatches caps the runs one
	// orchestrator pass may queue; OrchestratorMaxConflictFixes fills
	// {{max_conflict_fixes}} in its prompt. ConflictSettleAfter is how long
	// a detected conflict waits before the brief offers an automatic fix.
	// EventRetention is how long the event log keeps rows before the
	// scheduler's daily prune (default 30 days).
	ReviewStaleAfter             time.Duration
	OrchestratorMaxDispatches    int
	OrchestratorMaxConflictFixes int
	ConflictSettleAfter          time.Duration
	EventRetention               time.Duration

	// Runner mode (`projects runner`)
	ProjectsAPIURL       string
	KeycloakTokenURL     string
	KeycloakTokenPath    string
	WorkspaceRoot        string
	HerdrSpawnScript     string
	StrataMaxConcurrent  int
	P4000MaxConcurrent   int
	CloudMaxConcurrent   int
	RunnerPollIntervalMs int

	// Run watchdog (runner mode). An agent that goes idle without calling
	// finish_run is nudged in its own session after IdleNudgeAfter, again
	// every NudgeInterval up to MaxNudges, then closed as unreported. One
	// stuck on an interactive dialog is closed after BlockedTimeout. A run
	// past its role's runtime is told to wrap up, then closed one
	// NudgeInterval later. A run re-adopted after a runner restart that has
	// already been idle for StaleAdoptIdle is closed at once.
	IdleNudgeAfter         time.Duration
	NudgeInterval          time.Duration
	MaxNudges              int
	BlockedTimeout         time.Duration
	WorkerMaxRuntime       time.Duration
	OrchestratorMaxRuntime time.Duration
	StaleAdoptIdle         time.Duration

	// Compaction on wake (INFRA-37-D). A parked pi run woken after a wait
	// longer than its model's cache_ttl, with at least WakeCompactMinTokens
	// of context, is sent `/pi-vcc keep:1` before the wake, and the runner
	// waits up to WakeCompactTimeout for pi to finish compacting.
	WakeCompactMinTokens int
	WakeCompactTimeout   time.Duration

	// Cold parking for long waits (INFRA-37-J). A warm-parked pi run that
	// waited at least ColdParkAfter, or that is over the warm cap of 6
	// parked processes, is compacted with `/pi-vcc keep:1`, exited and its
	// terminal removed; the worktree and pi session stay, and the wake
	// relaunches `pi --session <run id>`. Default 30m: the longest catalog
	// cache_ttl (DeepSeek), so a cold park at the time limit doesn't throw
	// away a hot prompt cache; the warm cap still cold-parks earlier under
	// memory pressure. The wait's timeout and the wake row do not change.
	ColdParkAfter time.Duration

	// Quota probes (internal/usage), posted to the server for model
	// selection. Off where the runner has no subscription logins.
	UsageProbeInterval time.Duration
	UsageProbes        bool

	// PR mergeability probe (INFRA-73): how often the runner asks GitHub
	// (gh, as shamrock-agents) which ticket PRs conflict with their base.
	// Off where the runner has no gh login.
	PRProbeInterval time.Duration
	PRProbes        bool

	// Failed GitHub webhook delivery recovery (INFRA-93-C): how often the
	// runner scans the repository hook's deliveries and executes the
	// server-scheduled redeliveries. It never reads the webhook secret; the
	// Projects server owns retry state and policy and only tells the runner
	// what to scan and redeliver.
	WebhookRecoveryInterval time.Duration
	WebhookRecovery         bool
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envBoolOr(k string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(k)))
	switch v {
	case "":
		return def
	case "1", "true", "on", "yes":
		return true
	case "0", "false", "off", "no":
		return false
	default:
		return def
	}
}

func envIntOr(k string, def int) int {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func envInt64Or(k string, def int64) int64 {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func envDurationOr(k string, def time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return def
	}
	return d
}

func envList(k string) []string {
	var out []string
	for _, p := range strings.Split(os.Getenv(k), ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func LoadServer() Config {
	return Config{
		UIListen:                   envOr("PROJECTS_UI_LISTEN", ":8080"),
		APIListen:                  envOr("PROJECTS_API_LISTEN", ":8081"),
		PublicURL:                  strings.TrimRight(envOr("PROJECTS_PUBLIC_URL", "https://project.shamrock.systems"), "/"),
		DatabaseURL:                os.Getenv("DATABASE_URL"),
		Issuer:                     strings.TrimRight(envOr("PROJECTS_ISSUER", "https://id.shamrock.systems/realms/shamrock"), "/"),
		KeycloakInternal:           strings.TrimRight(envOr("PROJECTS_KEYCLOAK_INTERNAL", "http://keycloak-service.keycloak.svc.cluster.local:8080"), "/"),
		ClientID:                   envOr("PROJECTS_CLIENT_ID", "projects"),
		ClientSecretFile:           envOr("PROJECTS_CLIENT_SECRET_FILE", "/run/oidc/clientSecret"),
		OperatorSub:                os.Getenv("PROJECTS_OPERATOR_SUB"),
		DiscordBotTokenFile:        os.Getenv("PROJECTS_DISCORD_BOT_TOKEN_FILE"),
		DiscordAppID:               envOr("PROJECTS_DISCORD_APP_ID", "1582674648691114139"),
		DiscordGuildID:             envOr("PROJECTS_DISCORD_GUILD_ID", "1090406981153591307"),
		DiscordActiveCategory:      envOr("PROJECTS_DISCORD_ACTIVE_CATEGORY_ID", "1582630696546082856"),
		DiscordOperatorRoleID:      envOr("PROJECTS_DISCORD_OPERATOR_ROLE_ID", "1582681391366152343"),
		DiscordOperatorIDs:         envList("PROJECTS_DISCORD_OPERATOR_IDS"),
		GitHubWebhookSecretFile:    os.Getenv("PROJECTS_GITHUB_WEBHOOK_SECRET_FILE"),
		GitHubOperatorLogin:        envOr("PROJECTS_GITHUB_OPERATOR_LOGIN", ""),
		WebhookRecoveryMaxAttempts: envIntOr("PROJECTS_WEBHOOK_RECOVERY_MAX_ATTEMPTS", 5),
		ArmAutoMerge:               envBoolOr("PROJECTS_ARM_AUTO_MERGE", false),
		StackedDispatch:            envBoolOr("PROJECTS_STACKED_DISPATCH", false),
		ModelCatalog:               os.Getenv("PROJECTS_MODEL_CATALOG"),

		CIAppID:             envInt64Or("PROJECTS_CI_APP_ID", 0),
		CIFailureConfirm:    envDurationOr("PROJECTS_CI_FAILURE_CONFIRM", 10*time.Minute),
		CINoChecksAfter:     envDurationOr("PROJECTS_CI_NO_CHECKS_AFTER", 15*time.Minute),
		CIBuildStuckAfter:   envDurationOr("PROJECTS_CI_BUILD_STUCK_AFTER", 30*time.Minute),
		CIEffectsStuckAfter: envDurationOr("PROJECTS_CI_EFFECTS_STUCK_AFTER", time.Hour),
		CIReconcileInterval: envDurationOr("PROJECTS_CI_RECONCILE_INTERVAL", 60*time.Second),
		CIHistoryRetention:  envDurationOr("PROJECTS_CI_HISTORY_RETENTION", 7*24*time.Hour),
		CIMaxRunsPerHead:    envIntOr("PROJECTS_CI_MAX_RUNS_PER_HEAD", 300),
		CIEventStaleAfter:   envDurationOr("PROJECTS_CI_EVENT_STALE_AFTER", 24*time.Hour),

		ReviewStaleAfter:             envDurationOr("PROJECTS_REVIEW_STALE_AFTER", 24*time.Hour),
		OrchestratorMaxDispatches:    envIntOr("PROJECTS_ORCHESTRATOR_MAX_DISPATCHES", 6),
		OrchestratorMaxConflictFixes: envIntOr("PROJECTS_ORCHESTRATOR_MAX_CONFLICT_FIXES", 2),
		ConflictSettleAfter:          envDurationOr("PROJECTS_CONFLICT_SETTLE_AFTER", 30*time.Minute),
		EventRetention:               EventRetentionFromEnv(),
	}
}

// EventRetentionFromEnv reads PROJECTS_EVENT_RETENTION (a Go duration such as
// 720h, or a number of days such as 7d or 30), defaulting to 30 days.
func EventRetentionFromEnv() time.Duration {
	const def = 30 * 24 * time.Hour
	v := strings.TrimSpace(os.Getenv("PROJECTS_EVENT_RETENTION"))
	if v == "" {
		return def
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	if days, ok := strings.CutSuffix(v, "d"); ok {
		if n, err := strconv.Atoi(days); err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour
		}
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * 24 * time.Hour
	}
	return def
}

func LoadRunner() Config {
	// Per-lane cap on concurrently active runs. The cloud lane (go:, pi:,
	// claude, agy) is subscriptions; the local GPU lanes stay at 1. herdr's
	// herdr-runner unit sets PROJECTS_LANE_CLOUD_MAX=8 so a burst of 8
	// dispatched cloud runs does not sit in `queued` (INFRA-65).
	return Config{
		ProjectsAPIURL:       strings.TrimRight(envOr("PROJECTS_API_URL", "http://projects.projects.svc.cluster.local:8081"), "/"),
		KeycloakTokenURL:     envOr("PROJECTS_KEYCLOAK_TOKEN_URL", "http://keycloak-service.keycloak.svc.cluster.local:8080/realms/shamrock/protocol/openid-connect/token"),
		KeycloakTokenPath:    envOr("PROJECTS_KEYCLOAK_TOKEN_PATH", "/var/run/secrets/keycloak/token"),
		WorkspaceRoot:        envOr("PROJECTS_WORKSPACE_ROOT", filepath.Join(os.Getenv("HOME"), "work", ".projects")),
		HerdrSpawnScript:     envOr("PROJECTS_HERDR_SPAWN_SCRIPT", "/home/shamrock/.pi/agent/skills/herdr-subagents/scripts/spawn.sh"),
		StrataMaxConcurrent:  envIntOr("PROJECTS_LANE_STRATA_MAX", 1),
		P4000MaxConcurrent:   envIntOr("PROJECTS_LANE_P4000_MAX", 1),
		CloudMaxConcurrent:   envIntOr("PROJECTS_LANE_CLOUD_MAX", 3),
		RunnerPollIntervalMs: envIntOr("PROJECTS_RUNNER_POLL_MS", 2000),

		// Workers may legitimately run a full day (long builds, waiting out
		// CI or review); parked time is already excluded from the cap. The
		// orchestrator pass stays short at 30m.
		IdleNudgeAfter:         envDurationOr("PROJECTS_RUN_IDLE_NUDGE_AFTER", 90*time.Second),
		NudgeInterval:          envDurationOr("PROJECTS_RUN_NUDGE_INTERVAL", 4*time.Minute),
		MaxNudges:              envIntOr("PROJECTS_RUN_MAX_NUDGES", 2),
		BlockedTimeout:         envDurationOr("PROJECTS_RUN_BLOCKED_TIMEOUT", 15*time.Minute),
		WorkerMaxRuntime:       envDurationOr("PROJECTS_RUN_WORKER_MAX", 24*time.Hour),
		OrchestratorMaxRuntime: envDurationOr("PROJECTS_RUN_ORCHESTRATOR_MAX", 30*time.Minute),
		StaleAdoptIdle:         envDurationOr("PROJECTS_RUN_STALE_ADOPT_IDLE", 30*time.Minute),

		WakeCompactMinTokens: envIntOr("PROJECTS_WAKE_COMPACT_MIN_TOKENS", 20000),
		WakeCompactTimeout:   envDurationOr("PROJECTS_WAKE_COMPACT_TIMEOUT", 60*time.Second),
		ColdParkAfter:        envDurationOr("PROJECTS_COLD_PARK_AFTER", 30*time.Minute),

		UsageProbeInterval: envDurationOr("PROJECTS_USAGE_PROBE_INTERVAL", 5*time.Minute),
		UsageProbes:        envOr("PROJECTS_USAGE_PROBES", "on") != "off",

		PRProbeInterval: envDurationOr("PROJECTS_PR_PROBE_INTERVAL", 10*time.Minute),
		PRProbes:        envOr("PROJECTS_PR_PROBES", "on") != "off",

		WebhookRecoveryInterval: envDurationOr("PROJECTS_WEBHOOK_RECOVERY_INTERVAL", 5*time.Minute),
		WebhookRecovery:         envOr("PROJECTS_WEBHOOK_RECOVERY", "on") != "off",
	}
}

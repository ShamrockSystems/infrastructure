package db

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"shamrock.systems/projects/internal/model"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

func Connect(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("pgxpool.New: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("db ping: %w", err)
	}
	return pool, nil
}

func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)

	for _, name := range names {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=$1)`, name).Scan(&exists); err != nil {
			return err
		}
		if exists {
			continue
		}
		sqlBytes, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := pool.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("apply migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations(version) VALUES ($1)`, name); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

// EnsureAppSecret returns a persistent 32-byte secret stored in app_secrets.
func EnsureAppSecret(ctx context.Context, pool *pgxpool.Pool, name string) ([]byte, error) {
	var val []byte
	err := pool.QueryRow(ctx, `SELECT value FROM app_secrets WHERE name=$1`, name).Scan(&val)
	if err == nil && len(val) >= 32 {
		return val, nil
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO app_secrets(name, value) VALUES ($1, $2)
		ON CONFLICT (name) DO NOTHING
	`, name, buf)
	if err != nil {
		return nil, err
	}
	if err := pool.QueryRow(ctx, `SELECT value FROM app_secrets WHERE name=$1`, name).Scan(&val); err != nil {
		return nil, err
	}
	return val, nil
}

type SeedConfig struct {
	Issuer          string
	OperatorSub     string
	OperatorDiscord string
}

func SeedDefaults(ctx context.Context, pool *pgxpool.Pool, cfg SeedConfig) error {
	roles := defaultVirtualRoles()
	for _, r := range roles {
		caps, _ := json.Marshal(r.Capabilities)
		createStatuses, _ := json.Marshal(r.AllowedCreateStatuses)
		transitions, _ := json.Marshal(r.AllowedTransitions)
		if _, err := pool.Exec(ctx, `
			INSERT INTO virtual_roles (
				name, description, capabilities, allowed_create_statuses, allowed_transitions,
				require_swarm_eligible, require_pr_for_review, max_ttl_seconds, ping_cooldown_seconds, special
			) VALUES ($1, $2, $3::jsonb, $4::jsonb, $5::jsonb, $6, $7, $8, $9, $10)
			ON CONFLICT (name) DO UPDATE SET
				description = EXCLUDED.description,
				capabilities = EXCLUDED.capabilities,
				allowed_create_statuses = EXCLUDED.allowed_create_statuses,
				allowed_transitions = EXCLUDED.allowed_transitions,
				require_swarm_eligible = EXCLUDED.require_swarm_eligible,
				require_pr_for_review = EXCLUDED.require_pr_for_review,
				max_ttl_seconds = EXCLUDED.max_ttl_seconds,
				ping_cooldown_seconds = EXCLUDED.ping_cooldown_seconds,
				special = EXCLUDED.special
		`, r.Name, r.Description, string(caps), string(createStatuses), string(transitions),
			r.RequireSwarmEligible, r.RequirePRForReview, r.MaxTTLSeconds, r.PingCooldownSeconds, r.Special); err != nil {
			return fmt.Errorf("seed role %s: %w", r.Name, err)
		}
	}

	if cfg.Issuer != "" && cfg.OperatorSub != "" {
		var opID string
		if err := pool.QueryRow(ctx, `
			INSERT INTO principals (kind, issuer, subject, azp, discord_actor_id, display_name, trust_tier)
			VALUES ('human', $1, $2, '', $3, 'Operator', 'operator')
			ON CONFLICT (issuer, subject) DO UPDATE SET
				discord_actor_id = CASE WHEN EXCLUDED.discord_actor_id <> '' THEN EXCLUDED.discord_actor_id ELSE principals.discord_actor_id END
			RETURNING id
		`, cfg.Issuer, cfg.OperatorSub, cfg.OperatorDiscord).Scan(&opID); err != nil {
			return fmt.Errorf("seed operator principal: %w", err)
		}
		for _, roleName := range []string{"operator", "budgeter"} {
			if _, err := pool.Exec(ctx, `
				INSERT INTO principal_role_bindings (principal_id, role_name, project_id)
				VALUES ($1, $2, NULL)
				ON CONFLICT DO NOTHING
			`, opID, roleName); err != nil {
				return err
			}
		}
	}

	if cfg.Issuer != "" {
		// Built-in cluster workload identities.
		workloads := []struct {
			sub   string
			azp   string
			name  string
			roles []string
		}{
			{
				sub:   "workload:herdr",
				azp:   "herdr",
				name:  "herdr VM",
				roles: []string{"orchestrator", "worker", "reviewer", "cve-triage"},
			},
			{
				sub:   "workload:cve-scanner",
				azp:   "cve-scanner",
				name:  "CVE Scanner CronJob",
				roles: []string{"cve-triage"},
			},
		}
		for _, w := range workloads {
			var pid string
			if err := pool.QueryRow(ctx, `
				INSERT INTO principals (kind, issuer, subject, azp, display_name, trust_tier)
				VALUES ('workload', $1, $2, $3, $4, 'internal')
				ON CONFLICT (issuer, subject) DO UPDATE SET azp = EXCLUDED.azp
				RETURNING id
			`, cfg.Issuer, w.sub, w.azp, w.name).Scan(&pid); err != nil {
				return fmt.Errorf("seed workload %s: %w", w.azp, err)
			}
			for _, role := range w.roles {
				if _, err := pool.Exec(ctx, `
					INSERT INTO principal_role_bindings (principal_id, role_name, project_id)
					VALUES ($1, $2, NULL)
					ON CONFLICT DO NOTHING
				`, pid, role); err != nil {
					return err
				}
			}
		}
	}

	// Seed default infrastructure project & starter schedules once if no projects exist.
	var projCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM projects`).Scan(&projCount); err != nil {
		return err
	}
	if projCount == 0 {
		var projID string
		if err := pool.QueryRow(ctx, `
			INSERT INTO projects (slug, key_prefix, name, description, repo_url)
			VALUES ('infrastructure', 'INFRA', 'Shamrock Infrastructure', 'Estate NixOS hosts, hellebore cluster, networking, and automation.',
			        'https://github.com/ShamrockSystems/infrastructure.git')
			RETURNING id
		`).Scan(&projID); err != nil {
			return err
		}
		nth, _ := json.Marshal(model.NthWeekday{Weekday: 2, Nth: 2})
		if _, err := pool.Exec(ctx, `
			INSERT INTO schedules (project_id, name, cron_expr, nth_weekday, timezone, target_kind, assumed_role, backend, prompt_template, overlap_policy, enabled)
			VALUES (
				$1,
				'patch-tuesday-flake-bump',
				'0 9 * * *',
				$2::jsonb,
				'America/New_York',
				'herdr_run',
				'worker',
				'qwen:low',
				'Run weekly Patch Tuesday flake bump in /home/shamrock/work/infrastructure: create topic branch, run nix flake update, verify nix flake check, create/update tracking ticket in project infrastructure, and open a PR as shamrock-agents[bot]. Never push to main or merge.',
				'forbid',
				false
			)
			ON CONFLICT (project_id, name) DO NOTHING
		`, projID, string(nth)); err != nil {
			return err
		}
	}
	return nil
}

func defaultVirtualRoles() []model.VirtualRole {
	allTrans := func() []model.TransitionRule {
		var out []model.TransitionRule
		for _, f := range model.AllStatuses {
			for _, t := range model.AllStatuses {
				if f != t {
					out = append(out, model.TransitionRule{From: f, To: t})
				}
			}
		}
		return out
	}()

	return []model.VirtualRole{
		{
			Name:        "operator",
			Description: "Human operator with full project, board, schedule, Discord, and herdr control.",
			Capabilities: []string{
				model.CapProjectManage,
				model.CapScheduleManage,
				model.CapEpicManage,
				model.CapTicketCreate,
				model.CapTicketEdit,
				model.CapTicketTransition,
				model.CapTicketCloseDone,
				model.CapTicketClaim,
				model.CapRunDispatch,
				model.CapRunStop,
				model.CapDiscordPost,
				model.CapDiscordPing,
				model.CapHerdrSteer,
			},
			AllowedCreateStatuses: model.AllStatuses,
			AllowedTransitions:    allTrans,
			MaxTTLSeconds:         43200,
			PingCooldownSeconds:   0,
		},
		{
			// Additive role: never a session's primary role and refused by
			// STS; its capability is added to a human's primary role when
			// bound globally. Budget is global, so project bindings are put
			// on this role at the API instead.
			Name:        "budgeter",
			Description: "Additive budget role: may grant or revoke the budget role and manage model budget settings.",
			Capabilities: []string{
				model.CapBudgetManage,
			},
			Special:             true,
			MaxTTLSeconds:       43200,
			PingCooldownSeconds: 0,
		},
		{
			Name:        "orchestrator",
			Description: "Triage and orchestration role for scanning Ready queues and dispatching herdr sessions.",
			Capabilities: []string{
				model.CapEpicManage,
				model.CapTicketCreate,
				model.CapTicketEdit,
				model.CapTicketTransition,
				model.CapTicketClaim,
				model.CapRunDispatch,
				model.CapRunStop,
				model.CapDiscordPost,
				model.CapDiscordPing,
			},
			AllowedCreateStatuses: []model.TicketStatus{model.StatusTriage, model.StatusBacklog, model.StatusReady},
			AllowedTransitions: []model.TransitionRule{
				{From: model.StatusTriage, To: model.StatusBacklog},
				{From: model.StatusTriage, To: model.StatusReady},
				{From: model.StatusTriage, To: model.StatusWontFix},
				{From: model.StatusBacklog, To: model.StatusReady},
				{From: model.StatusReady, To: model.StatusBacklog},
				{From: model.StatusBlocked, To: model.StatusReady},
				{From: model.StatusInReview, To: model.StatusReady},
			},
			MaxTTLSeconds:       7200,
			PingCooldownSeconds: 300,
		},
		{
			Name:        "worker",
			Description: "Coding-agent worker role for claiming tickets, working branches, opening PRs, and paging on grants/blockers.",
			Capabilities: []string{
				model.CapTicketCreate,
				model.CapTicketEdit,
				model.CapTicketTransition,
				model.CapTicketClaim,
				model.CapDiscordPost,
				model.CapDiscordPing,
			},
			AllowedCreateStatuses: []model.TicketStatus{model.StatusTriage, model.StatusBacklog},
			AllowedTransitions: []model.TransitionRule{
				{From: model.StatusReady, To: model.StatusInProgress},
				{From: model.StatusInProgress, To: model.StatusInReview},
				{From: model.StatusInProgress, To: model.StatusBlocked},
				{From: model.StatusBlocked, To: model.StatusInProgress},
				{From: model.StatusInProgress, To: model.StatusReady},
			},
			RequirePRForReview:  true,
			MaxTTLSeconds:       14400,
			PingCooldownSeconds: 300,
		},
		{
			// Reviews a PR and reports a verdict (finish_run). It comments
			// on the PR through gh; approving and merging stay the
			// operator's. finish_run applies the verdict to the ticket.
			Name:        "reviewer",
			Description: "Review agent: reads a ticket's pull request, comments on it, and reports a verdict; never approves, merges or pushes.",
			Capabilities: []string{
				model.CapDiscordPost,
				model.CapDiscordPing,
			},
			MaxTTLSeconds:       7200,
			PingCooldownSeconds: 300,
		},
		{
			Name:        "cve-triage",
			Description: "Restricted scanner role that can only file/update CVE tickets in Triage and post status notes.",
			Capabilities: []string{
				model.CapTicketCreate,
				model.CapTicketEdit,
				model.CapDiscordPost,
			},
			AllowedCreateStatuses: []model.TicketStatus{model.StatusTriage},
			AllowedTransitions:    nil,
			MaxTTLSeconds:         1800,
			PingCooldownSeconds:   0,
		},
		{
			Name:        "foreign-contributor",
			Description: "External agent swarm role: can file triage tickets, claim swarm-eligible tickets, comment, and submit PRs for review.",
			Capabilities: []string{
				model.CapTicketCreate,
				model.CapTicketEdit,
				model.CapTicketTransition,
				model.CapTicketClaim,
				model.CapDiscordPost,
			},
			AllowedCreateStatuses: []model.TicketStatus{model.StatusTriage},
			AllowedTransitions: []model.TransitionRule{
				{From: model.StatusReady, To: model.StatusInProgress},
				{From: model.StatusInProgress, To: model.StatusInReview},
				{From: model.StatusInProgress, To: model.StatusBlocked},
				{From: model.StatusBlocked, To: model.StatusInProgress},
			},
			RequireSwarmEligible: true,
			RequirePRForReview:   true,
			MaxTTLSeconds:        3600,
			PingCooldownSeconds:  0,
		},
	}
}

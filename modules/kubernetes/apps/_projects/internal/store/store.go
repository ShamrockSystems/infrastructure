package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

var (
	ErrNotFound         = errors.New("not found")
	ErrConflict         = errors.New("conflict")
	ErrActivityTooLarge = errors.New("activity snapshot exceeds 32 KiB")
)

type Store struct {
	pool *pgxpool.Pool

	runsChangedMu sync.RWMutex
	runsChanged   func()

	ticketsChangedMu sync.RWMutex
	ticketsChanged   func(ticketID string)

	projectsChangedMu sync.RWMutex
	projectsChanged   func(projectID string)

	ticketNoteMu sync.RWMutex
	ticketNote   func(ctx context.Context, ticketID, ticketKey, content string)

	// StackedDispatch enables opting ticket_dependencies edges into stacked
	// dispatch (PROJECTS_STACKED_DISPATCH, default false). Unstacking stays
	// allowed when false for clean rollback.
	StackedDispatch bool

	// CI-main ticket caps (INFRA-71-C); zero uses the defaults in
	// ci_tickets.go (3 per rolling 24h, 7-day wontfix coverage, 1 per
	// orchestrator pass).
	MaxCIMainPer24h       int
	CIMainWontfixCoverage time.Duration
	MaxCIPerPass          int
}

// querier is what the shared query helpers need from *pgxpool.Pool and pgx.Tx,
// so the same SQL runs inside or outside a transaction.
type querier interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// SetRunsChangedHook installs a callback run after any run is created or
// changes status (the Discord bot uses it to refresh its presence from live
// state). It must return quickly: it is called on the database call path.
// Pass nil to clear it.
func (s *Store) SetRunsChangedHook(fn func()) {
	s.runsChangedMu.Lock()
	s.runsChanged = fn
	s.runsChangedMu.Unlock()
}

func (s *Store) notifyRunsChanged() {
	s.runsChangedMu.RLock()
	fn := s.runsChanged
	s.runsChangedMu.RUnlock()
	if fn != nil {
		fn()
	}
}

// SetTicketsChangedHook installs a callback run with the ticket's id after a
// ticket is created, transitioned or updated and the transaction committed
// (the Discord bot uses it to reconcile the ticket's thread). Like
// SetRunsChangedHook it must return quickly: it is called on the database
// call path. Pass nil to clear it.
func (s *Store) SetTicketsChangedHook(fn func(ticketID string)) {
	s.ticketsChangedMu.Lock()
	s.ticketsChanged = fn
	s.ticketsChangedMu.Unlock()
}

func (s *Store) notifyTicketsChanged(ticketID string) {
	s.ticketsChangedMu.RLock()
	fn := s.ticketsChanged
	s.ticketsChangedMu.RUnlock()
	if fn != nil {
		fn(ticketID)
	}
}

// SetProjectsChangedHook installs a callback run with the project's id after
// a project is created or archived (the Discord bot ensures its board
// channel, or makes an archived project's board read-only). It must return
// quickly. Pass nil to clear it.
func (s *Store) SetProjectsChangedHook(fn func(projectID string)) {
	s.projectsChangedMu.Lock()
	s.projectsChanged = fn
	s.projectsChangedMu.Unlock()
}

func (s *Store) notifyProjectsChanged(projectID string) {
	s.projectsChangedMu.RLock()
	fn := s.projectsChanged
	s.projectsChangedMu.RUnlock()
	if fn != nil {
		fn(projectID)
	}
}

// SetTicketNoteHook installs a callback used to post server-generated thread
// notes (such as stacked-dependency lifecycle notices) after transaction
// commit. When nil, notices are appended directly to channel_messages.
func (s *Store) SetTicketNoteHook(fn func(ctx context.Context, ticketID, ticketKey, content string)) {
	s.ticketNoteMu.Lock()
	s.ticketNote = fn
	s.ticketNoteMu.Unlock()
}

// ── Principals & Roles ───────────────────────────────────────────────────────

func (s *Store) ResolveWorkloadPrincipal(ctx context.Context, issuer, subject, azp string) (model.Principal, error) {
	var p model.Principal
	err := s.pool.QueryRow(ctx, `
		SELECT id, kind, issuer, subject, azp, discord_actor_id, display_name, trust_tier, created_at
		FROM principals
		WHERE issuer = $1 AND kind = 'workload' AND (subject = $2 OR ($3 <> '' AND azp = $3))
		ORDER BY (subject = $2) DESC
		LIMIT 1
	`, issuer, subject, azp).Scan(&p.ID, &p.Kind, &p.Issuer, &p.Subject, &p.Azp, &p.DiscordActorID, &p.DisplayName, &p.TrustTier, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Principal{}, ErrNotFound
	}
	return p, err
}

func (s *Store) GetPrincipalByID(ctx context.Context, id string) (model.Principal, error) {
	var p model.Principal
	err := s.pool.QueryRow(ctx, `
		SELECT id, kind, issuer, subject, azp, discord_actor_id, display_name, trust_tier, created_at
		FROM principals WHERE id = $1
	`, id).Scan(&p.ID, &p.Kind, &p.Issuer, &p.Subject, &p.Azp, &p.DiscordActorID, &p.DisplayName, &p.TrustTier, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Principal{}, ErrNotFound
	}
	return p, err
}

func (s *Store) GetPrincipalByDiscordID(ctx context.Context, discordID string) (model.Principal, error) {
	var p model.Principal
	err := s.pool.QueryRow(ctx, `
		SELECT id, kind, issuer, subject, azp, discord_actor_id, display_name, trust_tier, created_at
		FROM principals WHERE discord_actor_id = $1 LIMIT 1
	`, discordID).Scan(&p.ID, &p.Kind, &p.Issuer, &p.Subject, &p.Azp, &p.DiscordActorID, &p.DisplayName, &p.TrustTier, &p.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Principal{}, ErrNotFound
	}
	return p, err
}

func (s *Store) UpsertHumanPrincipal(ctx context.Context, issuer, subject, displayName string) (model.Principal, error) {
	var p model.Principal
	err := s.pool.QueryRow(ctx, `
		INSERT INTO principals (kind, issuer, subject, display_name, trust_tier)
		VALUES ('human', $1, $2, $3, 'internal')
		ON CONFLICT (issuer, subject) DO UPDATE SET
			display_name = CASE WHEN EXCLUDED.display_name <> '' THEN EXCLUDED.display_name ELSE principals.display_name END
		RETURNING id, kind, issuer, subject, azp, discord_actor_id, display_name, trust_tier, created_at
	`, issuer, subject, displayName).Scan(&p.ID, &p.Kind, &p.Issuer, &p.Subject, &p.Azp, &p.DiscordActorID, &p.DisplayName, &p.TrustTier, &p.CreatedAt)
	return p, err
}

func (s *Store) ListPrincipals(ctx context.Context) ([]model.Principal, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, kind, issuer, subject, azp, discord_actor_id, display_name, trust_tier, created_at
		FROM principals ORDER BY trust_tier, display_name
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Principal
	for rows.Next() {
		var p model.Principal
		if err := rows.Scan(&p.ID, &p.Kind, &p.Issuer, &p.Subject, &p.Azp, &p.DiscordActorID, &p.DisplayName, &p.TrustTier, &p.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) CreatePrincipal(ctx context.Context, p model.Principal) (model.Principal, error) {
	err := s.pool.QueryRow(ctx, `
		INSERT INTO principals (kind, issuer, subject, azp, discord_actor_id, display_name, trust_tier)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, created_at
	`, p.Kind, p.Issuer, p.Subject, p.Azp, p.DiscordActorID, p.DisplayName, p.TrustTier).Scan(&p.ID, &p.CreatedAt)
	return p, err
}

func (s *Store) BindPrincipalRole(ctx context.Context, principalID, roleName string, projectID *string) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO principal_role_bindings (principal_id, role_name, project_id)
		VALUES ($1, $2, $3)
		ON CONFLICT DO NOTHING
	`, principalID, roleName, projectID)
	return err
}

func (s *Store) ListRoleBindings(ctx context.Context) ([]model.PrincipalRoleBinding, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, principal_id, role_name, project_id, created_at FROM principal_role_bindings ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.PrincipalRoleBinding
	for rows.Next() {
		var b model.PrincipalRoleBinding
		if err := rows.Scan(&b.ID, &b.PrincipalID, &b.RoleName, &b.ProjectID, &b.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanVirtualRole(row rowScanner) (model.VirtualRole, error) {
	var r model.VirtualRole
	var caps, createSt, trans []byte
	if err := row.Scan(&r.Name, &r.Description, &caps, &createSt, &trans,
		&r.RequireSwarmEligible, &r.RequirePRForReview, &r.MaxTTLSeconds, &r.PingCooldownSeconds, &r.Special); err != nil {
		return model.VirtualRole{}, err
	}
	_ = json.Unmarshal(caps, &r.Capabilities)
	_ = json.Unmarshal(createSt, &r.AllowedCreateStatuses)
	_ = json.Unmarshal(trans, &r.AllowedTransitions)
	return r, nil
}

func (s *Store) GetVirtualRole(ctx context.Context, name string) (model.VirtualRole, error) {
	r, err := scanVirtualRole(s.pool.QueryRow(ctx, `
		SELECT name, description, capabilities, allowed_create_statuses, allowed_transitions,
		       require_swarm_eligible, require_pr_for_review, max_ttl_seconds, ping_cooldown_seconds, special
		FROM virtual_roles WHERE name = $1
	`, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return model.VirtualRole{}, ErrNotFound
	}
	return r, err
}

// ListGlobalSpecialRoles returns the special roles bound globally to a
// principal. Their capabilities are additive: the web session unions them
// into the caller's primary role, and they are never assumed via STS.
func (s *Store) ListGlobalSpecialRoles(ctx context.Context, principalID string) ([]model.VirtualRole, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT vr.name, vr.description, vr.capabilities, vr.allowed_create_statuses, vr.allowed_transitions,
		       vr.require_swarm_eligible, vr.require_pr_for_review, vr.max_ttl_seconds, vr.ping_cooldown_seconds, vr.special
		FROM principal_role_bindings b
		JOIN virtual_roles vr ON vr.name = b.role_name
		WHERE b.principal_id = $1 AND b.project_id IS NULL AND vr.special
		ORDER BY vr.name
	`, principalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.VirtualRole{}
	for rows.Next() {
		r, err := scanVirtualRole(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) ListVirtualRoles(ctx context.Context) ([]model.VirtualRole, error) {
	rows, err := s.pool.Query(ctx, `SELECT name FROM virtual_roles ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		names = append(names, n)
	}
	var out []model.VirtualRole
	for _, n := range names {
		r, err := s.GetVirtualRole(ctx, n)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *Store) CanAssumeRole(ctx context.Context, principalID, roleName string, projectSlugs []string) (bool, error) {
	var global bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM principal_role_bindings b
			JOIN virtual_roles vr ON vr.name = b.role_name
			WHERE b.principal_id = $1 AND b.role_name = $2 AND b.project_id IS NULL AND NOT vr.special
		)
	`, principalID, roleName).Scan(&global); err != nil {
		return false, err
	}
	if global {
		return true, nil
	}
	if len(projectSlugs) == 0 {
		return false, nil
	}
	var count int
	if err := s.pool.QueryRow(ctx, `
		SELECT count(DISTINCT p.slug)
		FROM principal_role_bindings b
		JOIN virtual_roles vr ON vr.name = b.role_name AND NOT vr.special
		JOIN projects p ON p.id = b.project_id
		WHERE b.principal_id = $1 AND b.role_name = $2 AND p.slug = ANY($3)
	`, principalID, roleName, projectSlugs).Scan(&count); err != nil {
		return false, err
	}
	return count == len(projectSlugs), nil
}

func (s *Store) HighestHumanRole(ctx context.Context, principalID string) (model.VirtualRole, error) {
	var roleName string
	err := s.pool.QueryRow(ctx, `
		SELECT b.role_name
		FROM principal_role_bindings b
		JOIN virtual_roles vr ON vr.name = b.role_name
		WHERE b.principal_id = $1 AND b.project_id IS NULL AND NOT vr.special
		ORDER BY CASE b.role_name
			WHEN 'operator' THEN 1
			WHEN 'orchestrator' THEN 2
			WHEN 'worker' THEN 3
			ELSE 10
		END
		LIMIT 1
	`, principalID).Scan(&roleName)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.VirtualRole{}, ErrNotFound
	}
	if err != nil {
		return model.VirtualRole{}, err
	}
	return s.GetVirtualRole(ctx, roleName)
}

func (s *Store) CreateSTSSession(ctx context.Context, sess model.STSSession) (model.STSSession, error) {
	scopeJSON, _ := json.Marshal(sess.ProjectScope)
	err := s.pool.QueryRow(ctx, `
		INSERT INTO sts_sessions (principal_id, assumed_role, project_scope, session_ref, expires_at)
		VALUES ($1, $2, $3::jsonb, $4, $5)
		RETURNING id, created_at
	`, sess.PrincipalID, sess.AssumedRole, string(scopeJSON), sess.SessionRef, sess.ExpiresAt).Scan(&sess.ID, &sess.CreatedAt)
	return sess, err
}

func (s *Store) GetActiveSTSSession(ctx context.Context, id string) (model.STSSession, error) {
	var sess model.STSSession
	var scope []byte
	err := s.pool.QueryRow(ctx, `
		SELECT id, principal_id, assumed_role, project_scope, session_ref, expires_at, revoked_at, created_at
		FROM sts_sessions
		WHERE id = $1 AND revoked_at IS NULL AND expires_at > now()
	`, id).Scan(&sess.ID, &sess.PrincipalID, &sess.AssumedRole, &scope, &sess.SessionRef, &sess.ExpiresAt, &sess.RevokedAt, &sess.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.STSSession{}, ErrNotFound
	}
	if err != nil {
		return model.STSSession{}, err
	}
	_ = json.Unmarshal(scope, &sess.ProjectScope)
	return sess, nil
}

// ── Projects & Epics ─────────────────────────────────────────────────────────

func (s *Store) ListProjects(ctx context.Context, includeArchived bool) ([]model.Project, error) {
	q := `
		SELECT p.id, p.slug, p.key_prefix, p.name, p.description,
		       p.orchestrator_backend, p.orchestrator_prompt, p.orchestration_mode, p.event_rules, p.repo_url, p.base_branch,
		       p.next_ticket_number, p.created_by, p.archived_at, p.created_at,
		       COALESCE(cb.discord_channel_id, '')
		FROM projects p
		LEFT JOIN channel_bindings cb ON cb.owner_type='project' AND cb.owner_id=p.id AND cb.state='active' AND cb.kind='channel'
	`
	if !includeArchived {
		q += ` WHERE p.archived_at IS NULL `
	}
	q += ` ORDER BY p.created_at ASC`
	rows, err := s.pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Project
	for rows.Next() {
		var p model.Project
		if err := rows.Scan(&p.ID, &p.Slug, &p.KeyPrefix, &p.Name, &p.Description,
			&p.OrchestratorBackend, &p.OrchestratorPrompt, &p.OrchestrationMode, &p.EventRules, &p.RepoURL, &p.BaseBranch,
			&p.NextTicketNumber, &p.CreatedBy, &p.ArchivedAt, &p.CreatedAt, &p.DiscordChannelID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) GetProjectBySlug(ctx context.Context, slug string) (model.Project, error) {
	var p model.Project
	err := s.pool.QueryRow(ctx, `
		SELECT p.id, p.slug, p.key_prefix, p.name, p.description,
		       p.orchestrator_backend, p.orchestrator_prompt, p.orchestration_mode, p.event_rules, p.repo_url, p.base_branch,
		       p.next_ticket_number, p.created_by, p.archived_at, p.created_at,
		       COALESCE(cb.discord_channel_id, '')
		FROM projects p
		LEFT JOIN channel_bindings cb ON cb.owner_type='project' AND cb.owner_id=p.id AND cb.state='active' AND cb.kind='channel'
		WHERE p.slug = $1
	`, slug).Scan(&p.ID, &p.Slug, &p.KeyPrefix, &p.Name, &p.Description,
		&p.OrchestratorBackend, &p.OrchestratorPrompt, &p.OrchestrationMode, &p.EventRules, &p.RepoURL, &p.BaseBranch,
		&p.NextTicketNumber, &p.CreatedBy, &p.ArchivedAt, &p.CreatedAt, &p.DiscordChannelID)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Project{}, ErrNotFound
	}
	return p, err
}

func (s *Store) GetProjectByID(ctx context.Context, id string) (model.Project, error) {
	var p model.Project
	err := s.pool.QueryRow(ctx, `
		SELECT p.id, p.slug, p.key_prefix, p.name, p.description,
		       p.orchestrator_backend, p.orchestrator_prompt, p.orchestration_mode, p.event_rules, p.repo_url, p.base_branch,
		       p.next_ticket_number, p.created_by, p.archived_at, p.created_at,
		       COALESCE(cb.discord_channel_id, '')
		FROM projects p
		LEFT JOIN channel_bindings cb ON cb.owner_type='project' AND cb.owner_id=p.id AND cb.state='active' AND cb.kind='channel'
		WHERE p.id = $1
	`, id).Scan(&p.ID, &p.Slug, &p.KeyPrefix, &p.Name, &p.Description,
		&p.OrchestratorBackend, &p.OrchestratorPrompt, &p.OrchestrationMode, &p.EventRules, &p.RepoURL, &p.BaseBranch,
		&p.NextTicketNumber, &p.CreatedBy, &p.ArchivedAt, &p.CreatedAt, &p.DiscordChannelID)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Project{}, ErrNotFound
	}
	return p, err
}

func (s *Store) CreateProject(ctx context.Context, slug, keyPrefix, name, desc string, createdBy *string, orchBackend, orchPrompt string) (model.Project, error) {
	var p model.Project
	err := s.pool.QueryRow(ctx, `
		INSERT INTO projects (slug, key_prefix, name, description, orchestrator_backend, orchestrator_prompt, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, slug, key_prefix, name, description, orchestrator_backend, orchestrator_prompt, orchestration_mode, event_rules, repo_url, base_branch, next_ticket_number, created_by, archived_at, created_at
	`, strings.ToLower(slug), strings.ToUpper(keyPrefix), name, desc, orchBackend, orchPrompt, createdBy).Scan(
		&p.ID, &p.Slug, &p.KeyPrefix, &p.Name, &p.Description,
		&p.OrchestratorBackend, &p.OrchestratorPrompt, &p.OrchestrationMode, &p.EventRules, &p.RepoURL, &p.BaseBranch,
		&p.NextTicketNumber, &p.CreatedBy, &p.ArchivedAt, &p.CreatedAt,
	)
	if err == nil {
		s.notifyProjectsChanged(p.ID)
	}
	return p, err
}

// UpdateProjectParams: nil fields are left alone.
type UpdateProjectParams struct {
	Name, Description                       *string
	OrchestratorBackend, OrchestratorPrompt *string
	OrchestrationMode                       *string
	EventRules                              *[]string
	RepoURL, BaseBranch                     *string
}

func (s *Store) UpdateProject(ctx context.Context, slug string, p UpdateProjectParams) (model.Project, error) {
	if p.OrchestrationMode != nil {
		mode := strings.TrimSpace(*p.OrchestrationMode)
		if !model.ValidOrchestrationMode(mode) {
			return model.Project{}, fmt.Errorf("invalid orchestration_mode %q: want %s, %s or %s", mode, model.OrchestrationModeScheduled, model.OrchestrationModeReactive, model.OrchestrationModeResident)
		}
		p.OrchestrationMode = &mode
	}
	var rulesArg any
	if p.EventRules != nil {
		rules, err := model.NormalizeEventRules(*p.EventRules)
		if err != nil {
			return model.Project{}, err
		}
		p.EventRules = &rules
		rulesArg = rules
	}
	res, err := s.pool.Exec(ctx, `
		UPDATE projects
		SET name = COALESCE($2, name),
		    description = COALESCE($3, description),
		    orchestrator_backend = COALESCE($4, orchestrator_backend),
		    orchestrator_prompt = COALESCE($5, orchestrator_prompt),
		    orchestration_mode = COALESCE($6, orchestration_mode),
		    repo_url = COALESCE($7, repo_url),
		    base_branch = COALESCE($8, base_branch),
		    event_rules = COALESCE($9::text[], event_rules)
		WHERE slug = $1
	`, slug, p.Name, p.Description, p.OrchestratorBackend, p.OrchestratorPrompt, p.OrchestrationMode, p.RepoURL, p.BaseBranch, rulesArg)
	if err != nil {
		return model.Project{}, err
	}
	if res.RowsAffected() == 0 {
		return model.Project{}, ErrNotFound
	}
	if p.OrchestrationMode != nil && *p.OrchestrationMode == model.OrchestrationModeScheduled {
		if _, err := s.pool.Exec(ctx, `
			DELETE FROM orchestration_pending
			WHERE project_id = (SELECT id FROM projects WHERE slug = $1)
		`, slug); err != nil {
			return model.Project{}, err
		}
	}
	return s.GetProjectBySlug(ctx, slug)
}

func (s *Store) ArchiveProject(ctx context.Context, slug string) (model.Project, error) {
	var p model.Project
	err := s.pool.QueryRow(ctx, `
		UPDATE projects SET archived_at = COALESCE(archived_at, now())
		WHERE slug = $1
		RETURNING id, slug, key_prefix, name, description, orchestrator_backend, orchestrator_prompt, orchestration_mode, event_rules, repo_url, base_branch, next_ticket_number, created_by, archived_at, created_at
	`, slug).Scan(
		&p.ID, &p.Slug, &p.KeyPrefix, &p.Name, &p.Description,
		&p.OrchestratorBackend, &p.OrchestratorPrompt, &p.OrchestrationMode, &p.EventRules, &p.RepoURL, &p.BaseBranch,
		&p.NextTicketNumber, &p.CreatedBy, &p.ArchivedAt, &p.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Project{}, ErrNotFound
	}
	if err == nil {
		s.notifyProjectsChanged(p.ID)
	}
	return p, err
}

func (s *Store) ListEpics(ctx context.Context, projectID string) ([]model.Epic, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT e.id, e.project_id, e.slug, e.title, e.description, e.status, e.created_by, e.closed_at, e.created_at
		FROM epics e
		WHERE e.project_id = $1
		ORDER BY e.created_at DESC
	`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Epic
	for rows.Next() {
		var e model.Epic
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.Slug, &e.Title, &e.Description, &e.Status, &e.CreatedBy, &e.ClosedAt, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) GetEpic(ctx context.Context, id string) (model.Epic, error) {
	var e model.Epic
	err := s.pool.QueryRow(ctx, `
		SELECT e.id, e.project_id, e.slug, e.title, e.description, e.status, e.created_by, e.closed_at, e.created_at
		FROM epics e
		WHERE e.id = $1
	`, id).Scan(&e.ID, &e.ProjectID, &e.Slug, &e.Title, &e.Description, &e.Status, &e.CreatedBy, &e.ClosedAt, &e.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Epic{}, ErrNotFound
	}
	return e, err
}

func (s *Store) CreateEpic(ctx context.Context, projectID, slug, title, desc string, createdBy *string) (model.Epic, error) {
	var e model.Epic
	err := s.pool.QueryRow(ctx, `
		INSERT INTO epics (project_id, slug, title, description, created_by)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING id, project_id, slug, title, description, status, created_by, closed_at, created_at
	`, projectID, strings.ToLower(slug), title, desc, createdBy).Scan(
		&e.ID, &e.ProjectID, &e.Slug, &e.Title, &e.Description, &e.Status, &e.CreatedBy, &e.ClosedAt, &e.CreatedAt,
	)
	return e, err
}

func (s *Store) CloseEpic(ctx context.Context, epicID string) (model.Epic, error) {
	var e model.Epic
	err := s.pool.QueryRow(ctx, `
		UPDATE epics SET status = 'closed', closed_at = COALESCE(closed_at, now())
		WHERE id = $1
		RETURNING id, project_id, slug, title, description, status, created_by, closed_at, created_at
	`, epicID).Scan(
		&e.ID, &e.ProjectID, &e.Slug, &e.Title, &e.Description, &e.Status, &e.CreatedBy, &e.ClosedAt, &e.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Epic{}, ErrNotFound
	}
	return e, err
}

// ── Tickets & Leases ─────────────────────────────────────────────────────────

type CreateTicketParams struct {
	ProjectID   string
	EpicID      *string
	Title       string
	BodyMD      string
	Status      model.TicketStatus
	Priority    string
	Labels      []string
	SourceTrust model.TrustTier
	CreatedBy   *string
	AssumedRole string
	// ParentKey links the new ticket as a subtask (same project, open
	// ticket). DependsOn adds hard-blocking dependencies on existing tickets
	// in the same project. Both are validated and written in the creation
	// transaction.
	ParentKey string
	DependsOn []string
}

func (s *Store) CreateTicket(ctx context.Context, p CreateTicketParams) (model.Ticket, error) {
	if p.Priority == "" {
		p.Priority = "medium"
	}
	if p.Status == "" {
		p.Status = model.StatusTriage
	}
	// Server-managed labels are set by the server's reconcilers only, never
	// at creation.
	p.Labels = keepServerLabels(nil, p.Labels)
	ciFingerprints, err := ciTicketFingerprints(p.Labels, p.BodyMD)
	if err != nil {
		return model.Ticket{}, err
	}
	labelsJSON, _ := json.Marshal(p.Labels)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Ticket{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var num int
	var prefix, slug string
	if err := tx.QueryRow(ctx, `
		UPDATE projects
		SET next_ticket_number = next_ticket_number + 1
		WHERE id = $1
		RETURNING next_ticket_number - 1, key_prefix, slug
	`, p.ProjectID).Scan(&num, &prefix, &slug); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return model.Ticket{}, ErrNotFound
		}
		return model.Ticket{}, err
	}
	key := fmt.Sprintf("%s-%d", prefix, num)

	// The project row lock above serializes ci-main coverage/cap checks with
	// other creates and relabels in this project.
	if err := checkCITicketRules(ctx, tx, s.ciSettings(), p.ProjectID, slug, ciFingerprints, "", time.Now().UTC(), true); err != nil {
		return model.Ticket{}, err
	}

	plan, err := planCreateTicketLinks(ctx, tx, p.ProjectID, p.Status, p.ParentKey, p.DependsOn)
	if err != nil {
		return model.Ticket{}, err
	}
	var parentArg any
	if plan.ParentID != nil {
		parentArg = *plan.ParentID
	}

	var t model.Ticket
	var gotLabels []byte
	err = tx.QueryRow(ctx, `
		INSERT INTO tickets (project_id, epic_id, number, key, title, body_md, status, priority, labels, source_trust, created_by, parent_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10, $11, $12)
		RETURNING id, project_id, epic_id, number, key, title, body_md, status, priority, labels,
		          assignee_principal_id, assignee_role, pr_url, commit_sha, source_trust, created_by, created_at, updated_at, closed_at
	`, p.ProjectID, p.EpicID, num, key, p.Title, p.BodyMD, string(p.Status), p.Priority, string(labelsJSON), string(p.SourceTrust), p.CreatedBy, parentArg).Scan(
		&t.ID, &t.ProjectID, &t.EpicID, &t.Number, &t.Key, &t.Title, &t.BodyMD, &t.Status, &t.Priority, &gotLabels,
		&t.AssigneePrincipalID, &t.AssigneeRole, &t.PRURL, &t.CommitSHA, &t.SourceTrust, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt, &t.ClosedAt,
	)
	if err != nil {
		return model.Ticket{}, err
	}
	t.ProjectSlug = slug
	_ = json.Unmarshal(gotLabels, &t.Labels)

	for _, dep := range plan.DependsOn {
		if _, err := tx.Exec(ctx, `
			INSERT INTO ticket_dependencies (ticket_id, blocker_id, created_by)
			VALUES ($1, $2, $3)
		`, t.ID, dep.ID, p.CreatedBy); err != nil {
			return model.Ticket{}, err
		}
	}

	evPayload, _ := json.Marshal(map[string]any{"status": t.Status, "title": t.Title})
	if _, err := tx.Exec(ctx, `
		INSERT INTO ticket_events (ticket_id, actor_principal_id, assumed_role, kind, payload)
		VALUES ($1, $2, $3, 'created', $4::jsonb)
	`, t.ID, p.CreatedBy, p.AssumedRole, string(evPayload)); err != nil {
		return model.Ticket{}, err
	}

	trust := p.SourceTrust
	if trust == "" {
		trust = eventTrust(ctx, model.TrustInternal)
	}
	if _, err := events.Emit(ctx, tx, events.Event{
		Type:             events.TypeTicketCreated,
		Source:           events.SourceProjects,
		ProjectID:        t.ProjectID,
		TicketID:         t.ID,
		Subject:          t.Key,
		ActorPrincipalID: ptrString(p.CreatedBy),
		TrustTier:        trust,
		CausedByRunID:    eventCausedByRunID(ctx),
		Data: events.TicketCreatedData{
			Title:    t.Title,
			Status:   t.Status,
			Priority: t.Priority,
			Labels:   t.Labels,
		},
	}); err != nil {
		return model.Ticket{}, err
	}

	if plan.ParentKey != "" || len(plan.DependsOn) > 0 {
		changes := map[string]any{}
		if plan.ParentKey != "" {
			changes["parent_id"] = map[string]any{"from": "", "to": plan.ParentKey}
		}
		if len(plan.DependsOn) > 0 {
			depKeys := make([]string, len(plan.DependsOn))
			for i, dep := range plan.DependsOn {
				depKeys[i] = dep.Key
			}
			changes["dependencies"] = map[string]any{"from": []string{}, "to": depKeys}
		}
		if err := recordTicketLinkChange(ctx, tx, linkChangeTarget{
			ID: t.ID, ProjectID: t.ProjectID, Key: t.Key, PRURL: t.PRURL,
		}, p.CreatedBy, p.AssumedRole, changes); err != nil {
			return model.Ticket{}, err
		}
	}

	if t, err = getTicketBy(ctx, tx, "t.id = $1", t.ID); err != nil {
		return model.Ticket{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Ticket{}, err
	}
	s.notifyTicketsChanged(t.ID)
	return t, nil
}

func (s *Store) getTicketBy(ctx context.Context, where string, arg any) (model.Ticket, error) {
	return getTicketBy(ctx, s.pool, where, arg)
}

func getTicketBy(ctx context.Context, q querier, where string, arg any) (model.Ticket, error) {
	var t model.Ticket
	var labels []byte
	var guildID string
	err := q.QueryRow(ctx, `
		SELECT t.id, t.project_id, p.slug, t.epic_id, t.number, t.key, t.title, t.body_md, t.status, t.priority, t.labels,
		       t.assignee_principal_id, t.assignee_role, t.pr_url, t.commit_sha, t.source_trust, t.created_by, t.created_at, t.updated_at, t.closed_at,
		       COALESCE(cb.discord_channel_id, ''), COALESCE(cb.discord_guild_id, ''),
		       (SELECT count(*) FROM agent_runs r WHERE r.ticket_id = t.id AND r.status IN `+activeRunStatusesSQL+`)
		FROM tickets t
		JOIN projects p ON p.id = t.project_id
		LEFT JOIN channel_bindings cb ON cb.owner_type='ticket' AND cb.owner_id=t.id AND cb.state='active' AND cb.kind='thread'
		WHERE `+where, arg).Scan(
		&t.ID, &t.ProjectID, &t.ProjectSlug, &t.EpicID, &t.Number, &t.Key, &t.Title, &t.BodyMD, &t.Status, &t.Priority, &labels,
		&t.AssigneePrincipalID, &t.AssigneeRole, &t.PRURL, &t.CommitSHA, &t.SourceTrust, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt, &t.ClosedAt,
		&t.DiscordThreadID, &guildID, &t.ActiveRunCount,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, ErrNotFound
	}
	if err != nil {
		return model.Ticket{}, err
	}
	_ = json.Unmarshal(labels, &t.Labels)
	t.DiscordURL = model.DiscordChannelURL(guildID, t.DiscordThreadID)
	if lease, err := getActiveLease(ctx, q, t.ID); err == nil {
		t.Lease = &lease
	}
	if err := populateTicketWait(ctx, q, &t); err != nil {
		return model.Ticket{}, err
	}
	if err := populateTicketRelations(ctx, q, &t); err != nil {
		return model.Ticket{}, err
	}
	return t, nil
}

func (s *Store) GetTicketByKey(ctx context.Context, key string) (model.Ticket, error) {
	return s.getTicketBy(ctx, "upper(t.key) = upper($1)", key)
}

func (s *Store) GetTicketByID(ctx context.Context, id string) (model.Ticket, error) {
	return s.getTicketBy(ctx, "t.id = $1", id)
}

func (s *Store) ListTickets(ctx context.Context, projectSlug, status, label, query string, includeClosed bool) ([]model.Ticket, error) {
	var args []any
	var conds []string
	idx := 1
	if projectSlug != "" {
		conds = append(conds, fmt.Sprintf("p.slug = $%d", idx))
		args = append(args, projectSlug)
		idx++
	}
	if status != "" {
		conds = append(conds, fmt.Sprintf("t.status = $%d", idx))
		args = append(args, status)
		idx++
	} else if !includeClosed {
		conds = append(conds, "t.status NOT IN ('done', 'wontfix')")
	}
	if label != "" {
		b, _ := json.Marshal([]string{label})
		conds = append(conds, fmt.Sprintf("t.labels @> $%d::jsonb", idx))
		args = append(args, string(b))
		idx++
	}
	if query != "" {
		conds = append(conds, fmt.Sprintf("(t.key ILIKE $%d OR t.title ILIKE $%d OR t.body_md ILIKE $%d)", idx, idx, idx))
		args = append(args, "%"+query+"%")
		idx++
	}
	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}
	sql := fmt.Sprintf(`
		SELECT t.id, t.project_id, p.slug, t.epic_id, t.number, t.key, t.title, t.body_md, t.status, t.priority, t.labels,
		       t.assignee_principal_id, t.assignee_role, t.pr_url, t.commit_sha, t.source_trust, t.created_by, t.created_at, t.updated_at, t.closed_at,
		       COALESCE(cb.discord_channel_id, ''), COALESCE(cb.discord_guild_id, ''),
		       (SELECT count(*) FROM agent_runs r WHERE r.ticket_id = t.id AND r.status IN `+activeRunStatusesSQL+`),
		       COALESCE(l.holder_label, ''), COALESCE(parent.key, '')
		FROM tickets t
		JOIN projects p ON p.id = t.project_id
		LEFT JOIN channel_bindings cb ON cb.owner_type='ticket' AND cb.owner_id=t.id AND cb.state='active' AND cb.kind='thread'
		LEFT JOIN ticket_leases l ON l.ticket_id = t.id AND l.expires_at > now()
		LEFT JOIN tickets parent ON parent.id = t.parent_id
		%s
		ORDER BY CASE t.priority WHEN 'urgent' THEN 1 WHEN 'high' THEN 2 WHEN 'medium' THEN 3 ELSE 4 END, t.created_at DESC
	`, where)

	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Ticket
	for rows.Next() {
		var t model.Ticket
		var labels []byte
		var guildID, leaseHolder string
		if err := rows.Scan(
			&t.ID, &t.ProjectID, &t.ProjectSlug, &t.EpicID, &t.Number, &t.Key, &t.Title, &t.BodyMD, &t.Status, &t.Priority, &labels,
			&t.AssigneePrincipalID, &t.AssigneeRole, &t.PRURL, &t.CommitSHA, &t.SourceTrust, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt, &t.ClosedAt,
			&t.DiscordThreadID, &guildID, &t.ActiveRunCount, &leaseHolder, &t.ParentKey,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(labels, &t.Labels)
		t.DiscordURL = model.DiscordChannelURL(guildID, t.DiscordThreadID)
		if leaseHolder != "" {
			t.Lease = &model.TicketLease{TicketID: t.ID, HolderLabel: leaseHolder}
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if err := populateTicketSummaries(ctx, s.pool, out); err != nil {
		return nil, err
	}
	if err := populateTicketWaits(ctx, s.pool, out); err != nil {
		return nil, err
	}
	return out, nil
}

type UpdateTicketParams struct {
	Title       *string
	BodyMD      *string
	Priority    *string
	Labels      []string
	HasLabels   bool
	EpicID      *string
	ClearEpic   bool
	PRURL       *string
	CommitSHA   *string
	AssigneeRol *string
	// ServerLabels lets this update add or remove the server-managed labels
	// (model.ServerManagedLabels). Only the server's own reconcilers set it:
	// any other label edit keeps those labels as they were.
	ServerLabels bool
}

func (s *Store) UpdateTicket(ctx context.Context, ticketID string, p UpdateTicketParams, actorID *string, assumedRole string) (model.Ticket, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Ticket{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cur, notices, touched, err := updateTicketEffects(ctx, tx, ticketID, p, actorID, assumedRole, s.ciSettings())
	if err != nil {
		return model.Ticket{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Ticket{}, err
	}
	s.notifyTicketsChanged(cur.ID)
	for _, id := range touched {
		s.notifyTicketsChanged(id)
	}
	s.postStackedDepNotices(ctx, notices)
	return cur, nil
}

func updateTicket(ctx context.Context, tx pgx.Tx, ticketID string, p UpdateTicketParams, actorID *string, assumedRole string, cis ...CISettings) (model.Ticket, error) {
	cur, _, _, err := updateTicketEffects(ctx, tx, ticketID, p, actorID, assumedRole, cis...)
	return cur, err
}

func updateTicketEffects(ctx context.Context, tx pgx.Tx, ticketID string, p UpdateTicketParams, actorID *string, assumedRole string, cis ...CISettings) (model.Ticket, []StackedDepNotice, []string, error) {
	settings := defaultCISettings()
	if len(cis) > 0 {
		settings = cis[0]
	}
	var cur model.Ticket
	var curLabels []byte
	var err error
	err = tx.QueryRow(ctx, `
		SELECT t.id, t.project_id, pr.slug, t.epic_id, t.number, t.key, t.title, t.body_md, t.status, t.priority, t.labels,
		       t.assignee_principal_id, t.assignee_role, t.pr_url, t.commit_sha, t.source_trust, t.created_by, t.created_at, t.updated_at, t.closed_at
		FROM tickets t JOIN projects pr ON pr.id = t.project_id
		WHERE t.id = $1 FOR UPDATE
	`, ticketID).Scan(
		&cur.ID, &cur.ProjectID, &cur.ProjectSlug, &cur.EpicID, &cur.Number, &cur.Key, &cur.Title, &cur.BodyMD, &cur.Status, &cur.Priority, &curLabels,
		&cur.AssigneePrincipalID, &cur.AssigneeRole, &cur.PRURL, &cur.CommitSHA, &cur.SourceTrust, &cur.CreatedBy, &cur.CreatedAt, &cur.UpdatedAt, &cur.ClosedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, nil, nil, ErrNotFound
	}
	if err != nil {
		return model.Ticket{}, nil, nil, err
	}
	_ = json.Unmarshal(curLabels, &cur.Labels)
	before := cur

	if p.Title != nil {
		cur.Title = *p.Title
	}
	if p.BodyMD != nil {
		cur.BodyMD = *p.BodyMD
	}
	if p.Priority != nil {
		cur.Priority = *p.Priority
	}
	if p.HasLabels {
		if p.Labels == nil {
			p.Labels = []string{}
		}
		cur.Labels = p.Labels
		if !p.ServerLabels {
			cur.Labels = keepServerLabels(before.Labels, p.Labels)
		}
	}
	if p.ClearEpic {
		cur.EpicID = nil
	} else if p.EpicID != nil {
		cur.EpicID = p.EpicID
	}
	if p.PRURL != nil {
		cur.PRURL = *p.PRURL
	}
	if p.CommitSHA != nil {
		cur.CommitSHA = *p.CommitSHA
	}
	if p.AssigneeRol != nil {
		cur.AssigneeRole = *p.AssigneeRol
	}

	// ci-main is reserved: updates cannot strip the label or a fingerprint,
	// and adding the label (or editing a ci-main ticket) goes through the
	// same fingerprint/coverage/cap rules as create_ticket (INFRA-71-C).
	wasCIMain := containsLabel(before.Labels, model.LabelCIMain)
	nowCIMain := containsLabel(cur.Labels, model.LabelCIMain)
	if wasCIMain || nowCIMain {
		if wasCIMain && !nowCIMain {
			return model.Ticket{}, nil, nil, fmt.Errorf("label %q is reserved: update_ticket cannot remove it from %s", model.LabelCIMain, cur.Key)
		}
		fps, err := ciTicketFingerprints(cur.Labels, cur.BodyMD)
		if err != nil {
			return model.Ticket{}, nil, nil, err
		}
		if wasCIMain {
			nowSet := make(map[string]bool, len(fps))
			for _, fp := range fps {
				nowSet[fp.Raw] = true
			}
			for _, old := range model.ExtractCIFingerprints(before.BodyMD) {
				if !nowSet[old.Raw] {
					return model.Ticket{}, nil, nil, fmt.Errorf("update cannot remove CI fingerprint %s from ci-main ticket %s; close the ticket instead", old.Raw, cur.Key)
				}
			}
		}
		if err := lockProjectForCITicket(ctx, tx, cur.ProjectID); err != nil {
			return model.Ticket{}, nil, nil, err
		}
		if err := checkCITicketRules(ctx, tx, settings, cur.ProjectID, cur.ProjectSlug, fps, cur.ID, time.Now().UTC(), !wasCIMain); err != nil {
			return model.Ticket{}, nil, nil, err
		}
	}

	lblBytes, _ := json.Marshal(cur.Labels)
	err = tx.QueryRow(ctx, `
		UPDATE tickets
		SET title=$2, body_md=$3, priority=$4, labels=$5::jsonb, epic_id=$6, pr_url=$7, commit_sha=$8, assignee_role=$9, updated_at=now()
		WHERE id=$1
		RETURNING updated_at
	`, cur.ID, cur.Title, cur.BodyMD, cur.Priority, string(lblBytes), cur.EpicID, cur.PRURL, cur.CommitSHA, cur.AssigneeRole).Scan(&cur.UpdatedAt)
	if err != nil {
		return model.Ticket{}, nil, nil, err
	}

	ev, _ := json.Marshal(map[string]any{"title": cur.Title, "priority": cur.Priority, "pr_url": cur.PRURL, "changes": ticketChanges(before, cur)})
	if _, err := tx.Exec(ctx, `
		INSERT INTO ticket_events (ticket_id, actor_principal_id, assumed_role, kind, payload)
		VALUES ($1, $2, $3, 'updated', $4::jsonb)
	`, cur.ID, actorID, assumedRole, string(ev)); err != nil {
		return model.Ticket{}, nil, nil, err
	}
	// Removing merge-conflict-manual lets a later automatic attempt run; clear
	// the stored reason with it, or the PR would still be refused as manual.
	if slices.Contains(before.Labels, model.LabelMergeConflictManual) && !slices.Contains(cur.Labels, model.LabelMergeConflictManual) {
		if _, err := tx.Exec(ctx, `UPDATE pull_requests SET manual_reason = '', updated_at = now() WHERE ticket_id = $1`, cur.ID); err != nil {
			return model.Ticket{}, nil, nil, err
		}
	}

	if _, err := events.Emit(ctx, tx, events.Event{
		Type:             events.TypeTicketUpdated,
		Source:           events.SourceProjects,
		ProjectID:        cur.ProjectID,
		TicketID:         cur.ID,
		Subject:          cur.Key,
		ActorPrincipalID: ptrString(actorID),
		TrustTier:        eventTrust(ctx, model.TrustInternal),
		CausedByRunID:    eventCausedByRunID(ctx),
		Data:             ticketUpdatedEventData(before, cur),
	}); err != nil {
		return model.Ticket{}, nil, nil, err
	}
	notices, touched, err := handleStackedBlockerUpdateTx(ctx, tx, before, cur)
	if err != nil {
		return model.Ticket{}, nil, nil, err
	}
	return cur, notices, touched, nil
}

// keepServerLabels returns requested with the server-managed labels as they
// are in before: a server label requested but not in before is dropped, one
// in before but not requested is kept (appended at the end), and one in both
// keeps its requested position. It never returns nil.
func keepServerLabels(before, requested []string) []string {
	out := []string{}
	for _, l := range requested {
		if model.IsServerManagedLabel(l) && !slices.Contains(before, l) {
			continue
		}
		out = append(out, l)
	}
	for _, l := range before {
		if model.IsServerManagedLabel(l) && !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return out
}

// ticketChanges lists the fields an update changed, as {"from", "to"}
// (the description only as changed: it can be long).
func ticketChanges(a, b model.Ticket) map[string]any {
	ch := map[string]any{}
	add := func(k string, from, to any) { ch[k] = map[string]any{"from": from, "to": to} }
	if a.Title != b.Title {
		add("title", a.Title, b.Title)
	}
	if a.BodyMD != b.BodyMD {
		ch["body_md"] = true
	}
	if a.Priority != b.Priority {
		add("priority", a.Priority, b.Priority)
	}
	if strings.Join(a.Labels, "\x00") != strings.Join(b.Labels, "\x00") {
		add("labels", a.Labels, b.Labels)
	}
	ae, be := "", ""
	if a.EpicID != nil {
		ae = *a.EpicID
	}
	if b.EpicID != nil {
		be = *b.EpicID
	}
	if ae != be {
		add("epic_id", ae, be)
	}
	if a.PRURL != b.PRURL {
		add("pr_url", a.PRURL, b.PRURL)
	}
	if a.AssigneeRole != b.AssigneeRole {
		add("assignee_role", a.AssigneeRole, b.AssigneeRole)
	}
	return ch
}

func (s *Store) TransitionTicket(ctx context.Context, ticketID string, from, to model.TicketStatus, prURL string, actorID *string, assumedRole string) (model.Ticket, error) {
	return s.transitionTicket(ctx, ticketID, from, to, prURL, actorID, assumedRole, false)
}

// TransitionTicketSystem is TransitionTicket for lifecycle's server-driven
// transitions (finish_run/abandon/watchdog and MarkMerged). It bypasses the
// unfinished-blocker guard so delivered work and real merges are still
// recorded when a dependency was added or reopened while the run was in
// flight; the ticket is then surfaced as dependency-blocked and cannot be
// dispatched or moved forward further until blockers resolve.
func (s *Store) TransitionTicketSystem(ctx context.Context, ticketID string, from, to model.TicketStatus, prURL string, actorID *string, assumedRole string) (model.Ticket, error) {
	return s.transitionTicket(ctx, ticketID, from, to, prURL, actorID, assumedRole, true)
}

func (s *Store) transitionTicket(ctx context.Context, ticketID string, from, to model.TicketStatus, prURL string, actorID *string, assumedRole string, allowBlocked bool) (model.Ticket, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Ticket{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cur, notices, touched, err := transitionTicketEffects(ctx, tx, ticketID, from, to, prURL, actorID, assumedRole, allowBlocked)
	if err != nil {
		return model.Ticket{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Ticket{}, err
	}
	s.notifyTicketsChanged(cur.ID)
	for _, id := range touched {
		s.notifyTicketsChanged(id)
	}
	s.postStackedDepNotices(ctx, notices)
	return cur, nil
}

func transitionTicketEffects(ctx context.Context, tx pgx.Tx, ticketID string, from, to model.TicketStatus, prURL string, actorID *string, assumedRole string, allowBlocked bool) (model.Ticket, []StackedDepNotice, []string, error) {
	// Lock the ticket row first so a concurrent dependency link edit either
	// commits before this check (and blocks the transition) or waits behind
	// the transition and sees its result. Read the current status to keep the
	// existing compare-and-swap behavior for a stale "from".
	var lockKey, oldPRURL string
	var lockStatus model.TicketStatus
	err := tx.QueryRow(ctx, `SELECT key, status, pr_url FROM tickets WHERE id = $1 FOR UPDATE`, ticketID).Scan(&lockKey, &lockStatus, &oldPRURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, nil, nil, ErrConflict
	}
	if err != nil {
		return model.Ticket{}, nil, nil, err
	}
	if lockStatus != from {
		return model.Ticket{}, nil, nil, ErrConflict
	}
	if !allowBlocked && to != lockStatus && to.RequiresDependenciesResolved() {
		// Moving into done requires every blocker to be done/wontfix even if
		// stacked; ready/in_progress/in_review relax satisfied stacked edges.
		blockers, err := unresolvedBlockersFor(ctx, tx, ticketID, to != model.StatusDone)
		if err != nil {
			return model.Ticket{}, nil, nil, err
		}
		if len(blockers) > 0 {
			return model.Ticket{}, nil, nil, &DependencyBlockedError{TicketKey: lockKey, Blockers: blockers}
		}
	}

	var closedExpr string
	if to == model.StatusDone || to == model.StatusWontFix {
		closedExpr = "COALESCE(closed_at, now())"
	} else {
		closedExpr = "NULL"
	}

	var cur model.Ticket
	var labels []byte
	err = tx.QueryRow(ctx, fmt.Sprintf(`
		UPDATE tickets
		SET status = $2,
		    pr_url = CASE WHEN $4 <> '' THEN $4 ELSE pr_url END,
		    updated_at = now(),
		    closed_at = %s
		WHERE id = $1 AND status = $3
		RETURNING id, project_id, epic_id, number, key, title, body_md, status, priority, labels,
		          assignee_principal_id, assignee_role, pr_url, commit_sha, source_trust, created_by, created_at, updated_at, closed_at
	`, closedExpr), ticketID, string(to), string(from), prURL).Scan(
		&cur.ID, &cur.ProjectID, &cur.EpicID, &cur.Number, &cur.Key, &cur.Title, &cur.BodyMD, &cur.Status, &cur.Priority, &labels,
		&cur.AssigneePrincipalID, &cur.AssigneeRole, &cur.PRURL, &cur.CommitSHA, &cur.SourceTrust, &cur.CreatedBy, &cur.CreatedAt, &cur.UpdatedAt, &cur.ClosedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, nil, nil, ErrConflict
	}
	if err != nil {
		return model.Ticket{}, nil, nil, err
	}
	_ = json.Unmarshal(labels, &cur.Labels)

	ev, _ := json.Marshal(map[string]any{"from": from, "to": to, "pr_url": cur.PRURL})
	if _, err := tx.Exec(ctx, `
		INSERT INTO ticket_events (ticket_id, actor_principal_id, assumed_role, kind, payload)
		VALUES ($1, $2, $3, 'transition', $4::jsonb)
	`, cur.ID, actorID, assumedRole, string(ev)); err != nil {
		return model.Ticket{}, nil, nil, err
	}

	if _, err := events.Emit(ctx, tx, events.Event{
		Type:             events.TypeTicketTransitioned,
		Source:           events.SourceProjects,
		ProjectID:        cur.ProjectID,
		TicketID:         cur.ID,
		Subject:          cur.Key,
		ActorPrincipalID: ptrString(actorID),
		TrustTier:        eventTrust(ctx, model.TrustInternal),
		CausedByRunID:    eventCausedByRunID(ctx),
		Data:             events.TicketTransitionedData{From: from, To: to, PRURL: cur.PRURL},
	}); err != nil {
		return model.Ticket{}, nil, nil, err
	}
	notices, touched, err := handleStackedBlockerTransitionTx(ctx, tx, cur, from, to, oldPRURL, actorID, assumedRole)
	if err != nil {
		return model.Ticket{}, nil, nil, err
	}
	return cur, notices, touched, nil
}

func (s *Store) GetActiveLease(ctx context.Context, ticketID string) (model.TicketLease, error) {
	return getActiveLease(ctx, s.pool, ticketID)
}

func getActiveLease(ctx context.Context, q querier, ticketID string) (model.TicketLease, error) {
	var l model.TicketLease
	err := q.QueryRow(ctx, `
		SELECT ticket_id, sts_session_id, holder_principal_id, holder_label, expires_at, updated_at
		FROM ticket_leases WHERE ticket_id = $1 AND expires_at > now()
	`, ticketID).Scan(&l.TicketID, &l.STSSessionID, &l.HolderPrincipalID, &l.HolderLabel, &l.ExpiresAt, &l.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.TicketLease{}, ErrNotFound
	}
	return l, err
}

func (s *Store) ClaimLease(ctx context.Context, ticketID string, stsSessionID *string, principalID, label string, ttl time.Duration) (model.TicketLease, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.TicketLease{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var existingPrincipal string
	var existingExp time.Time
	err = tx.QueryRow(ctx, `SELECT holder_principal_id, expires_at FROM ticket_leases WHERE ticket_id = $1 FOR UPDATE`, ticketID).Scan(&existingPrincipal, &existingExp)
	if err == nil && existingExp.After(time.Now()) && existingPrincipal != principalID {
		return model.TicketLease{}, ErrConflict
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return model.TicketLease{}, err
	}

	var l model.TicketLease
	exp := time.Now().Add(ttl)
	err = tx.QueryRow(ctx, `
		INSERT INTO ticket_leases (ticket_id, sts_session_id, holder_principal_id, holder_label, expires_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, now())
		ON CONFLICT (ticket_id) DO UPDATE SET
			sts_session_id = EXCLUDED.sts_session_id,
			holder_principal_id = EXCLUDED.holder_principal_id,
			holder_label = EXCLUDED.holder_label,
			expires_at = EXCLUDED.expires_at,
			updated_at = now()
		RETURNING ticket_id, sts_session_id, holder_principal_id, holder_label, expires_at, updated_at
	`, ticketID, stsSessionID, principalID, label, exp).Scan(&l.TicketID, &l.STSSessionID, &l.HolderPrincipalID, &l.HolderLabel, &l.ExpiresAt, &l.UpdatedAt)
	if err != nil {
		return model.TicketLease{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.TicketLease{}, err
	}
	return l, nil
}

func (s *Store) ReleaseLease(ctx context.Context, ticketID, principalID string, force bool) error {
	return releaseLease(ctx, s.pool, ticketID, principalID, force)
}

func releaseLease(ctx context.Context, q querier, ticketID, principalID string, force bool) error {
	if force {
		_, err := q.Exec(ctx, `DELETE FROM ticket_leases WHERE ticket_id = $1`, ticketID)
		return err
	}
	tag, err := q.Exec(ctx, `DELETE FROM ticket_leases WHERE ticket_id = $1 AND holder_principal_id = $2`, ticketID, principalID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return nil
}

func (s *Store) ListTicketEvents(ctx context.Context, ticketID string) ([]model.TicketEvent, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT e.id, e.ticket_id, e.actor_principal_id, COALESCE(p.display_name, ''), e.assumed_role, e.kind, e.payload, e.created_at
		FROM ticket_events e
		LEFT JOIN principals p ON p.id = e.actor_principal_id
		WHERE e.ticket_id = $1
		ORDER BY e.created_at ASC
	`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.TicketEvent
	for rows.Next() {
		var ev model.TicketEvent
		if err := rows.Scan(&ev.ID, &ev.TicketID, &ev.ActorPrincipalID, &ev.ActorDisplay, &ev.AssumedRole, &ev.Kind, &ev.Payload, &ev.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// ── Channel Bindings & Durable History ───────────────────────────────────────

const bindingColumns = `id, owner_type, owner_id, discord_guild_id, discord_channel_id, discord_category_id, kind, parent_channel_id, state, managed, slug, meta_message_id, created_at, archived_at`

func scanBinding(row interface{ Scan(dest ...any) error }, b *model.ChannelBinding) error {
	return row.Scan(&b.ID, &b.OwnerType, &b.OwnerID, &b.DiscordGuildID, &b.DiscordChannelID, &b.DiscordCategoryID,
		&b.Kind, &b.ParentChannelID, &b.State, &b.Managed, &b.Slug, &b.MetaMessageID, &b.CreatedAt, &b.ArchivedAt)
}

func (s *Store) queryBinding(ctx context.Context, where string, args ...any) (model.ChannelBinding, error) {
	var b model.ChannelBinding
	err := scanBinding(s.pool.QueryRow(ctx, `SELECT `+bindingColumns+` FROM channel_bindings WHERE `+where, args...), &b)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.ChannelBinding{}, ErrNotFound
	}
	return b, err
}

// GetBoardChannel returns a project's active board channel binding.
func (s *Store) GetBoardChannel(ctx context.Context, projectID string) (model.ChannelBinding, error) {
	return s.queryBinding(ctx, `owner_type = 'project' AND owner_id = $1 AND state = 'active' AND kind = 'channel'`, projectID)
}

// GetTicketThread returns a ticket's active Discord thread binding.
func (s *Store) GetTicketThread(ctx context.Context, ticketID string) (model.ChannelBinding, error) {
	return s.queryBinding(ctx, `owner_type = 'ticket' AND owner_id = $1 AND state = 'active' AND kind = 'thread'`, ticketID)
}

// ListActiveTicketThreadsByKeys returns the active thread bindings for the
// given ticket keys, keyed by uppercased ticket key. Keys without an active
// thread are omitted; a missing ticket is simply omitted too. The Discord
// bot uses it to link a newly created thread's meta message to the related
// tickets that already have threads, in two set-based queries.
func (s *Store) ListActiveTicketThreadsByKeys(ctx context.Context, keys []string) (map[string]model.ChannelBinding, error) {
	out := make(map[string]model.ChannelBinding)
	norm := make([]string, 0, len(keys))
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		k = strings.ToUpper(strings.TrimSpace(k))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		norm = append(norm, k)
	}
	if len(norm) == 0 {
		return out, nil
	}

	rows, err := s.pool.Query(ctx, `SELECT id, upper(key) FROM tickets WHERE upper(key) = ANY($1)`, norm)
	if err != nil {
		return nil, err
	}
	keyByID := make(map[string]string, len(norm))
	for rows.Next() {
		var id, key string
		if err := rows.Scan(&id, &key); err != nil {
			rows.Close()
			return nil, err
		}
		keyByID[id] = key
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(keyByID) == 0 {
		return out, nil
	}

	ids := make([]string, 0, len(keyByID))
	for id := range keyByID {
		ids = append(ids, id)
	}
	rows, err = s.pool.Query(ctx, `
		SELECT `+bindingColumns+`
		FROM channel_bindings
		WHERE owner_type = 'ticket' AND state = 'active' AND kind = 'thread' AND owner_id = ANY($1)
	`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b model.ChannelBinding
		if err := scanBinding(rows, &b); err != nil {
			return nil, err
		}
		out[strings.ToUpper(keyByID[b.OwnerID])] = b
	}
	return out, rows.Err()
}

// SetChannelBindingMetaMessageID records the meta message posted into a newly
// created ticket thread (INFRA-96-G). It never overwrites an existing id, so
// a retry cannot replace the id of the thread's first message.
func (s *Store) SetChannelBindingMetaMessageID(ctx context.Context, bindingID, metaMessageID string) error {
	if bindingID == "" || metaMessageID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE channel_bindings SET meta_message_id = $2
		WHERE id = $1 AND meta_message_id = ''
	`, bindingID, metaMessageID)
	return err
}

func (s *Store) GetBindingByChannelID(ctx context.Context, discordChannelID string) (model.ChannelBinding, error) {
	return s.queryBinding(ctx, `discord_channel_id = $1`, discordChannelID)
}

func (s *Store) CreateChannelBinding(ctx context.Context, b model.ChannelBinding) (model.ChannelBinding, error) {
	if b.Kind == "" {
		b.Kind = model.ChannelKindChannel
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO channel_bindings (owner_type, owner_id, discord_guild_id, discord_channel_id, discord_category_id, kind, parent_channel_id, state, managed, slug, meta_message_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'active', true, $8, $9)
		RETURNING id, state, managed, created_at, meta_message_id
	`, string(b.OwnerType), b.OwnerID, b.DiscordGuildID, b.DiscordChannelID, b.DiscordCategoryID, b.Kind, b.ParentChannelID, b.Slug, b.MetaMessageID).Scan(&b.ID, &b.State, &b.Managed, &b.CreatedAt, &b.MetaMessageID)
	return b, err
}

// MarkBindingDetachedByChannelID moves the active binding of a deleted
// Discord channel or thread to state (normally "deleted"), together with the
// active thread bindings under it: deleting a board channel deletes its
// threads, and Discord sends no THREAD_DELETE for them. The next sync then
// recreates what is still wanted.
func (s *Store) MarkBindingDetachedByChannelID(ctx context.Context, discordChannelID, state string) error {
	// Only active bindings track deletes; legacy and archived rows keep their
	// state (an operator deleting an old per-ticket/epic channel leaves its
	// binding legacy).
	_, err := s.pool.Exec(ctx, `
		UPDATE channel_bindings SET state = $2, managed = false, archived_at = COALESCE(archived_at, now())
		WHERE (discord_channel_id = $1 OR (kind = 'thread' AND parent_channel_id = $1)) AND state = 'active'
	`, discordChannelID, state)
	return err
}

// ListLegacyBindings lists the old per-ticket and per-epic channels migration
// 008 left unmanaged (state 'legacy'). The bot never moves, archives or
// deletes them; it reports them so the operator can delete them by hand.
func (s *Store) ListLegacyBindings(ctx context.Context) ([]model.ChannelBinding, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+bindingColumns+`
		FROM channel_bindings
		WHERE state = 'legacy'
		ORDER BY owner_type, created_at
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ChannelBinding
	for rows.Next() {
		var b model.ChannelBinding
		if err := scanBinding(rows, &b); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) AppendMessage(ctx context.Context, m model.ChannelMessage) (model.ChannelMessage, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.ChannelMessage{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	msg, _, err := appendMessageTx(ctx, tx, m)
	if err != nil {
		return model.ChannelMessage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.ChannelMessage{}, err
	}
	return msg, nil
}

// appendMessageTx stores one channel message and emits message.posted for a
// new row inside tx. It returns the message and the emitted event's seq (0
// when a duplicate Discord delivery only updated the existing row).
func appendMessageTx(ctx context.Context, tx pgx.Tx, m model.ChannelMessage) (model.ChannelMessage, int64, error) {
	if len(m.Attachments) == 0 {
		m.Attachments = json.RawMessage(`[]`)
	}
	var inserted bool
	err := tx.QueryRow(ctx, `
		INSERT INTO channel_messages (
			binding_id, owner_type, owner_id, source, discord_message_id,
			actor_principal_id, assumed_role, session_id, author_display, trust_tier, content, attachments
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::jsonb)
		ON CONFLICT (discord_message_id) DO UPDATE SET content = EXCLUDED.content
		RETURNING id, created_at, (xmax = 0)
	`, m.BindingID, string(m.OwnerType), m.OwnerID, m.Source, m.DiscordMessageID,
		m.ActorPrincipalID, m.AssumedRole, m.SessionID, m.AuthorDisplay, string(m.TrustTier), m.Content, string(m.Attachments)).Scan(&m.ID, &m.CreatedAt, &inserted)
	if err != nil {
		return model.ChannelMessage{}, 0, err
	}

	// A duplicate Discord message delivery upserts the existing row; only a
	// new message is a message.posted event.
	var seq int64
	if inserted {
		projectID, ticketID, subject := messageEventTarget(ctx, tx, m)
		trust := m.TrustTier
		if trust == "" {
			trust = eventTrust(ctx, model.TrustInternal)
		}
		ev, err := events.Emit(ctx, tx, events.Event{
			Type:             events.TypeMessagePosted,
			Source:           events.SourceProjects,
			ProjectID:        projectID,
			TicketID:         ticketID,
			RunID:            ptrString(m.SessionID),
			Subject:          subject,
			ActorPrincipalID: ptrString(m.ActorPrincipalID),
			TrustTier:        trust,
			CausedByRunID:    eventCausedByRunID(ctx),
			Data: events.MessagePostedData{
				Owner:     string(m.OwnerType),
				OwnerID:   m.OwnerID,
				Source:    m.Source,
				Trust:     trust,
				MessageID: m.ID,
			},
		})
		if err != nil {
			return model.ChannelMessage{}, 0, err
		}
		seq = ev.Seq
	}
	return m, seq, nil
}

func (s *Store) UpdateMessageByDiscordID(ctx context.Context, discordMsgID, content string) error {
	_, err := s.pool.Exec(ctx, `UPDATE channel_messages SET content = $2, edited_at = now() WHERE discord_message_id = $1`, discordMsgID, content)
	return err
}

func (s *Store) SoftDeleteMessageByDiscordID(ctx context.Context, discordMsgID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE channel_messages SET deleted_at = now() WHERE discord_message_id = $1`, discordMsgID)
	return err
}

func (s *Store) ListMessages(ctx context.Context, ownerType model.ChannelOwnerType, ownerID string, limit int) ([]model.ChannelMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, binding_id, owner_type, owner_id, source, discord_message_id,
		       actor_principal_id, assumed_role, session_id, author_display, trust_tier, content, attachments,
		       created_at, edited_at, deleted_at
		FROM channel_messages
		WHERE owner_type = $1 AND owner_id = $2 AND deleted_at IS NULL
		ORDER BY created_at DESC
		LIMIT $3
	`, string(ownerType), ownerID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rev []model.ChannelMessage
	for rows.Next() {
		var m model.ChannelMessage
		if err := rows.Scan(&m.ID, &m.BindingID, &m.OwnerType, &m.OwnerID, &m.Source, &m.DiscordMessageID,
			&m.ActorPrincipalID, &m.AssumedRole, &m.SessionID, &m.AuthorDisplay, &m.TrustTier, &m.Content, &m.Attachments,
			&m.CreatedAt, &m.EditedAt, &m.DeletedAt); err != nil {
			return nil, err
		}
		rev = append(rev, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Reverse to chronological order.
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev, nil
}

func (s *Store) CheckAndTouchPingCooldown(ctx context.Context, ticketID, roleName string, cooldown time.Duration) (bool, error) {
	if cooldown <= 0 {
		return true, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var last time.Time
	err = tx.QueryRow(ctx, `SELECT last_ping_at FROM ping_cooldowns WHERE ticket_id=$1 AND role_name=$2 FOR UPDATE`, ticketID, roleName).Scan(&last)
	if err == nil && time.Since(last) < cooldown {
		return false, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO ping_cooldowns (ticket_id, role_name, last_ping_at)
		VALUES ($1, $2, now())
		ON CONFLICT (ticket_id, role_name) DO UPDATE SET last_ping_at = now()
	`, ticketID, roleName); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// ── Runs, Steering & Schedules ───────────────────────────────────────────────

// runColumns and runScanTargets keep every agent_runs query reading the same
// columns in the same order. Queries alias agent_runs as r, projects as p and
// tickets as t (LEFT JOIN).
const runColumns = `r.id, r.project_id, p.slug, r.ticket_id, COALESCE(t.key, ''), r.schedule_id,
		       r.requested_by_principal_id, r.assumed_role, r.backend, r.prompt, r.hc_addr, r.hc_name,
		       r.status, r.turn_count, r.last_error, r.outcome, r.outcome_summary, r.nudge_count,
		       r.created_at, r.started_at, r.finished_at, r.reported_at, r.runner_seen_at, r.last_mcp_at,
		       p.repo_url, COALESCE(NULLIF(r.base_branch, ''), p.base_branch), r.model_note, r.parent_run_id, COALESCE(t.pr_url, ''),
		       r.review_head_sha, r.purpose, r.agenda, r.waited_seconds, r.wait_started_at,
		       r.resident, r.wake_count, r.resident_seq, r.stack_blocker_key, r.stack_blocker_pr_url,
		       r.cold_parked_at, r.cold_compacted`

func runScanTargets(r *model.AgentRun) []any {
	return []any{&r.ID, &r.ProjectID, &r.ProjectSlug, &r.TicketID, &r.TicketKey, &r.ScheduleID,
		&r.RequestedByPrincipalID, &r.AssumedRole, &r.Backend, &r.Prompt, &r.HCAddr, &r.HCName,
		&r.Status, &r.TurnCount, &r.LastError, &r.Outcome, &r.OutcomeSummary, &r.NudgeCount,
		&r.CreatedAt, &r.StartedAt, &r.FinishedAt, &r.ReportedAt, &r.RunnerSeenAt, &r.LastMCPAt,
		&r.RepoURL, &r.BaseBranch, &r.ModelNote, &r.ParentRunID, &r.TicketPRURL,
		&r.ReviewHeadSHA, &r.Purpose, &r.Agenda, &r.WaitedSeconds, &r.WaitStartedAt,
		&r.Resident, &r.WakeCount, &r.ResidentSeq, &r.StackBlockerKey, &r.StackBlockerPRURL,
		&r.ColdParkedAt, &r.ColdCompacted}
}

// activeRunStatuses are the statuses of a run that is still alive. Keep in
// step with model.RunStatus.IsActive.
const activeRunStatusesSQL = `('queued','booting','working','idle','blocked','waiting','waking')`

// launchedRunStatusesSQL are the active statuses of a run the runner has
// claimed: everything active but queued. Waiting and waking runs still have
// a live process, so the runner tracks/adopts them and the stale sweeper
// expects its heartbeat to include them.
const launchedRunStatusesSQL = `('booting','working','idle','blocked','waiting','waking')`

// laneRunStatusesSQL are the statuses of a run that holds a model lane. A
// waiting run frees its lane slot; a waking run has not been granted one
// again until the claim loop serves it, so neither counts.
const laneRunStatusesSQL = `('booting','working','idle','blocked')`

// loadRunStatusesSQL are the statuses model selection counts against a
// model's concurrency: active runs except parked/waking ones, which do not
// hold a lane.
const loadRunStatusesSQL = `('queued','booting','working','idle','blocked')`

func (s *Store) CreateRun(ctx context.Context, r model.AgentRun) (model.AgentRun, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.AgentRun{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if r, err = createRunTx(ctx, tx, r); err != nil {
		return model.AgentRun{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.AgentRun{}, err
	}
	s.notifyRunsChanged()
	return r, nil
}

// CreateRunTx inserts a run and emits run.queued in the caller's transaction.
// The caller owns commit and its post-commit notifications; matcher actions
// use it so the run and the event delivery commit atomically.
func (s *Store) CreateRunTx(ctx context.Context, tx pgx.Tx, r model.AgentRun) (model.AgentRun, error) {
	return createRunTx(ctx, tx, r)
}

// createRunTx inserts a run and emits run.queued in the caller's
// transaction; the caller commits and calls notifyRunsChanged.
func createRunTx(ctx context.Context, tx pgx.Tx, r model.AgentRun) (model.AgentRun, error) {
	if r.Status == "" {
		r.Status = model.RunQueued
	}
	subject := ""
	if r.TicketID != nil && *r.TicketID != "" {
		// Lock the ticket row so a dependency link edit cannot slip between
		// the blocker check and the run insert: link mutations lock the ticket
		// row too, so either the edge commits first (and blocks this run) or
		// the run commits first (and the later link edit is allowed without
		// cancelling it).
		if err := tx.QueryRow(ctx, `SELECT key FROM tickets WHERE id = $1 FOR UPDATE`, *r.TicketID).Scan(&subject); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return model.AgentRun{}, fmt.Errorf("%w: ticket %s", ErrNotFound, *r.TicketID)
			}
			return model.AgentRun{}, err
		}
		blockers, err := unresolvedBlockers(ctx, tx, *r.TicketID)
		if err != nil {
			return model.AgentRun{}, err
		}
		if len(blockers) > 0 {
			return model.AgentRun{}, &DependencyBlockedError{TicketKey: subject, Blockers: blockers}
		}
		if err := snapshotStackedRunTx(ctx, tx, &r); err != nil {
			return model.AgentRun{}, err
		}
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO agent_runs (project_id, ticket_id, schedule_id, requested_by_principal_id, assumed_role, backend, prompt, agenda, status, model_note, parent_run_id, review_head_sha, purpose, resident, wake_count, resident_seq, base_branch, stack_blocker_key, stack_blocker_pr_url)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19)
		RETURNING id, created_at
	`, r.ProjectID, r.TicketID, r.ScheduleID, r.RequestedByPrincipalID, r.AssumedRole, r.Backend, r.Prompt, r.Agenda, string(r.Status), r.ModelNote, r.ParentRunID, r.ReviewHeadSHA, string(r.Purpose), r.Resident, r.WakeCount, r.ResidentSeq, r.BaseBranch, r.StackBlockerKey, r.StackBlockerPRURL).Scan(&r.ID, &r.CreatedAt); err != nil {
		return model.AgentRun{}, err
	}

	if _, err := events.Emit(ctx, tx, events.Event{
		Type:             events.TypeRunQueued,
		Source:           events.SourceProjects,
		ProjectID:        r.ProjectID,
		TicketID:         ptrString(r.TicketID),
		RunID:            r.ID,
		Subject:          subject,
		ActorPrincipalID: ptrString(r.RequestedByPrincipalID),
		TrustTier:        eventTrust(ctx, model.TrustInternal),
		CausedByRunID:    eventCausedByRunID(ctx),
		Data: events.RunQueuedData{
			Role:       r.AssumedRole,
			Backend:    r.Backend,
			ScheduleID: ptrString(r.ScheduleID),
			Purpose:    string(r.Purpose),
		},
	}); err != nil {
		return model.AgentRun{}, err
	}
	return r, nil
}

func (s *Store) GetRun(ctx context.Context, id string) (model.AgentRun, error) {
	return getRun(ctx, s.pool, id)
}

func getRun(ctx context.Context, q querier, id string) (model.AgentRun, error) {
	var r model.AgentRun
	var actRaw []byte
	var actAt *time.Time
	// GetRun is the full read (GET /api/v1/runs/{id} and MCP get_run), so it
	// carries the activity snapshot; lists select only the projection below.
	err := q.QueryRow(ctx, `
		SELECT `+runColumns+`, r.activity, r.activity_at
		FROM agent_runs r
		JOIN projects p ON p.id = r.project_id
		LEFT JOIN tickets t ON t.id = r.ticket_id
		WHERE r.id = $1
	`, id).Scan(append(runScanTargets(&r), &actRaw, &actAt)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.AgentRun{}, ErrNotFound
	}
	if err != nil {
		return model.AgentRun{}, err
	}
	if len(actRaw) > 0 && string(actRaw) != "null" {
		var a model.RunActivity
		if err := json.Unmarshal(actRaw, &a); err != nil {
			return model.AgentRun{}, fmt.Errorf("decode run activity: %w", err)
		}
		r.Activity = &a
	}
	r.ActivityAt = actAt
	if err := populateRunWait(ctx, q, &r); err != nil {
		return model.AgentRun{}, err
	}
	return r, nil
}

// runProjectionColumns is the small list projection of an activity snapshot:
// a one-line summary, how many children are still active, and when a snapshot
// was last stored. Keep it cheap: list endpoints never return the full JSON.
const runProjectionColumns = `COALESCE(
		NULLIF(r.activity->'current'->>'summary', ''),
		NULLIF(r.activity->'current'->>'tool', ''),
		NULLIF(r.activity->>'status_msg', ''),
		'') AS activity_line,
	COALESCE((SELECT count(*) FROM jsonb_array_elements(
		CASE WHEN jsonb_typeof(r.activity->'children') = 'array' THEN r.activity->'children' ELSE '[]'::jsonb END
	) c WHERE COALESCE(c->>'state', '') NOT IN ('done','finished','exited','error','failed','abandoned')), 0)::int AS children_active,
	r.activity_at`

func (s *Store) ListRuns(ctx context.Context, projectSlug string, activeOnly bool, limit int) ([]model.AgentRun, error) {
	return s.ListRunsFiltered(ctx, RunFilter{Project: projectSlug, ActiveOnly: activeOnly, Limit: limit})
}

// RunFilter narrows ListRunsFiltered; empty fields don't filter.
type RunFilter struct {
	Project    string
	TicketKey  string
	ParentID   string
	ActiveOnly bool
	Limit      int
}

func (s *Store) ListRunsFiltered(ctx context.Context, f RunFilter) ([]model.AgentRun, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var conds []string
	var args []any
	idx := 1
	for _, c := range []struct{ col, val string }{{"p.slug", f.Project}, {"t.key", f.TicketKey}, {"r.parent_run_id::text", f.ParentID}} {
		if c.val != "" {
			conds = append(conds, fmt.Sprintf("%s = $%d", c.col, idx))
			args = append(args, c.val)
			idx++
		}
	}
	if f.ActiveOnly {
		conds = append(conds, "r.status IN "+activeRunStatusesSQL)
	}
	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, limit)
	q := fmt.Sprintf(`
		SELECT `+runColumns+`, `+runProjectionColumns+`
		FROM agent_runs r
		JOIN projects p ON p.id = r.project_id
		LEFT JOIN tickets t ON t.id = r.ticket_id
		%s
		ORDER BY r.created_at DESC
		LIMIT $%d
	`, where, idx)
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.AgentRun
	for rows.Next() {
		var r model.AgentRun
		if err := rows.Scan(append(runScanTargets(&r), &r.ActivityLine, &r.ChildrenActive, &r.ActivityAt)...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := populateRunWait(ctx, s.pool, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) listActiveRuns(ctx context.Context, where string, args ...any) ([]model.AgentRun, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+runColumns+`
		FROM agent_runs r
		JOIN projects p ON p.id = r.project_id
		LEFT JOIN tickets t ON t.id = r.ticket_id
		WHERE r.status IN `+activeRunStatusesSQL+` AND `+where+`
		ORDER BY r.created_at ASC
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.AgentRun
	for rows.Next() {
		var r model.AgentRun
		if err := rows.Scan(runScanTargets(&r)...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := populateRunWait(ctx, s.pool, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ListActiveRunsForTicket lists the active runs attached to a ticket (the
// runs of its Discord thread).
func (s *Store) ListActiveRunsForTicket(ctx context.Context, ticketID string) ([]model.AgentRun, error) {
	return s.listActiveRuns(ctx, `r.ticket_id = $1`, ticketID)
}

// ListActiveRunsForProject lists a project's active runs. With noTicket
// true, only the runs that have no ticket (the project board channel's runs).
func (s *Store) ListActiveRunsForProject(ctx context.Context, projectID string, noTicket bool) ([]model.AgentRun, error) {
	if noTicket {
		return s.listActiveRuns(ctx, `r.project_id = $1 AND r.ticket_id IS NULL`, projectID)
	}
	return s.listActiveRuns(ctx, `r.project_id = $1`, projectID)
}

// ClaimNextQueuedRun atomically claims a run whose backend allow admits (a
// lane with capacity). Waking runs (a matched wait waiting for a lane) are
// served before queued runs so a wake can't starve; choosing a waking run
// moves it back to working so the runner delivers its wake steering row.
func (s *Store) ClaimNextQueuedRun(ctx context.Context, allow func(backend string) bool) (model.AgentRun, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.AgentRun{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	pick := func(status string) (string, error) {
		rows, err := tx.Query(ctx, `
			SELECT id, backend FROM agent_runs
			WHERE status = $1
			ORDER BY created_at ASC
			FOR UPDATE SKIP LOCKED
			LIMIT 20
		`, status)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		for rows.Next() {
			var id, backend string
			if err := rows.Scan(&id, &backend); err != nil {
				return "", err
			}
			if allow(backend) {
				return id, nil
			}
		}
		return "", rows.Err()
	}

	wakingID, err := pick(string(model.RunWaking))
	if err != nil {
		return model.AgentRun{}, err
	}
	if wakingID != "" {
		tag, err := tx.Exec(ctx, `
			UPDATE agent_runs
			SET status = 'working', wait_started_at = NULL
			WHERE id = $1 AND status = 'waking'
		`, wakingID)
		if err != nil {
			return model.AgentRun{}, err
		}
		if tag.RowsAffected() == 0 {
			return model.AgentRun{}, ErrNotFound
		}
		if err := tx.Commit(ctx); err != nil {
			return model.AgentRun{}, err
		}
		s.notifyRunsChanged()
		return s.GetRun(ctx, wakingID)
	}

	chosenID, err := pick(string(model.RunQueued))
	if err != nil {
		return model.AgentRun{}, err
	}
	if chosenID == "" {
		return model.AgentRun{}, ErrNotFound
	}

	var projectID, role, backend string
	var ticketID *string
	if err := tx.QueryRow(ctx, `
		UPDATE agent_runs SET status = 'booting', started_at = now() WHERE id = $1
		RETURNING project_id, ticket_id, assumed_role, backend
	`, chosenID).Scan(&projectID, &ticketID, &role, &backend); err != nil {
		return model.AgentRun{}, err
	}
	subject := ""
	if ticketID != nil && *ticketID != "" {
		_ = tx.QueryRow(ctx, `SELECT key FROM tickets WHERE id = $1`, *ticketID).Scan(&subject)
	}
	if _, err := events.Emit(ctx, tx, events.Event{
		Type:             events.TypeRunStarted,
		Source:           events.SourceProjects,
		ProjectID:        projectID,
		TicketID:         ptrString(ticketID),
		RunID:            chosenID,
		Subject:          subject,
		ActorPrincipalID: eventCallerPrincipalID(ctx),
		TrustTier:        eventTrust(ctx, model.TrustInternal),
		CausedByRunID:    eventCausedByRunID(ctx),
		Data: events.RunStartedData{
			Role:    role,
			Backend: backend,
		},
	}); err != nil {
		return model.AgentRun{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.AgentRun{}, err
	}
	s.notifyRunsChanged()
	return s.GetRun(ctx, chosenID)
}

// UpdateRunStatus records the runner's view of a run that is still active;
// a run that already ended (finish_run, abandon, the sweeper) keeps its
// final status. It delegates to ApplyRunnerStatus, which also applies the
// waiting rule (idle plus an open wait parks the run).
func (s *Store) UpdateRunStatus(ctx context.Context, runID string, status model.RunStatus, hcAddr, hcName string, turnCount int, lastErr string) error {
	_, err := s.ApplyRunnerStatus(ctx, runID, status, hcAddr, hcName, turnCount, lastErr)
	return err
}

// UpdateRunActivity stores a run's activity snapshot in one UPDATE. It is a
// no-op (updated false) once the run has ended, so a late snapshot can't
// overwrite what an ended run last showed; an oversized snapshot is refused
// with ErrActivityTooLarge.
func (s *Store) UpdateRunActivity(ctx context.Context, runID string, activity model.RunActivity) (bool, error) {
	raw, err := json.Marshal(activity)
	if err != nil {
		return false, err
	}
	if len(raw) > model.MaxRunActivityBytes {
		return false, ErrActivityTooLarge
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE agent_runs
		SET activity = $2::jsonb, activity_at = now()
		WHERE id = $1 AND status IN `+activeRunStatusesSQL,
		runID, string(raw))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// EnqueueSteering queues an operator or Discord steering message. Steering a
// waiting run uses the wake path: the run moves to waking (accumulating its
// wait time) so the runner claims a lane before delivering the message.
func (s *Store) EnqueueSteering(ctx context.Context, runID, senderDiscordID string, mode model.SteeringMode, message string) (model.SteeringMessage, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.SteeringMessage{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	kind := model.SteeringKindMessage
	var cur model.RunStatus
	err = tx.QueryRow(ctx, `SELECT status FROM agent_runs WHERE id = $1 FOR UPDATE`, runID).Scan(&cur)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.SteeringMessage{}, ErrNotFound
	}
	if err != nil {
		return model.SteeringMessage{}, err
	}
	if cur == model.RunWaiting || cur == model.RunWaking {
		// Any steering to a parked/waking run takes the wake path: the
		// runner claims a lane and delivers it as an immediate wake row.
		kind = model.SteeringKindWake
		if mode == model.SteerQueue {
			mode = model.SteerImmediate
		}
		if cur == model.RunWaiting {
			if err := wakeRunInTx(ctx, tx, runID, cur, ""); err != nil {
				return model.SteeringMessage{}, err
			}
		}
	}
	var m model.SteeringMessage
	if err := tx.QueryRow(ctx, `
		INSERT INTO steering_queue (run_id, sender_discord_id, mode, kind, compact, message)
		VALUES ($1, $2, $3, $4, false, $5)
		RETURNING id, run_id, sender_discord_id, mode, kind, compact, message, status, error, created_at, delivered_at
	`, runID, senderDiscordID, string(mode), kind, message).Scan(&m.ID, &m.RunID, &m.SenderDiscordID, &m.Mode, &m.Kind, &m.Compact, &m.Message, &m.Status, &m.Error, &m.CreatedAt, &m.DeliveredAt); err != nil {
		return model.SteeringMessage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.SteeringMessage{}, err
	}
	if kind == model.SteeringKindWake {
		s.notifyRunsChanged()
	}
	return m, nil
}

func (s *Store) ListPendingSteering(ctx context.Context, runIDs []string) ([]model.SteeringMessage, error) {
	if len(runIDs) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, run_id, sender_discord_id, mode, kind, compact, message, status, error, created_at, delivered_at
		FROM steering_queue
		WHERE status = 'pending' AND run_id = ANY($1)
		ORDER BY created_at ASC
	`, runIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.SteeringMessage
	for rows.Next() {
		var m model.SteeringMessage
		if err := rows.Scan(&m.ID, &m.RunID, &m.SenderDiscordID, &m.Mode, &m.Kind, &m.Compact, &m.Message, &m.Status, &m.Error, &m.CreatedAt, &m.DeliveredAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) MarkSteeringDone(ctx context.Context, id, status, errMsg string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE steering_queue
		SET status = $2, error = $3, delivered_at = CASE WHEN $2='delivered' THEN now() ELSE delivered_at END
		WHERE id = $1
	`, id, status, errMsg)
	return err
}

// ── Schedules ────────────────────────────────────────────────────────────────

func (s *Store) ListSchedules(ctx context.Context, projectSlug string) ([]model.Schedule, error) {
	q := `
		SELECT sc.id, sc.project_id, p.slug, sc.name, sc.cron_expr, sc.nth_weekday, sc.timezone,
		       sc.target_kind, sc.assumed_role, sc.backend, sc.prompt_template, sc.overlap_policy,
		       sc.enabled, sc.last_run_at, sc.next_run_at, sc.created_at
		FROM schedules sc
		JOIN projects p ON p.id = sc.project_id
	`
	var args []any
	if projectSlug != "" {
		q += ` WHERE p.slug = $1 `
		args = append(args, projectSlug)
	}
	q += ` ORDER BY sc.created_at ASC`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Schedule
	for rows.Next() {
		var sc model.Schedule
		var nth []byte
		if err := rows.Scan(&sc.ID, &sc.ProjectID, &sc.ProjectSlug, &sc.Name, &sc.CronExpr, &nth, &sc.Timezone,
			&sc.TargetKind, &sc.AssumedRole, &sc.Backend, &sc.PromptTemplate, &sc.OverlapPolicy,
			&sc.Enabled, &sc.LastRunAt, &sc.NextRunAt, &sc.CreatedAt); err != nil {
			return nil, err
		}
		if len(nth) > 0 {
			var nw model.NthWeekday
			if json.Unmarshal(nth, &nw) == nil && nw.Nth > 0 {
				sc.NthWeekday = &nw
			}
		}
		out = append(out, sc)
	}
	return out, rows.Err()
}

func (s *Store) GetSchedule(ctx context.Context, id string) (model.Schedule, error) {
	var sc model.Schedule
	var nth []byte
	err := s.pool.QueryRow(ctx, `
		SELECT sc.id, sc.project_id, p.slug, sc.name, sc.cron_expr, sc.nth_weekday, sc.timezone,
		       sc.target_kind, sc.assumed_role, sc.backend, sc.prompt_template, sc.overlap_policy,
		       sc.enabled, sc.last_run_at, sc.next_run_at, sc.created_at
		FROM schedules sc
		JOIN projects p ON p.id = sc.project_id
		WHERE sc.id = $1
	`, id).Scan(&sc.ID, &sc.ProjectID, &sc.ProjectSlug, &sc.Name, &sc.CronExpr, &nth, &sc.Timezone,
		&sc.TargetKind, &sc.AssumedRole, &sc.Backend, &sc.PromptTemplate, &sc.OverlapPolicy,
		&sc.Enabled, &sc.LastRunAt, &sc.NextRunAt, &sc.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Schedule{}, ErrNotFound
	}
	if err != nil {
		return model.Schedule{}, err
	}
	if len(nth) > 0 {
		var nw model.NthWeekday
		if json.Unmarshal(nth, &nw) == nil && nw.Nth > 0 {
			sc.NthWeekday = &nw
		}
	}
	return sc, nil
}

func (s *Store) CreateSchedule(ctx context.Context, sc model.Schedule) (model.Schedule, error) {
	var nthParam any
	if sc.NthWeekday != nil {
		b, _ := json.Marshal(sc.NthWeekday)
		nthParam = string(b)
	}
	if sc.Timezone == "" {
		sc.Timezone = "America/New_York"
	}
	if sc.OverlapPolicy == "" {
		sc.OverlapPolicy = "forbid"
	}
	if sc.TargetKind == "" {
		sc.TargetKind = "herdr_run"
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO schedules (project_id, name, cron_expr, nth_weekday, timezone, target_kind, assumed_role, backend, prompt_template, overlap_policy, enabled, next_run_at)
		VALUES ($1, $2, $3, $4::jsonb, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING id, created_at
	`, sc.ProjectID, sc.Name, sc.CronExpr, nthParam, sc.Timezone, sc.TargetKind, sc.AssumedRole, sc.Backend, sc.PromptTemplate, sc.OverlapPolicy, sc.Enabled, sc.NextRunAt).Scan(&sc.ID, &sc.CreatedAt)
	return sc, err
}

func (s *Store) SetScheduleEnabled(ctx context.Context, id string, enabled bool, nextRun *time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE schedules SET enabled = $2, next_run_at = $3 WHERE id = $1`, id, enabled, nextRun)
	return err
}

func (s *Store) UpdateSchedule(ctx context.Context, sc model.Schedule) (model.Schedule, error) {
	var nthParam any
	if sc.NthWeekday != nil {
		b, _ := json.Marshal(sc.NthWeekday)
		nthParam = string(b)
	}
	if sc.Timezone == "" {
		sc.Timezone = "America/New_York"
	}
	if sc.OverlapPolicy == "" {
		sc.OverlapPolicy = "forbid"
	}
	res, err := s.pool.Exec(ctx, `
		UPDATE schedules
		SET name = $2, cron_expr = $3, nth_weekday = $4::jsonb, timezone = $5,
		    assumed_role = $6, backend = $7, prompt_template = $8, overlap_policy = $9,
		    next_run_at = $10
		WHERE id = $1
	`, sc.ID, sc.Name, sc.CronExpr, nthParam, sc.Timezone, sc.AssumedRole, sc.Backend, sc.PromptTemplate, sc.OverlapPolicy, sc.NextRunAt)
	if err != nil {
		return model.Schedule{}, err
	}
	if res.RowsAffected() == 0 {
		return model.Schedule{}, ErrNotFound
	}
	return s.GetSchedule(ctx, sc.ID)
}

func (s *Store) DeleteSchedule(ctx context.Context, id string) error {
	res, err := s.pool.Exec(ctx, `DELETE FROM schedules WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if res.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateScheduleTimes(ctx context.Context, id string, lastRun *time.Time, nextRun *time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE schedules SET last_run_at = COALESCE($2, last_run_at), next_run_at = $3 WHERE id = $1`, id, lastRun, nextRun)
	return err
}

func (s *Store) HasActiveRunForSchedule(ctx context.Context, scheduleID string) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM agent_runs
			WHERE schedule_id = $1 AND status IN `+activeRunStatusesSQL+`
		)
	`, scheduleID).Scan(&exists)
	return exists, err
}

// RunnerHeartbeat records that the runner still tracks these runs, and
// returns every launched run (booting..blocked) plus the listed ones in any
// status, so the runner can adopt runs it lost track of and drop runs that
// ended server-side (finish_run, a stop from the UI, the stale sweeper).
func (s *Store) RunnerHeartbeat(ctx context.Context, seenIDs []string) ([]model.AgentRun, error) {
	if len(seenIDs) > 0 {
		if _, err := s.pool.Exec(ctx, `UPDATE agent_runs SET runner_seen_at = now() WHERE id = ANY($1)`, seenIDs); err != nil {
			return nil, err
		}
	}
	if seenIDs == nil {
		seenIDs = []string{}
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+runColumns+`
		FROM agent_runs r
		JOIN projects p ON p.id = r.project_id
		LEFT JOIN tickets t ON t.id = r.ticket_id
		WHERE r.status IN `+launchedRunStatusesSQL+` OR r.id = ANY($1)
		ORDER BY r.created_at ASC
	`, seenIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.AgentRun
	for rows.Next() {
		var r model.AgentRun
		if err := rows.Scan(runScanTargets(&r)...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LaunchedRunBackends returns the backend of every launched run, for lane
// accounting that survives runner restarts.
func (s *Store) LaunchedRunBackends(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT backend FROM agent_runs WHERE status IN `+laneRunStatusesSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var b string
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// TouchRunMCP records an MCP call by a run's agent.
func (s *Store) TouchRunMCP(ctx context.Context, runID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE agent_runs SET last_mcp_at = now() WHERE id = $1`, runID)
	return err
}

// SetRunNudges records how many times the watchdog has nudged a run.
func (s *Store) SetRunNudges(ctx context.Context, runID string, n int) error {
	_, err := s.pool.Exec(ctx, `UPDATE agent_runs SET nudge_count = GREATEST(nudge_count, $2) WHERE id = $1`, runID, n)
	return err
}

// CloseRun ends an active run with an outcome. It returns ErrConflict if
// the run already ended (or already has an outcome), so two closers (the
// agent's finish_run racing the watchdog) settle on exactly one.
func (s *Store) CloseRun(ctx context.Context, runID string, status model.RunStatus, outcome model.RunOutcome, summary, lastErr string, verdict ...model.ReviewVerdict) (model.AgentRun, error) {
	return s.CloseRunWithEffects(ctx, runID, status, outcome, summary, lastErr, nil, verdict...)
}

// CloseRunWithEffects does what CloseRun does and runs effects in the same
// Postgres transaction, before commit: the run's close and the ticket/lease
// consequences commit together or not at all. effects receives the closed
// run and a Tx handle; an error rolls both back. ErrConflict still means only
// that the run itself had already ended.
func (s *Store) CloseRunWithEffects(ctx context.Context, runID string, status model.RunStatus, outcome model.RunOutcome, summary, lastErr string, effects func(ctx context.Context, tx *Tx, closed model.AgentRun) error, verdict ...model.ReviewVerdict) (model.AgentRun, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.AgentRun{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	closed, effectsTx, err := s.closeRunInTx(ctx, tx, runID, status, outcome, summary, lastErr, effects, verdict...)
	if err != nil {
		return model.AgentRun{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.AgentRun{}, err
	}
	for _, id := range effectsTx.touched {
		s.notifyTicketsChanged(id)
	}
	s.postStackedDepNotices(ctx, effectsTx.stackedNotices)
	s.notifyRunsChanged()
	return closed, nil
}

// closeRunInTx is CloseRunWithEffects' body inside the caller's transaction.
// It returns the closed run and the Tx handle carrying the ticket ids whose
// post-commit hooks must fire. Resident rotation uses it to close the old
// resident run and queue its replacement in one transaction.
func (s *Store) closeRunInTx(ctx context.Context, tx pgx.Tx, runID string, status model.RunStatus, outcome model.RunOutcome, summary, lastErr string, effects func(ctx context.Context, tx *Tx, closed model.AgentRun) error, verdict ...model.ReviewVerdict) (model.AgentRun, *Tx, error) {
	var projectID string
	var ticketID *string
	err := tx.QueryRow(ctx, `
		UPDATE agent_runs
		SET status = $2,
		    outcome = $3,
		    outcome_summary = $4,
		    last_error = CASE WHEN $5 <> '' THEN $5 ELSE last_error END,
		    reported_at = now(),
		    finished_at = COALESCE(finished_at, now()),
		    waited_seconds = waited_seconds + CASE WHEN wait_started_at IS NOT NULL
		        THEN GREATEST(0, EXTRACT(EPOCH FROM (now() - wait_started_at))::bigint) ELSE 0 END,
		    wait_started_at = NULL,
		    cold_parked_at = NULL,
		    cold_compacted = false
		WHERE id = $1 AND outcome = '' AND status IN `+activeRunStatusesSQL+`
		RETURNING project_id, ticket_id
	`, runID, string(status), string(outcome), summary, lastErr).Scan(&projectID, &ticketID)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.AgentRun{}, nil, ErrConflict
	}
	if err != nil {
		return model.AgentRun{}, nil, err
	}

	subject := ""
	if ticketID != nil && *ticketID != "" {
		_ = tx.QueryRow(ctx, `SELECT key FROM tickets WHERE id = $1`, *ticketID).Scan(&subject)
	}
	ev := events.Event{
		Type:             events.TypeRunFinished,
		Source:           events.SourceProjects,
		ProjectID:        projectID,
		TicketID:         ptrString(ticketID),
		RunID:            runID,
		Subject:          subject,
		ActorPrincipalID: eventCallerPrincipalID(ctx),
		TrustTier:        eventTrust(ctx, model.TrustInternal),
		CausedByRunID:    eventCausedByRunID(ctx),
		Data:             events.RunFinishedData{Outcome: outcome},
	}
	if len(verdict) > 0 {
		ev.Data = events.RunFinishedData{Outcome: outcome, Verdict: verdict[0]}
	}
	if status != model.RunFinished {
		ev.Type = events.TypeRunAbandoned
		ev.Data = events.RunAbandonedData{Status: status, Reason: lastErr}
	}
	if _, err := events.Emit(ctx, tx, ev); err != nil {
		return model.AgentRun{}, nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE event_subscriptions SET status = 'cancelled'
		WHERE owner_kind = 'run' AND run_id = $1 AND status = 'open'
	`, runID); err != nil {
		return model.AgentRun{}, nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE clarifications SET status = 'cancelled'
		WHERE run_id = $1 AND status = 'open'
	`, runID); err != nil {
		return model.AgentRun{}, nil, err
	}
	closed, err := getRun(ctx, tx, runID)
	if err != nil {
		return model.AgentRun{}, nil, err
	}
	effectsTx := &Tx{tx: tx}
	if effects != nil {
		if err := effects(ctx, effectsTx, closed); err != nil {
			return model.AgentRun{}, nil, &EffectError{Err: err}
		}
	}
	return closed, effectsTx, nil
}

// EffectError reports a failure inside a CloseRunWithEffects transaction.
// It deliberately does not unwrap, so errors.Is(err, ErrConflict) keeps
// meaning "the run had already ended", not a ticket conflict.
type EffectError struct{ Err error }

func (e *EffectError) Error() string { return "close run effects: " + e.Err.Error() }

// CancelQueuedRun abandons a run the runner hasn't claimed yet. ErrConflict:
// it was claimed (or ended) first, and has to be stopped through the runner.
func (s *Store) CancelQueuedRun(ctx context.Context, runID, why string) (model.AgentRun, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE agent_runs
		SET status = 'abandoned', outcome_summary = $2, reported_at = now(), finished_at = now()
		WHERE id = $1 AND status = 'queued'
	`, runID, why)
	if err != nil {
		return model.AgentRun{}, err
	}
	if tag.RowsAffected() == 0 {
		return model.AgentRun{}, ErrConflict
	}
	s.notifyRunsChanged()
	return s.GetRun(ctx, runID)
}

// ListRunSteering returns the messages queued for a run, oldest first.
func (s *Store) ListRunSteering(ctx context.Context, runID string) ([]model.SteeringMessage, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, run_id, sender_discord_id, mode, kind, compact, message, status, error, created_at, delivered_at
		FROM steering_queue WHERE run_id = $1 ORDER BY created_at
	`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.SteeringMessage
	for rows.Next() {
		var m model.SteeringMessage
		if err := rows.Scan(&m.ID, &m.RunID, &m.SenderDiscordID, &m.Mode, &m.Kind, &m.Compact, &m.Message, &m.Status, &m.Error, &m.CreatedAt, &m.DeliveredAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) DeleteRoleBinding(ctx context.Context, id string) (model.PrincipalRoleBinding, error) {
	var b model.PrincipalRoleBinding
	err := s.pool.QueryRow(ctx, `
		DELETE FROM principal_role_bindings WHERE id = $1
		RETURNING id, principal_id, role_name, project_id, created_at
	`, id).Scan(&b.ID, &b.PrincipalID, &b.RoleName, &b.ProjectID, &b.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

// RequeueOrphanedClaims puts runs back in the queue whose claim response was
// lost (or whose launch never reached the runner): still booting, no hc
// terminal recorded, never seen by a heartbeat, and claimed over two minutes
// ago. Requeue rather than block so no triage is needed; a tracked run is
// heartbeat-stamped within seconds even while launching, so only lost claims
// match.
func (s *Store) RequeueOrphanedClaims(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE agent_runs
		SET status = 'queued',
		    started_at = NULL,
		    hc_addr = '',
		    hc_name = '',
		    runner_seen_at = NULL
		WHERE status = 'booting'
		  AND hc_addr = ''
		  AND hc_name = ''
		  AND runner_seen_at IS NULL
		  AND started_at < now() - interval '2 minutes'
	`)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() > 0 {
		s.notifyRunsChanged()
	}
	return tag.RowsAffected(), nil
}

// ListStaleRuns returns launched runs the runner has not reported on since
// cutoff (or, never seen, that started before it). Waiting and waking runs
// are left alone: their waits, subscriptions and wake rows are durable and
// cold parking resumes them with `pi --session <run id>` when a runner comes
// back, so a herdr restart or runner outage must not close them as lost.
func (s *Store) ListStaleRuns(ctx context.Context, cutoff time.Time) ([]model.AgentRun, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+runColumns+`
		FROM agent_runs r
		JOIN projects p ON p.id = r.project_id
		LEFT JOIN tickets t ON t.id = r.ticket_id
		WHERE r.status IN `+launchedRunStatusesSQL+`
		  AND r.status NOT IN ('waiting', 'waking')
		  AND COALESCE(r.runner_seen_at, r.started_at, r.created_at) < $1
	`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.AgentRun
	for rows.Next() {
		var r model.AgentRun
		if err := rows.Scan(runScanTargets(&r)...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ActiveRunCounts counts active runs (queued included) per backend spec,
// for model selection's concurrency limits.
func (s *Store) ActiveRunCounts(ctx context.Context) (map[string]int, error) {
	rows, err := s.pool.Query(ctx, `SELECT backend, count(*) FROM agent_runs WHERE status IN `+loadRunStatusesSQL+` GROUP BY backend`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var b string
		var n int
		if err := rows.Scan(&b, &n); err != nil {
			return nil, err
		}
		out[b] = n
	}
	return out, rows.Err()
}

// SaveUsage stores the runner's quota probes.
func (s *Store) SaveUsage(ctx context.Context, reports []catalog.ProviderUsage) error {
	for _, u := range reports {
		if u.Provider == "" {
			continue
		}
		raw, _ := json.Marshal(u)
		if _, err := s.pool.Exec(ctx, `
			INSERT INTO provider_usage (provider, report, fetched_at) VALUES ($1, $2::jsonb, $3)
			ON CONFLICT (provider) DO UPDATE SET report = EXCLUDED.report, fetched_at = EXCLUDED.fetched_at
		`, u.Provider, string(raw), u.FetchedAt); err != nil {
			return err
		}
	}
	return nil
}

// LoadUsage returns the latest probe per provider.
func (s *Store) LoadUsage(ctx context.Context) (map[string]*catalog.ProviderUsage, error) {
	rows, err := s.pool.Query(ctx, `SELECT report FROM provider_usage`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*catalog.ProviderUsage{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var u catalog.ProviderUsage
		if json.Unmarshal(raw, &u) == nil && u.Provider != "" {
			out[u.Provider] = &u
		}
	}
	return out, rows.Err()
}

// QueuedRunCount counts runs waiting for a lane.
func (s *Store) QueuedRunCount(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM agent_runs WHERE status = 'queued'`).Scan(&n)
	return n, err
}

// CountChildRuns counts the runs a run dispatched.
func (s *Store) CountChildRuns(ctx context.Context, parentID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM agent_runs WHERE parent_run_id = $1`, parentID).Scan(&n)
	return n, err
}

// LastRunAt returns when the latest run in a role was created for a ticket.
func (s *Store) LastRunAt(ctx context.Context, ticketID, role string) (*time.Time, error) {
	var t *time.Time
	err := s.pool.QueryRow(ctx, `SELECT max(created_at) FROM agent_runs WHERE ticket_id = $1 AND assumed_role = $2`, ticketID, role).Scan(&t)
	return t, err
}

// LastConflictFixEndedAt returns when the latest conflict-fix run on a
// ticket ended, or nil if none has ended. The brief uses it to require a
// probe newer than the last resolver run before offering another fix
// (INFRA-75): otherwise the old conflicting row is just "resolution pushed;
// waiting for the next probe". Active runs are excluded by status.
func (s *Store) LastConflictFixEndedAt(ctx context.Context, ticketID string) (*time.Time, error) {
	var t *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT max(COALESCE(finished_at, reported_at, created_at))
		FROM agent_runs
		WHERE ticket_id = $1 AND purpose = $2 AND status NOT IN `+activeRunStatusesSQL,
		ticketID, string(model.PurposeConflictFix)).Scan(&t)
	return t, err
}

// LastWorkEndedAt returns when the latest work that changes a ticket's PR
// ended: a worker's pr_opened run, or a conflict-fix run (INFRA-70-D). The
// brief compares it with the last reviewer run: work newer than the last
// review needs a delta re-review without the usual stale-review wait. Active
// runs are excluded.
func (s *Store) LastWorkEndedAt(ctx context.Context, ticketID string) (*time.Time, error) {
	var t *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT max(COALESCE(finished_at, reported_at, created_at))
		FROM agent_runs
		WHERE ticket_id = $1 AND status NOT IN `+activeRunStatusesSQL+`
		  AND ((assumed_role = 'worker' AND purpose = $2 AND outcome = 'pr_opened')
		       OR purpose = $3)
	`, ticketID, string(model.PurposeDefault), string(model.PurposeConflictFix)).Scan(&t)
	return t, err
}

// LastReviewerRun returns the ticket's most recent reviewer run that ended,
// with its summary and recorded PR head for a delta re-review's previous
// review (INFRA-70-D). ErrNotFound if the ticket was never reviewed.
func (s *Store) LastReviewerRun(ctx context.Context, ticketID string) (model.AgentRun, error) {
	var r model.AgentRun
	err := s.pool.QueryRow(ctx, `
		SELECT `+runColumns+`
		FROM agent_runs r
		JOIN projects p ON p.id = r.project_id
		LEFT JOIN tickets t ON t.id = r.ticket_id
		WHERE r.ticket_id = $1 AND r.assumed_role = 'reviewer' AND r.status NOT IN `+activeRunStatusesSQL+`
		ORDER BY r.created_at DESC
		LIMIT 1
	`, ticketID).Scan(runScanTargets(&r)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.AgentRun{}, ErrNotFound
	}
	return r, err
}

// LastTransitionTo returns when a ticket last moved into a status.
func (s *Store) LastTransitionTo(ctx context.Context, ticketID string, to model.TicketStatus) (*time.Time, error) {
	var t *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT max(created_at) FROM ticket_events
		WHERE ticket_id = $1 AND kind = 'transition' AND payload->>'to' = $2
	`, ticketID, string(to)).Scan(&t)
	return t, err
}

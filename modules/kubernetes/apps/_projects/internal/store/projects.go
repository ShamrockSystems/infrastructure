package store

// Projects and epics.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/model"
)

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
			return model.Project{}, fmt.Errorf("invalid orchestration_mode %q: want %s or %s", mode, model.OrchestrationModeScheduled, model.OrchestrationModeReactive)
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

package store

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/github"
	"shamrock.systems/projects/internal/model"
)

// FindGitHubProject returns the active project whose repo_url names the
// repository (owner/repo, case-insensitive, with or without .git). ok is
// false when no project names it, in which case the webhook is ignored.
func (s *Store) FindGitHubProject(ctx context.Context, repo string) (model.Project, bool, error) {
	key := github.RepoKey(repo)
	if key == "" {
		return model.Project{}, false, nil
	}
	projects, err := s.ListProjects(ctx, false)
	if err != nil {
		return model.Project{}, false, err
	}
	for _, p := range projects {
		if github.RepoKey(p.RepoURL) == key {
			return p, true, nil
		}
	}
	return model.Project{}, false, nil
}

// FindGitHubTicket maps a GitHub event to a ticket in the project: first by
// the ticket's stored pr_url, then by an agent/<key> branch. ok is false when
// neither matches.
func (s *Store) FindGitHubTicket(ctx context.Context, projectID, prURL, branch string) (model.Ticket, bool, error) {
	if prURL = strings.TrimSpace(prURL); prURL != "" {
		var id string
		err := s.pool.QueryRow(ctx, `
			SELECT id FROM tickets
			WHERE project_id = $1
			  AND pr_url <> ''
			  AND lower(rtrim(pr_url, '/')) = lower(rtrim($2, '/'))
			ORDER BY updated_at DESC
			LIMIT 1
		`, projectID, prURL).Scan(&id)
		if err == nil {
			t, err := s.GetTicketByID(ctx, id)
			if err != nil {
				return model.Ticket{}, false, err
			}
			return t, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return model.Ticket{}, false, err
		}
	}
	if key := github.TicketKeyFromBranch(branch); key != "" {
		var id string
		err := s.pool.QueryRow(ctx, `
			SELECT id FROM tickets
			WHERE project_id = $1 AND upper(key) = upper($2)
			LIMIT 1
		`, projectID, key).Scan(&id)
		if err == nil {
			t, err := s.GetTicketByID(ctx, id)
			if err != nil {
				return model.Ticket{}, false, err
			}
			return t, true, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return model.Ticket{}, false, err
		}
	}
	return model.Ticket{}, false, nil
}

// EmitEventOnce writes ev in its own transaction unless ev.DedupeKey is
// already in the log, in which case it writes nothing and returns
// inserted=false. It takes the same advisory transaction lock as
// events.Emit before checking, so concurrent replays cannot both insert and
// the unique dedupe_key cannot turn a replay into an error.
func (s *Store) EmitEventOnce(ctx context.Context, ev events.Event) (events.Event, bool, error) {
	return s.EmitEventOnceWith(ctx, ev, nil)
}

// EmitEventOnceWith is EmitEventOnce plus then, run inside the same
// transaction after the insert with the recorded event (seq and time set).
// The webhook uses it to apply the CI reducer (INFRA-134) so the github.*
// event, the derived CI rows and any ci.main.changed event commit or roll
// back together. A duplicate delivery (inserted=false) never runs then; an
// error from then rolls the insert back too.
func (s *Store) EmitEventOnceWith(ctx context.Context, ev events.Event, then func(context.Context, pgx.Tx, events.Event) error) (events.Event, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return events.Event{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if ev.DedupeKey != "" {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, events.AdvisoryLockID); err != nil {
			return events.Event{}, false, err
		}
		var one int
		err := tx.QueryRow(ctx, `SELECT 1 FROM events WHERE dedupe_key = $1`, ev.DedupeKey).Scan(&one)
		if err == nil {
			return events.Event{}, false, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return events.Event{}, false, err
		}
	}
	out, err := events.Emit(ctx, tx, ev)
	if err != nil {
		return events.Event{}, false, err
	}
	if then != nil {
		if err := then(ctx, tx, out); err != nil {
			return events.Event{}, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return events.Event{}, false, err
	}
	return out, true, nil
}

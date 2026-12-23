package store

// Cron schedules that start runs.

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/model"
)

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

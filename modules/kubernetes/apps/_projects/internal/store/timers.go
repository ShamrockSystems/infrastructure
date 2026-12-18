package store

// Timer and capacity event sources (INFRA-37-F).
//
// Timers (023_timers.sql) fire from the scheduler's 5 s timer tick through
// FireDueTimers: one transaction per firing locks the due row with FOR
// UPDATE SKIP LOCKED, emits timer.fired deduped on
// events.TimerDedupeKey(id, next_fire_at), and advances or closes the timer,
// so a firing is emitted once even across crashes or a second replica.
//
// Schedules stay in `schedules` and keep their own trigger path; the
// scheduler calls EmitScheduleFired for each due firing, deduped per
// (schedule, next_run_at), so a firing that is retried after a failed
// trigger is still one event.
//
// capacity.changed is emitted by RecordCapacity after a usage report: the
// tiers with budget are compared, per project, with the last
// capacity.changed event in that project's log. Comparing with the log
// rather than with the previous report also catches changes that came from
// time passing (a window resetting, a probe going stale) at the next report.
// A project with no earlier capacity.changed (new, or pruned past
// retention) gets one with previous [].

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

// maxTimerFiringsPerTick bounds one FireDueTimers call, so a backlog after
// downtime cannot hold the scheduler for long; the rest fire next tick.
const maxTimerFiringsPerTick = 200

const timerSelect = `
	SELECT id, project_id, kind, cron_expr, nth_weekday, timezone,
	       next_fire_at, last_fired_at, fire_count, status,
	       COALESCE(run_id, ''), COALESCE(ticket_id, ''), note,
	       COALESCE(created_by, ''), created_at
	FROM timers
`

func scanTimer(row interface{ Scan(...any) error }) (model.Timer, error) {
	var t model.Timer
	var nth []byte
	if err := row.Scan(&t.ID, &t.ProjectID, &t.Kind, &t.CronExpr, &nth, &t.Timezone,
		&t.NextFireAt, &t.LastFiredAt, &t.FireCount, &t.Status,
		&t.RunID, &t.TicketID, &t.Note, &t.CreatedBy, &t.CreatedAt); err != nil {
		return model.Timer{}, err
	}
	if len(nth) > 0 {
		var nw model.NthWeekday
		if json.Unmarshal(nth, &nw) == nil && nw.Nth > 0 {
			t.NthWeekday = &nw
		}
	}
	return t, nil
}

// CreateTimer stores an active timer. The caller validates the spec and
// resolves NextFireAt (scheduler.PlanTimer); this only checks the invariants
// the table enforces anyway, with clearer errors.
func (s *Store) CreateTimer(ctx context.Context, t model.Timer) (model.Timer, error) {
	if t.ProjectID == "" {
		return model.Timer{}, errors.New("timer: project is required")
	}
	if t.NextFireAt == nil {
		return model.Timer{}, errors.New("timer: next_fire_at is required")
	}
	switch t.Kind {
	case model.TimerOnce:
		t.CronExpr = ""
		t.NthWeekday = nil
	case model.TimerCron:
		if t.CronExpr == "" {
			return model.Timer{}, errors.New("timer: cron timer needs a cron expression")
		}
	default:
		return model.Timer{}, fmt.Errorf("timer: invalid kind %q", t.Kind)
	}
	if t.Timezone == "" {
		t.Timezone = "UTC"
	}
	var nth any
	if t.NthWeekday != nil && t.NthWeekday.Nth > 0 {
		raw, err := json.Marshal(t.NthWeekday)
		if err != nil {
			return model.Timer{}, err
		}
		nth = string(raw)
	}
	row := s.pool.QueryRow(ctx, `
		INSERT INTO timers (project_id, kind, cron_expr, nth_weekday, timezone, next_fire_at,
		                    run_id, ticket_id, note, created_by)
		VALUES ($1, $2, $3, $4::jsonb, $5, $6, NULLIF($7, ''), NULLIF($8, ''), $9, NULLIF($10, ''))
		RETURNING id, project_id, kind, cron_expr, nth_weekday, timezone,
		          next_fire_at, last_fired_at, fire_count, status,
		          COALESCE(run_id, ''), COALESCE(ticket_id, ''), note,
		          COALESCE(created_by, ''), created_at
	`, t.ProjectID, t.Kind, t.CronExpr, nth, t.Timezone, t.NextFireAt.UTC(),
		t.RunID, t.TicketID, t.Note, t.CreatedBy)
	return scanTimer(row)
}

// GetTimer returns one timer, or ErrNotFound.
func (s *Store) GetTimer(ctx context.Context, id string) (model.Timer, error) {
	t, err := scanTimer(s.pool.QueryRow(ctx, timerSelect+` WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Timer{}, ErrNotFound
	}
	return t, err
}

// ListTimers lists a project's timers, newest first; activeOnly keeps only
// timers that will still fire.
func (s *Store) ListTimers(ctx context.Context, projectID string, activeOnly bool) ([]model.Timer, error) {
	q := timerSelect + ` WHERE project_id = $1`
	if activeOnly {
		q += ` AND status = 'active'`
	}
	q += ` ORDER BY created_at DESC, id LIMIT 500`
	rows, err := s.pool.Query(ctx, q, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Timer
	for rows.Next() {
		t, err := scanTimer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CancelTimer stops an active timer. ErrNotFound if it does not exist;
// ErrConflict if it already finished or was cancelled.
func (s *Store) CancelTimer(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE timers SET status = 'cancelled', next_fire_at = NULL
		WHERE id = $1 AND status = 'active'
	`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	if _, err := s.GetTimer(ctx, id); err != nil {
		return err
	}
	return ErrConflict
}

// TimerNext computes a timer's next firing after it fired at `now`; nil ends
// the timer. It is the scheduler's cron evaluation, passed in because the
// store cannot import the scheduler.
type TimerNext func(t model.Timer, now time.Time) (*time.Time, error)

// FireDueTimers fires every active timer whose next_fire_at is at or before
// now (up to a per-call bound), each in its own transaction, and returns how
// many timer.fired events it emitted. A timer whose next firing cannot be
// computed (a cron expression that no longer parses) is cancelled after
// this firing rather than retried every tick.
func (s *Store) FireDueTimers(ctx context.Context, now time.Time, next TimerNext) (int, error) {
	fired := 0
	for i := 0; i < maxTimerFiringsPerTick; i++ {
		ok, emitted, err := s.fireOneTimer(ctx, now.UTC(), next)
		if err != nil {
			return fired, err
		}
		if emitted {
			fired++
		}
		if !ok {
			break
		}
	}
	return fired, nil
}

// fireOneTimer handles the earliest due timer. ok is false when none is due.
func (s *Store) fireOneTimer(ctx context.Context, now time.Time, next TimerNext) (ok, emitted bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	t, err := scanTimer(tx.QueryRow(ctx, timerSelect+`
		WHERE status = 'active' AND next_fire_at <= $1
		ORDER BY next_fire_at, id
		LIMIT 1
		FOR UPDATE SKIP LOCKED
	`, now))
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, tx.Commit(ctx)
	}
	if err != nil {
		return false, false, err
	}
	scheduled := t.NextFireAt.UTC()
	kind := t.Kind
	emitted, err = emitOnceInTx(ctx, tx, events.Event{
		Type:      events.TypeTimerFired,
		Source:    events.SourceTimer,
		ProjectID: t.ProjectID,
		TicketID:  t.TicketID,
		RunID:     t.RunID,
		Subject:   events.TimerSubject(t.ID),
		TrustTier: model.TrustInternal,
		Time:      now,
		Data:      events.TimerFiredData{TimerID: t.ID, Kind: kind, ScheduledAt: scheduled},
		DedupeKey: events.TimerDedupeKey(t.ID, scheduled),
	})
	if err != nil {
		return false, false, err
	}

	status := model.TimerActive
	var nextAt *time.Time
	if next != nil {
		nextAt, err = next(t, now)
	} else if t.Kind == model.TimerCron {
		err = errors.New("no cron evaluator")
	}
	switch {
	case err != nil:
		status, nextAt = model.TimerCancelled, nil
	case nextAt == nil:
		status = model.TimerDone
	case !nextAt.After(scheduled):
		// A next firing that does not move forward would fire forever.
		status, nextAt = model.TimerCancelled, nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE timers
		SET next_fire_at = $2, status = $3, last_fired_at = $4,
		    fire_count = fire_count + CASE WHEN $5 THEN 1 ELSE 0 END
		WHERE id = $1
	`, t.ID, nextAt, status, now, emitted); err != nil {
		return false, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, false, err
	}
	return true, emitted, nil
}

// emitOnceInTx emits ev inside tx unless its dedupe key is already in the
// log. It takes the event advisory lock first (Emit takes it again; advisory
// locks are re-entrant within a session) so the check and insert cannot
// race another emitter.
func emitOnceInTx(ctx context.Context, tx pgx.Tx, ev events.Event) (bool, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, events.AdvisoryLockID); err != nil {
		return false, err
	}
	if ev.DedupeKey != "" {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE dedupe_key = $1)`, ev.DedupeKey).Scan(&exists); err != nil {
			return false, err
		}
		if exists {
			return false, nil
		}
	}
	if _, err := events.Emit(ctx, tx, ev); err != nil {
		return false, err
	}
	return true, nil
}

// EmitScheduleFired records that a schedule's firing at scheduledAt came due:
// timer.fired {schedule_id}, deduped per (schedule, scheduledAt). It is
// independent of whether the firing queued a run (overlap, no budget).
func (s *Store) EmitScheduleFired(ctx context.Context, sc model.Schedule, scheduledAt, now time.Time) (bool, error) {
	_, inserted, err := s.EmitEventOnce(ctx, events.Event{
		Type:      events.TypeTimerFired,
		Source:    events.SourceTimer,
		ProjectID: sc.ProjectID,
		Subject:   events.ScheduleSubject(sc.ID),
		TrustTier: model.TrustInternal,
		Time:      now.UTC(),
		Data:      events.TimerFiredData{ScheduleID: sc.ID, Kind: "schedule", ScheduledAt: scheduledAt.UTC()},
		DedupeKey: events.ScheduleDedupeKey(sc.ID, scheduledAt),
	})
	return inserted, err
}

// RecordCapacity emits capacity.changed into every project whose last
// capacity.changed named a different set of tiers with budget (or that has
// none yet). tiers need not be sorted. It returns the number of events.
func (s *Store) RecordCapacity(ctx context.Context, tiers []int) (int, error) {
	cur := normalizeTiers(tiers)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Serialize concurrent reports: each compares against what the other
	// emitted.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, events.AdvisoryLockID); err != nil {
		return 0, err
	}
	rows, err := tx.Query(ctx, `
		SELECT p.id,
		       (SELECT e.data FROM events e
		        WHERE e.project_id = p.id AND e.type = $1
		        ORDER BY e.seq DESC LIMIT 1)
		FROM projects p
		ORDER BY p.id
	`, events.TypeCapacityChanged)
	if err != nil {
		return 0, err
	}
	type proj struct {
		id   string
		prev []int
		seen bool
	}
	var projects []proj
	for rows.Next() {
		p := proj{prev: []int{}}
		var raw []byte
		if err := rows.Scan(&p.id, &raw); err != nil {
			rows.Close()
			return 0, err
		}
		if len(raw) > 0 {
			var d events.CapacityChangedData
			if json.Unmarshal(raw, &d) == nil {
				p.prev, p.seen = normalizeTiers(d.TiersAvailable), true
			}
		}
		projects = append(projects, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	n := 0
	for _, p := range projects {
		if p.seen && slices.Equal(p.prev, cur) {
			continue
		}
		if _, err := events.Emit(ctx, tx, events.Event{
			Type:      events.TypeCapacityChanged,
			Source:    events.SourceProjects,
			ProjectID: p.id,
			Subject:   "capacity",
			TrustTier: model.TrustInternal,
			Data:      events.CapacityChangedData{TiersAvailable: cur, Previous: p.prev},
		}); err != nil {
			return 0, err
		}
		n++
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return n, nil
}

// normalizeTiers sorts and dedupes tiers and never returns nil, so the event
// carries [] rather than null.
func normalizeTiers(tiers []int) []int {
	out := make([]int, 0, len(tiers))
	for _, t := range tiers {
		if !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out
}

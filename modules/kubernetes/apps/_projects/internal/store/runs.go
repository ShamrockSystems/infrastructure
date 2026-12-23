package store

// Agent runs: create, claim, list, status and activity, close, and the
// queries the runner, scheduler and brief make about them.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

// ── Runs, Steering & Schedules ───────────────────────────────────────────────

// runColumns and runScanTargets keep every agent_runs query reading the same
// columns in the same order. Queries alias agent_runs as r, projects as p and
// tickets as t (LEFT JOIN).
const runColumns = `r.id, r.project_id, p.slug, r.ticket_id, COALESCE(t.key, ''), r.schedule_id,
		       r.requested_by_principal_id, r.assumed_role, r.backend, r.prompt, r.hc_addr, r.hc_name,
		       r.status, r.turn_count, r.last_error, r.outcome, r.outcome_summary, r.nudge_count,
		       r.created_at, r.started_at, r.finished_at, r.reported_at, r.runner_seen_at, r.last_mcp_at,
		       p.repo_url, p.base_branch, r.model_note, r.parent_run_id, COALESCE(t.pr_url, ''),
		       r.review_head_sha, r.purpose, r.agenda, r.waited_seconds, r.wait_started_at,
		       r.cold_parked_at, r.cold_compacted`

func runScanTargets(r *model.AgentRun) []any {
	return []any{&r.ID, &r.ProjectID, &r.ProjectSlug, &r.TicketID, &r.TicketKey, &r.ScheduleID,
		&r.RequestedByPrincipalID, &r.AssumedRole, &r.Backend, &r.Prompt, &r.HCAddr, &r.HCName,
		&r.Status, &r.TurnCount, &r.LastError, &r.Outcome, &r.OutcomeSummary, &r.NudgeCount,
		&r.CreatedAt, &r.StartedAt, &r.FinishedAt, &r.ReportedAt, &r.RunnerSeenAt, &r.LastMCPAt,
		&r.RepoURL, &r.BaseBranch, &r.ModelNote, &r.ParentRunID, &r.TicketPRURL,
		&r.ReviewHeadSHA, &r.Purpose, &r.Agenda, &r.WaitedSeconds, &r.WaitStartedAt,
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
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO agent_runs (project_id, ticket_id, schedule_id, requested_by_principal_id, assumed_role, backend, prompt, agenda, status, model_note, parent_run_id, review_head_sha, purpose)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING id, created_at
	`, r.ProjectID, r.TicketID, r.ScheduleID, r.RequestedByPrincipalID, r.AssumedRole, r.Backend, r.Prompt, r.Agenda, string(r.Status), r.ModelNote, r.ParentRunID, r.ReviewHeadSHA, string(r.Purpose)).Scan(&r.ID, &r.CreatedAt); err != nil {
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
// a one-line summary and when a snapshot was last stored. Keep it cheap: list endpoints never return the full JSON.
const runProjectionColumns = `COALESCE(
		NULLIF(r.activity->'current'->>'summary', ''),
		NULLIF(r.activity->'current'->>'tool', ''),
		NULLIF(r.activity->>'status_msg', ''),
		'') AS activity_line,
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
		if err := rows.Scan(append(runScanTargets(&r), &r.ActivityLine, &r.ActivityAt)...); err != nil {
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

	// pick returns the oldest run in status whose backend allow accepts,
	// locked. Every candidate is considered: a LIMIT before the backend
	// filter let 20 runs of a full lane starve every other lane behind
	// them. The rows are read unlocked, then the chosen one is locked and
	// rechecked, so a run another claimer took is skipped.
	pick := func(status string) (string, error) {
		rows, err := tx.Query(ctx, `
			SELECT id, backend FROM agent_runs
			WHERE status = $1
			ORDER BY created_at ASC
		`, status)
		if err != nil {
			return "", err
		}
		var candidates []string
		for rows.Next() {
			var id, backend string
			if err := rows.Scan(&id, &backend); err != nil {
				rows.Close()
				return "", err
			}
			if allow(backend) {
				candidates = append(candidates, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return "", err
		}
		for _, id := range candidates {
			var locked string
			err := tx.QueryRow(ctx, `
				SELECT id FROM agent_runs WHERE id = $1 AND status = $2
				FOR UPDATE SKIP LOCKED
			`, id, status).Scan(&locked)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return "", err
			}
			return locked, nil
		}
		return "", nil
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
	s.notifyRunsChanged()
	return closed, nil
}

// closeRunInTx is CloseRunWithEffects' body inside the caller's transaction.
// It returns the closed run and the Tx handle carrying the ticket ids whose
// post-commit hooks must fire.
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
		    cold_compacted = false,
		    -- The runner stops posting when a run ends, so its last snapshot
		    -- would say working forever; a closed run's agent has exited.
		    -- current is kept as the last thing it was doing. UpdateRunActivity
		    -- only writes active runs, so this stays.
		    activity = CASE WHEN activity IS NULL THEN NULL
		        ELSE jsonb_set(activity, '{state}', '"exited"') END
		WHERE id = $1 AND outcome = '' AND status IN `+activeRunStatusesSQL+`
		RETURNING project_id, ticket_id
	`, runID, string(status), string(outcome), summary, lastErr).Scan(&projectID, &ticketID)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.AgentRun{}, nil, ErrConflict
	}
	if err != nil {
		return model.AgentRun{}, nil, err
	}
	// Steering queued for the run can no longer be delivered; say so instead
	// of leaving it pending forever.
	if _, err := tx.Exec(ctx, `
		UPDATE steering_queue SET status = 'failed', error = 'run ended before delivery'
		WHERE run_id = $1 AND status = 'pending'
	`, runID); err != nil {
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

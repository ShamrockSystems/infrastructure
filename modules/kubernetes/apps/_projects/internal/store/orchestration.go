package store

// Reactive orchestration state (INFRA-37-G, migration 024_orchestration_mode)
// and the pending agenda resident fallback passes use (INFRA-37-H).
//
// orchestration_pending is one coalescing window per reactive project: the
// trigger action appends normalized event entries in the same transaction as
// the event delivery, the reactor reads due rows and QueueOrchestrationPass
// deletes the window while inserting the pass run in one transaction. Events
// that arrive while a pass is active therefore start a fresh row for the next
// pass instead of being lost. A due window that cannot run for capacity stays
// put with deferred_capacity=true so a capacity.changed event that gains a
// tier can wake it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

const maxPendingAgendaEvents = 100

var (
	// ErrOrchestrationActive: an orchestrator pass is already active for the
	// project; the pending agenda is kept for the next pass.
	ErrOrchestrationActive = errors.New("an orchestrator pass is already active")
	// ErrOrchestrationRateLimited: the project already queued its hourly cap
	// of passes; the pending agenda is kept until the window slides.
	ErrOrchestrationRateLimited = errors.New("orchestration pass rate limit reached")
	// ErrOrchestrationNotDue: a newer event pushed the coalescing window's
	// due time past now after the reactor listed it.
	ErrOrchestrationNotDue = errors.New("orchestration agenda is not due yet")
	// ErrOrchestrationScheduled: the project is not in reactive or resident
	// mode.
	ErrOrchestrationScheduled = errors.New("project is not in reactive or resident orchestration mode")
	// ErrOrchestrationPending: a coalescing agenda exists, so a resident run
	// must not start ahead of the fallback reactive pass.
	ErrOrchestrationPending = errors.New("an orchestration agenda is pending")
)

// AgendaEntry is one trigger event in a pending orchestration agenda: a
// compact, structured summary (never message or webhook text) that renders
// into the pass prompt and is stored on the run.
type AgendaEntry struct {
	Seq       int64           `json:"seq"`
	Type      string          `json:"type"`
	Source    string          `json:"source,omitempty"`
	Subject   string          `json:"subject,omitempty"`
	Time      time.Time       `json:"time"`
	TrustTier model.TrustTier `json:"trust_tier,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// OrchestrationPending is one due project's coalescing window.
type OrchestrationPending struct {
	ProjectID        string
	Project          model.Project
	FirstEventAt     time.Time
	LastEventAt      time.Time
	DueAt            time.Time
	Events           []AgendaEntry
	EventCount       int
	DeferredCapacity bool
}

// ProjectOrchestrationModeTx reads a project's mode inside tx. ErrNotFound
// when the project is gone.
func (s *Store) ProjectOrchestrationModeTx(ctx context.Context, tx pgx.Tx, projectID string) (string, error) {
	var mode string
	err := tx.QueryRow(ctx, `SELECT orchestration_mode FROM projects WHERE id = $1`, projectID).Scan(&mode)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return mode, err
}

// IsOrchestratorRunTx reports whether runID is (or was) an orchestrator run,
// for the loop guard: an orchestrator's own actions emit events with
// caused_by_run_id set to it, and those must not trigger another pass.
func (s *Store) IsOrchestratorRunTx(ctx context.Context, tx pgx.Tx, runID string) (bool, error) {
	var yes bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM agent_runs WHERE id = $1 AND assumed_role = 'orchestrator')
	`, runID).Scan(&yes)
	return yes, err
}

// TicketNeedsOperatorReplyTx reports whether a ticket is in the operator's
// court: status blocked, or labelled needs-info. An operator message on such
// a ticket (or on the project board) wakes a reactive pass.
func (s *Store) TicketNeedsOperatorReplyTx(ctx context.Context, tx pgx.Tx, ticketID string) (bool, error) {
	var status model.TicketStatus
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT status, labels FROM tickets WHERE id = $1`, ticketID).Scan(&status, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if status == model.StatusBlocked {
		return true, nil
	}
	var labels []string
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &labels)
	}
	for _, l := range labels {
		if l == "needs-info" {
			return true, nil
		}
	}
	return false, nil
}

// OrchestrationPendingDeferredTx reports whether the pending agenda was held
// back for capacity, so a capacity.changed gain event may wake it.
func (s *Store) OrchestrationPendingDeferredTx(ctx context.Context, tx pgx.Tx, projectID string) (bool, error) {
	var deferred bool
	err := tx.QueryRow(ctx, `
		SELECT deferred_capacity FROM orchestration_pending WHERE project_id = $1
	`, projectID).Scan(&deferred)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return deferred, err
}

// AddOrchestrationEventTx appends one trigger event to the project's pending
// agenda in the matcher's transaction. The coalescing deadline is
// min(last_event + quiet, first_event + maxWindow): a burst waits for 2
// quiet minutes, but never more than 10 minutes from its first event.
func (s *Store) AddOrchestrationEventTx(ctx context.Context, tx pgx.Tx, projectID string, entry AgendaEntry, now time.Time, quiet, maxWindow time.Duration) error {
	if quiet <= 0 {
		quiet = 2 * time.Minute
	}
	if maxWindow <= 0 {
		maxWindow = 10 * time.Minute
	}
	now = now.UTC()

	var (
		first    time.Time
		raw      []byte
		count    int
		deferred bool
	)
	err := tx.QueryRow(ctx, `
		SELECT first_event_at, events, event_count, deferred_capacity
		FROM orchestration_pending
		WHERE project_id = $1
		FOR UPDATE
	`, projectID).Scan(&first, &raw, &count, &deferred)
	if errors.Is(err, pgx.ErrNoRows) {
		entries := []AgendaEntry{entry}
		encoded, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		due := now.Add(quiet)
		if capDue := now.Add(maxWindow); capDue.Before(due) {
			due = capDue
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO orchestration_pending (
				project_id, first_event_at, last_event_at, due_at,
				events, event_count, deferred_capacity, updated_at
			) VALUES ($1, $2, $2, $3, $4::jsonb, 1, false, $2)
		`, projectID, now, due, string(encoded))
		return err
	}
	if err != nil {
		return err
	}

	var entries []AgendaEntry
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &entries); err != nil {
			return fmt.Errorf("orchestration pending events: %w", err)
		}
	}
	for _, e := range entries {
		if e.Seq == entry.Seq && e.Type == entry.Type {
			return nil // already recorded; keep the window as it is
		}
	}
	entries = append(entries, entry)
	count++
	if len(entries) > maxPendingAgendaEvents {
		entries = entries[len(entries)-maxPendingAgendaEvents:]
	}
	encoded, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	due := now.Add(quiet)
	if capDue := first.Add(maxWindow); capDue.Before(due) {
		due = capDue
	}
	_, err = tx.Exec(ctx, `
		UPDATE orchestration_pending
		SET last_event_at = $2, due_at = $3, events = $4::jsonb,
		    event_count = $5, deferred_capacity = $6, updated_at = $2
		WHERE project_id = $1
	`, projectID, now, due, string(encoded), count, deferred)
	return err
}

// SetOrchestrationDeferred marks (or clears) a pending agenda held back for
// capacity. It is a no-op when there is no pending row.
func (s *Store) SetOrchestrationDeferred(ctx context.Context, projectID string, deferred bool) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE orchestration_pending
		SET deferred_capacity = $2, updated_at = now()
		WHERE project_id = $1 AND deferred_capacity <> $2
	`, projectID, deferred)
	return err
}

// DeleteOrchestrationPending removes a project's pending agenda (leaving
// reactive mode, or after tests).
func (s *Store) DeleteOrchestrationPending(ctx context.Context, projectID string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM orchestration_pending WHERE project_id = $1`, projectID)
	return err
}

// ListDueOrchestrationPending returns reactive projects whose coalescing
// window is due at or before now, oldest deadline first.
func (s *Store) ListDueOrchestrationPending(ctx context.Context, now time.Time) ([]OrchestrationPending, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT op.project_id, p.slug, p.orchestrator_backend, p.orchestrator_prompt,
		       p.orchestration_mode, p.event_rules, p.repo_url, p.base_branch,
		       op.first_event_at, op.last_event_at, op.due_at, op.events,
		       op.event_count, op.deferred_capacity
		FROM orchestration_pending op
		JOIN projects p ON p.id = op.project_id
		WHERE p.orchestration_mode IN ('reactive', 'resident')
		  AND p.archived_at IS NULL
		  AND op.due_at <= $1
		ORDER BY op.due_at ASC, op.project_id ASC
	`, now.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OrchestrationPending
	for rows.Next() {
		var p OrchestrationPending
		var raw []byte
		if err := rows.Scan(
			&p.ProjectID, &p.Project.Slug, &p.Project.OrchestratorBackend, &p.Project.OrchestratorPrompt,
			&p.Project.OrchestrationMode, &p.Project.EventRules, &p.Project.RepoURL, &p.Project.BaseBranch,
			&p.FirstEventAt, &p.LastEventAt, &p.DueAt, &raw,
			&p.EventCount, &p.DeferredCapacity,
		); err != nil {
			return nil, err
		}
		p.Project.ID = p.ProjectID
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p.Events); err != nil {
				return nil, fmt.Errorf("orchestration pending events for %s: %w", p.ProjectID, err)
			}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// QueueOrchestrationPass atomically claims a project's due pending agenda
// and inserts the orchestrator pass built from it. It refuses while another
// orchestrator run is active, when the hourly rate limit is reached, or when
// a newer event pushed due_at past now (the pending row is left untouched).
// On success the pending row is deleted in the same transaction, so events
// arriving after the claim start the next window.
func (s *Store) QueueOrchestrationPass(ctx context.Context, projectID string, now, since time.Time, maxPasses int, build func(OrchestrationPending) (model.AgentRun, error)) (model.AgentRun, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.AgentRun{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	now = now.UTC()

	var proj model.Project
	proj.ID = projectID
	err = tx.QueryRow(ctx, `
		SELECT slug, key_prefix, name, description, orchestrator_backend, orchestrator_prompt,
		       orchestration_mode, repo_url, base_branch
		FROM projects WHERE id = $1 FOR UPDATE
	`, projectID).Scan(
		&proj.Slug, &proj.KeyPrefix, &proj.Name, &proj.Description,
		&proj.OrchestratorBackend, &proj.OrchestratorPrompt,
		&proj.OrchestrationMode, &proj.RepoURL, &proj.BaseBranch,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.AgentRun{}, ErrNotFound
	}
	if err != nil {
		return model.AgentRun{}, err
	}
	if proj.OrchestrationMode != model.OrchestrationModeReactive && proj.OrchestrationMode != model.OrchestrationModeResident {
		return model.AgentRun{}, ErrOrchestrationScheduled
	}

	var pending OrchestrationPending
	var raw []byte
	err = tx.QueryRow(ctx, `
		SELECT first_event_at, last_event_at, due_at, events, event_count, deferred_capacity
		FROM orchestration_pending WHERE project_id = $1 FOR UPDATE
	`, projectID).Scan(
		&pending.FirstEventAt, &pending.LastEventAt, &pending.DueAt, &raw,
		&pending.EventCount, &pending.DeferredCapacity,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.AgentRun{}, ErrNotFound
	}
	if err != nil {
		return model.AgentRun{}, err
	}
	if pending.DueAt.After(now) {
		return model.AgentRun{}, ErrOrchestrationNotDue
	}
	pending.ProjectID = projectID
	pending.Project = proj
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &pending.Events); err != nil {
			return model.AgentRun{}, fmt.Errorf("orchestration pending events: %w", err)
		}
	}

	var active bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM agent_runs
			WHERE project_id = $1 AND assumed_role = 'orchestrator'
			  AND status IN `+activeRunStatusesSQL+`
		)
	`, projectID).Scan(&active); err != nil {
		return model.AgentRun{}, err
	}
	if active {
		return model.AgentRun{}, ErrOrchestrationActive
	}
	if maxPasses > 0 {
		var count int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM agent_runs
			WHERE project_id = $1 AND assumed_role = 'orchestrator' AND created_at > $2
		`, projectID, since.UTC()).Scan(&count); err != nil {
			return model.AgentRun{}, err
		}
		if count >= maxPasses {
			return model.AgentRun{}, ErrOrchestrationRateLimited
		}
	}

	run, err := build(pending)
	if err != nil {
		return model.AgentRun{}, err
	}
	run.ProjectID = projectID
	run.AssumedRole = "orchestrator"
	if run.Status == "" {
		run.Status = model.RunQueued
	}
	run, err = createRunTx(ctx, tx, run)
	if err != nil {
		return model.AgentRun{}, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM orchestration_pending WHERE project_id = $1`, projectID); err != nil {
		return model.AgentRun{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.AgentRun{}, err
	}
	s.notifyRunsChanged()
	return run, nil
}

// AgendaEntryFromEvent copies the structured parts of ev an agenda may show.
func AgendaEntryFromEvent(ev events.Event) AgendaEntry {
	e := AgendaEntry{
		Seq:       ev.Seq,
		Type:      ev.Type,
		Source:    ev.Source,
		Subject:   ev.Subject,
		Time:      ev.Time,
		TrustTier: ev.TrustTier,
	}
	switch d := ev.Data.(type) {
	case nil:
	case json.RawMessage:
		if len(d) > 0 {
			e.Data = append([]byte(nil), d...)
		}
	case []byte:
		if len(d) > 0 {
			e.Data = append([]byte(nil), d...)
		}
	default:
		if b, err := json.Marshal(d); err == nil && len(b) > 0 && string(b) != "null" {
			e.Data = b
		}
	}
	return e
}

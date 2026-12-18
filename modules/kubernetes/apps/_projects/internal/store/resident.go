package store

// Resident orchestrator state (INFRA-37-H, migration 028_resident_orchestrator).
//
// A resident project keeps one long-lived orchestrator run. Between passes
// the run calls wait_for_event on the orchestration filter; the matcher wakes
// it with every orchestration event since its last wake (resident_seq) as the
// agenda, or the server rotates it after 12 hours or 20 wakes and queues a
// fresh resident run with that agenda. Trigger subscriptions stay installed
// as in reactive mode: while a resident run is active they record nothing
// (the resident run's cursor covers the event log), and when it dies they
// coalesce events into a fallback reactive pass.
//
// resident_seq is the cursor of the last wake/agenda batch. It is advanced
// over every event scanned up to the batch's end, so events that are not
// orchestration triggers are not rescanned and events that arrive while the
// run works are picked up by the next wait. GatherResidentAgenda filters
// through the same structured prefilter + CEL where as the wait subscription
// and applies the loop guard (events caused by an orchestrator run are
// ignored).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/subscriptions"
)

// ResidentRunBuilder builds a new resident orchestrator run for a project.
type ResidentRunBuilder func(proj model.Project, entries []AgendaEntry, lastSeq int64) (model.AgentRun, error)

// ResidentRotationBuilder builds the replacement for an old resident run.
type ResidentRotationBuilder func(old model.AgentRun, proj model.Project, entries []AgendaEntry, lastSeq int64) (model.AgentRun, error)

// GatherResidentAgenda returns every orchestration event after afterSeq that
// matches filter+whereExpr, minus the loop-guard echoes (events caused by an
// orchestrator run), and the newest project event seq scanned. It never
// returns a nil slice.
func (s *Store) GatherResidentAgenda(ctx context.Context, projectID string, filter subscriptions.Filter, whereExpr string, afterSeq int64) ([]AgendaEntry, int64, error) {
	return gatherResidentAgenda(ctx, s.pool, projectID, filter, whereExpr, afterSeq)
}

// GatherResidentAgendaTx is GatherResidentAgenda inside tx.
func (s *Store) GatherResidentAgendaTx(ctx context.Context, tx pgx.Tx, projectID string, filter subscriptions.Filter, whereExpr string, afterSeq int64) ([]AgendaEntry, int64, error) {
	return gatherResidentAgenda(ctx, tx, projectID, filter, whereExpr, afterSeq)
}

func gatherResidentAgenda(ctx context.Context, q querier, projectID string, filter subscriptions.Filter, whereExpr string, afterSeq int64) ([]AgendaEntry, int64, error) {
	filter = filter.Normalize()
	sub := subscriptions.Subscription{
		ProjectID: projectID,
		Filter:    filter,
		WhereExpr: whereExpr,
		AfterSeq:  afterSeq,
	}
	var prog *subscriptions.Program
	if strings.TrimSpace(whereExpr) != "" {
		p, err := subscriptions.CompileWhere(whereExpr)
		if err != nil {
			return nil, afterSeq, err
		}
		prog = p
	}

	lastSeq := afterSeq
	cursor := afterSeq
	var matched []events.Event
	const batch = 200
	for {
		rows, err := q.Query(ctx, `
			SELECT seq, id, type, source,
			       COALESCE(project_id, ''), COALESCE(ticket_id, ''), COALESCE(run_id, ''),
			       subject, COALESCE(actor_principal_id, ''), trust_tier,
			       COALESCE(caused_by_run_id, ''), data, schema_version,
			       COALESCE(dedupe_key, ''), occurred_at, recorded_at
			FROM events
			WHERE project_id = $1 AND seq > $2
			ORDER BY seq ASC
			LIMIT $3
		`, projectID, cursor, batch)
		if err != nil {
			return nil, afterSeq, err
		}
		var evs []events.Event
		for rows.Next() {
			var ev events.Event
			var raw []byte
			if err := rows.Scan(&ev.Seq, &ev.ID, &ev.Type, &ev.Source,
				&ev.ProjectID, &ev.TicketID, &ev.RunID,
				&ev.Subject, &ev.ActorPrincipalID, &ev.TrustTier,
				&ev.CausedByRunID, &raw, &ev.SchemaVersion,
				&ev.DedupeKey, &ev.Time, &ev.RecordedAt); err != nil {
				rows.Close()
				return nil, afterSeq, err
			}
			ev.SpecVersion = events.SpecVersion
			if len(raw) > 0 {
				ev.Data = json.RawMessage(append([]byte(nil), raw...))
			} else {
				ev.Data = json.RawMessage(`{}`)
			}
			evs = append(evs, ev)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, afterSeq, err
		}
		rows.Close()
		if len(evs) == 0 {
			break
		}
		for _, ev := range evs {
			if ev.Seq > lastSeq {
				lastSeq = ev.Seq
			}
			cursor = ev.Seq
			if !sub.MatchesPrefilter(ev) {
				continue
			}
			if prog != nil {
				ok, err := prog.Eval(ev)
				if err != nil || !ok {
					continue
				}
			}
			matched = append(matched, ev)
		}
		if len(evs) < batch {
			break
		}
	}

	entries := []AgendaEntry{}
	if len(matched) == 0 {
		return entries, lastSeq, nil
	}
	// Loop guard: an orchestrator's own actions carry its run id in
	// caused_by_run_id and must not appear in its next agenda. A child run's
	// finish carries the child's id, so it stays.
	var causedIDs []string
	seen := map[string]bool{}
	for _, ev := range matched {
		if ev.CausedByRunID != "" && !seen[ev.CausedByRunID] {
			seen[ev.CausedByRunID] = true
			causedIDs = append(causedIDs, ev.CausedByRunID)
		}
	}
	skip := map[string]bool{}
	if len(causedIDs) > 0 {
		rows, err := q.Query(ctx, `
			SELECT id FROM agent_runs
			WHERE id = ANY($1) AND assumed_role = 'orchestrator'
		`, causedIDs)
		if err != nil {
			return nil, afterSeq, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, afterSeq, err
			}
			skip[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, afterSeq, err
		}
		rows.Close()
	}
	for _, ev := range matched {
		if ev.CausedByRunID != "" && skip[ev.CausedByRunID] {
			continue
		}
		entries = append(entries, AgendaEntryFromEvent(ev))
	}
	return entries, lastSeq, nil
}

func getProjectForResidentTx(ctx context.Context, tx pgx.Tx, projectID string) (model.Project, error) {
	var p model.Project
	err := tx.QueryRow(ctx, `
		SELECT id, slug, key_prefix, name, description,
		       orchestrator_backend, orchestrator_prompt, orchestration_mode, event_rules, repo_url, base_branch,
		       next_ticket_number, created_by, archived_at, created_at
		FROM projects WHERE id = $1 FOR UPDATE
	`, projectID).Scan(
		&p.ID, &p.Slug, &p.KeyPrefix, &p.Name, &p.Description,
		&p.OrchestratorBackend, &p.OrchestratorPrompt, &p.OrchestrationMode, &p.EventRules, &p.RepoURL, &p.BaseBranch,
		&p.NextTicketNumber, &p.CreatedBy, &p.ArchivedAt, &p.CreatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Project{}, ErrNotFound
	}
	return p, err
}

// CreateResidentRun queues the single resident orchestrator run of a project.
// It refuses while another orchestrator run is active, while a fallback
// agenda is pending, or past the hourly pass cap (so a crash-looping resident
// cannot bypass the reactive rate limit). It starts its cursor at the newest
// event seq so enabling resident mode does not replay old history.
func (s *Store) CreateResidentRun(ctx context.Context, projectID string, since time.Time, maxPasses int, build ResidentRunBuilder) (model.AgentRun, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.AgentRun{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	proj, err := getProjectForResidentTx(ctx, tx, projectID)
	if err != nil {
		return model.AgentRun{}, err
	}
	if proj.ArchivedAt != nil || proj.OrchestrationMode != model.OrchestrationModeResident {
		return model.AgentRun{}, ErrOrchestrationScheduled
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
	var pending bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM orchestration_pending WHERE project_id = $1)
	`, projectID).Scan(&pending); err != nil {
		return model.AgentRun{}, err
	}
	if pending {
		return model.AgentRun{}, ErrOrchestrationPending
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
	var latest int64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(MAX(seq), 0) FROM events WHERE project_id = $1
	`, projectID).Scan(&latest); err != nil {
		return model.AgentRun{}, err
	}
	run, err := build(proj, nil, latest)
	if err != nil {
		return model.AgentRun{}, err
	}
	run.ProjectID = projectID
	run.AssumedRole = "orchestrator"
	run.Resident = true
	run.WakeCount = 0
	run.ResidentSeq = latest
	if run.Status == "" {
		run.Status = model.RunQueued
	}
	run, err = createRunTx(ctx, tx, run)
	if err != nil {
		return model.AgentRun{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.AgentRun{}, err
	}
	s.notifyRunsChanged()
	return run, nil
}

// RotateResidentRun closes an active resident orchestrator run (finished,
// outcome done) and queues its replacement in one transaction. entries and
// lastSeq are the events since the old run's last wake, gathered by the
// caller with GatherResidentAgenda; the new run starts from lastSeq.
func (s *Store) RotateResidentRun(ctx context.Context, runID, summary string, entries []AgendaEntry, lastSeq int64, build ResidentRotationBuilder) (model.AgentRun, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.AgentRun{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	newRun, err := s.RotateResidentRunTx(ctx, tx, runID, summary, entries, lastSeq, build)
	if err != nil {
		return model.AgentRun{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.AgentRun{}, err
	}
	s.notifyRunsChanged()
	return newRun, nil
}

// RotateResidentRunTx is RotateResidentRun inside the caller's transaction
// (the matcher action rotates atomically with the event delivery that
// triggered it).
func (s *Store) RotateResidentRunTx(ctx context.Context, tx pgx.Tx, runID, summary string, entries []AgendaEntry, lastSeq int64, build ResidentRotationBuilder) (model.AgentRun, error) {
	var projectID string
	err := tx.QueryRow(ctx, `SELECT project_id FROM agent_runs WHERE id = $1`, runID).Scan(&projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.AgentRun{}, ErrNotFound
	}
	if err != nil {
		return model.AgentRun{}, err
	}
	proj, err := getProjectForResidentTx(ctx, tx, projectID)
	if err != nil {
		return model.AgentRun{}, err
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM agent_runs WHERE id = $1 FOR UPDATE`, runID); err != nil {
		return model.AgentRun{}, err
	}
	old, err := getRun(ctx, tx, runID)
	if err != nil {
		return model.AgentRun{}, err
	}
	if !old.Resident || !old.Status.IsActive() {
		return model.AgentRun{}, ErrConflict
	}
	// The old run's finish is its own echo (loop guard), so it must not
	// queue a reactive pass or fall back.
	rotCtx := auth.WithCaller(ctx, auth.Caller{
		Principal:  model.Principal{TrustTier: model.TrustInternal},
		SessionRef: model.RunSessionRef(old.ID),
	})
	if _, _, err := s.closeRunInTx(rotCtx, tx, runID, model.RunFinished, model.OutcomeDone, summary, "", nil); err != nil {
		return model.AgentRun{}, err
	}
	newRun, err := build(old, proj, entries, lastSeq)
	if err != nil {
		return model.AgentRun{}, err
	}
	newRun.ProjectID = old.ProjectID
	newRun.AssumedRole = "orchestrator"
	newRun.Resident = true
	newRun.WakeCount = 0
	newRun.ResidentSeq = lastSeq
	if newRun.Backend == "" {
		newRun.Backend = old.Backend
	}
	if newRun.ModelNote == "" {
		newRun.ModelNote = old.ModelNote
	}
	if newRun.RequestedByPrincipalID == nil {
		newRun.RequestedByPrincipalID = old.RequestedByPrincipalID
	}
	if newRun.Status == "" {
		newRun.Status = model.RunQueued
	}
	newRun, err = createRunTx(rotCtx, tx, newRun)
	if err != nil {
		return model.AgentRun{}, err
	}
	return newRun, nil
}

// IsResidentRunTx reports whether runID is (or was) a resident orchestrator
// run. The trigger loop guard lets a resident run's own finish/abandon fall
// through (so the project falls back to reactive passes when the resident run
// dies) while still skipping ordinary orchestrator echoes.
func (s *Store) IsResidentRunTx(ctx context.Context, tx pgx.Tx, runID string) (bool, error) {
	var yes bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM agent_runs
			WHERE id = $1 AND assumed_role = 'orchestrator' AND resident
		)
	`, runID).Scan(&yes)
	return yes, err
}

// HasActiveResidentOrchestratorTx reports whether the project has an active
// resident orchestrator run, so trigger actions skip queueing a fallback
// agenda while the resident run is alive.
func (s *Store) HasActiveResidentOrchestratorTx(ctx context.Context, tx pgx.Tx, projectID string) (bool, error) {
	var yes bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM agent_runs
			WHERE project_id = $1 AND assumed_role = 'orchestrator' AND resident
			  AND status IN `+activeRunStatusesSQL+`
		)
	`, projectID).Scan(&yes)
	return yes, err
}

// UpdateResidentWait records a resident wait's cursor/agenda update. wakeInc
// is 1 when an immediate agenda batch was returned, 0 when the run just
// parks.
func (s *Store) UpdateResidentWait(ctx context.Context, runID string, seq int64, wakeInc int, agenda string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE agent_runs
		SET resident_seq = GREATEST(resident_seq, $2),
		    wake_count = wake_count + $3,
		    agenda = CASE WHEN $4 <> '' THEN $4 ELSE agenda END
		WHERE id = $1 AND status IN `+activeRunStatusesSQL+`
	`, runID, seq, wakeInc, agenda)
	return err
}

// ResidentWakeParams is one batched resident wake: the steering text, the
// agenda stored on the run, and the new cursor/wake count.
type ResidentWakeParams struct {
	RunID          string
	SubscriptionID string
	EventSeq       int64
	Text           string
	Agenda         string
	Seq            int64
}

// DeliverResidentWakeTx writes the batched wake steering row for a parked
// resident orchestrator run and moves it to waking (accumulating wait time),
// or leaves a working run working with the wake row pending. It does nothing
// for a run that is not an active resident orchestrator, or one already
// waking (the event stays after resident_seq for its next wait).
func (s *Store) DeliverResidentWakeTx(ctx context.Context, tx pgx.Tx, p ResidentWakeParams) (bool, error) {
	var (
		status    model.RunStatus
		projectID string
		ticketID  *string
		waitStart *time.Time
		resident  bool
	)
	err := tx.QueryRow(ctx, `
		SELECT status, project_id, ticket_id, wait_started_at, resident
		FROM agent_runs WHERE id = $1 FOR UPDATE
	`, p.RunID).Scan(&status, &projectID, &ticketID, &waitStart, &resident)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !resident || !status.IsActive() || status == model.RunWaking {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO steering_queue (run_id, sender_discord_id, mode, kind, compact, message)
		VALUES ($1, '', 'immediate', 'wake', false, $2)
	`, p.RunID, p.Text); err != nil {
		return false, fmt.Errorf("resident wake: queue steering for %s: %w", p.RunID, err)
	}
	now := time.Now().UTC()
	var waitedAdd int64
	if waitStart != nil {
		if d := now.Sub(*waitStart); d > 0 {
			waitedAdd = int64(d / time.Second)
		}
	}
	newStatus := status
	if status == model.RunWaiting || status == model.RunIdle {
		newStatus = model.RunWaking
	}
	if _, err := tx.Exec(ctx, `
		UPDATE agent_runs
		SET status = $2,
		    waited_seconds = waited_seconds + $3,
		    wait_started_at = CASE WHEN $2 = 'waking' THEN NULL ELSE wait_started_at END,
		    resident_seq = GREATEST(resident_seq, $4),
		    wake_count = wake_count + 1,
		    agenda = CASE WHEN $5 <> '' THEN $5 ELSE agenda END
		WHERE id = $1
	`, p.RunID, string(newStatus), waitedAdd, p.Seq, p.Agenda); err != nil {
		return false, err
	}
	if newStatus == model.RunWaking {
		if _, err := extendLeaseForRunTx(ctx, tx, p.RunID); err != nil {
			return false, err
		}
	}
	subject := ""
	if ticketID != nil && *ticketID != "" {
		_ = tx.QueryRow(ctx, `SELECT key FROM tickets WHERE id = $1`, *ticketID).Scan(&subject)
	}
	if _, err := events.Emit(ctx, tx, events.Event{
		Type:      events.TypeRunWoken,
		Source:    events.SourceProjects,
		ProjectID: projectID,
		TicketID:  ptrString(ticketID),
		RunID:     p.RunID,
		Subject:   subject,
		TrustTier: model.TrustInternal,
		Data:      events.RunWokenData{SubscriptionID: p.SubscriptionID, EventSeq: p.EventSeq},
	}); err != nil {
		return false, err
	}
	return true, nil
}

// ListResidentRunsDueForRotation returns active resident orchestrator runs
// older than maxAge (from start, or creation when never started), plus
// waiting/idle runs that already reached maxWakes. A working run that just
// processed its twentieth wake is rotated when it next calls wait_for_event
// (or when it parks), not cut off mid-pass.
func (s *Store) ListResidentRunsDueForRotation(ctx context.Context, now time.Time, maxAge time.Duration, maxWakes int) ([]model.AgentRun, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+runColumns+`
		FROM agent_runs r
		JOIN projects p ON p.id = r.project_id
		LEFT JOIN tickets t ON t.id = r.ticket_id
		WHERE r.resident
		  AND r.status IN `+activeRunStatusesSQL+`
		  AND p.orchestration_mode = 'resident'
		  AND p.archived_at IS NULL
		  AND (
		    COALESCE(r.started_at, r.created_at) <= $1
		    OR ($2 > 0 AND r.wake_count >= $2 AND r.status IN ('waiting', 'idle'))
		  )
		ORDER BY r.created_at ASC
	`, now.UTC().Add(-maxAge), maxWakes)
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

// ListResidentProjectsWithoutRun returns resident projects with no active
// orchestrator run and no pending fallback agenda: the reactor queues their
// resident run. A project with a pending agenda is left to the reactive
// fallback path first.
func (s *Store) ListResidentProjectsWithoutRun(ctx context.Context) ([]model.Project, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT p.id, p.slug, p.key_prefix, p.name, p.description,
		       p.orchestrator_backend, p.orchestrator_prompt, p.orchestration_mode, p.event_rules, p.repo_url, p.base_branch,
		       p.next_ticket_number, p.created_by, p.archived_at, p.created_at,
		       COALESCE(cb.discord_channel_id, '')
		FROM projects p
		LEFT JOIN channel_bindings cb ON cb.owner_type='project' AND cb.owner_id=p.id AND cb.state='active' AND cb.kind='channel'
		WHERE p.orchestration_mode = 'resident'
		  AND p.archived_at IS NULL
		  AND NOT EXISTS (
		    SELECT 1 FROM agent_runs r
		    WHERE r.project_id = p.id AND r.assumed_role = 'orchestrator'
		      AND r.status IN `+activeRunStatusesSQL+`
		  )
		  AND NOT EXISTS (
		    SELECT 1 FROM orchestration_pending op WHERE op.project_id = p.id
		  )
		ORDER BY p.created_at ASC
	`)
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

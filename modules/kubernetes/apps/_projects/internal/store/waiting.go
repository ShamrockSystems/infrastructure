package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/subscriptions"
)

// ApplyRunnerStatus records the runner's view of a run that is still active.
// Idle plus an open wait parks the run as waiting; a pending wake steering
// row keeps it waking instead. It returns the effective status after that
// rule (the runner uses it to know the run is parked). A run that already
// ended (finish_run, abandon, the sweeper) keeps its final status.
func (s *Store) ApplyRunnerStatus(ctx context.Context, runID string, status model.RunStatus, hcAddr, hcName string, turnCount int, lastErr string) (model.RunStatus, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return status, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		cur       model.RunStatus
		projectID string
		ticketID  *string
		waitStart *time.Time
	)
	err = tx.QueryRow(ctx, `
		SELECT status, project_id, ticket_id, wait_started_at
		FROM agent_runs WHERE id = $1 FOR UPDATE
	`, runID).Scan(&cur, &projectID, &ticketID, &waitStart)
	if errors.Is(err, pgx.ErrNoRows) {
		return status, nil
	}
	if err != nil {
		return status, err
	}
	if !cur.IsActive() {
		return cur, nil
	}

	now := time.Now().UTC()
	effective := status
	var waitedAdd int64
	var waitSubID string
	emitWaiting := false
	accumulate := func() {
		if waitStart != nil {
			if d := now.Sub(*waitStart); d > 0 {
				waitedAdd += int64(d / time.Second)
			}
			waitStart = nil
		}
	}

	switch {
	case !status.IsActive():
		effective = status
		accumulate()
	case status == model.RunWaiting:
		effective = model.RunWaiting
		if waitStart == nil {
			waitStart = &now
		}
		if cur != model.RunWaiting {
			emitWaiting = true
			_ = tx.QueryRow(ctx, `
				SELECT id FROM event_subscriptions
				WHERE status = 'open' AND owner_kind = 'run' AND run_id = $1 AND expires_at > now()
				ORDER BY expires_at, created_at LIMIT 1
			`, runID).Scan(&waitSubID)
		}
	case status == model.RunWaking:
		effective = model.RunWaking
		accumulate()
	case status == model.RunIdle:
		var pendingWake bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM steering_queue
				WHERE run_id = $1 AND kind = 'wake' AND status = 'pending'
			)
		`, runID).Scan(&pendingWake); err != nil {
			return status, err
		}
		var subID string
		errSub := tx.QueryRow(ctx, `
			SELECT id FROM event_subscriptions
			WHERE status = 'open' AND owner_kind = 'run' AND run_id = $1 AND expires_at > now()
			ORDER BY expires_at, created_at LIMIT 1
		`, runID).Scan(&subID)
		hasSub := errSub == nil
		if errSub != nil && !errors.Is(errSub, pgx.ErrNoRows) {
			return status, errSub
		}
		switch {
		case pendingWake:
			effective = model.RunWaking
			accumulate()
		case hasSub:
			effective = model.RunWaiting
			waitSubID = subID
			if waitStart == nil {
				waitStart = &now
			}
			if cur != model.RunWaiting {
				emitWaiting = true
			}
		default:
			effective = model.RunIdle
			accumulate()
		}
	case status == model.RunWorking:
		effective = model.RunWorking
		accumulate()
	default:
		effective = status
	}

	finishedSQL := "finished_at"
	if !effective.IsActive() {
		finishedSQL = "COALESCE(finished_at, now())"
	}
	if _, err := tx.Exec(ctx, `
		UPDATE agent_runs
		SET status = $2,
		    hc_addr = CASE WHEN $3 <> '' THEN $3 ELSE hc_addr END,
		    hc_name = CASE WHEN $4 <> '' THEN $4 ELSE hc_name END,
		    turn_count = CASE WHEN $5 > 0 THEN $5 ELSE turn_count END,
		    last_error = CASE WHEN $6 <> '' THEN $6 ELSE last_error END,
		    waited_seconds = waited_seconds + $7,
		    wait_started_at = $8,
		    cold_parked_at = CASE WHEN $3 <> '' THEN NULL ELSE cold_parked_at END,
		    cold_compacted = CASE WHEN $3 <> '' THEN false ELSE cold_compacted END,
		    finished_at = `+finishedSQL+`
		WHERE id = $1
	`, runID, string(effective), hcAddr, hcName, turnCount, lastErr, waitedAdd, waitStart); err != nil {
		return status, err
	}
	if effective == model.RunWaiting {
		if _, err := extendLeaseForRunTx(ctx, tx, runID); err != nil {
			return status, err
		}
	}
	if emitWaiting {
		subject := ""
		if ticketID != nil && *ticketID != "" {
			_ = tx.QueryRow(ctx, `SELECT key FROM tickets WHERE id = $1`, *ticketID).Scan(&subject)
		}
		if _, err := events.Emit(ctx, tx, events.Event{
			Type:             events.TypeRunWaiting,
			Source:           events.SourceProjects,
			ProjectID:        projectID,
			TicketID:         ptrString(ticketID),
			RunID:            runID,
			Subject:          subject,
			ActorPrincipalID: eventCallerPrincipalID(ctx),
			TrustTier:        eventTrust(ctx, model.TrustInternal),
			CausedByRunID:    eventCausedByRunID(ctx),
			Data:             events.RunWaitingData{SubscriptionID: waitSubID},
		}); err != nil {
			return status, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return status, err
	}
	s.notifyRunsChanged()
	return effective, nil
}

// wakeRunInTx moves a waiting run to waking, accumulating its completed wait
// time, and emits run.woken. It is used when steering (not an event match)
// uses the wake path.
func wakeRunInTx(ctx context.Context, tx pgx.Tx, runID string, cur model.RunStatus, subID string) error {
	var (
		projectID string
		ticketID  *string
		waitStart *time.Time
		now       = time.Now().UTC()
		waitedAdd int64
	)
	if err := tx.QueryRow(ctx, `SELECT project_id, ticket_id, wait_started_at FROM agent_runs WHERE id = $1 FOR UPDATE`, runID).Scan(&projectID, &ticketID, &waitStart); err != nil {
		return err
	}
	if waitStart != nil {
		if d := now.Sub(*waitStart); d > 0 {
			waitedAdd = int64(d / time.Second)
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE agent_runs
		SET status = 'waking', waited_seconds = waited_seconds + $2, wait_started_at = NULL
		WHERE id = $1 AND status IN ('waiting', 'idle')
	`, runID, waitedAdd); err != nil {
		return err
	}
	if _, err := extendLeaseForRunTx(ctx, tx, runID); err != nil {
		return err
	}
	subject := ""
	if ticketID != nil && *ticketID != "" {
		_ = tx.QueryRow(ctx, `SELECT key FROM tickets WHERE id = $1`, *ticketID).Scan(&subject)
	}
	_, err := events.Emit(ctx, tx, events.Event{
		Type:             events.TypeRunWoken,
		Source:           events.SourceProjects,
		ProjectID:        projectID,
		TicketID:         ptrString(ticketID),
		RunID:            runID,
		Subject:          subject,
		ActorPrincipalID: eventCallerPrincipalID(ctx),
		TrustTier:        eventTrust(ctx, model.TrustInternal),
		Data:             events.RunWokenData{SubscriptionID: subID},
	})
	return err
}

func extendLeaseForRunTx(ctx context.Context, tx pgx.Tx, runID string) (int64, error) {
	tag, err := tx.Exec(ctx, `
		UPDATE ticket_leases l
		SET expires_at = GREATEST(
		      l.expires_at,
		      now() + interval '30 minutes',
		      COALESCE((
		        SELECT MAX(s.expires_at) FROM event_subscriptions s
		        WHERE s.owner_kind = 'run' AND s.run_id = $1 AND s.status = 'open'
		      ), now() + interval '30 minutes')
		    ),
		    updated_at = now()
		WHERE l.ticket_id = (SELECT ticket_id FROM agent_runs WHERE id = $1)
	`, runID)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// ExtendWaitingRunLeases renews the ticket lease of every ticket with a
// waiting or waking run. The lifecycle sweep calls it every minute; marking a
// run waiting also extends once.
func (s *Store) ExtendWaitingRunLeases(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE ticket_leases l
		SET expires_at = GREATEST(
		      l.expires_at,
		      now() + interval '30 minutes',
		      COALESCE((
		        SELECT MAX(s.expires_at) FROM event_subscriptions s
		        JOIN agent_runs r ON r.id = s.run_id
		        WHERE r.ticket_id = l.ticket_id
		          AND s.status = 'open'
		          AND r.status IN ('waiting', 'waking')
		      ), now() + interval '30 minutes')
		    ),
		    updated_at = now()
		WHERE EXISTS (
			SELECT 1 FROM agent_runs r
			WHERE r.ticket_id = l.ticket_id
			  AND r.status IN ('waiting', 'waking')
		)
	`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// populateRunWait fills a run's WaitingOn and WaitUntil projection from its
// open subscriptions (earliest deadline first). Closed waits contribute
// nothing.
func populateRunWait(ctx context.Context, q querier, r *model.AgentRun) error {
	rows, err := q.Query(ctx, `
		SELECT note, filter, expires_at
		FROM event_subscriptions
		WHERE status = 'open' AND owner_kind = 'run' AND run_id = $1
		ORDER BY expires_at ASC, created_at ASC
	`, r.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var descs []string
	var until *time.Time
	for rows.Next() {
		var note string
		var raw []byte
		var exp time.Time
		if err := rows.Scan(&note, &raw, &exp); err != nil {
			return err
		}
		var f subscriptions.Filter
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &f)
		}
		if d := waitDescription(note, f); d != "" {
			descs = append(descs, d)
		}
		if until == nil || exp.Before(*until) {
			e := exp
			until = &e
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(descs) > 0 {
		r.WaitingOn = strings.Join(descs, "; ")
	}
	r.WaitUntil = until
	return nil
}

// populateTicketWait fills a ticket's WaitingOn/WaitUntil from the earliest
// open wait on one of its active runs.
func populateTicketWait(ctx context.Context, q querier, t *model.Ticket) error {
	rows, err := q.Query(ctx, `
		SELECT s.note, s.filter, s.expires_at
		FROM event_subscriptions s
		JOIN agent_runs r ON r.id = s.run_id
		WHERE s.status = 'open' AND r.ticket_id = $1 AND r.status IN `+activeRunStatusesSQL+`
		ORDER BY s.expires_at ASC, s.created_at ASC
	`, t.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var note string
		var raw []byte
		var exp time.Time
		if err := rows.Scan(&note, &raw, &exp); err != nil {
			return err
		}
		var f subscriptions.Filter
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &f)
		}
		t.WaitingOn = waitDescription(note, f)
		e := exp
		t.WaitUntil = &e
		break
	}
	return rows.Err()
}

// populateTicketWaits is populateTicketWait for a list (the board), in one
// query: the earliest open wait of an active run on each ticket.
func populateTicketWaits(ctx context.Context, q querier, tickets []model.Ticket) error {
	if len(tickets) == 0 {
		return nil
	}
	ids := make([]string, len(tickets))
	index := make(map[string]int, len(tickets))
	for i := range tickets {
		ids[i] = tickets[i].ID
		index[tickets[i].ID] = i
	}
	rows, err := q.Query(ctx, `
		SELECT DISTINCT ON (r.ticket_id) r.ticket_id, s.note, s.filter, s.expires_at
		FROM event_subscriptions s
		JOIN agent_runs r ON r.id = s.run_id
		WHERE s.status = 'open' AND r.ticket_id = ANY($1) AND r.status IN `+activeRunStatusesSQL+`
		ORDER BY r.ticket_id, s.expires_at ASC, s.created_at ASC
	`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ticketID, note string
		var raw []byte
		var exp time.Time
		if err := rows.Scan(&ticketID, &note, &raw, &exp); err != nil {
			return err
		}
		i, ok := index[ticketID]
		if !ok {
			continue
		}
		var f subscriptions.Filter
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &f)
		}
		tickets[i].WaitingOn = waitDescription(note, f)
		e := exp
		tickets[i].WaitUntil = &e
	}
	return rows.Err()
}

func waitDescription(note string, f subscriptions.Filter) string {
	if n := strings.TrimSpace(note); n != "" {
		return n
	}
	f = f.Normalize()
	switch {
	case len(f.Types) > 0:
		return strings.Join(f.Types, ", ")
	case f.Ticket != "":
		return "ticket " + f.Ticket
	case f.Subject != "":
		return "subject " + f.Subject
	case f.Source != "":
		return "source " + f.Source
	default:
		return "event"
	}
}

// LatestEventSeq returns the newest event seq in a project (0 if none), used
// as wait_for_event's default after_seq so a wait only sees future events.
func (s *Store) LatestEventSeq(ctx context.Context, projectID string) (int64, error) {
	var seq int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events WHERE project_id = $1`, projectID).Scan(&seq)
	return seq, err
}

// FindMatchingEvent scans a project's events after afterSeq and returns the
// first one matching sub's structured prefilter and CEL where expression.
// It backs wait_for_event's immediate return on an existing match.
func (s *Store) FindMatchingEvent(ctx context.Context, sub subscriptions.Subscription, afterSeq int64) (events.Event, bool, error) {
	sub.AfterSeq = afterSeq
	var prog *subscriptions.Program
	if strings.TrimSpace(sub.WhereExpr) != "" {
		p, err := subscriptions.CompileWhere(sub.WhereExpr)
		if err != nil {
			return events.Event{}, false, err
		}
		prog = p
	}
	cursor := afterSeq
	const batch = 200
	for scanned := 0; scanned < 10000; scanned += batch {
		rows, err := s.pool.Query(ctx, `
			SELECT seq, id, type, source,
			       COALESCE(project_id, ''), COALESCE(ticket_id, ''), COALESCE(run_id, ''),
			       subject, COALESCE(actor_principal_id, ''), trust_tier,
			       COALESCE(caused_by_run_id, ''), data, schema_version,
			       COALESCE(dedupe_key, ''), occurred_at, recorded_at
			FROM events
			WHERE project_id = $1 AND seq > $2
			ORDER BY seq ASC
			LIMIT $3
		`, sub.ProjectID, cursor, batch)
		if err != nil {
			return events.Event{}, false, err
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
				return events.Event{}, false, err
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
			return events.Event{}, false, err
		}
		rows.Close()
		if len(evs) == 0 {
			return events.Event{}, false, nil
		}
		for _, ev := range evs {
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
			return ev, true, nil
		}
		if len(evs) < batch {
			return events.Event{}, false, nil
		}
	}
	return events.Event{}, false, nil
}

// MarkSubscriptionMatched closes an open subscription as fired by an event
// that wait_for_event found already present (so the matcher never wakes the
// run for it later). It reports whether this call performed the transition.
func (s *Store) MarkSubscriptionMatched(ctx context.Context, subID string, ev events.Event) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE event_subscriptions
		SET status = 'fired', fired_seq = $2, match_count = match_count + 1
		WHERE id = $1 AND status = 'open'
	`, subID, ev.Seq)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// CountOpenWaits counts a run's open subscriptions (the 3-open-waits limit).
func (s *Store) CountOpenWaits(ctx context.Context, runID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM event_subscriptions
		WHERE owner_kind = 'run' AND run_id = $1 AND status = 'open'
	`, runID).Scan(&n)
	return n, err
}

// CountParkedRuns counts other parked (waiting or waking, warm or cold) runs.
func (s *Store) CountParkedRuns(ctx context.Context, excludeRunID string) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM agent_runs
		WHERE status IN ('waiting', 'waking') AND id <> $1
	`, excludeRunID).Scan(&n)
	return n, err
}

// MarkRunColdParked records that a waiting or waking run has been cold
// parked: its pi process is gone and its hc terminal removed, while status,
// waits, lease and worktree stay. compacted is whether pi-vcc compacted the
// session before exit. The runner retries this if the server was unreachable
// right after removing the terminal. Returns the run's current status so an
// ended run is not mistaken for a newly cold one.
func (s *Store) MarkRunColdParked(ctx context.Context, runID string, compacted bool) (model.RunStatus, error) {
	var status model.RunStatus
	err := s.pool.QueryRow(ctx, `
		UPDATE agent_runs
		SET cold_parked_at = COALESCE(cold_parked_at, now()),
		    cold_compacted = cold_compacted OR $2,
		    hc_addr = '',
		    hc_name = '',
		    runner_seen_at = now()
		WHERE id = $1 AND status IN ('waiting', 'waking')
		RETURNING status
	`, runID, compacted).Scan(&status)
	if err == nil {
		s.notifyRunsChanged()
		return status, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	err = s.pool.QueryRow(ctx, `SELECT status FROM agent_runs WHERE id = $1`, runID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return status, err
}

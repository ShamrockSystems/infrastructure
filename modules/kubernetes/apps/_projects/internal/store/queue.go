package store

// Merge-queue failure (INFRA-124, part A of INFRA-122). The webhook handler
// records the github.pull_request.dequeued event in the shared event log and
// then, for a failure removal on a mapped ticket, sets the server-managed
// queue-failed label and posts the reason to the ticket thread. Clearing the
// label on a new head, an enqueue or any close goes through the same
// helper as setting it, so an operator/agent edit can't leave it stuck and a
// replay of the dequeue delivery is a no-op for the label.
//
// Queue check runs arrive on gh-readonly-queue/<base>/pr-<N>-<sha> with an
// empty pull_requests list; normalize attaches them to PR N and this query
// reads the failing names of the latest queue head for the ticket message.

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

// SetQueueFailedLabel makes the ticket carry queue-failed (failed=true) or
// not (failed=false). It returns changed=false when the label was already in
// that state, so replaying a delivery never writes a second ticket.updated
// event. The ticket's status is left alone: a queue ejection keeps the
// ticket in in_review for the orchestrator's fix-up.
func (s *Store) SetQueueFailedLabel(ctx context.Context, ticketID string, failed bool) (model.Ticket, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Ticket{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	t, err := lockTicket(ctx, tx, "id = $1", ticketID)
	if errors.Is(err, ErrNotFound) {
		return model.Ticket{}, false, ErrNotFound
	}
	if err != nil {
		return model.Ticket{}, false, err
	}
	has := slices.Contains(t.Labels, model.LabelQueueFailed)
	if has == failed || (failed && !t.open()) {
		_ = tx.Rollback(ctx)
		cur, err := s.GetTicketByID(ctx, ticketID)
		return cur, false, err
	}
	labels := make([]string, 0, len(t.Labels)+1)
	for _, l := range t.Labels {
		if l == model.LabelQueueFailed {
			continue
		}
		labels = append(labels, l)
	}
	if failed {
		labels = append(labels, model.LabelQueueFailed)
	}
	updated, err := updateTicket(ctx, tx, t.ID, UpdateTicketParams{Labels: labels, HasLabels: true, ServerLabels: true}, nil, "system")
	if err != nil {
		return model.Ticket{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Ticket{}, false, err
	}
	s.notifyTicketsChanged(updated.ID)
	return updated, true, nil
}

// QueueCheckFailures returns the distinct failing check_run names from the
// most recent merge-queue head's check_run.completed events for ticketID, in
// event order, capped at limit. Queue check runs are the ones normalize
// recorded with a queue_branch; a ticket with no queue check runs yields an
// empty slice.
func (s *Store) QueueCheckFailures(ctx context.Context, ticketID string, limit int) ([]string, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	var branch string
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(data->>'queue_branch', '')
		FROM events
		WHERE ticket_id = $1 AND type = $2 AND COALESCE(data->>'queue_branch', '') <> ''
		ORDER BY seq DESC
		LIMIT 1
	`, ticketID, events.TypeGithubCheckRunCompleted).Scan(&branch)
	if errors.Is(err, pgx.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(data->>'name', '')
		FROM events
		WHERE ticket_id = $1 AND type = $2
		  AND data->>'queue_branch' = $3
		  AND COALESCE(data->>'name', '') <> ''
		  AND COALESCE(data->>'conclusion', '') NOT IN ('', 'success', 'neutral', 'skipped')
		ORDER BY seq ASC
	`, ticketID, events.TypeGithubCheckRunCompleted, branch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, rows.Err()
}

// setQueueFailedLabelTx adds or removes queue-failed on the locked ticket t,
// keeping t.Labels in step so a later reconcileLabelTx in the same
// transaction doesn't drop the change. ServerLabels is set because the label
// is server-managed; returns whether the labels changed.
func setQueueFailedLabelTx(ctx context.Context, tx pgx.Tx, t *lockedTicket, want bool) (bool, error) {
	has := slices.Contains(t.Labels, model.LabelQueueFailed)
	if has == want {
		return false, nil
	}
	labels := make([]string, 0, len(t.Labels)+1)
	for _, l := range t.Labels {
		if l == model.LabelQueueFailed {
			continue
		}
		labels = append(labels, l)
	}
	if want {
		labels = append(labels, model.LabelQueueFailed)
	}
	updated, err := updateTicket(ctx, tx, t.ID, UpdateTicketParams{Labels: labels, HasLabels: true, ServerLabels: true}, nil, "system")
	if err != nil {
		return false, err
	}
	t.Labels = updated.Labels
	return true, nil
}

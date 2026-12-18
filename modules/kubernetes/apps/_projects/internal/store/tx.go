package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/model"
)

// Tx is a transaction-bound store handle for the ticket/lease work a run
// close applies alongside the run update. CloseRunWithEffects owns the
// transaction and lifetime of the handle.
type Tx struct {
	tx             pgx.Tx
	touched        []string
	stackedNotices []StackedDepNotice
}

// touch records a ticket whose write must trigger the ticket-changed hook
// after the close transaction commits.
func (tx *Tx) touch(ticketID string) {
	for _, id := range tx.touched {
		if id == ticketID {
			return
		}
	}
	tx.touched = append(tx.touched, ticketID)
}

func (tx *Tx) addStackedNotices(notices []StackedDepNotice) {
	for _, n := range notices {
		replaced := false
		for i := range tx.stackedNotices {
			if tx.stackedNotices[i].DependentID == n.DependentID && tx.stackedNotices[i].BlockerKey == n.BlockerKey {
				tx.stackedNotices[i] = n
				replaced = true
				break
			}
		}
		if !replaced {
			tx.stackedNotices = append(tx.stackedNotices, n)
		}
	}
}

// GetTicketByKey returns the ticket (with its active lease, if any) and locks
// its row for the rest of the transaction, so a concurrent ticket edit
// serializes behind the close instead of racing its label/transition
// decisions.
func (tx *Tx) GetTicketByKey(ctx context.Context, key string) (model.Ticket, error) {
	var id string
	err := tx.tx.QueryRow(ctx, `SELECT id FROM tickets WHERE upper(key) = upper($1) FOR UPDATE`, key).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, ErrNotFound
	}
	if err != nil {
		return model.Ticket{}, err
	}
	return getTicketBy(ctx, tx.tx, "t.id = $1", id)
}

func (tx *Tx) GetActiveLease(ctx context.Context, ticketID string) (model.TicketLease, error) {
	return getActiveLease(ctx, tx.tx, ticketID)
}

func (tx *Tx) ReleaseLease(ctx context.Context, ticketID, principalID string, force bool) error {
	return releaseLease(ctx, tx.tx, ticketID, principalID, force)
}

func (tx *Tx) UpdateTicket(ctx context.Context, ticketID string, p UpdateTicketParams, actorID *string, assumedRole string) (model.Ticket, error) {
	t, notices, touched, err := updateTicketEffects(ctx, tx.tx, ticketID, p, actorID, assumedRole)
	if err == nil {
		tx.touch(t.ID)
		for _, id := range touched {
			tx.touch(id)
		}
		tx.addStackedNotices(notices)
	}
	return t, err
}

func (tx *Tx) TransitionTicket(ctx context.Context, ticketID string, from, to model.TicketStatus, prURL string, actorID *string, assumedRole string) (model.Ticket, error) {
	t, notices, touched, err := transitionTicketEffects(ctx, tx.tx, ticketID, from, to, prURL, actorID, assumedRole, false)
	if err == nil {
		tx.touch(t.ID)
		for _, id := range touched {
			tx.touch(id)
		}
		tx.addStackedNotices(notices)
	}
	return t, err
}

// TransitionTicketSystem is TransitionTicket for lifecycle's server-driven
// transitions (finish_run/abandon/watchdog); it bypasses the dependency
// blocker guard so delivered work is still recorded.
func (tx *Tx) TransitionTicketSystem(ctx context.Context, ticketID string, from, to model.TicketStatus, prURL string, actorID *string, assumedRole string) (model.Ticket, error) {
	t, notices, touched, err := transitionTicketEffects(ctx, tx.tx, ticketID, from, to, prURL, actorID, assumedRole, true)
	if err == nil {
		tx.touch(t.ID)
		for _, id := range touched {
			tx.touch(id)
		}
		tx.addStackedNotices(notices)
	}
	return t, err
}

// PRHeadForTicket returns the stored probe head of the ticket's current PR,
// or ErrNotFound when the PR has no row (or its URL is another PR).
func (tx *Tx) PRHeadForTicket(ctx context.Context, ticketID, prURL string) (string, error) {
	url := model.CanonicalPRURL(prURL)
	if url == "" {
		return "", ErrNotFound
	}
	var sha string
	err := tx.tx.QueryRow(ctx, `
		SELECT head_sha FROM pull_requests WHERE ticket_id = $1 AND pr_url = $2
	`, ticketID, url).Scan(&sha)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return sha, err
}

// SetRunReviewHead records the PR head a review run checked out, if it is
// not already set (INFRA-70-D delta re-reviews).
func (tx *Tx) SetRunReviewHead(ctx context.Context, runID, sha string) error {
	if sha == "" {
		return nil
	}
	_, err := tx.tx.Exec(ctx, `
		UPDATE agent_runs SET review_head_sha = $2 WHERE id = $1 AND review_head_sha = ''
	`, runID, sha)
	return err
}

// SetPullRequestManualReason records why the ticket's current PR was set
// aside for a human (a failed conflict fix), for the brief and the board.
func (tx *Tx) SetPullRequestManualReason(ctx context.Context, ticketID, prURL, reason string) error {
	url := model.CanonicalPRURL(prURL)
	if url == "" {
		return nil
	}
	_, err := tx.tx.Exec(ctx, `
		UPDATE pull_requests SET manual_reason = $3, updated_at = now()
		WHERE ticket_id = $1 AND pr_url = $2
	`, ticketID, url, reason)
	return err
}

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
	tx      pgx.Tx
	touched []string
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
	t, err := updateTicket(ctx, tx.tx, ticketID, p, actorID, assumedRole)
	if err == nil {
		tx.touch(t.ID)
	}
	return t, err
}

func (tx *Tx) TransitionTicket(ctx context.Context, ticketID string, from, to model.TicketStatus, prURL string, actorID *string, assumedRole string) (model.Ticket, error) {
	t, err := transitionTicket(ctx, tx.tx, ticketID, from, to, prURL, actorID, assumedRole)
	if err == nil {
		tx.touch(t.ID)
	}
	return t, err
}

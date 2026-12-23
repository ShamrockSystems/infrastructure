package store

// Ticket leases: one holder at a time, with an expiry.

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/model"
)

func (s *Store) GetActiveLease(ctx context.Context, ticketID string) (model.TicketLease, error) {
	return getActiveLease(ctx, s.pool, ticketID)
}

func getActiveLease(ctx context.Context, q querier, ticketID string) (model.TicketLease, error) {
	var l model.TicketLease
	err := q.QueryRow(ctx, `
		SELECT ticket_id, sts_session_id, holder_principal_id, holder_label, expires_at, updated_at
		FROM ticket_leases WHERE ticket_id = $1 AND expires_at > now()
	`, ticketID).Scan(&l.TicketID, &l.STSSessionID, &l.HolderPrincipalID, &l.HolderLabel, &l.ExpiresAt, &l.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.TicketLease{}, ErrNotFound
	}
	return l, err
}

func (s *Store) ClaimLease(ctx context.Context, ticketID string, stsSessionID *string, principalID, label string, ttl time.Duration) (model.TicketLease, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.TicketLease{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var existingPrincipal string
	var existingExp time.Time
	err = tx.QueryRow(ctx, `SELECT holder_principal_id, expires_at FROM ticket_leases WHERE ticket_id = $1 FOR UPDATE`, ticketID).Scan(&existingPrincipal, &existingExp)
	if err == nil && existingExp.After(time.Now()) && existingPrincipal != principalID {
		return model.TicketLease{}, ErrConflict
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return model.TicketLease{}, err
	}

	var l model.TicketLease
	exp := time.Now().Add(ttl)
	err = tx.QueryRow(ctx, `
		INSERT INTO ticket_leases (ticket_id, sts_session_id, holder_principal_id, holder_label, expires_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, now())
		ON CONFLICT (ticket_id) DO UPDATE SET
			sts_session_id = EXCLUDED.sts_session_id,
			holder_principal_id = EXCLUDED.holder_principal_id,
			holder_label = EXCLUDED.holder_label,
			expires_at = EXCLUDED.expires_at,
			updated_at = now()
		RETURNING ticket_id, sts_session_id, holder_principal_id, holder_label, expires_at, updated_at
	`, ticketID, stsSessionID, principalID, label, exp).Scan(&l.TicketID, &l.STSSessionID, &l.HolderPrincipalID, &l.HolderLabel, &l.ExpiresAt, &l.UpdatedAt)
	if err != nil {
		return model.TicketLease{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.TicketLease{}, err
	}
	return l, nil
}

func (s *Store) ReleaseLease(ctx context.Context, ticketID, principalID string, force bool) error {
	return releaseLease(ctx, s.pool, ticketID, principalID, force)
}

func releaseLease(ctx context.Context, q querier, ticketID, principalID string, force bool) error {
	if force {
		_, err := q.Exec(ctx, `DELETE FROM ticket_leases WHERE ticket_id = $1`, ticketID)
		return err
	}
	tag, err := q.Exec(ctx, `DELETE FROM ticket_leases WHERE ticket_id = $1 AND holder_principal_id = $2`, ticketID, principalID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return nil
}

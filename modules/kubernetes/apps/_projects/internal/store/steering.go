package store

// Steering messages queued for a running agent session.

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/model"
)

// EnqueueSteering queues an operator or Discord steering message. Steering a
// waiting run uses the wake path: the run moves to waking (accumulating its
// wait time) so the runner claims a lane before delivering the message.
func (s *Store) EnqueueSteering(ctx context.Context, runID, senderDiscordID string, mode model.SteeringMode, message string) (model.SteeringMessage, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.SteeringMessage{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	kind := model.SteeringKindMessage
	var cur model.RunStatus
	err = tx.QueryRow(ctx, `SELECT status FROM agent_runs WHERE id = $1 FOR UPDATE`, runID).Scan(&cur)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.SteeringMessage{}, ErrNotFound
	}
	if err != nil {
		return model.SteeringMessage{}, err
	}
	if cur == model.RunWaiting || cur == model.RunWaking {
		// Any steering to a parked/waking run takes the wake path: the
		// runner claims a lane and delivers it as an immediate wake row.
		kind = model.SteeringKindWake
		if mode == model.SteerQueue {
			mode = model.SteerImmediate
		}
		if cur == model.RunWaiting {
			if err := wakeRunInTx(ctx, tx, runID, cur, ""); err != nil {
				return model.SteeringMessage{}, err
			}
		}
	}
	var m model.SteeringMessage
	if err := tx.QueryRow(ctx, `
		INSERT INTO steering_queue (run_id, sender_discord_id, mode, kind, compact, message)
		VALUES ($1, $2, $3, $4, false, $5)
		RETURNING id, run_id, sender_discord_id, mode, kind, compact, message, status, error, created_at, delivered_at
	`, runID, senderDiscordID, string(mode), kind, message).Scan(&m.ID, &m.RunID, &m.SenderDiscordID, &m.Mode, &m.Kind, &m.Compact, &m.Message, &m.Status, &m.Error, &m.CreatedAt, &m.DeliveredAt); err != nil {
		return model.SteeringMessage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.SteeringMessage{}, err
	}
	if kind == model.SteeringKindWake {
		s.notifyRunsChanged()
	}
	return m, nil
}

func (s *Store) ListPendingSteering(ctx context.Context, runIDs []string) ([]model.SteeringMessage, error) {
	if len(runIDs) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, run_id, sender_discord_id, mode, kind, compact, message, status, error, created_at, delivered_at
		FROM steering_queue
		WHERE status = 'pending' AND run_id = ANY($1)
		ORDER BY created_at ASC
	`, runIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.SteeringMessage
	for rows.Next() {
		var m model.SteeringMessage
		if err := rows.Scan(&m.ID, &m.RunID, &m.SenderDiscordID, &m.Mode, &m.Kind, &m.Compact, &m.Message, &m.Status, &m.Error, &m.CreatedAt, &m.DeliveredAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) MarkSteeringDone(ctx context.Context, id, status, errMsg string) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE steering_queue
		SET status = $2, error = $3, delivered_at = CASE WHEN $2='delivered' THEN now() ELSE delivered_at END
		WHERE id = $1
	`, id, status, errMsg)
	return err
}

// ListRunSteering returns the messages queued for a run, oldest first.
func (s *Store) ListRunSteering(ctx context.Context, runID string) ([]model.SteeringMessage, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, run_id, sender_discord_id, mode, kind, compact, message, status, error, created_at, delivered_at
		FROM steering_queue WHERE run_id = $1 ORDER BY created_at
	`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.SteeringMessage
	for rows.Next() {
		var m model.SteeringMessage
		if err := rows.Scan(&m.ID, &m.RunID, &m.SenderDiscordID, &m.Mode, &m.Kind, &m.Compact, &m.Message, &m.Status, &m.Error, &m.CreatedAt, &m.DeliveredAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

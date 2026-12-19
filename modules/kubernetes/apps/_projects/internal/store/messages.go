package store

// Thread and board messages, and the per-ticket ping cooldown.

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

func (s *Store) AppendMessage(ctx context.Context, m model.ChannelMessage) (model.ChannelMessage, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.ChannelMessage{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	msg, _, err := appendMessageTx(ctx, tx, m)
	if err != nil {
		return model.ChannelMessage{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.ChannelMessage{}, err
	}
	return msg, nil
}

// appendMessageTx stores one channel message and emits message.posted for a
// new row inside tx. It returns the message and the emitted event's seq (0
// when a duplicate Discord delivery only updated the existing row).
func appendMessageTx(ctx context.Context, tx pgx.Tx, m model.ChannelMessage) (model.ChannelMessage, int64, error) {
	if len(m.Attachments) == 0 {
		m.Attachments = json.RawMessage(`[]`)
	}
	var inserted bool
	err := tx.QueryRow(ctx, `
		INSERT INTO channel_messages (
			binding_id, owner_type, owner_id, source, discord_message_id,
			actor_principal_id, assumed_role, session_id, author_display, trust_tier, content, attachments
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::jsonb)
		ON CONFLICT (discord_message_id) DO UPDATE SET content = EXCLUDED.content
		RETURNING id, created_at, (xmax = 0)
	`, m.BindingID, string(m.OwnerType), m.OwnerID, m.Source, m.DiscordMessageID,
		m.ActorPrincipalID, m.AssumedRole, m.SessionID, m.AuthorDisplay, string(m.TrustTier), m.Content, string(m.Attachments)).Scan(&m.ID, &m.CreatedAt, &inserted)
	if err != nil {
		return model.ChannelMessage{}, 0, err
	}

	// A duplicate Discord message delivery upserts the existing row; only a
	// new message is a message.posted event.
	var seq int64
	if inserted {
		projectID, ticketID, subject := messageEventTarget(ctx, tx, m)
		trust := m.TrustTier
		if trust == "" {
			trust = eventTrust(ctx, model.TrustInternal)
		}
		ev, err := events.Emit(ctx, tx, events.Event{
			Type:             events.TypeMessagePosted,
			Source:           events.SourceProjects,
			ProjectID:        projectID,
			TicketID:         ticketID,
			RunID:            ptrString(m.SessionID),
			Subject:          subject,
			ActorPrincipalID: ptrString(m.ActorPrincipalID),
			TrustTier:        trust,
			CausedByRunID:    eventCausedByRunID(ctx),
			Data: events.MessagePostedData{
				Owner:     string(m.OwnerType),
				OwnerID:   m.OwnerID,
				Source:    m.Source,
				Trust:     trust,
				MessageID: m.ID,
			},
		})
		if err != nil {
			return model.ChannelMessage{}, 0, err
		}
		seq = ev.Seq
	}
	return m, seq, nil
}

func (s *Store) UpdateMessageByDiscordID(ctx context.Context, discordMsgID, content string) error {
	_, err := s.pool.Exec(ctx, `UPDATE channel_messages SET content = $2, edited_at = now() WHERE discord_message_id = $1`, discordMsgID, content)
	return err
}

func (s *Store) SoftDeleteMessageByDiscordID(ctx context.Context, discordMsgID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE channel_messages SET deleted_at = now() WHERE discord_message_id = $1`, discordMsgID)
	return err
}

func (s *Store) ListMessages(ctx context.Context, ownerType model.ChannelOwnerType, ownerID string, limit int) ([]model.ChannelMessage, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, binding_id, owner_type, owner_id, source, discord_message_id,
		       actor_principal_id, assumed_role, session_id, author_display, trust_tier, content, attachments,
		       created_at, edited_at, deleted_at
		FROM channel_messages
		WHERE owner_type = $1 AND owner_id = $2 AND deleted_at IS NULL
		ORDER BY created_at DESC
		LIMIT $3
	`, string(ownerType), ownerID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rev []model.ChannelMessage
	for rows.Next() {
		var m model.ChannelMessage
		if err := rows.Scan(&m.ID, &m.BindingID, &m.OwnerType, &m.OwnerID, &m.Source, &m.DiscordMessageID,
			&m.ActorPrincipalID, &m.AssumedRole, &m.SessionID, &m.AuthorDisplay, &m.TrustTier, &m.Content, &m.Attachments,
			&m.CreatedAt, &m.EditedAt, &m.DeletedAt); err != nil {
			return nil, err
		}
		rev = append(rev, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Reverse to chronological order.
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev, nil
}

func (s *Store) CheckAndTouchPingCooldown(ctx context.Context, ticketID, roleName string, cooldown time.Duration) (bool, error) {
	if cooldown <= 0 {
		return true, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var last time.Time
	err = tx.QueryRow(ctx, `SELECT last_ping_at FROM ping_cooldowns WHERE ticket_id=$1 AND role_name=$2 FOR UPDATE`, ticketID, roleName).Scan(&last)
	if err == nil && time.Since(last) < cooldown {
		return false, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO ping_cooldowns (ticket_id, role_name, last_ping_at)
		VALUES ($1, $2, now())
		ON CONFLICT (ticket_id, role_name) DO UPDATE SET last_ping_at = now()
	`, ticketID, roleName); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

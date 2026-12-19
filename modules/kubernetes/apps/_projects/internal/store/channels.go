package store

// Discord channel bindings: a project's board channel and each ticket's
// thread.

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/model"
)

// ── Channel Bindings & Durable History ───────────────────────────────────────

const bindingColumns = `id, owner_type, owner_id, discord_guild_id, discord_channel_id, discord_category_id, kind, parent_channel_id, state, managed, slug, meta_message_id, created_at, archived_at`

func scanBinding(row interface{ Scan(dest ...any) error }, b *model.ChannelBinding) error {
	return row.Scan(&b.ID, &b.OwnerType, &b.OwnerID, &b.DiscordGuildID, &b.DiscordChannelID, &b.DiscordCategoryID,
		&b.Kind, &b.ParentChannelID, &b.State, &b.Managed, &b.Slug, &b.MetaMessageID, &b.CreatedAt, &b.ArchivedAt)
}

func (s *Store) queryBinding(ctx context.Context, where string, args ...any) (model.ChannelBinding, error) {
	var b model.ChannelBinding
	err := scanBinding(s.pool.QueryRow(ctx, `SELECT `+bindingColumns+` FROM channel_bindings WHERE `+where, args...), &b)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.ChannelBinding{}, ErrNotFound
	}
	return b, err
}

// GetBoardChannel returns a project's active board channel binding.
func (s *Store) GetBoardChannel(ctx context.Context, projectID string) (model.ChannelBinding, error) {
	return s.queryBinding(ctx, `owner_type = 'project' AND owner_id = $1 AND state = 'active' AND kind = 'channel'`, projectID)
}

// GetTicketThread returns a ticket's active Discord thread binding.
func (s *Store) GetTicketThread(ctx context.Context, ticketID string) (model.ChannelBinding, error) {
	return s.queryBinding(ctx, `owner_type = 'ticket' AND owner_id = $1 AND state = 'active' AND kind = 'thread'`, ticketID)
}

// ListActiveTicketThreadsByKeys returns the active thread bindings for the
// given ticket keys, keyed by uppercased ticket key. Keys without an active
// thread are omitted; a missing ticket is simply omitted too. The Discord
// bot uses it to link a newly created thread's meta message to the related
// tickets that already have threads, in two set-based queries.
func (s *Store) ListActiveTicketThreadsByKeys(ctx context.Context, keys []string) (map[string]model.ChannelBinding, error) {
	out := make(map[string]model.ChannelBinding)
	norm := make([]string, 0, len(keys))
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		k = strings.ToUpper(strings.TrimSpace(k))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		norm = append(norm, k)
	}
	if len(norm) == 0 {
		return out, nil
	}

	rows, err := s.pool.Query(ctx, `SELECT id, upper(key) FROM tickets WHERE upper(key) = ANY($1)`, norm)
	if err != nil {
		return nil, err
	}
	keyByID := make(map[string]string, len(norm))
	for rows.Next() {
		var id, key string
		if err := rows.Scan(&id, &key); err != nil {
			rows.Close()
			return nil, err
		}
		keyByID[id] = key
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(keyByID) == 0 {
		return out, nil
	}

	ids := make([]string, 0, len(keyByID))
	for id := range keyByID {
		ids = append(ids, id)
	}
	rows, err = s.pool.Query(ctx, `
		SELECT `+bindingColumns+`
		FROM channel_bindings
		WHERE owner_type = 'ticket' AND state = 'active' AND kind = 'thread' AND owner_id = ANY($1)
	`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var b model.ChannelBinding
		if err := scanBinding(rows, &b); err != nil {
			return nil, err
		}
		out[strings.ToUpper(keyByID[b.OwnerID])] = b
	}
	return out, rows.Err()
}

// SetChannelBindingMetaMessageID records the meta message posted into a newly
// created ticket thread (INFRA-96-G). It never overwrites an existing id, so
// a retry cannot replace the id of the thread's first message.
func (s *Store) SetChannelBindingMetaMessageID(ctx context.Context, bindingID, metaMessageID string) error {
	if bindingID == "" || metaMessageID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE channel_bindings SET meta_message_id = $2
		WHERE id = $1 AND meta_message_id = ''
	`, bindingID, metaMessageID)
	return err
}

func (s *Store) GetBindingByChannelID(ctx context.Context, discordChannelID string) (model.ChannelBinding, error) {
	return s.queryBinding(ctx, `discord_channel_id = $1`, discordChannelID)
}

func (s *Store) CreateChannelBinding(ctx context.Context, b model.ChannelBinding) (model.ChannelBinding, error) {
	if b.Kind == "" {
		b.Kind = model.ChannelKindChannel
	}
	err := s.pool.QueryRow(ctx, `
		INSERT INTO channel_bindings (owner_type, owner_id, discord_guild_id, discord_channel_id, discord_category_id, kind, parent_channel_id, state, managed, slug, meta_message_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'active', true, $8, $9)
		RETURNING id, state, managed, created_at, meta_message_id
	`, string(b.OwnerType), b.OwnerID, b.DiscordGuildID, b.DiscordChannelID, b.DiscordCategoryID, b.Kind, b.ParentChannelID, b.Slug, b.MetaMessageID).Scan(&b.ID, &b.State, &b.Managed, &b.CreatedAt, &b.MetaMessageID)
	return b, err
}

// MarkBindingDetachedByChannelID moves the active binding of a deleted
// Discord channel or thread to state (normally "deleted"), together with the
// active thread bindings under it: deleting a board channel deletes its
// threads, and Discord sends no THREAD_DELETE for them. The next sync then
// recreates what is still wanted.
func (s *Store) MarkBindingDetachedByChannelID(ctx context.Context, discordChannelID, state string) error {
	// Only active bindings track deletes; legacy and archived rows keep their
	// state (an operator deleting an old per-ticket/epic channel leaves its
	// binding legacy).
	_, err := s.pool.Exec(ctx, `
		UPDATE channel_bindings SET state = $2, managed = false, archived_at = COALESCE(archived_at, now())
		WHERE (discord_channel_id = $1 OR (kind = 'thread' AND parent_channel_id = $1)) AND state = 'active'
	`, discordChannelID, state)
	return err
}

// ListLegacyBindings lists the old per-ticket and per-epic channels migration
// 008 left unmanaged (state 'legacy'). The bot never moves, archives or
// deletes them; it reports them so the operator can delete them by hand.
func (s *Store) ListLegacyBindings(ctx context.Context) ([]model.ChannelBinding, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+bindingColumns+`
		FROM channel_bindings
		WHERE state = 'legacy'
		ORDER BY owner_type, created_at
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ChannelBinding
	for rows.Next() {
		var b model.ChannelBinding
		if err := scanBinding(rows, &b); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

package store

// Clarifications (INFRA-61): structured ask-and-wait questions, their
// options, and the operator's answer. request_clarification creates the
// record, posts the ticket message and registers the asking run's wait;
// answering from the web UI or Discord completes the record, records the
// operator's answer as a ticket message, and wakes the waiting run directly
// (marking its wait fired so the matcher never delivers a duplicate wake).
//
// The answer only collects the operator's words: it never approves, merges,
// enqueues, arms or otherwise acts on a PR.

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

const clarificationSelect = `
	SELECT c.id, c.project_id, p.slug, c.ticket_id, t.key,
	       COALESCE(c.run_id, ''), COALESCE(c.subscription_id, ''), COALESCE(c.message_id, ''),
	       c.status, c.questions, c.answers, c.answer_md, COALESCE(c.answer_message_id, ''),
	       c.answer_source, COALESCE(c.created_by, ''), c.created_at,
	       c.answered_at, COALESCE(c.answered_by, ''), c.answered_by_display
	FROM clarifications c
	JOIN projects p ON p.id = c.project_id
	JOIN tickets t ON t.id = c.ticket_id
`

func scanClarification(row interface{ Scan(...any) error }) (model.Clarification, error) {
	var c model.Clarification
	var rawQ, rawA []byte
	if err := row.Scan(
		&c.ID, &c.ProjectID, &c.ProjectSlug, &c.TicketID, &c.TicketKey,
		&c.RunID, &c.SubscriptionID, &c.MessageID,
		&c.Status, &rawQ, &rawA, &c.AnswerMD, &c.AnswerMessageID,
		&c.AnswerSource, &c.CreatedBy, &c.CreatedAt,
		&c.AnsweredAt, &c.AnsweredBy, &c.AnsweredByDisplay,
	); err != nil {
		return model.Clarification{}, err
	}
	if len(rawQ) > 0 {
		if err := json.Unmarshal(rawQ, &c.Questions); err != nil {
			return model.Clarification{}, err
		}
	}
	if c.Questions == nil {
		c.Questions = []model.ClarificationQuestion{}
	}
	if len(rawA) > 0 {
		if err := json.Unmarshal(rawA, &c.Answers); err != nil {
			return model.Clarification{}, err
		}
	}
	return c, nil
}

// CreateClarification inserts an open clarification with normalised
// questions. It returns the stored record with its generated id and ticket
// key.
func (s *Store) CreateClarification(ctx context.Context, c model.Clarification) (model.Clarification, error) {
	qs, err := model.NormalizeClarificationQuestions(c.Questions)
	if err != nil {
		return model.Clarification{}, err
	}
	raw, err := json.Marshal(qs)
	if err != nil {
		return model.Clarification{}, err
	}
	var id string
	if err := s.pool.QueryRow(ctx, `
		INSERT INTO clarifications (
			project_id, ticket_id, run_id, status, questions, created_by
		) VALUES ($1, $2, NULLIF($3, ''), 'open', $4::jsonb, NULLIF($5, ''))
		RETURNING id
	`, c.ProjectID, c.TicketID, strings.TrimSpace(c.RunID), string(raw), strings.TrimSpace(c.CreatedBy)).Scan(&id); err != nil {
		return model.Clarification{}, err
	}
	return s.GetClarification(ctx, id)
}

// GetClarification returns one clarification with its ticket key and project
// slug populated. ErrNotFound when missing.
func (s *Store) GetClarification(ctx context.Context, id string) (model.Clarification, error) {
	c, err := scanClarification(s.pool.QueryRow(ctx, clarificationSelect+` WHERE c.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Clarification{}, ErrNotFound
	}
	return c, err
}

// ListClarificationsForTicket returns a ticket's clarifications newest first,
// including answered and cancelled ones.
func (s *Store) ListClarificationsForTicket(ctx context.Context, ticketID string, limit int) ([]model.Clarification, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, clarificationSelect+` WHERE c.ticket_id = $1 ORDER BY c.created_at DESC, c.id DESC LIMIT $2`, ticketID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Clarification{}
	for rows.Next() {
		c, err := scanClarification(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// AttachClarificationMessage records the ticket-thread message carrying the
// questions (and Discord's answer button).
func (s *Store) AttachClarificationMessage(ctx context.Context, id, messageID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE clarifications SET message_id = NULLIF($2, '') WHERE id = $1`, id, messageID)
	return err
}

// AttachClarificationSubscription records the asking run's wait subscription
// for the operator's answer.
func (s *Store) AttachClarificationSubscription(ctx context.Context, id, subscriptionID string) error {
	_, err := s.pool.Exec(ctx, `UPDATE clarifications SET subscription_id = NULLIF($2, '') WHERE id = $1`, id, subscriptionID)
	return err
}

// CancelClarification closes an unanswered clarification without waking a
// run (used when request_clarification fails before parking).
func (s *Store) CancelClarification(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, `UPDATE clarifications SET status = 'cancelled' WHERE id = $1 AND status = 'open'`, id)
	return err
}

// CompleteClarificationParams describes the operator's answer to a
// clarification. AnswerMessageID is set when the caller already posted the
// answer message through the Discord channel manager (so it is mirrored and
// stored with a Discord id); otherwise CompleteClarificationAnswer inserts it
// in the same transaction.
type CompleteClarificationParams struct {
	ClarificationID  string
	Answers          []model.ClarificationAnswer
	ActorPrincipalID string
	AssumedRole      string
	AuthorDisplay    string
	Trust            model.TrustTier
	Source           string
	AnswerMessageID  string
}

// CompleteClarificationAnswer records the operator's answer, posts it to the
// ticket thread when no pre-posted message is supplied, emits
// clarification.answered, and atomically fires the asking run's wait and
// wakes it with the answer. It returns ErrConflict when the clarification was
// already answered, cancelled or expired.
func (s *Store) CompleteClarificationAnswer(ctx context.Context, p CompleteClarificationParams) (model.Clarification, model.ChannelMessage, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Clarification{}, model.ChannelMessage{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	c, err := scanClarification(tx.QueryRow(ctx, clarificationSelect+` WHERE c.id = $1 FOR UPDATE OF c`, p.ClarificationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Clarification{}, model.ChannelMessage{}, ErrNotFound
	}
	if err != nil {
		return model.Clarification{}, model.ChannelMessage{}, err
	}
	if c.Status != model.ClarificationOpen {
		return c, model.ChannelMessage{}, ErrConflict
	}
	answers, err := model.NormalizeClarificationAnswers(c.Questions, p.Answers)
	if err != nil {
		return c, model.ChannelMessage{}, err
	}
	answerMD := model.FormatClarificationAnswer(c.TicketKey, answers)
	rawAnswers, err := json.Marshal(answers)
	if err != nil {
		return model.Clarification{}, model.ChannelMessage{}, err
	}
	trust := p.Trust
	if trust == "" {
		trust = model.TrustOperator
	}
	assumedRole := p.AssumedRole
	if assumedRole == "" {
		assumedRole = "operator"
	}
	author := p.AuthorDisplay
	if author == "" {
		author = "Operator"
	}
	source := strings.TrimSpace(p.Source)
	if source == "" {
		source = "web"
	}
	var answerMsg model.ChannelMessage
	if strings.TrimSpace(p.AnswerMessageID) != "" {
		answerMsg, err = getChannelMessageTx(ctx, tx, p.AnswerMessageID)
		if err != nil {
			return model.Clarification{}, model.ChannelMessage{}, err
		}
	} else {
		var actorID *string
		if strings.TrimSpace(p.ActorPrincipalID) != "" {
			id := p.ActorPrincipalID
			actorID = &id
		}
		answerMsg, _, err = appendMessageTx(ctx, tx, model.ChannelMessage{
			OwnerType:        model.OwnerTicket,
			OwnerID:          c.TicketID,
			Source:           source,
			ActorPrincipalID: actorID,
			AssumedRole:      assumedRole,
			AuthorDisplay:    author,
			TrustTier:        trust,
			Content:          answerMD,
		})
		if err != nil {
			return model.Clarification{}, model.ChannelMessage{}, err
		}
	}
	answerID := answerMsg.ID
	var answeredAt time.Time
	if err := tx.QueryRow(ctx, `
		UPDATE clarifications
		SET status = 'answered',
		    answers = $2::jsonb,
		    answer_md = $3,
		    answer_message_id = NULLIF($4, ''),
		    answer_source = $5,
		    answered_at = now(),
		    answered_by = NULLIF($6, ''),
		    answered_by_display = $7
		WHERE id = $1
		RETURNING answered_at
	`, c.ID, string(rawAnswers), answerMD, answerID, source, strings.TrimSpace(p.ActorPrincipalID), author).Scan(&answeredAt); err != nil {
		return model.Clarification{}, model.ChannelMessage{}, err
	}

	clarEv, err := events.Emit(ctx, tx, events.Event{
		Type:             events.TypeClarificationAnswered,
		Source:           events.SourceProjects,
		ProjectID:        c.ProjectID,
		TicketID:         c.TicketID,
		RunID:            c.RunID,
		Subject:          c.TicketKey,
		ActorPrincipalID: strings.TrimSpace(p.ActorPrincipalID),
		TrustTier:        trust,
		Data: events.ClarificationAnsweredData{
			ClarificationID: c.ID,
			MessageID:       answerID,
		},
	})
	if err != nil {
		return model.Clarification{}, model.ChannelMessage{}, err
	}

	woke := false
	if c.SubscriptionID != "" {
		sub, subErr := scanStoreSubscription(tx.QueryRow(ctx, subscriptionSelect+` WHERE s.id = $1 FOR UPDATE OF s`, c.SubscriptionID))
		if subErr != nil && !errors.Is(subErr, pgx.ErrNoRows) {
			return model.Clarification{}, model.ChannelMessage{}, subErr
		}
		if subErr == nil && sub.Status == subscriptions.StatusOpen {
			if _, err := tx.Exec(ctx, `
				UPDATE event_subscriptions
				SET status = 'fired', fired_seq = $2, match_count = match_count + 1
				WHERE id = $1 AND status = 'open'
			`, sub.ID, clarEv.Seq); err != nil {
				return model.Clarification{}, model.ChannelMessage{}, err
			}
			sub.Status = subscriptions.StatusFired
			sub.FiredSeq = &clarEv.Seq
			if err := (subscriptions.WakeAction{}).Deliver(ctx, tx, sub, clarEv); err != nil {
				return model.Clarification{}, model.ChannelMessage{}, err
			}
			woke = true
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Clarification{}, model.ChannelMessage{}, err
	}
	if woke {
		s.notifyRunsChanged()
	}

	c.Status = model.ClarificationAnswered
	c.Answers = answers
	c.AnswerMD = answerMD
	c.AnswerMessageID = answerID
	c.AnswerSource = source
	c.AnsweredAt = &answeredAt
	c.AnsweredBy = strings.TrimSpace(p.ActorPrincipalID)
	c.AnsweredByDisplay = author
	return c, answerMsg, nil
}

func getChannelMessageTx(ctx context.Context, tx pgx.Tx, id string) (model.ChannelMessage, error) {
	var m model.ChannelMessage
	err := tx.QueryRow(ctx, `
		SELECT id, binding_id, owner_type, owner_id, source, discord_message_id,
		       actor_principal_id, assumed_role, session_id, author_display, trust_tier, content, attachments,
		       created_at, edited_at, deleted_at
		FROM channel_messages WHERE id = $1
	`, id).Scan(&m.ID, &m.BindingID, &m.OwnerType, &m.OwnerID, &m.Source, &m.DiscordMessageID,
		&m.ActorPrincipalID, &m.AssumedRole, &m.SessionID, &m.AuthorDisplay, &m.TrustTier, &m.Content, &m.Attachments,
		&m.CreatedAt, &m.EditedAt, &m.DeletedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.ChannelMessage{}, ErrNotFound
	}
	return m, err
}

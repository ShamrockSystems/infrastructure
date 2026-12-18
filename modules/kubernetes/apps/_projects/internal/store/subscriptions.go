package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/subscriptions"
)

const (
	// DefaultSubscriptionLimit is list_subscriptions' page size when none is
	// given.
	DefaultSubscriptionLimit = 100
	// MaxSubscriptionLimit caps one list_subscriptions page.
	MaxSubscriptionLimit = 500
)

// CreateSubscriptionParams describes a new durable subscription. The
// structured filter and where expression are validated before insert: CEL
// compile errors are returned to the caller here.
type CreateSubscriptionParams struct {
	ProjectID string
	OwnerKind string
	RunID     string
	TicketID  string
	Filter    subscriptions.Filter
	WhereExpr string
	AfterSeq  int64
	CreatedBy string
	ExpiresAt time.Time
	Note      string
	// Recurring keeps the subscription open across matches (orchestration
	// triggers); ordinary waits are one-shot and default false.
	Recurring bool
}

// CreateSubscription validates and stores a new open subscription scoped to
// its project. Filter.Ticket (a ticket key) is resolved to ticket_id and
// Filter.Project (a slug) to project_id; WhereExpr is compiled now, so syntax
// or type errors fail creation.
func (s *Store) CreateSubscription(ctx context.Context, p CreateSubscriptionParams) (subscriptions.Subscription, error) {
	switch p.OwnerKind {
	case subscriptions.OwnerRun:
		if strings.TrimSpace(p.RunID) == "" {
			return subscriptions.Subscription{}, errors.New("run_id is required for owner_kind=run")
		}
	case subscriptions.OwnerTrigger, subscriptions.OwnerRule:
	default:
		return subscriptions.Subscription{}, fmt.Errorf("owner_kind must be %q, %q or %q", subscriptions.OwnerRun, subscriptions.OwnerTrigger, subscriptions.OwnerRule)
	}
	if p.ExpiresAt.IsZero() {
		return subscriptions.Subscription{}, errors.New("expires_at is required")
	}
	if p.AfterSeq < 0 {
		return subscriptions.Subscription{}, errors.New("after_seq must be >= 0")
	}
	filter := p.Filter.Normalize()
	if err := filter.Validate(); err != nil {
		return subscriptions.Subscription{}, err
	}
	if strings.TrimSpace(p.WhereExpr) != "" {
		if _, err := subscriptions.CompileWhere(p.WhereExpr); err != nil {
			return subscriptions.Subscription{}, err
		}
	} else {
		p.WhereExpr = ""
	}

	projectID := strings.TrimSpace(p.ProjectID)
	if filter.Project != "" {
		proj, err := s.GetProjectBySlug(ctx, filter.Project)
		if err != nil {
			return subscriptions.Subscription{}, fmt.Errorf("project %q: %w", filter.Project, err)
		}
		if projectID != "" && projectID != proj.ID {
			return subscriptions.Subscription{}, fmt.Errorf("filter project %q does not match project_id", filter.Project)
		}
		projectID = proj.ID
	}
	if projectID == "" {
		return subscriptions.Subscription{}, errors.New("project_id or filter.project is required")
	}
	var slug string
	if err := s.pool.QueryRow(ctx, `SELECT slug FROM projects WHERE id = $1`, projectID).Scan(&slug); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return subscriptions.Subscription{}, ErrNotFound
		}
		return subscriptions.Subscription{}, err
	}
	filter.Project = slug

	ticketID := strings.TrimSpace(p.TicketID)
	if filter.Ticket != "" {
		t, err := s.GetTicketByKey(ctx, filter.Ticket)
		if err != nil {
			return subscriptions.Subscription{}, fmt.Errorf("ticket %q: %w", filter.Ticket, err)
		}
		if t.ProjectID != projectID {
			return subscriptions.Subscription{}, fmt.Errorf("ticket %q is not in project %q", filter.Ticket, slug)
		}
		if ticketID != "" && ticketID != t.ID {
			return subscriptions.Subscription{}, errors.New("filter.ticket does not match ticket_id")
		}
		ticketID = t.ID
	}

	filterJSON, err := json.Marshal(filter)
	if err != nil {
		return subscriptions.Subscription{}, err
	}
	var id string
	var createdAt time.Time
	if err := s.pool.QueryRow(ctx, `
		INSERT INTO event_subscriptions (
			project_id, owner_kind, run_id, ticket_id, filter, where_expr,
			after_seq, created_by, expires_at, note, recurring
		) VALUES (
			$1, $2, NULLIF($3, ''), NULLIF($4, ''), $5::jsonb, $6,
			$7, NULLIF($8, ''), $9, $10, $11
		)
		RETURNING id, created_at
	`, projectID, p.OwnerKind, strings.TrimSpace(p.RunID), ticketID, string(filterJSON),
		p.WhereExpr, p.AfterSeq, strings.TrimSpace(p.CreatedBy), p.ExpiresAt.UTC(), p.Note, p.Recurring).Scan(&id, &createdAt); err != nil {
		return subscriptions.Subscription{}, err
	}
	return s.GetSubscription(ctx, id)
}

// GetSubscription returns one subscription with its project slug and ticket
// key populated.
func (s *Store) GetSubscription(ctx context.Context, id string) (subscriptions.Subscription, error) {
	row := s.pool.QueryRow(ctx, subscriptionSelect+` WHERE s.id = $1`, id)
	sub, err := scanStoreSubscription(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return subscriptions.Subscription{}, ErrNotFound
	}
	return sub, err
}

// ListSubscriptionsFilter narrows ListSubscriptions. Empty fields do not
// filter. Scope restricts to subscriptions whose project is one of these
// slugs (the caller's STS project scope).
type ListSubscriptionsFilter struct {
	Scope     []string
	Project   string
	RunID     string
	TicketKey string
	Status    string
	Limit     int
}

// ListSubscriptions returns subscriptions in newest-first order. The slice is
// never nil so JSON encodes [] rather than null.
func (s *Store) ListSubscriptions(ctx context.Context, f ListSubscriptionsFilter) ([]subscriptions.Subscription, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = DefaultSubscriptionLimit
	}
	if limit > MaxSubscriptionLimit {
		limit = MaxSubscriptionLimit
	}

	var conds []string
	var args []any
	add := func(format string, v any) {
		args = append(args, v)
		conds = append(conds, fmt.Sprintf(format, len(args)))
	}
	if len(f.Scope) > 0 {
		add("p.slug = ANY($%d)", f.Scope)
	}
	if f.Project != "" {
		add("p.slug = $%d", f.Project)
	}
	if f.RunID != "" {
		add("s.run_id = $%d", f.RunID)
	}
	if f.TicketKey != "" {
		add("upper(t.key) = upper($%d)", f.TicketKey)
	}
	if f.Status != "" {
		add("s.status = $%d", f.Status)
	}
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	args = append(args, limit)
	q := subscriptionSelect + where + fmt.Sprintf(" ORDER BY s.created_at DESC, s.id DESC LIMIT $%d", len(args))

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []subscriptions.Subscription{}
	for rows.Next() {
		sub, err := scanStoreSubscription(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// CancelSubscription closes an open subscription. ErrNotFound if it does not
// exist; ErrConflict if it is already fired, cancelled or expired.
func (s *Store) CancelSubscription(ctx context.Context, id string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE event_subscriptions SET status = $2 WHERE id = $1 AND status = $3
	`, id, subscriptions.StatusCancelled, subscriptions.StatusOpen)
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		return nil
	}
	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM event_subscriptions WHERE id = $1)`, id).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	return ErrConflict
}

// CancelSubscriptionAsOperator closes an open subscription on a human's
// behalf (the web UI's cancel button, INFRA-37-I) and, unlike a run's own
// cancel_wait, tells the owner: it emits wait.cancelled, and when that was
// the owning run's last open wait it delivers the event through the
// WakeAction, so a parked run wakes ("your wait was cancelled, continue")
// instead of sitting parked until its max runtime. All of it is one
// transaction. ErrNotFound if the subscription does not exist; ErrConflict
// if it is no longer open.
func (s *Store) CancelSubscriptionAsOperator(ctx context.Context, id, principalID, displayName string, trust model.TrustTier) (subscriptions.Subscription, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return subscriptions.Subscription{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	sub, err := scanStoreSubscription(tx.QueryRow(ctx, subscriptionSelect+` WHERE s.id = $1 FOR UPDATE OF s`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return subscriptions.Subscription{}, ErrNotFound
	}
	if err != nil {
		return subscriptions.Subscription{}, err
	}
	if sub.Status != subscriptions.StatusOpen {
		return sub, ErrConflict
	}
	if _, err := tx.Exec(ctx, `UPDATE event_subscriptions SET status = $2 WHERE id = $1`, sub.ID, subscriptions.StatusCancelled); err != nil {
		return subscriptions.Subscription{}, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE clarifications SET status = $2
		WHERE subscription_id = $1 AND status = 'open'
	`, sub.ID, model.ClarificationCancelled); err != nil {
		return subscriptions.Subscription{}, err
	}
	sub.Status = subscriptions.StatusCancelled

	ticketID, subject := sub.TicketID, sub.TicketKey
	if ticketID == "" && sub.RunID != "" {
		_ = tx.QueryRow(ctx, `
			SELECT COALESCE(r.ticket_id, ''), COALESCE(t.key, '')
			FROM agent_runs r LEFT JOIN tickets t ON t.id = r.ticket_id
			WHERE r.id = $1
		`, sub.RunID).Scan(&ticketID, &subject)
	}
	if trust == "" {
		trust = model.TrustOperator
	}
	ev, err := events.Emit(ctx, tx, events.Event{
		Type:             events.TypeWaitCancelled,
		Source:           events.SourceProjects,
		ProjectID:        sub.ProjectID,
		TicketID:         ticketID,
		RunID:            sub.RunID,
		Subject:          subject,
		ActorPrincipalID: principalID,
		TrustTier:        trust,
		Data:             events.WaitCancelledData{SubscriptionID: sub.ID, CancelledBy: displayName},
	})
	if err != nil {
		return subscriptions.Subscription{}, err
	}

	if sub.OwnerKind == subscriptions.OwnerRun && sub.RunID != "" {
		var others int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM event_subscriptions
			WHERE owner_kind = 'run' AND run_id = $1 AND status = 'open'
		`, sub.RunID).Scan(&others); err != nil {
			return subscriptions.Subscription{}, err
		}
		if others == 0 {
			if err := (subscriptions.WakeAction{}).Deliver(ctx, tx, sub, ev); err != nil {
				return subscriptions.Subscription{}, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return subscriptions.Subscription{}, err
	}
	return sub, nil
}

const subscriptionSelect = `
	SELECT s.id, s.project_id, p.slug, s.owner_kind,
	       COALESCE(s.run_id, ''), COALESCE(s.ticket_id, ''), COALESCE(t.key, ''),
	       s.filter, s.where_expr, s.after_seq, COALESCE(s.created_by, ''),
	       s.created_at, s.expires_at, s.status, s.fired_seq, s.match_count, s.recurring, s.note
	FROM event_subscriptions s
	JOIN projects p ON p.id = s.project_id
	LEFT JOIN tickets t ON t.id = s.ticket_id
`

func scanStoreSubscription(row interface{ Scan(...any) error }) (subscriptions.Subscription, error) {
	var sub subscriptions.Subscription
	var raw []byte
	if err := row.Scan(
		&sub.ID, &sub.ProjectID, &sub.ProjectSlug, &sub.OwnerKind,
		&sub.RunID, &sub.TicketID, &sub.TicketKey,
		&raw, &sub.WhereExpr, &sub.AfterSeq, &sub.CreatedBy,
		&sub.CreatedAt, &sub.ExpiresAt, &sub.Status, &sub.FiredSeq, &sub.MatchCount, &sub.Recurring, &sub.Note,
	); err != nil {
		return subscriptions.Subscription{}, err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &sub.Filter); err != nil {
			return subscriptions.Subscription{}, fmt.Errorf("subscription %s filter: %w", sub.ID, err)
		}
	}
	return sub, nil
}

package subscriptions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

const (
	// MatcherConsumer is the event_cursors row the matcher advances.
	MatcherConsumer = "subscriptions"
	// DefaultPollInterval is the fallback scan interval; LISTEN/NOTIFY wakes
	// the matcher sooner, and the poll covers notifications lost across a
	// reconnect.
	DefaultPollInterval = 5 * time.Second
	defaultBatchSize    = 200
)

// Action is what the matcher performs when a subscription matches an event
// (or times out). It runs inside the matcher's transaction, after the
// event_deliveries row is inserted and before the cursor and subscription
// changes commit. Returning an error rolls the whole transaction back, so the
// event is retried later; the Action must therefore be idempotent.
type Action interface {
	Deliver(ctx context.Context, tx pgx.Tx, sub Subscription, ev events.Event) error
}

// ActionFunc adapts a function to Action.
type ActionFunc func(ctx context.Context, tx pgx.Tx, sub Subscription, ev events.Event) error

func (f ActionFunc) Deliver(ctx context.Context, tx pgx.Tx, sub Subscription, ev events.Event) error {
	return f(ctx, tx, sub, ev)
}

// LogAction is the placeholder action until INFRA-37-C adds wake delivery:
// it only logs the delivery.
type LogAction struct{}

func (LogAction) Deliver(_ context.Context, _ pgx.Tx, sub Subscription, ev events.Event) error {
	slog.Info("subscriptions: delivered",
		"subscription_id", sub.ID, "event_seq", ev.Seq, "event_type", ev.Type, "run_id", sub.RunID)
	return nil
}

// Matcher reads the event log from its cursor, matches open subscriptions and
// delivers them. One Matcher runs in the server process: Run listens on the
// events channel and also processes pending events every 5 s.
type Matcher struct {
	pool    *pgxpool.Pool
	action  Action
	now     func() time.Time
	program sync.Map // where expression -> *Program (or compile error holder)

	// PollInterval overrides DefaultPollInterval (tests may shorten it).
	PollInterval time.Duration
	// BatchSize is the maximum number of events read per query.
	BatchSize int

	// failures counts failed deliveries per subscription and event, so one
	// that keeps failing is dead-lettered instead of holding the cursor.
	failMu      sync.Mutex
	failures    map[deliveryKey]int
	deadLetters atomic.Int64
}

type deliveryKey struct {
	sub string
	seq int64
}

// MaxDeliveryAttempts is how often one subscription's delivery of one event
// may fail before the matcher skips it. The cursor is global: before, a
// single Action that always failed (a bad rule, a row it could not lock)
// stopped every wake, trigger and rule of every project behind it. Retries
// still cover a transient error such as a deadlock with a closing run.
const MaxDeliveryAttempts = 3

// noteFailure counts a failed delivery and reports whether it has now
// failed MaxDeliveryAttempts times.
func (m *Matcher) noteFailure(k deliveryKey) bool {
	m.failMu.Lock()
	defer m.failMu.Unlock()
	if m.failures == nil {
		m.failures = map[deliveryKey]int{}
	}
	m.failures[k]++
	return m.failures[k] >= MaxDeliveryAttempts
}

func (m *Matcher) forgetFailures(seq int64) {
	m.failMu.Lock()
	defer m.failMu.Unlock()
	for k := range m.failures {
		if k.seq <= seq {
			delete(m.failures, k)
		}
	}
}

// NewMatcher builds a matcher. A nil action only records deliveries.
func NewMatcher(pool *pgxpool.Pool, action Action) *Matcher {
	if action == nil {
		action = ActionFunc(func(context.Context, pgx.Tx, Subscription, events.Event) error { return nil })
	}
	return &Matcher{pool: pool, action: action, now: time.Now}
}

func (m *Matcher) currentTime() time.Time {
	if m.now != nil {
		return m.now().UTC()
	}
	return time.Now().UTC()
}

func (m *Matcher) pollInterval() time.Duration {
	if m.PollInterval > 0 {
		return m.PollInterval
	}
	return DefaultPollInterval
}

func (m *Matcher) batchSize() int {
	if m.BatchSize > 0 {
		return m.BatchSize
	}
	return defaultBatchSize
}

// Run starts the LISTEN listener and the poll loop, processing pending events
// until ctx is cancelled. It blocks; call it in a goroutine.
func (m *Matcher) Run(ctx context.Context) {
	if m.pool == nil {
		slog.Warn("subscriptions: matcher started without a database pool")
		return
	}
	wake := make(chan struct{}, 1)
	go m.listen(ctx, wake)

	ticker := time.NewTicker(m.pollInterval())
	defer ticker.Stop()

	scan := func() {
		if _, err := m.ProcessPending(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("subscriptions: matcher scan failed", "err", err)
		}
	}
	scan()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			scan()
		case <-ticker.C:
			scan()
		}
	}
}

// listen holds one dedicated connection LISTENing on events.NotifyChannel and
// signals wake on each notification. Reconnects on errors; the poll loop
// covers the gap.
func (m *Matcher) listen(ctx context.Context, wake chan<- struct{}) {
	for ctx.Err() == nil {
		cfg := m.pool.Config().ConnConfig.Copy()
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("subscriptions: listen connect failed", "err", err)
			if !sleepCtx(ctx, time.Second) {
				return
			}
			continue
		}
		if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{events.NotifyChannel}.Sanitize()); err != nil {
			_ = closeConn(conn)
			if ctx.Err() != nil {
				return
			}
			slog.Warn("subscriptions: listen failed", "err", err)
			if !sleepCtx(ctx, time.Second) {
				return
			}
			continue
		}
		// A reconnect may have missed notifications while disconnected.
		notifyWake(wake)
		for ctx.Err() == nil {
			if _, err := conn.WaitForNotification(ctx); err != nil {
				if ctx.Err() == nil {
					slog.Warn("subscriptions: listen connection lost", "err", err)
				}
				break
			}
			notifyWake(wake)
		}
		_ = closeConn(conn)
		if ctx.Err() != nil {
			return
		}
		if !sleepCtx(ctx, time.Second) {
			return
		}
	}
}

func closeConn(conn *pgx.Conn) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return conn.Close(ctx)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func notifyWake(wake chan<- struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}

// ProcessPending expires overdue subscriptions and then processes every event
// after the matcher cursor, returning how many deliveries (including timeout
// deliveries) happened. It is safe to call from tests directly.
func (m *Matcher) ProcessPending(ctx context.Context) (int, error) {
	if m.pool == nil {
		return 0, errors.New("subscriptions: nil database pool")
	}
	if err := m.ensureCursor(ctx); err != nil {
		return 0, err
	}
	now := m.currentTime()
	expired, err := m.expireOverdue(ctx, now)
	if err != nil {
		return expired, err
	}
	delivered := 0
	for {
		cursor, err := m.cursor(ctx)
		if err != nil {
			return delivered, err
		}
		evs, err := m.eventsAfter(ctx, cursor, m.batchSize())
		if err != nil {
			return delivered, err
		}
		if len(evs) == 0 {
			break
		}
		for _, ev := range evs {
			n, err := m.processEvent(ctx, ev, now)
			if err != nil {
				return delivered, err
			}
			delivered += n
		}
		if len(evs) < m.batchSize() {
			break
		}
	}
	return delivered + expired, nil
}

func (m *Matcher) ensureCursor(ctx context.Context) error {
	_, err := m.pool.Exec(ctx, `
		INSERT INTO event_cursors (consumer, last_seq) VALUES ($1, 0)
		ON CONFLICT (consumer) DO NOTHING
	`, MatcherConsumer)
	return err
}

func (m *Matcher) cursor(ctx context.Context) (int64, error) {
	var seq int64
	err := m.pool.QueryRow(ctx, `SELECT last_seq FROM event_cursors WHERE consumer = $1`, MatcherConsumer).Scan(&seq)
	return seq, err
}

func (m *Matcher) eventsAfter(ctx context.Context, after int64, limit int) ([]events.Event, error) {
	rows, err := m.pool.Query(ctx, `
		SELECT seq, id, type, source,
		       COALESCE(project_id, ''), COALESCE(ticket_id, ''), COALESCE(run_id, ''),
		       subject, COALESCE(actor_principal_id, ''), trust_tier,
		       COALESCE(caused_by_run_id, ''), data, schema_version,
		       COALESCE(dedupe_key, ''), occurred_at, recorded_at
		FROM events
		WHERE seq > $1
		ORDER BY seq ASC
		LIMIT $2
	`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []events.Event
	for rows.Next() {
		var ev events.Event
		var raw []byte
		if err := rows.Scan(&ev.Seq, &ev.ID, &ev.Type, &ev.Source,
			&ev.ProjectID, &ev.TicketID, &ev.RunID,
			&ev.Subject, &ev.ActorPrincipalID, &ev.TrustTier,
			&ev.CausedByRunID, &raw, &ev.SchemaVersion,
			&ev.DedupeKey, &ev.Time, &ev.RecordedAt); err != nil {
			return nil, err
		}
		ev.SpecVersion = events.SpecVersion
		if len(raw) > 0 {
			ev.Data = json.RawMessage(append([]byte(nil), raw...))
		} else {
			ev.Data = json.RawMessage(`{}`)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// processEvent handles one event in its own transaction: lock the cursor,
// load matching open subscriptions, evaluate them, record deliveries and call
// the Action, then advance the cursor. All or nothing.
func (m *Matcher) processEvent(ctx context.Context, ev events.Event, now time.Time) (int, error) {
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var last int64
	if err := tx.QueryRow(ctx, `
		SELECT last_seq FROM event_cursors WHERE consumer = $1 FOR UPDATE
	`, MatcherConsumer).Scan(&last); err != nil {
		return 0, err
	}
	if ev.Seq <= last {
		// Another scan already committed this event.
		return 0, tx.Commit(ctx)
	}

	delivered := 0
	if ev.ProjectID != "" {
		subs, err := m.openSubscriptionsFor(ctx, tx, ev, now)
		if err != nil {
			return 0, err
		}
		for _, sub := range subs {
			if !sub.MatchesPrefilter(ev) {
				continue
			}
			prog, err := m.compile(sub.WhereExpr)
			if err != nil {
				slog.Warn("subscriptions: stored where expression does not compile",
					"subscription_id", sub.ID, "err", err)
				continue
			}
			ok, err := prog.Eval(ev)
			if err != nil {
				// A CEL runtime error (missing field, wrong type, cost limit)
				// must not stall the cursor: treat it as no match.
				slog.Warn("subscriptions: where expression evaluation skipped event",
					"subscription_id", sub.ID, "event_seq", ev.Seq, "err", err)
				continue
			}
			if !ok {
				continue
			}
			// A savepoint per delivery, so a dead-lettered one rolls back
			// alone and the event's other subscriptions still deliver.
			if _, err := tx.Exec(ctx, `SAVEPOINT delivery`); err != nil {
				return 0, err
			}
			inserted, err := m.deliverInTx(ctx, tx, sub, ev, false)
			if err != nil {
				if !m.noteFailure(deliveryKey{sub.ID, ev.Seq}) {
					return 0, err
				}
				if _, rerr := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT delivery`); rerr != nil {
					return 0, rerr
				}
				slog.Error("subscriptions: delivery dead-lettered after repeated failures",
					"subscription_id", sub.ID, "owner_kind", sub.OwnerKind, "note", sub.Note,
					"event_seq", ev.Seq, "event_type", ev.Type, "attempts", MaxDeliveryAttempts, "err", err)
				m.deadLetters.Add(1)
				continue
			}
			if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT delivery`); err != nil {
				return 0, err
			}
			if inserted {
				delivered++
			}
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE event_cursors SET last_seq = $2, updated_at = now() WHERE consumer = $1
	`, MatcherConsumer, ev.Seq); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	m.forgetFailures(ev.Seq)
	return delivered, nil
}

// DeadLetters is how many deliveries this matcher has skipped after
// MaxDeliveryAttempts failures since it started.
func (m *Matcher) DeadLetters() int64 { return m.deadLetters.Load() }

func (m *Matcher) openSubscriptionsFor(ctx context.Context, tx pgx.Tx, ev events.Event, now time.Time) ([]Subscription, error) {
	rows, err := tx.Query(ctx, `
		SELECT s.id, s.project_id,
		       COALESCE((SELECT slug FROM projects WHERE id = s.project_id), ''),
		       s.owner_kind,
		       COALESCE(s.run_id, ''), COALESCE(s.ticket_id, ''),
		       COALESCE((SELECT key FROM tickets WHERE id = s.ticket_id), ''),
		       s.filter, s.where_expr, s.after_seq, COALESCE(s.created_by, ''),
		       s.created_at, s.expires_at, s.status, s.fired_seq, s.match_count, s.recurring, s.note
		FROM event_subscriptions s
		WHERE s.status = 'open'
		  AND s.project_id = $1
		  AND s.after_seq < $2
		  AND s.expires_at > $3
		ORDER BY s.created_at, s.id
		FOR UPDATE
	`, ev.ProjectID, ev.Seq, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var subs []Subscription
	for rows.Next() {
		sub, err := scanSubscription(rows)
		if err != nil {
			return nil, err
		}
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSubscription(row rowScanner) (Subscription, error) {
	var sub Subscription
	var raw []byte
	if err := row.Scan(
		&sub.ID, &sub.ProjectID, &sub.ProjectSlug, &sub.OwnerKind,
		&sub.RunID, &sub.TicketID, &sub.TicketKey,
		&raw, &sub.WhereExpr, &sub.AfterSeq, &sub.CreatedBy,
		&sub.CreatedAt, &sub.ExpiresAt, &sub.Status, &sub.FiredSeq, &sub.MatchCount, &sub.Recurring, &sub.Note,
	); err != nil {
		return Subscription{}, err
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &sub.Filter); err != nil {
			return Subscription{}, fmt.Errorf("subscription %s filter: %w", sub.ID, err)
		}
	}
	return sub, nil
}

func (m *Matcher) compile(where string) (*Program, error) {
	if where == "" {
		return nil, nil
	}
	if v, ok := m.program.Load(where); ok {
		if p, ok := v.(*Program); ok {
			return p, nil
		}
	}
	p, err := CompileWhere(where)
	if err != nil {
		return nil, err
	}
	m.program.Store(where, p)
	return p, nil
}

// deliverInTx inserts the delivery row, calls the Action once and updates the
// subscription. A duplicate delivery (already recorded by an earlier
// committed attempt) skips the Action but still settles an inexplicably open
// subscription to fired for timeout=false (expired for timeout=true).
func (m *Matcher) deliverInTx(ctx context.Context, tx pgx.Tx, sub Subscription, ev events.Event, timeout bool) (bool, error) {
	var inserted bool
	err := tx.QueryRow(ctx, `
		INSERT INTO event_deliveries (subscription_id, event_seq)
		VALUES ($1, $2)
		ON CONFLICT (subscription_id, event_seq) DO NOTHING
		RETURNING true
	`, sub.ID, ev.Seq).Scan(&inserted)
	if errors.Is(err, pgx.ErrNoRows) {
		inserted = false
	} else if err != nil {
		return false, err
	}
	if inserted {
		if err := m.action.Deliver(ctx, tx, sub, ev); err != nil {
			return false, fmt.Errorf("subscription %s action: %w", sub.ID, err)
		}
		if sub.Recurring {
			// A recurring trigger stays open; advance its after_seq past the
			// event so neither a cursor reset nor retention references it.
			if _, err := tx.Exec(ctx, `
				UPDATE event_subscriptions
				SET fired_seq = $2,
				    after_seq = GREATEST(after_seq, $2),
				    match_count = match_count + CASE WHEN $3 THEN 0 ELSE 1 END
				WHERE id = $1 AND status = 'open'
			`, sub.ID, ev.Seq, timeout); err != nil {
				return false, err
			}
			return true, nil
		}
		status := StatusFired
		if timeout {
			status = StatusExpired
		}
		if _, err := tx.Exec(ctx, `
			UPDATE event_subscriptions
			SET status = $2,
			    fired_seq = CASE WHEN $3 THEN fired_seq ELSE $4::bigint END,
			    match_count = match_count + CASE WHEN $3 THEN 0 ELSE 1 END
			WHERE id = $1 AND status = 'open'
		`, sub.ID, status, timeout, ev.Seq); err != nil {
			return false, err
		}
		return true, nil
	}
	// Replay: the delivery row already exists, so never call the Action again.
	if sub.Recurring {
		return false, nil
	}
	status := StatusFired
	if timeout {
		status = StatusExpired
	}
	if _, err := tx.Exec(ctx, `
		UPDATE event_subscriptions
		SET status = $2,
		    fired_seq = CASE WHEN fired_seq IS NULL AND NOT $3 THEN $4::bigint ELSE fired_seq END
		WHERE id = $1 AND status = 'open'
	`, sub.ID, status, timeout, ev.Seq); err != nil {
		return false, err
	}
	return false, nil
}

// expireOverdue marks open subscriptions past expires_at as expired, emits
// wait.timeout for each, and invokes the Action with the timeout event. Each
// subscription is handled in its own transaction, so one failing Action does
// not block other expirations and retries replay cleanly.
func (m *Matcher) expireOverdue(ctx context.Context, now time.Time) (int, error) {
	rows, err := m.pool.Query(ctx, `
		SELECT id FROM event_subscriptions
		WHERE status = 'open' AND expires_at <= $1
		ORDER BY expires_at, id
	`, now)
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()

	expired := 0
	for _, id := range ids {
		ok, err := m.expireOne(ctx, id, now)
		if err != nil {
			return expired, err
		}
		if ok {
			expired++
		}
	}
	return expired, nil
}

func (m *Matcher) expireOne(ctx context.Context, id string, now time.Time) (bool, error) {
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	row := tx.QueryRow(ctx, `
		SELECT s.id, s.project_id,
		       COALESCE((SELECT slug FROM projects WHERE id = s.project_id), ''),
		       s.owner_kind,
		       COALESCE(s.run_id, ''), COALESCE(s.ticket_id, ''),
		       COALESCE((SELECT key FROM tickets WHERE id = s.ticket_id), ''),
		       s.filter, s.where_expr, s.after_seq, COALESCE(s.created_by, ''),
		       s.created_at, s.expires_at, s.status, s.fired_seq, s.match_count, s.recurring, s.note
		FROM event_subscriptions s
		WHERE s.id = $1
		FOR UPDATE
	`, id)
	sub, err := scanSubscription(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if sub.Status != StatusOpen || sub.ExpiresAt.After(now) {
		return false, nil
	}

	ev, err := events.Emit(ctx, tx, events.Event{
		Type:      events.TypeWaitTimeout,
		Source:    events.SourceProjects,
		ProjectID: sub.ProjectID,
		TicketID:  sub.TicketID,
		RunID:     sub.RunID,
		Subject:   sub.TicketKey,
		TrustTier: model.TrustInternal,
		Data:      events.WaitTimeoutData{SubscriptionID: sub.ID},
	})
	if err != nil {
		return false, err
	}
	if _, err := m.deliverInTx(ctx, tx, sub, ev, true); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

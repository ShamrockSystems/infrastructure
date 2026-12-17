// Package events is the append-only event log for Shamrock Projects.
//
// Events are written in the same Postgres transaction as the change they
// record (an outbox), so a rollback takes the event with it and there is no
// dual-write gap between the ticket/run/message rows and the log. The envelope
// uses CloudEvents 1.0 attribute names (id, source, type, specversion, time,
// subject, data) as plain JSON, without the CloudEvents SDK: the rows in
// Postgres are the source of truth and the service already speaks JSON.
//
// Ordering: seq is a BIGSERIAL, but sequence values can commit out of order
// and a cursor reader (seq > cursor) would then skip a late commit. Emit
// therefore takes a transaction-scoped advisory lock before inserting, so
// emitters serialize and commit in seq order. At this service's volume (tens
// of events an hour) that is cheap.
//
// Wake-up: Emit sends pg_notify('events', seq) inside the same transaction, so
// the notification is delivered on commit. The subscriptions matcher
// (internal/subscriptions) LISTENs on a dedicated connection and also polls
// seq > cursor every 5 s because NOTIFY is lost across a reconnect.
//
// Emit only writes typed, normalized data (see data.go); raw webhook bodies
// and message text are never stored in events.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/model"
)

const (
	// SpecVersion is the CloudEvents specversion this envelope follows.
	SpecVersion = "1.0"
	// NotifyChannel is the Postgres NOTIFY channel carrying each new event's
	// seq as text.
	NotifyChannel = "events"
	// DefaultSchemaVersion is the data schema version of every event today.
	DefaultSchemaVersion = 1
	// AdvisoryLockID serializes event inserts across transactions so seq
	// order equals commit order. It is distinct from the scheduler's lock
	// (7482910451).
	AdvisoryLockID int64 = 7482910452
)

// Event is the event envelope stored in `events`. JSON attribute names follow
// CloudEvents 1.0: specversion, id, source, type, time, subject and data; the
// remaining fields are extension attributes.
type Event struct {
	Seq              int64           `json:"seq"`
	SpecVersion      string          `json:"specversion"`
	ID               string          `json:"id"`
	Source           string          `json:"source"`
	Type             string          `json:"type"`
	Subject          string          `json:"subject,omitempty"`
	Time             time.Time       `json:"time"` // occurred_at
	Data             any             `json:"data,omitempty"`
	SchemaVersion    int             `json:"schema_version,omitempty"`
	ProjectID        string          `json:"project_id,omitempty"`
	TicketID         string          `json:"ticket_id,omitempty"`
	RunID            string          `json:"run_id,omitempty"`
	ActorPrincipalID string          `json:"actor_principal_id,omitempty"`
	TrustTier        model.TrustTier `json:"trust_tier,omitempty"`
	CausedByRunID    string          `json:"caused_by_run_id,omitempty"`
	DedupeKey        string          `json:"dedupe_key,omitempty"`
	RecordedAt       time.Time       `json:"recorded_at"`
}

// Emit writes ev to the events table inside tx, acquires the advisory
// transaction lock first so concurrent emitters commit in seq order, and
// queues pg_notify('events', seq) for delivery on commit. It returns the event
// with seq, id and recorded_at filled in.
func Emit(ctx context.Context, tx pgx.Tx, ev Event) (Event, error) {
	if tx == nil {
		return Event{}, errors.New("events: nil transaction")
	}
	if ev.Type == "" {
		return Event{}, errors.New("events: type is required")
	}
	if ev.Source == "" {
		return Event{}, errors.New("events: source is required")
	}
	if ev.SpecVersion == "" {
		ev.SpecVersion = SpecVersion
	}
	if ev.SchemaVersion <= 0 {
		ev.SchemaVersion = DefaultSchemaVersion
	}
	if ev.Time.IsZero() {
		ev.Time = time.Now().UTC()
	}
	raw, err := encodeData(ev.Data)
	if err != nil {
		return Event{}, err
	}

	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, AdvisoryLockID); err != nil {
		return Event{}, fmt.Errorf("events: advisory lock: %w", err)
	}

	if err := tx.QueryRow(ctx, `
		INSERT INTO events (
			id, type, source, project_id, ticket_id, run_id, subject,
			actor_principal_id, trust_tier, caused_by_run_id, data,
			schema_version, dedupe_key, occurred_at
		) VALUES (
			COALESCE(NULLIF($1, ''), encode(gen_random_bytes(12), 'hex')),
			$2, $3, NULLIF($4, ''), NULLIF($5, ''), NULLIF($6, ''), $7,
			NULLIF($8, ''), $9, NULLIF($10, ''), $11::jsonb,
			$12, NULLIF($13, ''), $14
		)
		RETURNING seq, id, recorded_at
	`, ev.ID, ev.Type, ev.Source, ev.ProjectID, ev.TicketID, ev.RunID, ev.Subject,
		ev.ActorPrincipalID, string(ev.TrustTier), ev.CausedByRunID, string(raw),
		ev.SchemaVersion, ev.DedupeKey, ev.Time).Scan(&ev.Seq, &ev.ID, &ev.RecordedAt); err != nil {
		return Event{}, fmt.Errorf("events: insert: %w", err)
	}

	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, NotifyChannel, strconv.FormatInt(ev.Seq, 10)); err != nil {
		return Event{}, fmt.Errorf("events: notify: %w", err)
	}
	return ev, nil
}

func encodeData(v any) ([]byte, error) {
	switch d := v.(type) {
	case nil:
		return []byte("{}"), nil
	case json.RawMessage:
		if len(d) == 0 {
			return []byte("{}"), nil
		}
		return d, nil
	case []byte:
		if len(d) == 0 {
			return []byte("{}"), nil
		}
		return d, nil
	default:
		b, err := json.Marshal(d)
		if err != nil {
			return nil, fmt.Errorf("events: encode data: %w", err)
		}
		if len(b) == 0 || string(b) == "null" {
			return []byte("{}"), nil
		}
		return b, nil
	}
}

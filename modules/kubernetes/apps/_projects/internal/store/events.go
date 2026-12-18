package store

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

const (
	// DefaultEventLimit is list_events' page size when none is given.
	DefaultEventLimit = 100
	// MaxEventLimit caps one list_events page.
	MaxEventLimit = 500
)

// EventFilter narrows ListEvents. Empty fields do not filter.
type EventFilter struct {
	// Scope restricts to events whose project is one of these slugs (the
	// caller's STS project scope). Empty means no project restriction.
	Scope []string
	// Project restricts to one project slug (the UI filter).
	Project string
	// TicketKey restricts to one ticket's events.
	TicketKey string
	// Types restricts to these event types; an entry may end in '*' (or
	// contain '*' globs), e.g. "ticket.*" or "github.pull_request.*".
	Types []string
	// AfterSeq returns events with seq strictly greater than this cursor.
	AfterSeq int64
	// BeforeSeq, when positive, returns events with seq strictly less than
	// it (the web UI's "older" page).
	BeforeSeq int64
	// Latest returns the newest Limit matching events instead of the oldest
	// after AfterSeq; the page is still in seq order. BeforeSeq implies it.
	Latest bool
	// Limit caps the page (default DefaultEventLimit, max MaxEventLimit).
	Limit int
}

// ListEvents returns events matching f in seq order and the cursor to pass as
// AfterSeq next time: the last returned event's seq, or f.AfterSeq when nothing
// matched. The slice is never nil so JSON encodes [] rather than null.
func (s *Store) ListEvents(ctx context.Context, f EventFilter) ([]events.Event, int64, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = DefaultEventLimit
	}
	if limit > MaxEventLimit {
		limit = MaxEventLimit
	}
	after := f.AfterSeq
	if after < 0 {
		after = 0
	}

	var conds []string
	var args []any
	add := func(format string, v any) {
		args = append(args, v)
		conds = append(conds, fmt.Sprintf(format, len(args)))
	}

	add("e.seq > $%d", after)
	if f.BeforeSeq > 0 {
		add("e.seq < $%d", f.BeforeSeq)
	}
	order := "ASC"
	if f.Latest || f.BeforeSeq > 0 {
		order = "DESC"
	}
	if len(f.Scope) > 0 {
		add("e.project_id IN (SELECT id FROM projects WHERE slug = ANY($%d))", f.Scope)
	}
	if f.Project != "" {
		add("e.project_id = (SELECT id FROM projects WHERE slug = $%d)", f.Project)
	}
	if f.TicketKey != "" {
		add("e.ticket_id IN (SELECT id FROM tickets WHERE upper(key) = upper($%d))", f.TicketKey)
	}
	var typeConds []string
	for _, raw := range f.Types {
		pat := strings.TrimSpace(raw)
		if pat == "" {
			continue
		}
		if strings.Contains(pat, "*") {
			args = append(args, globToLike(pat))
			typeConds = append(typeConds, fmt.Sprintf(`e.type LIKE $%d ESCAPE '\'`, len(args)))
		} else {
			args = append(args, pat)
			typeConds = append(typeConds, fmt.Sprintf("e.type = $%d", len(args)))
		}
	}
	if len(typeConds) > 0 {
		conds = append(conds, "("+strings.Join(typeConds, " OR ")+")")
	}
	args = append(args, limit)

	q := fmt.Sprintf(`
		SELECT e.seq, e.id, e.type, e.source,
		       COALESCE(e.project_id, ''), COALESCE(e.ticket_id, ''), COALESCE(e.run_id, ''),
		       e.subject, COALESCE(e.actor_principal_id, ''), e.trust_tier,
		       COALESCE(e.caused_by_run_id, ''), e.data, e.schema_version,
		       COALESCE(e.dedupe_key, ''), e.occurred_at, e.recorded_at
		FROM events e
		WHERE %s
		ORDER BY e.seq %s
		LIMIT $%d
	`, strings.Join(conds, " AND "), order, len(args))

	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	out := []events.Event{}
	cursor := after
	for rows.Next() {
		var ev events.Event
		var raw []byte
		if err := rows.Scan(&ev.Seq, &ev.ID, &ev.Type, &ev.Source,
			&ev.ProjectID, &ev.TicketID, &ev.RunID,
			&ev.Subject, &ev.ActorPrincipalID, &ev.TrustTier,
			&ev.CausedByRunID, &raw, &ev.SchemaVersion,
			&ev.DedupeKey, &ev.Time, &ev.RecordedAt); err != nil {
			return nil, 0, err
		}
		ev.SpecVersion = events.SpecVersion
		if len(raw) > 0 {
			ev.Data = json.RawMessage(append([]byte(nil), raw...))
		} else {
			ev.Data = json.RawMessage(`{}`)
		}
		if ev.Seq > cursor {
			cursor = ev.Seq
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if order == "DESC" {
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, cursor, nil
}

// HeadEventSeq is the newest event's seq (0 for an empty log): where a live
// tail that wants only new events starts.
func (s *Store) HeadEventSeq(ctx context.Context) (int64, error) {
	var seq int64
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(max(seq), 0) FROM events`).Scan(&seq)
	return seq, err
}

// PruneEvents deletes events that occurred before olderThan and returns how
// many went. The scheduler runs it daily with PROJECTS_EVENT_RETENTION
// (default 30 days). Events an open subscription could still deliver (its
// after_seq is before the event and the project matches) are kept until the
// subscription closes, as INFRA-37-B requires.
func (s *Store) PruneEvents(ctx context.Context, olderThan time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM events e
		WHERE e.occurred_at < $1
		  AND NOT EXISTS (
		    SELECT 1 FROM event_subscriptions s
		    WHERE s.status = 'open'
		      AND NOT s.recurring
		      AND s.project_id = e.project_id
		      AND s.after_seq < e.seq
		  )
	`, olderThan)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func globToLike(pattern string) string {
	var b strings.Builder
	for _, r := range pattern {
		switch r {
		case '%', '_', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '*':
			b.WriteByte('%')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// eventCausedByRunID is the run of the caller's STS session, if the caller is
// a dispatched run (session_ref "run:<id>"), so orchestration can tell its own
// echoes from other actors' changes.
func eventCausedByRunID(ctx context.Context) string {
	if c, ok := auth.CallerFromContext(ctx); ok {
		return model.RunIDFromSessionRef(c.SessionRef)
	}
	return ""
}

func eventCallerTrust(ctx context.Context) model.TrustTier {
	if c, ok := auth.CallerFromContext(ctx); ok {
		return c.Principal.TrustTier
	}
	return ""
}

func eventCallerPrincipalID(ctx context.Context) string {
	if c, ok := auth.CallerFromContext(ctx); ok {
		return c.Principal.ID
	}
	return ""
}

func eventTrust(ctx context.Context, fallback model.TrustTier) model.TrustTier {
	if t := eventCallerTrust(ctx); t != "" {
		return t
	}
	if fallback != "" {
		return fallback
	}
	return model.TrustInternal
}

func ptrString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func messageEventTarget(ctx context.Context, tx pgx.Tx, m model.ChannelMessage) (projectID, ticketID, subject string) {
	switch m.OwnerType {
	case model.OwnerTicket:
		ticketID = m.OwnerID
		var key string
		if err := tx.QueryRow(ctx, `SELECT project_id, key FROM tickets WHERE id = $1`, m.OwnerID).Scan(&projectID, &key); err == nil {
			subject = key
		}
	case model.OwnerProject:
		projectID = m.OwnerID
		_ = tx.QueryRow(ctx, `SELECT slug FROM projects WHERE id = $1`, m.OwnerID).Scan(&subject)
	case model.OwnerEpic:
		_ = tx.QueryRow(ctx, `SELECT project_id, slug FROM epics WHERE id = $1`, m.OwnerID).Scan(&projectID, &subject)
	}
	return projectID, ticketID, subject
}

func ticketUpdatedEventData(before, after model.Ticket) events.TicketUpdatedData {
	changes := ticketChanges(before, after)
	fields := make([]string, 0, len(changes))
	for name := range changes {
		fields = append(fields, name)
	}
	sort.Strings(fields)

	beforeLabels := make(map[string]bool, len(before.Labels))
	for _, l := range before.Labels {
		beforeLabels[l] = true
	}
	afterLabels := make(map[string]bool, len(after.Labels))
	for _, l := range after.Labels {
		afterLabels[l] = true
	}
	var added, removed []string
	for _, l := range after.Labels {
		if !beforeLabels[l] {
			added = append(added, l)
		}
	}
	for _, l := range before.Labels {
		if !afterLabels[l] {
			removed = append(removed, l)
		}
	}
	return events.TicketUpdatedData{
		Fields:        fields,
		LabelsAdded:   added,
		LabelsRemoved: removed,
		PRURL:         after.PRURL,
	}
}

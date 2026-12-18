// Package subscriptions implements durable event subscriptions (INFRA-37-B):
// the structured prefilter, the optional CEL `where` expression, and the
// matcher that delivers events from the log at least once and idempotently.
//
// A subscription is scoped to one project and one owner (a run or a trigger).
// Its structured prefilter is required and is what gets indexed and
// authorized: type globs, ticket, subject, source and minimum trust. The CEL
// expression is optional, runs over the event envelope (with `data` decoded)
// and does no I/O. It is compiled at creation and evaluated with a cost limit
// so a hostile or accidental expression cannot burn the server's CPU.
//
// Delivery is at-least-once: the matcher advances event_cursors, inserts the
// event_deliveries row, runs the Action and updates the subscription in one
// Postgres transaction. A crash before commit replays the event; a replay
// after commit finds the delivery row and skips the Action. Actions therefore
// must be idempotent on their own side as well.
package subscriptions

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

// Owner kinds.
const (
	OwnerRun     = "run"
	OwnerTrigger = "trigger"
	// OwnerRule is a server-side event rule subscription (INFRA-62): a
	// recurring subscription whose Action dispatches work without a model.
	OwnerRule = "rule"
)

// ResidentWaitNote is the note of the run subscription that backs a resident
// orchestrator's wait on the orchestration filter (INFRA-37-H). It is
// identified by this note so the matcher action can batch every orchestration
// event since the last wake into one agenda instead of waking on the first
// one, and so the UI shows what the run is waiting on.
const ResidentWaitNote = "orchestration events"

// Subscription statuses.
const (
	StatusOpen      = "open"
	StatusFired     = "fired"
	StatusCancelled = "cancelled"
	StatusExpired   = "expired"
)

// ValidStatus reports whether s is a subscription status.
func ValidStatus(s string) bool {
	switch s {
	case StatusOpen, StatusFired, StatusCancelled, StatusExpired:
		return true
	default:
		return false
	}
}

// Filter is the structured prefilter of a subscription. Empty fields do not
// filter. Project is the project slug (the subscription's project_id is the
// canonical scope); Ticket is a ticket key resolved to ticket_id at creation.
type Filter struct {
	Types    []string        `json:"types,omitempty"`
	Project  string          `json:"project,omitempty"`
	Ticket   string          `json:"ticket,omitempty"`
	Subject  string          `json:"subject,omitempty"`
	Source   string          `json:"source,omitempty"`
	MinTrust model.TrustTier `json:"min_trust,omitempty"`
}

// Normalize returns a copy of f with type patterns trimmed and empty entries
// dropped.
func (f Filter) Normalize() Filter {
	out := f
	out.Types = nil
	for _, raw := range f.Types {
		if pat := strings.TrimSpace(raw); pat != "" {
			out.Types = append(out.Types, pat)
		}
	}
	out.Ticket = strings.TrimSpace(out.Ticket)
	out.Subject = strings.TrimSpace(out.Subject)
	out.Source = strings.TrimSpace(out.Source)
	return out
}

// Validate checks the required structured prefilter. A subscription must
// narrow by at least one of types, ticket, subject or source; the project
// scope is always present on the row itself.
func (f Filter) Validate() error {
	n := f.Normalize()
	if len(n.Types) == 0 && n.Ticket == "" && n.Subject == "" && n.Source == "" {
		return errors.New("filter requires at least one of types, ticket, subject or source")
	}
	for _, pat := range n.Types {
		if _, err := path.Match(pat, "x"); err != nil {
			return fmt.Errorf("invalid type pattern %q: %w", pat, err)
		}
	}
	switch n.MinTrust {
	case "", model.TrustOperator, model.TrustInternal, model.TrustForeign:
	default:
		return fmt.Errorf("invalid min_trust %q", n.MinTrust)
	}
	return nil
}

// Subscription is a row of event_subscriptions.
type Subscription struct {
	ID          string    `json:"id"`
	ProjectID   string    `json:"project_id"`
	ProjectSlug string    `json:"project_slug,omitempty"`
	OwnerKind   string    `json:"owner_kind"`
	RunID       string    `json:"run_id,omitempty"`
	TicketID    string    `json:"ticket_id,omitempty"`
	TicketKey   string    `json:"ticket_key,omitempty"`
	Filter      Filter    `json:"filter"`
	WhereExpr   string    `json:"where,omitempty"`
	AfterSeq    int64     `json:"after_seq"`
	CreatedBy   string    `json:"created_by,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	ExpiresAt   time.Time `json:"expires_at"`
	Status      string    `json:"status"`
	FiredSeq    *int64    `json:"fired_seq,omitempty"`
	MatchCount  int       `json:"match_count"`
	// Recurring subscriptions (orchestration triggers) stay open after a
	// match so the matcher calls the action for every matching event; ordinary
	// run waits are one-shot and close on their first match.
	Recurring bool   `json:"recurring,omitempty"`
	Note      string `json:"note,omitempty"`
}

// Delivery is a row of event_deliveries: the subscription has already acted
// on event_seq.
type Delivery struct {
	SubscriptionID string    `json:"subscription_id"`
	EventSeq       int64     `json:"event_seq"`
	DeliveredAt    time.Time `json:"delivered_at"`
}

// trustRank orders trust tiers for minimum-trust filtering.
func trustRank(t model.TrustTier) int {
	switch t {
	case model.TrustOperator:
		return 3
	case model.TrustInternal:
		return 2
	case model.TrustForeign:
		return 1
	default:
		return 0
	}
}

// MatchesPrefilter reports whether ev passes the structured prefilter. CEL
// evaluation is separate (see Program.Eval).
func (s Subscription) MatchesPrefilter(ev events.Event) bool {
	if s.ProjectID != "" && ev.ProjectID != s.ProjectID {
		return false
	}
	if s.AfterSeq > 0 && ev.Seq <= s.AfterSeq {
		return false
	}
	f := s.Filter
	if len(f.Types) > 0 {
		matched := false
		for _, pat := range f.Types {
			pat = strings.TrimSpace(pat)
			if pat == "" {
				continue
			}
			if ok, err := path.Match(pat, ev.Type); err == nil && ok {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if s.TicketID != "" {
		if ev.TicketID != s.TicketID {
			return false
		}
	} else if f.Ticket != "" && !strings.EqualFold(ev.Subject, f.Ticket) {
		return false
	}
	if f.Subject != "" && ev.Subject != f.Subject {
		return false
	}
	if f.Source != "" && ev.Source != f.Source {
		return false
	}
	if f.MinTrust != "" && trustRank(ev.TrustTier) < trustRank(f.MinTrust) {
		return false
	}
	return true
}

// EventVars builds the CEL activation for an event: {"event": {...}}. The
// envelope uses the CloudEvents attribute names plus extension fields, and
// data is decoded as a JSON object.
func EventVars(ev events.Event) map[string]any {
	data := map[string]any{}
	switch d := ev.Data.(type) {
	case nil:
	case json.RawMessage:
		if len(d) > 0 {
			data = decodeJSONObject(d)
		}
	case []byte:
		if len(d) > 0 {
			data = decodeJSONObject(d)
		}
	default:
		if raw, err := json.Marshal(d); err == nil {
			data = decodeJSONObject(raw)
		}
	}
	specVersion := ev.SpecVersion
	if specVersion == "" {
		specVersion = events.SpecVersion
	}
	event := map[string]any{
		"seq":                ev.Seq,
		"specversion":        specVersion,
		"id":                 ev.ID,
		"source":             ev.Source,
		"type":               ev.Type,
		"subject":            ev.Subject,
		"time":               ev.Time.UTC().Format(time.RFC3339Nano),
		"data":               data,
		"schema_version":     ev.SchemaVersion,
		"project_id":         ev.ProjectID,
		"ticket_id":          ev.TicketID,
		"run_id":             ev.RunID,
		"actor_principal_id": ev.ActorPrincipalID,
		"trust_tier":         string(ev.TrustTier),
		"caused_by_run_id":   ev.CausedByRunID,
		"dedupe_key":         ev.DedupeKey,
		"recorded_at":        ev.RecordedAt.UTC().Format(time.RFC3339Nano),
	}
	return map[string]any{"event": event}
}

// decodeJSONObject decodes a JSON object with integral numbers as int64 so
// CEL integer comparisons behave as expected.
func decodeJSONObject(raw []byte) map[string]any {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return map[string]any{}
	}
	if m, ok := normalizeJSONValue(v).(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func normalizeJSONValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		if f, err := x.Float64(); err == nil {
			return f
		}
		return x.String()
	case map[string]any:
		for k, val := range x {
			x[k] = normalizeJSONValue(val)
		}
		return x
	case []any:
		for i, val := range x {
			x[i] = normalizeJSONValue(val)
		}
		return x
	default:
		return v
	}
}

package subscriptions

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/redact"
)

// WakeAction is the matcher action for an agent run's wait (INFRA-37-C): a
// matched event (or a wait.timeout) writes a wake steering row of kind wake
// and moves a parked run to waking (accumulating its wait time); a run that
// is still working keeps working and finds the wake row pending. Trigger
// subscriptions are logged only until INFRA-37-G adds orchestration actions.
type WakeAction struct{}

func (WakeAction) Deliver(ctx context.Context, tx pgx.Tx, sub Subscription, ev events.Event) error {
	if sub.OwnerKind != OwnerRun || sub.RunID == "" {
		slog.Info("subscriptions: delivered",
			"subscription_id", sub.ID, "event_seq", ev.Seq, "event_type", ev.Type, "run_id", sub.RunID)
		return nil
	}
	if ev.Type == events.TypeWaitTimeout || ev.Type == events.TypeWaitCancelled {
		status := model.ClarificationExpired
		if ev.Type == events.TypeWaitCancelled {
			status = model.ClarificationCancelled
		}
		if _, err := tx.Exec(ctx, `
			UPDATE clarifications SET status = $2
			WHERE subscription_id = $1 AND status = 'open'
		`, sub.ID, status); err != nil {
			return fmt.Errorf("wake: close clarification for subscription %s: %w", sub.ID, err)
		}
	}
	var (
		status    model.RunStatus
		projectID string
		ticketID  *string
	)
	err := tx.QueryRow(ctx, `
		SELECT status, project_id, ticket_id FROM agent_runs WHERE id = $1 FOR UPDATE
	`, sub.RunID).Scan(&status, &projectID, &ticketID)
	if err == pgx.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("wake: lock run %s: %w", sub.RunID, err)
	}
	if !status.IsActive() {
		return nil
	}

	subject := sub.TicketKey
	if subject == "" && ticketID != nil && *ticketID != "" {
		_ = tx.QueryRow(ctx, `SELECT key FROM tickets WHERE id = $1`, *ticketID).Scan(&subject)
	}
	text, err := wakeText(ctx, tx, sub, ev, subject)
	if err != nil {
		return err
	}
	// One wake per run and event: a second wait of this run matching the
	// same event (migration 040) adds nothing the first did not deliver.
	var seq *int64
	if ev.Seq > 0 {
		seq = &ev.Seq
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO steering_queue (run_id, sender_discord_id, mode, kind, compact, message, event_seq)
		VALUES ($1, '', 'immediate', 'wake', false, $2, $3)
		ON CONFLICT (run_id, event_seq) WHERE kind = 'wake' AND event_seq IS NOT NULL DO NOTHING
	`, sub.RunID, text, seq)
	if err != nil {
		return fmt.Errorf("wake: queue steering for %s: %w", sub.RunID, err)
	}
	if tag.RowsAffected() == 0 {
		slog.Info("subscriptions: run already woken for this event",
			"run_id", sub.RunID, "subscription_id", sub.ID, "event_seq", ev.Seq)
		return nil
	}

	now := time.Now().UTC()
	switch status {
	case model.RunWaiting, model.RunIdle:
		var waitStart *time.Time
		if err := tx.QueryRow(ctx, `SELECT wait_started_at FROM agent_runs WHERE id = $1`, sub.RunID).Scan(&waitStart); err != nil {
			return err
		}
		var waitedAdd int64
		if waitStart != nil {
			if d := now.Sub(*waitStart); d > 0 {
				waitedAdd = int64(d / time.Second)
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE agent_runs
			SET status = 'waking',
			    waited_seconds = waited_seconds + $2,
			    wait_started_at = NULL
			WHERE id = $1 AND status IN ('waiting', 'idle')
		`, sub.RunID, waitedAdd); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE ticket_leases l
			SET expires_at = GREATEST(
			      l.expires_at,
			      now() + interval '30 minutes',
			      COALESCE((
			        SELECT MAX(s.expires_at) FROM event_subscriptions s
			        WHERE s.owner_kind = 'run' AND s.run_id = $1 AND s.status = 'open'
			      ), now() + interval '30 minutes')
			    ),
			    updated_at = now()
			WHERE l.ticket_id = (SELECT ticket_id FROM agent_runs WHERE id = $1)
		`, sub.RunID); err != nil {
			return err
		}
	}
	if _, err := events.Emit(ctx, tx, events.Event{
		Type:      events.TypeRunWoken,
		Source:    events.SourceProjects,
		ProjectID: projectID,
		TicketID:  ptr(ticketID),
		RunID:     sub.RunID,
		Subject:   subject,
		TrustTier: model.TrustInternal,
		Data:      events.RunWokenData{SubscriptionID: sub.ID, EventSeq: ev.Seq},
	}); err != nil {
		return err
	}
	slog.Info("subscriptions: woke run",
		"run_id", sub.RunID, "subscription_id", sub.ID, "event_seq", ev.Seq, "event_type", ev.Type)
	return nil
}

func ptr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// wakeText renders the structured, redacted wake message. Foreign-trust
// message events never quote text; operator and internal messages do.
func wakeText(ctx context.Context, tx pgx.Tx, sub Subscription, ev events.Event, ticketKey string) (string, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "[event seq %d] %s", ev.Seq, ev.Type)
	if ticketKey != "" {
		fmt.Fprintf(&b, " on %s", ticketKey)
	}
	if ev.Type == events.TypeWaitTimeout {
		fmt.Fprintf(&b, ": wait %s timed out", sub.ID)
		return redact.Redact(b.String() + ". Continue your task or finish_run."), nil
	}
	fields := eventFields(ev)
	if ev.Type == events.TypeClarificationAnswered {
		if id := stringField(fields, "clarification_id"); id != "" {
			var answer string
			if err := tx.QueryRow(ctx, `SELECT answer_md FROM clarifications WHERE id = $1`, id).Scan(&answer); err == nil && strings.TrimSpace(answer) != "" {
				content := clipWake(redact.Redact(strings.TrimSpace(answer)), 800)
				fmt.Fprintf(&b, " (operator answer): %q", content)
				return redact.Redact(b.String() + ". Continue your task."), nil
			}
		}
	}
	if ev.Type == events.TypeMessagePosted && ev.TrustTier != model.TrustForeign {
		if id := stringField(fields, "message_id"); id != "" {
			var content string
			if err := tx.QueryRow(ctx, `SELECT content FROM channel_messages WHERE id = $1`, id).Scan(&content); err == nil {
				trust := string(ev.TrustTier)
				if trust == "" {
					trust = "internal"
				}
				content = clipWake(redact.Redact(strings.TrimSpace(content)), 500)
				fmt.Fprintf(&b, " (%s message): %q", trust, content)
				return redact.Redact(b.String() + ". Continue your task."), nil
			}
		}
	}
	if summary := summarizeFields(fields); summary != "" {
		fmt.Fprintf(&b, ": %s", summary)
	}
	return redact.Redact(b.String() + ". Continue your task."), nil
}

func eventFields(ev events.Event) map[string]any {
	out := map[string]any{}
	var raw []byte
	switch d := ev.Data.(type) {
	case json.RawMessage:
		raw = d
	case []byte:
		raw = d
	default:
		if d != nil {
			raw, _ = json.Marshal(d)
		}
	}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return out
}

func stringField(m map[string]any, k string) string {
	if v, ok := m[k].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// summarizeFields renders the normalized event data as sorted key=value
// pairs, keeping only scalar/compact values. Free text is never quoted for
// foreign trust (data holds structured fields only; this is belt and braces).
func summarizeFields(fields map[string]any) string {
	if len(fields) == 0 {
		return ""
	}
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sortStrings(keys)
	var parts []string
	for _, k := range keys {
		v := fields[k]
		var s string
		switch x := v.(type) {
		case string:
			s = x
		case bool, float64, int, int64:
			s = fmt.Sprint(x)
		default:
			raw, err := json.Marshal(x)
			if err != nil {
				continue
			}
			s = string(raw)
		}
		parts = append(parts, k+"="+clipWake(redact.Redact(s), 120))
		if len(parts) >= 8 {
			break
		}
	}
	return strings.Join(parts, ", ")
}

func sortStrings(xs []string) {
	for i := 1; i < len(xs); i++ {
		for j := i; j > 0 && xs[j] < xs[j-1]; j-- {
			xs[j], xs[j-1] = xs[j-1], xs[j]
		}
	}
}

func clipWake(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

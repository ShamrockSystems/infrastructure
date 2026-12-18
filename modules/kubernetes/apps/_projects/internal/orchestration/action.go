package orchestration

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

// Coalescing and rate limits from the operator's decisions (2026-12-17):
// wait 2 minutes of quiet, at most 10 minutes for a continuous burst, and at
// most 6 passes per project per hour.
const (
	CoalesceQuiet       = 2 * time.Minute
	CoalesceMaxWindow   = 10 * time.Minute
	MaxPassesPerHour    = 6
	ReactorTickInterval = 5 * time.Second
)

// TriggerAction is the matcher action for reactive orchestration passes
// (INFRA-37-G) and resident orchestrator sessions (INFRA-37-H): it records
// matching trigger events in the project's coalescing agenda, guards against
// an orchestrator's own echoes, skips the reactive agenda while a resident
// run is alive (the resident's own wait covers the log, and its death falls
// back to triggers), batches resident wakes, and delegates ordinary run waits
// to the wake action.
type TriggerAction struct {
	Store *store.Store
	// Wake handles subscriptions owned by a run (wait_for_event); nil just
	// logs trigger deliveries.
	Wake subscriptions.Action
	// Rules handles owner_kind=rule subscriptions (server-side event rules,
	// INFRA-62); nil just logs rule deliveries.
	Rules subscriptions.Action
	// Now is the clock for coalescing deadlines; nil uses time.Now.
	Now func() time.Time
	// Quiet and MaxWindow override CoalesceQuiet / CoalesceMaxWindow.
	Quiet     time.Duration
	MaxWindow time.Duration
	// MaxDispatchesPerPass and MaxConflictFixesPerPass fill the resident
	// replacement prompt when a wake rotates the run (INFRA-37-H).
	MaxDispatchesPerPass    int
	MaxConflictFixesPerPass int
}

// NewTriggerAction builds the combined matcher action for the server.
func NewTriggerAction(st *store.Store, wake subscriptions.Action, now func() time.Time) *TriggerAction {
	if now == nil {
		now = time.Now
	}
	return &TriggerAction{
		Store: st, Wake: wake, Rules: &RuleAction{Store: st}, Now: now,
		MaxDispatchesPerPass: 6, MaxConflictFixesPerPass: DefaultMaxConflictFixes,
	}
}

func (a *TriggerAction) currentTime() time.Time {
	if a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

// Deliver implements subscriptions.Action.
func (a *TriggerAction) Deliver(ctx context.Context, tx pgx.Tx, sub subscriptions.Subscription, ev events.Event) error {
	if sub.OwnerKind == subscriptions.OwnerRule {
		if a.Rules != nil {
			return a.Rules.Deliver(ctx, tx, sub, ev)
		}
		slog.Info("subscriptions: delivered",
			"subscription_id", sub.ID, "event_seq", ev.Seq, "event_type", ev.Type, "rule", sub.Note)
		return nil
	}
	if sub.OwnerKind == subscriptions.OwnerRun {
		if sub.Note == subscriptions.ResidentWaitNote {
			handled, err := a.deliverResidentWait(ctx, tx, sub, ev)
			if handled {
				return err
			}
		}
		if a.Wake != nil {
			return a.Wake.Deliver(ctx, tx, sub, ev)
		}
		slog.Info("subscriptions: delivered",
			"subscription_id", sub.ID, "event_seq", ev.Seq, "event_type", ev.Type, "run_id", sub.RunID)
		return nil
	}
	if sub.OwnerKind != subscriptions.OwnerTrigger || !strings.HasPrefix(sub.Note, TriggerNotePrefix) {
		slog.Info("subscriptions: delivered",
			"subscription_id", sub.ID, "event_seq", ev.Seq, "event_type", ev.Type)
		return nil
	}
	if a.Store == nil {
		return errors.New("orchestration trigger action: no store")
	}

	mode, err := a.Store.ProjectOrchestrationModeTx(ctx, tx, sub.ProjectID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if mode != model.OrchestrationModeReactive && mode != model.OrchestrationModeResident {
		return nil
	}

	// Loop guard: an orchestrator's own actions carry its run id in
	// caused_by_run_id and must not queue another pass. A child run's finish
	// carries the child's id, so it still does.
	if ev.CausedByRunID != "" {
		isOrch, err := a.Store.IsOrchestratorRunTx(ctx, tx, ev.CausedByRunID)
		if err != nil {
			return err
		}
		if isOrch {
			skip := true
			// A resident orchestrator's own finish/abandon is how its
			// session dies; let it through so the triggers fall back to a
			// reactive pass. A normal rotation already has its replacement
			// active, so the resident-active check below skips it.
			if ev.Type == events.TypeRunFinished || ev.Type == events.TypeRunAbandoned {
				resident, err := a.Store.IsResidentRunTx(ctx, tx, ev.CausedByRunID)
				if err != nil {
					return err
				}
				skip = !resident
			}
			if skip {
				slog.Info("orchestration: loop guard skipped event",
					"project_id", sub.ProjectID, "trigger", sub.Note, "event_seq", ev.Seq, "caused_by_run_id", ev.CausedByRunID)
				return nil
			}
		}
	}

	// Resident mode keeps its triggers as the fallback path: while the
	// resident run is alive it consumes events through its own wait cursor,
	// so triggers must not also queue a pending reactive agenda. Once it dies
	// no active resident run exists and triggers coalesce a fallback pass.
	if mode == model.OrchestrationModeResident {
		active, err := a.Store.HasActiveResidentOrchestratorTx(ctx, tx, sub.ProjectID)
		if err != nil {
			return err
		}
		if active {
			return nil
		}
	}

	switch sub.Note {
	case TriggerCapacityChanged:
		if !capacityGained(ev) {
			return nil
		}
		deferred, err := a.Store.OrchestrationPendingDeferredTx(ctx, tx, sub.ProjectID)
		if err != nil {
			return err
		}
		if !deferred {
			return nil
		}
	case TriggerOperatorMessage:
		ok, err := a.operatorMessageQualifies(ctx, tx, ev)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
	case TriggerTicketCreated:
		// The CEL where already checks status == triage; keep a Go check so
		// a misconfigured stored filter cannot queue a pass for another
		// status.
		var d events.TicketCreatedData
		if !decodeEventData(ev, &d) || d.Status != model.StatusTriage {
			return nil
		}
	case TriggerReviewVerdict:
		// The filter's MinTrust floor excludes foreign reviewers; keep a Go
		// check so an outdated stored subscription cannot wake a pass for a
		// public reviewer's review.
		if ev.TrustTier != model.TrustInternal && ev.TrustTier != model.TrustOperator {
			return nil
		}
	case TriggerCIChanged:
		// Only canonical actionable transitions wake a pass: into failing,
		// effects_failing or stuck, or into green from a non-green state.
		// Keep a Go check so an outdated stored filter cannot wake for
		// running/unknown transitions or a green->green echo.
		var d events.CIMainChangedData
		if !decodeEventData(ev, &d) || !ciTransitionActionable(d) {
			return nil
		}
	case TriggerReviewLabel:
		// Only the review-approved / changes-requested label additions are
		// near-merge signals; other ticket edits stay out of the agenda.
		var d events.TicketUpdatedData
		if !decodeEventData(ev, &d) ||
			(!slices.Contains(d.LabelsAdded, LabelReviewApproved) && !slices.Contains(d.LabelsAdded, LabelChangesRequested)) {
			return nil
		}
	}

	quiet, maxWindow := a.Quiet, a.MaxWindow
	if quiet <= 0 {
		quiet = CoalesceQuiet
	}
	if maxWindow <= 0 {
		maxWindow = CoalesceMaxWindow
	}
	if err := a.Store.AddOrchestrationEventTx(ctx, tx, sub.ProjectID, AgendaEntryFromEvent(ev), a.currentTime(), quiet, maxWindow); err != nil {
		return err
	}
	slog.Info("orchestration: trigger event queued",
		"project_id", sub.ProjectID, "trigger", sub.Note, "event_seq", ev.Seq, "event_type", ev.Type)
	return nil
}

func (a *TriggerAction) operatorMessageQualifies(ctx context.Context, tx pgx.Tx, ev events.Event) (bool, error) {
	var d events.MessagePostedData
	if !decodeEventData(ev, &d) {
		return false, nil
	}
	switch model.ChannelOwnerType(d.Owner) {
	case model.OwnerProject:
		return true, nil
	case model.OwnerTicket:
		ticketID := ev.TicketID
		if ticketID == "" {
			ticketID = d.OwnerID
		}
		if ticketID == "" {
			return false, nil
		}
		return a.Store.TicketNeedsOperatorReplyTx(ctx, tx, ticketID)
	default:
		return false, nil
	}
}

func ciTransitionActionable(d events.CIMainChangedData) bool {
	switch d.To {
	case "failing", "effects_failing", "stuck":
		return true
	case "green":
		return d.From != "green"
	}
	return false
}

func capacityGained(ev events.Event) bool {
	var d events.CapacityChangedData
	if !decodeEventData(ev, &d) {
		return false
	}
	prev := make(map[int]bool, len(d.Previous))
	for _, t := range d.Previous {
		prev[t] = true
	}
	for _, t := range d.TiersAvailable {
		if !prev[t] {
			return true
		}
	}
	return false
}

func decodeEventData(ev events.Event, out any) bool {
	var raw []byte
	switch d := ev.Data.(type) {
	case json.RawMessage:
		raw = d
	case []byte:
		raw = d
	default:
		if d == nil {
			return false
		}
		b, err := json.Marshal(d)
		if err != nil {
			return false
		}
		raw = b
	}
	if len(raw) == 0 {
		return false
	}
	return json.Unmarshal(raw, out) == nil
}

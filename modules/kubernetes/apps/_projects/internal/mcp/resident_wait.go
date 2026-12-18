package mcp

// Resident orchestrator wait (INFRA-37-H): a resident orchestrator run does
// not call finish_run at the end of a pass. Its wait_for_event call is
// handled here on the orchestration filter:
//   - if the run reached 12h or 20 wakes, finish it and queue a fresh
//     resident run with the events since its last wake as the agenda;
//   - if events are already waiting since the last wake, return the whole
//     agenda immediately (no parking);
//   - otherwise register one run wait on the orchestration filter and park.
//
// The matcher action in internal/orchestration batches every event since the
// run's resident_seq into one wake, so an event that arrives while the run
// works is not lost and never wakes it mid-pass.

import (
	"context"
	"errors"
	"strconv"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

func (s *Server) waitResident(ctx context.Context, c auth.Caller, run model.AgentRun, timeout time.Duration) (*sdkmcp.CallToolResult, any, error) {
	run, err := s.store.GetRun(ctx, run.ID)
	if err != nil {
		return errResult("run not found")
	}
	if !run.Status.IsActive() {
		return errResult("run already ended (" + string(run.Status) + ")")
	}
	if !run.Resident || run.AssumedRole != "orchestrator" {
		return errResult("wait_for_event: not a resident orchestrator run")
	}
	// A retried call must not leave a second open wait behind; cancel any
	// leftover resident orchestration wait before deciding what to return.
	open, err := s.store.ListSubscriptions(ctx, store.ListSubscriptionsFilter{
		RunID: run.ID, Status: subscriptions.StatusOpen, Limit: store.MaxSubscriptionLimit,
	})
	if err != nil {
		return errResult(err.Error())
	}
	for _, sub := range open {
		if sub.OwnerKind == subscriptions.OwnerRun && sub.RunID == run.ID && sub.Note == subscriptions.ResidentWaitNote {
			if err := s.store.CancelSubscription(ctx, sub.ID); err != nil && !errors.Is(err, store.ErrConflict) {
				return errResult(err.Error())
			}
		}
	}
	now := time.Now().UTC()
	filter := orchestration.OrchestrationFilter(run.ProjectSlug)
	entries, lastSeq, err := s.store.GatherResidentAgenda(ctx, run.ProjectID, filter, orchestration.OrchestrationWhere, run.ResidentSeq)
	if err != nil {
		return errResult(err.Error())
	}

	// Rotation: finish this run and queue its replacement with the events
	// since the last wake as the new run's agenda.
	if due, reason := orchestration.ResidentRotationReason(run, now); due {
		newRun, err := orchestration.RotateResidentNow(ctx, s.store, run, entries, lastSeq, reason, s.MaxDispatchesPerPass, s.MaxConflictFixesPerPass)
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
			return jsonResult(map[string]any{
				"rotated": true,
				"parked":  false,
				"next":    "The resident session has already rotated or ended; end your turn and do not call finish_run.",
			})
		}
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{
			"rotated":    true,
			"parked":     false,
			"new_run_id": newRun.ID,
			"agenda":     orchestration.RenderAgenda(entries),
			"next":       "The resident session rotated (a fresh resident run was queued). END YOUR TURN now and do not call finish_run.",
		})
	}

	if len(entries) > 0 {
		agendaText := orchestration.RenderAgenda(entries)
		if err := s.store.UpdateResidentWait(ctx, run.ID, lastSeq, 1, agendaText); err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{
			"matched":    true,
			"parked":     false,
			"agenda":     agendaText,
			"events":     entries,
			"wake_count": run.WakeCount + 1,
			"next":       "Handle this agenda first, then work the brief. When the pass is done, call wait_for_event again as in section 4.",
		})
	}

	// No events yet: park on the orchestration filter. A resident wait is
	// one-shot; the matcher fires it with the batched agenda wake.
	if n, err := s.store.CountOpenWaits(ctx, run.ID); err != nil {
		return errResult(err.Error())
	} else if n >= model.MaxOpenWaitsPerRun {
		return errResult("run already has open waits; cancel_wait one before waiting again")
	}
	if n, err := s.store.CountParkedRuns(ctx, run.ID); err != nil {
		return errResult(err.Error())
	} else if n >= model.MaxWarmParkedRuns {
		return errResult("warm parking is full: " + strconv.Itoa(n) + " runs are already parked; finish_run or retry after one wakes")
	}

	sub, err := s.store.CreateSubscription(ctx, store.CreateSubscriptionParams{
		ProjectID: run.ProjectID,
		OwnerKind: subscriptions.OwnerRun,
		RunID:     run.ID,
		Filter:    filter,
		WhereExpr: orchestration.OrchestrationWhere,
		AfterSeq:  lastSeq,
		CreatedBy: c.Principal.ID,
		ExpiresAt: now.Add(timeout),
		Note:      subscriptions.ResidentWaitNote,
	})
	if err != nil {
		return errResult(err.Error())
	}
	if err := s.store.UpdateResidentWait(ctx, run.ID, lastSeq, 0, ""); err != nil {
		_ = s.store.CancelSubscription(ctx, sub.ID)
		return errResult(err.Error())
	}
	return jsonResult(map[string]any{
		"matched":         false,
		"parked":          true,
		"subscription_id": sub.ID,
		"waiting_on":      subscriptions.ResidentWaitNote,
		"wait_until":      sub.ExpiresAt,
		"wake_count":      run.WakeCount,
		"next":            "Parked. END YOUR TURN now: do not call finish_run and do not answer with a message. Your run is waiting, frees its model lane, and you will be woken in this session with every event since your last wake as the agenda.",
	})
}

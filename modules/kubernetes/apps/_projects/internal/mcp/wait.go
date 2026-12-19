package mcp

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/scheduler"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

func (s *Server) registerWaitTools() {
	type waitArgs struct {
		Types    []string `json:"types,omitempty" jsonschema:"Event types to match: exact names or globs, e.g. github.check_suite.completed or github.pull_request.*"`
		Ticket   string   `json:"ticket,omitempty" jsonschema:"Optional ticket key filter (e.g. INFRA-53)"`
		Subject  string   `json:"subject,omitempty" jsonschema:"Optional exact event subject filter"`
		Source   string   `json:"source,omitempty" jsonschema:"Optional event source filter: projects | github | timer | discord"`
		MinTrust string   `json:"min_trust,omitempty" jsonschema:"Minimum event trust tier: operator | internal | foreign"`
		Where    string   `json:"where,omitempty" jsonschema:"Optional CEL expression over the event envelope, e.g. event.data.conclusion in ['success','failure']"`
		AfterSeq *int64   `json:"after_seq,omitempty" jsonschema:"Only match events with seq greater than this cursor (from list_events). Omitted: only events from now on. 0 searches the project log from the start"`
		Timeout  string   `json:"timeout,omitempty" jsonschema:"Required deadline as a Go duration or days, e.g. 30m, 2h, 24h, 7d. Default 2h; max 24h for workers/reviewers, 7d for the orchestrator"`
		Note     string   `json:"note,omitempty" jsonschema:"Short human/agent label for why you are waiting, shown as waiting_on"`
		After    string   `json:"after,omitempty" jsonschema:"Sleep: a duration such as 90s, 10m or 2h, with no event filter. Starts a one-shot timer and parks until its timer.fired event; capped like timeout"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name: "wait_for_event",
		Description: "Wait for an event without holding a model lane or being nudged. By default only events from now on match; with after_seq, an event matching the filter already past that cursor is returned immediately. " +
			"Otherwise registers a durable wait and returns parked: true; when it returns parked you MUST end your turn now (do not call finish_run, do not reply with a message) " +
			"and you will be woken in this session with the event, including a wait.timeout event at the deadline. Requires at least one of types, ticket, subject or source; " +
			"timeout defaults to 2h and is capped at 24h for workers/reviewers and 7d for the orchestrator; at most 3 open waits per run. " +
			"A long wait, or one above herdr's warm cap of parked processes, is cold-parked: the runner compacts the context with pi-vcc, exits pi and removes its terminal while keeping the worktree; the wake relaunches the same pi session, so still end your turn and wait for it. " +
			"To sleep instead, give only after (a duration such as 10m): you are woken by a timer.fired event then.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args waitArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		runID := model.RunIDFromSessionRef(c.SessionRef)
		if runID == "" {
			return errResult("wait_for_event is only for sessions dispatched as runs (session_ref run:<id>); this session is " + c.SessionRef)
		}
		run, err := s.store.GetRun(ctx, runID)
		if err != nil {
			return errResult("run not found")
		}
		if !run.Status.IsActive() {
			return errResult(fmt.Sprintf("run %s already ended (%s)", shortID(run.ID), run.Status))
		}
		if len(c.ProjectScope) > 0 && !containsStr(c.ProjectScope, run.ProjectSlug) {
			return errResult(fmt.Sprintf("run %s is outside this session's project scope", shortID(run.ID)))
		}
		filter := subscriptions.Filter{
			Types:    args.Types,
			Ticket:   args.Ticket,
			Subject:  args.Subject,
			Source:   args.Source,
			MinTrust: model.TrustTier(strings.TrimSpace(args.MinTrust)),
		}
		sleep, err := parseSleep(args.After, run.AssumedRole, filter, args.Where)
		if err != nil {
			return errResult(err.Error())
		}
		var timeout time.Duration
		if sleep > 0 {
			// The deadline is a backstop past the timer, so the timer's
			// event (not wait.timeout) is what normally wakes a sleep.
			timeout = sleep + sleepGrace
		} else {
			if timeout, err = parseWaitTimeout(args.Timeout, run.AssumedRole); err != nil {
				return errResult(err.Error())
			}
			if err := filter.Validate(); err != nil {
				// A project alone is not a valid prefilter: wait_for_event
				// needs at least one of types, ticket, subject or source
				// (or after, for a sleep).
				return errResult(err.Error() + " (or give only after, to sleep)")
			}
		}
		// No cursor means "from now on". Defaulting to 0 searched the log
		// from the start and returned the oldest match, an event long
		// handled, instead of waiting.
		var after int64
		if args.AfterSeq != nil {
			after = *args.AfterSeq
			if after < 0 {
				return errResult("after_seq must be >= 0")
			}
		} else if after, err = s.store.LatestEventSeq(ctx, run.ProjectID); err != nil {
			return errResult(err.Error())
		}
		if n, err := s.store.CountOpenWaits(ctx, run.ID); err != nil {
			return errResult(err.Error())
		} else if n >= model.MaxOpenWaitsPerRun {
			return errResult(fmt.Sprintf("run already has %d open waits (limit %d); cancel_wait one before adding another", n, model.MaxOpenWaitsPerRun))
		}

		// A sleep is a one-shot timer owned by this run plus a wait on its
		// timer.fired event (INFRA-37-F).
		var timer model.Timer
		if sleep > 0 {
			planned, err := scheduler.PlanTimer(scheduler.TimerSpec{After: sleep}, time.Now())
			if err != nil {
				return errResult(err.Error())
			}
			planned.ProjectID = run.ProjectID
			planned.RunID = run.ID
			if run.TicketID != nil {
				planned.TicketID = *run.TicketID
			}
			planned.CreatedBy = c.Principal.ID
			planned.Note = strings.TrimSpace(args.Note)
			if timer, err = s.store.CreateTimer(ctx, planned); err != nil {
				return errResult(err.Error())
			}
			filter = subscriptions.Filter{
				Types:   []string{events.TypeTimerFired},
				Source:  events.SourceTimer,
				Subject: events.TimerSubject(timer.ID),
			}
			if strings.TrimSpace(args.Note) == "" {
				args.Note = "sleep until " + timer.NextFireAt.UTC().Format(time.RFC3339)
			}
		}
		// cancelSleep stops the sleep's timer when the wait does not go ahead.
		cancelSleep := func() {
			if timer.ID != "" {
				_ = s.store.CancelTimer(ctx, timer.ID)
			}
		}
		if filter.Project == "" {
			filter.Project = run.ProjectSlug
		}
		now := time.Now().UTC()
		sub, err := s.store.CreateSubscription(ctx, store.CreateSubscriptionParams{
			ProjectID: run.ProjectID,
			OwnerKind: subscriptions.OwnerRun,
			RunID:     run.ID,
			Filter:    filter,
			WhereExpr: args.Where,
			AfterSeq:  after,
			CreatedBy: c.Principal.ID,
			ExpiresAt: now.Add(timeout),
			Note:      strings.TrimSpace(args.Note),
		})
		if err != nil {
			cancelSleep()
			return errResult(err.Error())
		}

		// Catch an event that committed between CreateSubscription and now
		// (or that was already there): return it immediately instead of
		// parking, and close the subscription so the matcher does not wake
		// us for it later.
		if ev, found, err := s.store.FindMatchingEvent(ctx, sub, after); err != nil {
			_ = s.store.CancelSubscription(ctx, sub.ID)
			cancelSleep()
			return errResult(err.Error())
		} else if found {
			claimed, err := s.store.MarkSubscriptionMatched(ctx, sub.ID, ev)
			if err != nil {
				return errResult(err.Error())
			}
			if !claimed {
				// The matcher fired this wait first, so a wake is already on
				// its way with that event: park and take it, rather than
				// handle this one now and be woken again for the same thing.
				return jsonResult(map[string]any{
					"matched":         false,
					"parked":          true,
					"subscription_id": sub.ID,
					"waiting_on":      sub.Note,
					"wait_until":      sub.ExpiresAt,
					"next":            "Parked. END YOUR TURN now: do not call finish_run and do not answer with a message. A matching event already arrived and you will be woken with it in this session.",
				})
			}
			return jsonResult(map[string]any{
				"matched":         true,
				"parked":          false,
				"event":           ev,
				"subscription_id": sub.ID,
				"next":            "An event already matched: handle it and continue your task. You were not parked.",
			})
		}

		waitingOn := sub.Note
		if waitingOn == "" {
			waitingOn = args.Ticket
			if waitingOn == "" {
				waitingOn = strings.Join(sub.Filter.Types, ", ")
			}
			if waitingOn == "" {
				waitingOn = args.Subject
			}
			if waitingOn == "" {
				waitingOn = args.Source
			}
			if waitingOn == "" {
				waitingOn = "event"
			}
		}
		out := map[string]any{
			"matched":         false,
			"parked":          true,
			"subscription_id": sub.ID,
			"waiting_on":      waitingOn,
			"wait_until":      sub.ExpiresAt,
			"next":            "Parked. END YOUR TURN now: do not call finish_run and do not answer with a message. Your run is waiting, frees its model lane, and you will be woken in this session with the event.",
		}
		if timer.ID != "" {
			out["timer_id"] = timer.ID
			out["sleep_until"] = timer.NextFireAt
		}
		return jsonResult(out)
	})

	type cancelWaitArgs struct {
		ID             string `json:"id,omitempty" jsonschema:"Subscription id returned by wait_for_event"`
		SubscriptionID string `json:"subscription_id,omitempty" jsonschema:"Alias for id"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "cancel_wait",
		Description: "Cancel one of this run's open event waits (by subscription id), or all of them when no id is given. The run will not be woken by a cancelled wait.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args cancelWaitArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		runID := model.RunIDFromSessionRef(c.SessionRef)
		if runID == "" {
			return errResult("cancel_wait is only for sessions dispatched as runs (session_ref run:<id>); this session is " + c.SessionRef)
		}
		id := strings.TrimSpace(args.ID)
		if id == "" {
			id = strings.TrimSpace(args.SubscriptionID)
		}
		if id != "" {
			sub, err := s.store.GetSubscription(ctx, id)
			if errors.Is(err, store.ErrNotFound) {
				return errResult("subscription not found: " + id)
			}
			if err != nil {
				return errResult(err.Error())
			}
			if sub.OwnerKind != subscriptions.OwnerRun || sub.RunID != runID {
				return errResult("subscription " + id + " does not belong to this run")
			}
			if err := s.store.CancelSubscription(ctx, sub.ID); err != nil && !errors.Is(err, store.ErrConflict) {
				return errResult(err.Error())
			}
			s.cancelSleepTimer(ctx, sub, runID)
			return jsonResult(map[string]any{"cancelled": []string{sub.ID}, "count": 1})
		}
		subs, err := s.store.ListSubscriptions(ctx, store.ListSubscriptionsFilter{RunID: runID, Status: subscriptions.StatusOpen, Limit: store.MaxSubscriptionLimit})
		if err != nil {
			return errResult(err.Error())
		}
		var cancelled []string
		for _, sub := range subs {
			if sub.OwnerKind != subscriptions.OwnerRun || sub.RunID != runID {
				continue
			}
			if err := s.store.CancelSubscription(ctx, sub.ID); err != nil && !errors.Is(err, store.ErrConflict) {
				return errResult(err.Error())
			}
			s.cancelSleepTimer(ctx, sub, runID)
			cancelled = append(cancelled, sub.ID)
		}
		if cancelled == nil {
			cancelled = []string{}
		}
		return jsonResult(map[string]any{"cancelled": cancelled, "count": len(cancelled)})
	})
}

// sleepGrace is how long past a sleep's timer its subscription stays open:
// the timer fires within a scheduler timer tick and the matcher delivers
// within its poll, so the grace is only a backstop (the wait then ends with
// wait.timeout instead).
const sleepGrace = time.Minute

// parseSleep parses wait_for_event's after (a sleep). It returns 0 when
// after is empty. A sleep takes no event filter or where expression: those
// wait for an event, with timeout as their deadline.
func parseSleep(raw, role string, filter subscriptions.Filter, where string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	f := filter.Normalize()
	if len(f.Types) > 0 || f.Ticket != "" || f.Subject != "" || f.Source != "" || f.MinTrust != "" || strings.TrimSpace(where) != "" {
		return 0, errors.New("after is a sleep and takes no event filter; to wait for an event with a deadline, use timeout instead of after")
	}
	d, err := parseDurationDays(raw)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid after %q: give a positive duration such as 90s, 10m or 2h", raw)
	}
	if d < scheduler.MinTimerAfter {
		return 0, fmt.Errorf("after %s is shorter than %s", d, scheduler.MinTimerAfter)
	}
	if limit := model.WaitTimeoutLimit(role); d > limit {
		return 0, fmt.Errorf("after %s exceeds the %s limit for role %s", d, limit, role)
	}
	return d, nil
}

// cancelSleepTimer stops the one-shot timer behind a cancelled sleep, if
// sub is one of this run's sleeps. A timer that already fired is left alone.
func (s *Server) cancelSleepTimer(ctx context.Context, sub subscriptions.Subscription, runID string) {
	id, ok := strings.CutPrefix(sub.Filter.Subject, "timer:")
	if !ok || sub.Filter.Source != events.SourceTimer {
		return
	}
	t, err := s.store.GetTimer(ctx, id)
	if err != nil || t.RunID != runID {
		return
	}
	_ = s.store.CancelTimer(ctx, id)
}

// parseWaitTimeout parses wait_for_event's timeout: empty defaults to 2h,
// Go durations and a "d" (days) suffix are accepted, and the role's cap is
// enforced (24h for workers/reviewers, 7d for the orchestrator).
func parseWaitTimeout(raw, role string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	d := model.DefaultWaitTimeout
	if raw != "" {
		parsed, err := parseDurationDays(raw)
		if err != nil || parsed <= 0 {
			return 0, fmt.Errorf("invalid timeout %q: give a positive duration such as 30m, 2h, 24h or 7d", raw)
		}
		d = parsed
	}
	limit := model.WaitTimeoutLimit(role)
	if d > limit {
		return 0, fmt.Errorf("timeout %s exceeds the %s limit for role %s", d, limit, role)
	}
	return d, nil
}

func parseDurationDays(s string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseFloat(days, 64)
		if err != nil {
			return 0, err
		}
		return time.Duration(n * float64(24*time.Hour)), nil
	}
	return time.ParseDuration(s)
}

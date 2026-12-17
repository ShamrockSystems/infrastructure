package mcp

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"shamrock.systems/projects/internal/model"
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
		AfterSeq int64    `json:"after_seq,omitempty" jsonschema:"Only match events with seq greater than this cursor (from list_events); 0 searches the project log from the start"`
		Timeout  string   `json:"timeout,omitempty" jsonschema:"Required deadline as a Go duration or days, e.g. 30m, 2h, 24h, 7d. Default 2h; max 24h for workers/reviewers, 7d for the orchestrator"`
		Note     string   `json:"note,omitempty" jsonschema:"Short human/agent label for why you are waiting, shown as waiting_on"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name: "wait_for_event",
		Description: "Wait for an event without holding a model lane or being nudged. If an event matching the filter already exists after after_seq, returns it immediately. " +
			"Otherwise registers a durable wait and returns parked: true; when it returns parked you MUST end your turn now (do not call finish_run, do not reply with a message) " +
			"and you will be woken in this session with the event, including a wait.timeout event at the deadline. Requires at least one of types, ticket, subject or source; " +
			"timeout defaults to 2h and is capped at 24h for workers/reviewers and 7d for the orchestrator; at most 3 open waits per run.",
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
		timeout, err := parseWaitTimeout(args.Timeout, run.AssumedRole)
		if err != nil {
			return errResult(err.Error())
		}
		filter := subscriptions.Filter{
			Types:    args.Types,
			Ticket:   args.Ticket,
			Subject:  args.Subject,
			Source:   args.Source,
			MinTrust: model.TrustTier(strings.TrimSpace(args.MinTrust)),
		}
		if err := filter.Validate(); err != nil {
			// A project alone is not a valid prefilter: wait_for_event needs
			// at least one of types, ticket, subject or source.
			return errResult(err.Error())
		}
		if filter.Project == "" {
			filter.Project = run.ProjectSlug
		}
		if n, err := s.store.CountOpenWaits(ctx, run.ID); err != nil {
			return errResult(err.Error())
		} else if n >= model.MaxOpenWaitsPerRun {
			return errResult(fmt.Sprintf("run already has %d open waits (limit %d); cancel_wait one before adding another", n, model.MaxOpenWaitsPerRun))
		}
		after := args.AfterSeq
		if after < 0 {
			return errResult("after_seq must be >= 0")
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
			return errResult(err.Error())
		}

		// Catch an event that committed between CreateSubscription and now
		// (or that was already there): return it immediately instead of
		// parking, and close the subscription so the matcher does not wake
		// us for it later.
		if ev, found, err := s.store.FindMatchingEvent(ctx, sub, after); err != nil {
			_ = s.store.CancelSubscription(ctx, sub.ID)
			return errResult(err.Error())
		} else if found {
			claimed, err := s.store.MarkSubscriptionMatched(ctx, sub.ID, ev)
			if err != nil {
				return errResult(err.Error())
			}
			// If the matcher already fired it for another event, report the
			// event we found anyway; the run is not parked.
			_ = claimed
			return jsonResult(map[string]any{
				"matched":         true,
				"parked":          false,
				"event":           ev,
				"subscription_id": sub.ID,
				"next":            "An event already matched: handle it and continue your task. You were not parked.",
			})
		}

		if n, err := s.store.CountParkedRuns(ctx, run.ID); err != nil {
			_ = s.store.CancelSubscription(ctx, sub.ID)
			return errResult(err.Error())
		} else if n >= model.MaxWarmParkedRuns {
			_ = s.store.CancelSubscription(ctx, sub.ID)
			return errResult(fmt.Sprintf("warm parking is full: %d runs are already parked (limit %d); finish_run or retry after one wakes", n, model.MaxWarmParkedRuns))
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
		return jsonResult(map[string]any{
			"matched":         false,
			"parked":          true,
			"subscription_id": sub.ID,
			"waiting_on":      waitingOn,
			"wait_until":      sub.ExpiresAt,
			"next":            "Parked. END YOUR TURN now: do not call finish_run and do not answer with a message. Your run is waiting, frees its model lane, and you will be woken in this session with the event.",
		})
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
			cancelled = append(cancelled, sub.ID)
		}
		if cancelled == nil {
			cancelled = []string{}
		}
		return jsonResult(map[string]any{"cancelled": cancelled, "count": len(cancelled)})
	})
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

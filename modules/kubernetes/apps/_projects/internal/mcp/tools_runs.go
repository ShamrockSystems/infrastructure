package mcp

// MCP tools that dispatch, inspect and finish runs.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
)

// registerRunTools registers dispatch_run, get_capacity, get_run and
// finish_run.
func (s *Server) registerRunTools() {
	type dispatchArgs struct {
		Project     string `json:"project" jsonschema:"Project slug"`
		TicketKey   string `json:"ticket_key,omitempty" jsonschema:"Optional ticket key"`
		AssumedRole string `json:"assumed_role,omitempty" jsonschema:"Virtual role for the spawned session (default worker)"`
		TierMin     int    `json:"tier_min,omitempty" jsonschema:"Least model strength the task needs: 4 strong, 3 high-mid, 2 mid, 1 low-mid (see get_capacity). Default 1."`
		TierPref    int    `json:"tier_pref,omitempty" jsonschema:"Tier to try first (then stronger, then weaker down to tier_min). Default: tier_min, so a worker gets the cheapest model strong enough; omitting tier_min too picks the strongest."`
		Trivial     bool   `json:"trivial,omitempty" jsonschema:"Mechanical, low-risk work: keep it on the cheap, plentiful tiers"`
		Backend     string `json:"backend,omitempty" jsonschema:"Leave empty to choose by tier. Otherwise a model id from get_capacity, or a raw backend spec (operator overrides)."`
		Prompt      string `json:"prompt" jsonschema:"Self-contained task brief: goal, acceptance criteria, relevant files, constraints. The agent sees nothing else but the ticket."`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name: "dispatch_run",
		Description: "Queue a herdr agent session. Choose its model by tier (tier_min, tier_pref, trivial), not by name: the server picks a model " +
			"from tier_pref (default tier_min) upward whose subscription has budget (get_capacity shows them). Fails with 'no model at the requested tier has budget' when nothing fits: " +
			"defer the ticket then, don't lower tier_min. Refuses a ticket that already has an active run or is blocked by unfinished dependencies, listing the blockers.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args dispatchArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		if err := c.RequireCap(model.CapRunDispatch, args.Project); err != nil {
			return errResult(err.Error())
		}
		proj, err := s.store.GetProjectBySlug(ctx, args.Project)
		if err != nil {
			return errResult("project not found")
		}
		role := args.AssumedRole
		if role == "" {
			role = "worker"
		}
		var ticketID *string
		if args.TicketKey != "" {
			t, err := s.store.GetTicketByKey(ctx, args.TicketKey)
			if err != nil {
				return errResult("ticket not found")
			}
			if t.ActiveRunCount > 0 {
				return errResult(fmt.Sprintf("%s already has %d active run(s); wait for it to finish", t.Key, t.ActiveRunCount))
			}
			if msg := dependencyBlockedMessage(t); msg != "" {
				return errResult(msg)
			}
			ticketID = &t.ID
		}
		parent, err := s.checkPassBudget(ctx, c)
		if err != nil {
			return errResult(err.Error())
		}
		choice, err := s.dispatch.Resolve(ctx, catalog.Request{
			Backend: strings.TrimSpace(args.Backend), Role: role,
			TierMin: args.TierMin, TierPref: args.TierPref, Trivial: args.Trivial,
		})
		if err != nil {
			return errResult(err.Error())
		}
		pid := c.Principal.ID
		run, err := s.store.CreateRun(ctx, model.AgentRun{
			ProjectID:              proj.ID,
			TicketID:               ticketID,
			RequestedByPrincipalID: &pid,
			AssumedRole:            role,
			Backend:                choice.Backend,
			Prompt:                 args.Prompt,
			Status:                 model.RunQueued,
			ModelNote:              choice.Note,
			ParentRunID:            parent,
		})
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{
			"run_id":  run.ID,
			"status":  run.Status,
			"backend": choice.Backend,
			"model":   choice.ModelID,
			"tier":    choice.Tier,
			"why":     choice.Note,
		})
	})

	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name: "get_capacity",
		Description: "What agents can run now: each model's strength tier, whether it is available and why not, the subscriptions' 5-hour, " +
			"weekly and monthly usage against their reset times, active runs per lane and the queue. Read it before dispatching.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, _ emptyArgs) (*sdkmcp.CallToolResult, any, error) {
		if _, err := requireCaller(ctx); err != nil {
			return errResult(err.Error())
		}
		rep, err := s.dispatch.Capacity(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(rep)
	})

	type runIDArgs struct {
		RunID string `json:"run_id" jsonschema:"Run ID"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "get_run",
		Description: "Get current status of a dispatched herdr run.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args runIDArgs) (*sdkmcp.CallToolResult, any, error) {
		if _, err := requireCaller(ctx); err != nil {
			return errResult(err.Error())
		}
		r, err := s.store.GetRun(ctx, args.RunID)
		if err != nil {
			return errResult("run not found")
		}
		return jsonResult(r)
	})

	type finishArgs struct {
		Outcome string `json:"outcome" jsonschema:"pr_opened | done | no_change | needs_info | blocked | failed"`
		Summary string `json:"summary" jsonschema:"What you did, what is left, and anything the operator must decide. Markdown; for needs_info, your numbered questions."`
		PRURL   string `json:"pr_url,omitempty" jsonschema:"The pull request you opened (required for pr_opened)"`
		Verdict string `json:"verdict,omitempty" jsonschema:"Review runs only: approve | changes_requested | comment"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name: "finish_run",
		Description: "End your dispatched run and report its outcome. Call it exactly once, as your LAST action, whatever happened; " +
			"a run that stops without it is nudged and then closed as unreported. It posts your summary to the ticket thread " +
			"(to the project channel for a run without a ticket, such as an orchestration pass), " +
			"moves your ticket (pr_opened, or done/no_change with a PR -> in_review; done/no_change without a PR -> triage, labelled agent-done; needs_info/blocked/failed -> blocked, labelled), " +
			"releases your lease, and ends your session. Outcomes: pr_opened (you opened a PR: give pr_url); " +
			"done (deliverable posted without a PR, e.g. a proposal or an orchestration pass); no_change (nothing needed doing: say why); " +
			"needs_info (requirements unclear: put numbered questions in summary; the operator is paged); " +
			"blocked (an external blocker such as a grant or another ticket); failed (you could not complete it: say what you tried).",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args finishArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		runID := model.RunIDFromSessionRef(c.SessionRef)
		if runID == "" {
			return errResult("finish_run is only for sessions dispatched as runs (session_ref run:<id>); this session is " + c.SessionRef)
		}
		run, err := s.store.GetRun(ctx, runID)
		if err != nil {
			return errResult("run not found")
		}
		pid := c.Principal.ID
		actor := lifecycle.Actor{
			PrincipalID: &pid,
			Role:        c.Role.Name,
			Display:     fmt.Sprintf("%s [%s · run %s]", c.Principal.DisplayName, c.Role.Name, shortID(run.ID)),
			Trust:       c.Principal.TrustTier,
		}
		closed, note, err := s.lifecycle.Finish(ctx, run, actor, model.RunOutcome(args.Outcome), args.Summary, args.PRURL, model.ReviewVerdict(args.Verdict))
		if errors.Is(err, lifecycle.ErrAlreadyClosed) {
			final, getErr := s.store.GetRun(ctx, runID)
			if getErr != nil {
				return errResult(fmt.Sprintf("run %s already ended, and its final state could not be read: %v; stop here", shortID(run.ID), getErr))
			}
			// A retried finish_run with the same report (the first call
			// committed but its response was lost) is idempotent: the ticket
			// and lease effects committed with the close, so this only
			// acknowledges it without re-posting (a completion message lost
			// after commit is accepted, and a posted one must not duplicate).
			// Anything else reports what actually ended the run (a second
			// different report, or the watchdog).
			if final.Status == model.RunFinished && final.Outcome == model.RunOutcome(args.Outcome) && final.OutcomeSummary == strings.TrimSpace(args.Summary) {
				return jsonResult(map[string]any{
					"run_id":     final.ID,
					"status":     final.Status,
					"outcome":    final.Outcome,
					"ticket":     "",
					"idempotent": true,
					"next":       "Your run is closed and your session will be ended. Do not call any more tools.",
				})
			}
			outcome := string(final.Outcome)
			if outcome == "" {
				outcome = "none"
			}
			return errResult(fmt.Sprintf("run %s already ended (status %s, outcome %s); this report was not applied, stop here", shortID(final.ID), final.Status, outcome))
		}
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{
			"run_id":  closed.ID,
			"status":  closed.Status,
			"outcome": closed.Outcome,
			"ticket":  note,
			"next":    "Your run is closed and your session will be ended. Do not call any more tools.",
		})
	})
}

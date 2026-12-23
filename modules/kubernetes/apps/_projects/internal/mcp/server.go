package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/discord"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
	"shamrock.systems/projects/internal/workspace"
)

type Server struct {
	store     *store.Store
	discord   discord.ChannelManager
	lifecycle *lifecycle.Service
	dispatch  *dispatch.Dispatcher
	publicURL string
	sdk       *sdkmcp.Server

	// ReviewStaleAfter: a PR in review this long without a review run is
	// listed for one in the orchestration brief.
	ReviewStaleAfter time.Duration
	// ConflictSettleAfter: a detected conflict younger than this is left
	// out of the brief's conflicted list so a merge wave can settle
	// (default 30 minutes).
	ConflictSettleAfter time.Duration
	// MaxDispatchesPerPass caps the runs one orchestrator pass may queue.
	MaxDispatchesPerPass int
	// CIEventStaleAfter overrides the brief.ci stale threshold (INFRA-137);
	// 0 uses orchestration.DefaultCIEventStaleAfter.
	CIEventStaleAfter time.Duration
}

func NewServer(st *store.Store, dc discord.ChannelManager, lc *lifecycle.Service, dp *dispatch.Dispatcher, publicURL string) *Server {
	s := &Server{
		store:     st,
		discord:   dc,
		lifecycle: lc,
		dispatch:  dp,
		publicURL: strings.TrimRight(publicURL, "/"),
		sdk: sdkmcp.NewServer(&sdkmcp.Implementation{
			Name:    "shamrock-projects",
			Version: "0.1.0",
		}, nil),
	}
	// Tool groups, one file each (tools_*.go); the order is the order
	// tools/list returns.
	s.registerBoardTools()
	s.registerTicketTools()
	s.registerMessageTools()
	s.registerRunTools()
	s.registerOrchestrationTools()
	s.registerSubscriptionTools()
	s.registerWaitTools()
	return s
}

func (s *Server) HTTPHandler() http.Handler {
	return sdkmcp.NewStreamableHTTPHandler(func(_ *http.Request) *sdkmcp.Server {
		return s.sdk
	}, &sdkmcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
	})
}

func jsonResult(v any) (*sdkmcp.CallToolResult, any, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{
			&sdkmcp.TextContent{Text: string(b)},
		},
	}, nil, nil
}

func errResult(msg string) (*sdkmcp.CallToolResult, any, error) {
	return &sdkmcp.CallToolResult{
		IsError: true,
		Content: []sdkmcp.Content{
			&sdkmcp.TextContent{Text: msg},
		},
	}, nil, nil
}

// ensureTicketThread lazily creates a ticket's Discord thread when Discord
// is connected, updating the ticket's thread id and link. Done and wontfix
// tickets get none (the bot's sync creates one if the ticket reopens).
func (s *Server) ensureTicketThread(ctx context.Context, t *model.Ticket) {
	if s.discord == nil || !s.discord.Enabled() || t.DiscordThreadID != "" {
		return
	}
	if t.Status == model.StatusDone || t.Status == model.StatusWontFix {
		return
	}
	b, err := s.discord.EnsureTicketThread(ctx, *t)
	if err != nil {
		slog.Warn("discord: failed to ensure ticket thread", "ticket", t.Key, "err", err)
		return
	}
	t.DiscordThreadID = b.DiscordChannelID
	t.DiscordURL = model.DiscordChannelURL(b.DiscordGuildID, b.DiscordChannelID)
}

// ticketRunsLister is the slice of the store get_ticket reads for the
// ticket's active runs; an interface so the projection is tested without a
// database.
type ticketRunsLister interface {
	ListRunsFiltered(ctx context.Context, f store.RunFilter) ([]model.AgentRun, error)
}

// ticketActiveRuns lists the ticket's active runs in the same RunItem shape
// as get_orchestration_brief's in_flight entries (INFRA-30), including the
// INFRA-23 activity projection. A ticket with no active run gets an empty
// list; a run that never posted activity has an empty line.
func ticketActiveRuns(ctx context.Context, st ticketRunsLister, t model.Ticket, now time.Time) ([]orchestration.RunItem, error) {
	runs, err := st.ListRunsFiltered(ctx, store.RunFilter{
		Project: t.ProjectSlug, TicketKey: t.Key, ActiveOnly: true, Limit: 50,
	})
	if err != nil {
		return nil, err
	}
	return orchestration.RunItemsFromRuns(runs, now), nil
}

func requireCaller(ctx context.Context) (auth.Caller, error) {
	c, ok := auth.CallerFromContext(ctx)
	if !ok {
		return auth.Caller{}, errors.New("unauthenticated")
	}
	return c, nil
}

// emptyArgs is the input of a tool that takes no arguments.
type emptyArgs struct{}

// checkPassBudget returns the calling run (when the caller is a run) and
// refuses a dispatch past an orchestrator pass's cap.
func (s *Server) checkPassBudget(ctx context.Context, c auth.Caller) (*string, error) {
	parentID := model.RunIDFromSessionRef(c.SessionRef)
	if parentID == "" {
		return nil, nil
	}
	if c.Role.Name == "orchestrator" && s.MaxDispatchesPerPass > 0 {
		n, err := s.store.CountChildRuns(ctx, parentID)
		if err != nil {
			return nil, err
		}
		if n >= s.MaxDispatchesPerPass {
			return nil, fmt.Errorf("this pass has already queued %d runs, its limit: leave the rest for the next pass and finish", n)
		}
	}
	return &parentID, nil
}

func (s *Server) registerOrchestrationTools() {
	type projectArgs struct {
		Project string `json:"project" jsonschema:"Project slug"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name: "get_orchestration_brief",
		Description: "The board sorted for an orchestrator pass: answered (the operator replied to questions), awaiting_operator (leave these), " +
			"triage, dependency_blocked (open tickets with unfinished dependencies: each item carries blocked_by entries with key, title, status and " +
			"in_flight; done/wontfix blockers are resolved and an in-flight blocker still blocks — leave these tickets alone, do not dispatch or move " +
			"them forward until blockers reach done/wontfix), conflicted (in-review PRs ready for an automatic conflict fix, each with a conflict block: number, head/base SHA, files, " +
			"hours conflicted, attempts, why), conflicts_manual (conflicting PRs that need a human, with the reason), queue_failed (in-review PRs " +
			"removed from the merge queue), stale_reviews (PRs waiting " +
			"too long for a review, plus in-review PRs changed since their last review for a delta re-review; conflicted tickets are left out), changes_requested (a review asked for changes; conflict:true when its PR " +
			"conflicts), ready (free to dispatch), unreported (runs that ended without reporting or failed), in_flight (active runs, each with activity_line " +
			"and activity_at from the run's latest activity snapshot). " +
			"Items carry parent_key and subtask_total/subtask_done when the ticket is a subtask or parent. Leased tickets and tickets with active " +
			"runs are left out. Also includes ci: main-branch CI state (branch, head_sha, head_age_min, state, why, red_since, last_green_sha, " +
			"last_finished_sha, stuck_since, updated_at, unknown_reason, last_event_at, last_event_age_min, stale, stale_warning) and items: only confirmed actionable failures (fingerprint, kind, name, " +
			"conclusion, details_url, head_sha, first_bad_sha, first_seen_at, confirmed, culprit_pr, culprit_ticket) with covered_by from the open " +
			"ci-main ticket covering each fingerprint; running/provisional failures show only as why. Omitted when the project has no CI source; " +
			"state unknown with unknown_reason means no main push has been seen since deploy (no backfill); stale warns that no CI webhook event (push/check_run/check_suite) has been seen recently, and unknown_reason also flags a repository webhook missing those events.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args projectArgs) (*sdkmcp.CallToolResult, any, error) {
		if _, err := requireCaller(ctx); err != nil {
			return errResult(err.Error())
		}
		stale := s.ReviewStaleAfter
		if stale <= 0 {
			stale = 24 * time.Hour
		}
		settle := s.ConflictSettleAfter
		if settle <= 0 {
			settle = orchestration.DefaultConflictSettleAfter
		}
		b, err := orchestration.BuildBriefWithCIStaleAfter(ctx, s.store, args.Project, stale, settle, time.Now(), s.CIEventStaleAfter)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(b)
	})

	type clarifyArgs struct {
		Key       string `json:"key" jsonschema:"Ticket key"`
		Questions []any  `json:"questions" jsonschema:"1 to 5 specific questions, each answerable in a line or two and saying why it matters; each is a string or an object {question, options} where options are choices the operator can pick"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name: "request_clarification",
		Description: "Ask the operator about a ticket whose requirements are unclear: posts numbered questions (each optionally with options to choose from) to its thread, pings the operator, and labels it needs-info. " +
			"When called by a run it parks the run on a wait for the operator's interactive answer (web UI or Discord answer button); if the result says parked: true, END YOUR TURN now (do not call finish_run) — " +
			"you will be woken in this session with the operator's answer (or wait.timeout). The brief lists the ticket under answered once they reply.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args clarifyArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.Key)
		if err != nil {
			return errResult("ticket not found")
		}
		if err := c.RequireCap(model.CapDiscordPing, t.ProjectSlug); err != nil {
			return errResult(err.Error())
		}
		qs, err := parseClarificationQuestions(args.Questions)
		if err != nil {
			return errResult(err.Error())
		}

		runID := model.RunIDFromSessionRef(c.SessionRef)
		var run *model.AgentRun
		var timeout time.Duration
		if runID != "" {
			r, err := s.store.GetRun(ctx, runID)
			if err != nil {
				return errResult("run not found")
			}
			if !r.Status.IsActive() {
				return errResult(fmt.Sprintf("run %s already ended (%s)", shortID(r.ID), r.Status))
			}
			if len(c.ProjectScope) > 0 && !containsStr(c.ProjectScope, r.ProjectSlug) {
				return errResult(fmt.Sprintf("run %s is outside this session's project scope", shortID(r.ID)))
			}
			if r.ProjectID != t.ProjectID {
				return errResult(fmt.Sprintf("%s is not in run %s's project", t.Key, shortID(r.ID)))
			}
			if n, err := s.store.CountOpenWaits(ctx, r.ID); err != nil {
				return errResult(err.Error())
			} else if n >= model.MaxOpenWaitsPerRun {
				return errResult(fmt.Sprintf("run already has %d open waits (limit %d); cancel_wait one before asking the operator", n, model.MaxOpenWaitsPerRun))
			}
			if n, err := s.store.CountParkedRuns(ctx, r.ID); err != nil {
				return errResult(err.Error())
			} else if n >= model.MaxWarmParkedRuns {
				return errResult(fmt.Sprintf("warm parking is full: %d runs are already parked (limit %d); finish_run or retry after one wakes", n, model.MaxWarmParkedRuns))
			}
			timeout = model.WaitTimeoutLimit(r.AssumedRole)
			run = &r
		}

		pid := c.Principal.ID
		cl, err := s.store.CreateClarification(ctx, model.Clarification{
			ProjectID: t.ProjectID, TicketID: t.ID, RunID: runID, Questions: qs, CreatedBy: pid,
		})
		if err != nil {
			return errResult(err.Error())
		}
		cleanup := func() { _ = s.store.CancelClarification(ctx, cl.ID) }
		body := model.RenderClarificationMessage(t.Key, cl.Questions, run != nil)

		labels := append([]string{}, t.Labels...)
		if !containsStr(labels, orchestration.LabelNeedsInfo) {
			labels = append(labels, orchestration.LabelNeedsInfo)
		}
		if _, err := s.store.UpdateTicket(ctx, t.ID, store.UpdateTicketParams{Labels: labels, HasLabels: true}, &pid, c.Role.Name); err != nil {
			cleanup()
			return errResult(err.Error())
		}
		ping, _ := s.store.CheckAndTouchPingCooldown(ctx, t.ID, c.Role.Name, time.Duration(c.Role.PingCooldownSeconds)*time.Second)
		display := fmt.Sprintf("%s [%s]", c.Principal.DisplayName, c.Role.Name)
		var posted model.ChannelMessage
		if s.discord != nil {
			target := discord.PostTarget{OwnerType: model.OwnerTicket, OwnerID: t.ID}
			if cp, ok := s.discord.(discord.ClarificationPoster); ok {
				posted, err = cp.PostClarification(ctx, target, &pid, c.Role.Name, runID, display, c.Principal.TrustTier, body, ping, cl.ID)
			} else {
				posted, err = s.discord.Post(ctx, target, &pid, c.Role.Name, runID, display, c.Principal.TrustTier, body, ping, nil)
			}
		} else {
			posted, err = s.store.AppendMessage(ctx, model.ChannelMessage{
				OwnerType: model.OwnerTicket, OwnerID: t.ID, Source: "mcp", ActorPrincipalID: &pid,
				AssumedRole: c.Role.Name, AuthorDisplay: display, TrustTier: c.Principal.TrustTier, Content: body,
			})
		}
		if err != nil {
			cleanup()
			return errResult(err.Error())
		}
		if err := s.store.AttachClarificationMessage(ctx, cl.ID, posted.ID); err != nil {
			cleanup()
			return errResult(err.Error())
		}

		var sub subscriptions.Subscription
		if run != nil {
			latest, err := s.store.LatestEventSeq(ctx, run.ProjectID)
			if err != nil {
				cleanup()
				return errResult(err.Error())
			}
			sub, err = s.store.CreateSubscription(ctx, store.CreateSubscriptionParams{
				ProjectID: run.ProjectID,
				OwnerKind: subscriptions.OwnerRun,
				RunID:     run.ID,
				TicketID:  t.ID,
				Filter: subscriptions.Filter{
					Types:    []string{events.TypeClarificationAnswered},
					Project:  t.ProjectSlug,
					Ticket:   t.Key,
					Source:   events.SourceProjects,
					MinTrust: model.TrustOperator,
				},
				WhereExpr: "event.data.clarification_id == '" + cl.ID + "'",
				AfterSeq:  latest,
				CreatedBy: c.Principal.ID,
				ExpiresAt: time.Now().UTC().Add(timeout),
				Note:      "operator answer on " + t.Key,
			})
			if err != nil {
				cleanup()
				return errResult(err.Error())
			}
			if err := s.store.AttachClarificationSubscription(ctx, cl.ID, sub.ID); err != nil {
				_ = s.store.CancelSubscription(ctx, sub.ID)
				cleanup()
				return errResult(err.Error())
			}
		}

		out := map[string]any{
			"ticket": t.Key, "clarification_id": cl.ID, "questions": len(cl.Questions),
			"operator_pinged": ping, "label": orchestration.LabelNeedsInfo, "parked": false,
		}
		if sub.ID != "" {
			out["parked"] = true
			out["subscription_id"] = sub.ID
			out["waiting_on"] = sub.Note
			out["wait_until"] = sub.ExpiresAt
			out["next"] = "Parked. END YOUR TURN now: do not call finish_run and do not answer with a message. Your run is waiting, frees its model lane, and you will be woken in this session with the operator's answer (or wait.timeout)."
		} else {
			out["next"] = "Questions posted; the operator's answer arrives in this ticket's thread."
		}
		return jsonResult(out)
	})

	type reviewArgs struct {
		Key string `json:"key" jsonschema:"Ticket key of a ticket in review with a PR"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name: "dispatch_review",
		Description: "Queue a review of a ticket's pull request by the strongest model with budget at or above the reviewer tier. " +
			"The reviewer reads the PR in a checkout of its head, comments on it with gh (never approving or merging), and reports a verdict, " +
			"which labels the ticket (review-approved) or sends it back to ready (changes-requested). When the ticket's last pr_opened " +
			"worker or conflict-fix run is newer than its last review, the reviewer gets a delta-review brief: the previous review and " +
			"the git range-diff of the new head against the reviewed head. Refuses a ticket that already has an active run or is " +
			"blocked by unfinished dependencies, listing the blockers.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args reviewArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.Key)
		if err != nil {
			return errResult("ticket not found")
		}
		if err := c.RequireCap(model.CapRunDispatch, t.ProjectSlug); err != nil {
			return errResult(err.Error())
		}
		n := workspace.PRNumber(t.PRURL)
		if n == "" {
			return errResult(t.Key + " has no pull request to review")
		}
		if t.ActiveRunCount > 0 {
			return errResult(fmt.Sprintf("%s already has %d active run(s)", t.Key, t.ActiveRunCount))
		}
		if msg := dependencyBlockedMessage(t); msg != "" {
			return errResult(msg)
		}
		proj, err := s.store.GetProjectBySlug(ctx, t.ProjectSlug)
		if err != nil {
			return errResult("project not found")
		}
		parent, err := s.checkPassBudget(ctx, c)
		if err != nil {
			return errResult(err.Error())
		}
		choice, err := s.dispatch.Resolve(ctx, catalog.Request{Role: "reviewer"})
		if err != nil {
			return errResult(err.Error())
		}
		var pr *model.PullRequest
		if got, err := s.store.GetPullRequestForTicket(ctx, t.ID); err == nil {
			pr = &got
		} else if !errors.Is(err, store.ErrNotFound) {
			return errResult(err.Error())
		}
		prompt := orchestration.ReviewPrompt(t, n)
		if delta, ok, err := orchestration.DeltaReviewFor(ctx, s.store, t, pr); err != nil {
			return errResult(err.Error())
		} else if ok {
			prompt = orchestration.ReviewPrompt(t, n, delta)
		}
		var reviewHead string
		if pr != nil {
			reviewHead = pr.HeadSHA
		}
		pid := c.Principal.ID
		run, err := s.store.CreateRun(ctx, model.AgentRun{
			ProjectID:              proj.ID,
			TicketID:               &t.ID,
			RequestedByPrincipalID: &pid,
			AssumedRole:            "reviewer",
			Backend:                choice.Backend,
			Prompt:                 prompt,
			Status:                 model.RunQueued,
			ModelNote:              choice.Note,
			ParentRunID:            parent,
			ReviewHeadSHA:          reviewHead,
		})
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{"run_id": run.ID, "ticket": t.Key, "pr": t.PRURL, "model": choice.ModelID, "tier": choice.Tier, "why": choice.Note})
	})

	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name: "dispatch_conflict_fix",
		Description: "Queue a worker to rebase an in-review ticket's conflicting pull request onto the base branch and update the same PR. " +
			"The server writes the brief and enforces the rules: the PR must be the agents' own (branch agent/<key>, same repository, " +
			"against the project's base branch, opened by shamrock-agents), foreign tickets need swarm-eligible, no sops files and at most " +
			"8 conflicting files, no run in flight, at most 2 attempts per PR and never twice on the same head and base. " +
			"The model is chosen by tier (2, or 3 for a retry). Refuses a ticket blocked by unfinished dependencies, listing the blockers. " +
			"A refusal says why; 'manual' ones need a human, the others may pass later.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args reviewArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.Key)
		if err != nil {
			return errResult("ticket not found")
		}
		if err := c.RequireCap(model.CapRunDispatch, t.ProjectSlug); err != nil {
			return errResult(err.Error())
		}
		proj, err := s.store.GetProjectBySlug(ctx, t.ProjectSlug)
		if err != nil {
			return errResult("project not found")
		}
		var pr *model.PullRequest
		if t.PRURL != "" {
			got, err := s.store.GetPullRequestForTicket(ctx, t.ID)
			switch {
			case err == nil:
				pr = &got
			case !errors.Is(err, store.ErrNotFound):
				return errResult(err.Error())
			}
		}
		plan, err := orchestration.CheckConflictFix(t, proj.BaseBranch, pr)
		if err != nil {
			return conflictFixRefused(t.Key, err)
		}
		if msg := dependencyBlockedMessage(t); msg != "" {
			return errResult(msg)
		}
		parent, err := s.checkPassBudget(ctx, c)
		if err != nil {
			return errResult(err.Error())
		}
		choice, err := s.dispatch.Resolve(ctx, catalog.Request{Role: "worker", TierMin: plan.TierMin, TierPref: plan.TierPref})
		if err != nil {
			return errResult(err.Error())
		}
		pid := c.Principal.ID
		note := plan.Why
		if choice.Note != "" {
			note += "; " + choice.Note
		}
		run, recorded, err := s.store.CreateConflictFixRun(ctx, model.AgentRun{
			ProjectID:              proj.ID,
			TicketID:               &t.ID,
			RequestedByPrincipalID: &pid,
			AssumedRole:            "worker",
			Backend:                choice.Backend,
			Prompt:                 orchestration.ConflictPrompt(t, *pr),
			Status:                 model.RunQueued,
			ModelNote:              note,
			ParentRunID:            parent,
		}, store.ConflictFixExpect{PRURL: pr.PRURL, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA, Attempts: pr.Attempts})
		if errors.Is(err, store.ErrConflict) {
			return errResult(fmt.Sprintf("refused %s (retry later): %v", t.Key, err))
		}
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{
			"run_id":  run.ID,
			"ticket":  t.Key,
			"pr":      recorded.PRURL,
			"attempt": recorded.Attempts,
			"files":   recorded.ConflictFiles,
			"model":   choice.ModelID,
			"tier":    choice.Tier,
			"why":     note,
		})
	})
}

// dependencyBlockedMessage formats the same refusal the store returns for a
// ticket with unresolved dependency blockers, built from a detail read so MCP
// dispatch and transition paths can refuse early. The store re-checks under
// its row lock, so a dependency that lands between the read and the mutation
// still refuses with the same message.
func dependencyBlockedMessage(t model.Ticket) string {
	var blockers []model.TicketDependency
	for _, b := range t.BlockedBy {
		if !b.Status.SatisfiesDependency() {
			blockers = append(blockers, b)
		}
	}
	if len(blockers) == 0 {
		return ""
	}
	return (&store.DependencyBlockedError{TicketKey: t.Key, Blockers: blockers}).Error()
}

// conflictFixRefused reports a CheckConflictFix refusal, saying whether a
// later pass may try again or the PR needs a human.
func conflictFixRefused(key string, err error) (*sdkmcp.CallToolResult, any, error) {
	var r *orchestration.Refusal
	if errors.As(err, &r) && r.Manual {
		return errResult(fmt.Sprintf("refused %s (manual: leave it for a human): %s", key, r.Reason))
	}
	return errResult(fmt.Sprintf("refused %s (retry later): %v", key, err))
}

func containsStr(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func (s *Server) resolveMessageTarget(ctx context.Context, rawType, rawID string) (model.ChannelOwnerType, string, string, error) {
	switch model.ChannelOwnerType(rawType) {
	case model.OwnerProject:
		proj, err := s.store.GetProjectBySlug(ctx, rawID)
		if err != nil {
			return "", "", "", fmt.Errorf("project %q not found", rawID)
		}
		return model.OwnerProject, proj.ID, proj.Slug, nil
	case model.OwnerEpic:
		ep, err := s.store.GetEpic(ctx, rawID)
		if err != nil {
			return "", "", "", fmt.Errorf("epic %q not found", rawID)
		}
		proj, err := s.store.GetProjectByID(ctx, ep.ProjectID)
		if err != nil {
			return "", "", "", fmt.Errorf("project for epic %q not found", rawID)
		}
		return model.OwnerEpic, ep.ID, proj.Slug, nil
	case model.OwnerTicket:
		t, err := s.store.GetTicketByKey(ctx, rawID)
		if err != nil {
			return "", "", "", fmt.Errorf("ticket %q not found", rawID)
		}
		return model.OwnerTicket, t.ID, t.ProjectSlug, nil
	default:
		return "", "", "", fmt.Errorf("invalid target_type %q (expected project, epic, or ticket)", rawType)
	}
}

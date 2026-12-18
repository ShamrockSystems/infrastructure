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
	// MaxConflictFixesPerPass fills {{max_conflict_fixes}} in a resident
	// replacement run's prompt (INFRA-37-H).
	MaxConflictFixesPerPass int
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
	s.registerTools()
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
// list; a run that never posted activity has an empty line and 0 children.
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

func (s *Server) registerTools() {
	type emptyArgs struct{}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "whoami",
		Description: "Return the authenticated principal, assumed virtual role, effective capabilities, and project scope.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, _ emptyArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{
			"principal_id":  c.Principal.ID,
			"display_name":  c.Principal.DisplayName,
			"trust_tier":    c.Principal.TrustTier,
			"assumed_role":  c.Role.Name,
			"capabilities":  c.Capabilities(),
			"project_scope": c.ProjectScope,
			"session_ref":   c.SessionRef,
		})
	})

	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "list_projects",
		Description: "List active projects.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, _ emptyArgs) (*sdkmcp.CallToolResult, any, error) {
		if _, err := requireCaller(ctx); err != nil {
			return errResult(err.Error())
		}
		projects, err := s.store.ListProjects(ctx, false)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(projects)
	})

	type boardArgs struct {
		Project     string `json:"project" jsonschema:"Project slug (e.g. infrastructure)"`
		IncludeDone bool   `json:"include_done,omitempty" jsonschema:"Include done and wontfix tickets"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "get_board",
		Description: "Get a compact Kanban summary for a project (epics + ticket keys, statuses, labels, leases, active run counts, parent keys, subtask progress and dependency-blocked state with blocker keys, plus each ticket's blocked_by entries with stacked dependency state, and each open PR's stored number, head/base SHA, draft, mergeable state, GitHub labels and native stack layer; stacks lists the stacked-PR groups with positions, needs_stack_rebase and stack_conflict).",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args boardArgs) (*sdkmcp.CallToolResult, any, error) {
		if _, err := requireCaller(ctx); err != nil {
			return errResult(err.Error())
		}
		proj, err := s.store.GetProjectBySlug(ctx, args.Project)
		if err != nil {
			return errResult("project not found: " + args.Project)
		}
		epics, err := s.store.ListEpics(ctx, proj.ID)
		if err != nil {
			return errResult(err.Error())
		}
		tickets, err := s.store.ListTickets(ctx, proj.Slug, "", "", "", args.IncludeDone)
		if err != nil {
			return errResult(err.Error())
		}
		prs, err := s.store.ListPullRequestsForProject(ctx, proj.Slug)
		if err != nil {
			return errResult(err.Error())
		}
		prList := make([]model.PullRequest, 0, len(prs))
		for _, pr := range prs {
			prList = append(prList, pr)
		}
		stacks := model.StackGroups(prList)
		columns := map[model.TicketStatus][]model.TicketSummary{}
		for _, st := range model.AllStatuses {
			columns[st] = []model.TicketSummary{}
		}
		for _, t := range tickets {
			holder := ""
			if t.Lease != nil {
				holder = t.Lease.HolderLabel
			}
			summary := model.TicketSummary{
				Key:               t.Key,
				Title:             t.Title,
				Status:            t.Status,
				Priority:          t.Priority,
				Labels:            t.Labels,
				EpicID:            t.EpicID,
				AssigneeRole:      t.AssigneeRole,
				LeaseHolder:       holder,
				ActiveRunCount:    t.ActiveRunCount,
				ParentKey:         t.ParentKey,
				SubtaskTotal:      t.SubtaskTotal,
				SubtaskDone:       t.SubtaskDone,
				DependencyBlocked: t.DependencyBlocked,
				BlockedBy:         t.BlockedBy,
				BlockedByKeys:     t.BlockedByKeys,
				BlockedByCount:    t.BlockedByCount,
			}
			if pr, ok := prs[t.ID]; ok {
				summary.PR = pr.Summary()
				summary.PR.Stack = model.StackSummaryFor(stacks, pr)
			}
			columns[t.Status] = append(columns[t.Status], summary)
		}
		return jsonResult(map[string]any{
			"project": proj,
			"epics":   epics,
			"columns": columns,
			// Native GitHub stacked-PR groups (INFRA-142): read-only.
			"stacks": stacks,
		})
	})

	type searchArgs struct {
		Project string `json:"project,omitempty" jsonschema:"Optional project slug filter"`
		Status  string `json:"status,omitempty" jsonschema:"Optional status filter"`
		Label   string `json:"label,omitempty" jsonschema:"Optional label filter"`
		Query   string `json:"query,omitempty" jsonschema:"Optional substring search in key, title, or body"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "search_tickets",
		Description: "Search tickets across projects by status, label, or text query; results carry parent keys, subtask progress and dependency-blocked state with blocker keys.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args searchArgs) (*sdkmcp.CallToolResult, any, error) {
		if _, err := requireCaller(ctx); err != nil {
			return errResult(err.Error())
		}
		tickets, err := s.store.ListTickets(ctx, args.Project, args.Status, args.Label, args.Query, true)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(tickets)
	})

	type listEventsArgs struct {
		Types    []string `json:"types,omitempty" jsonschema:"Event types to include: exact names or globs such as ticket.transitioned or github.pull_request.*"`
		Ticket   string   `json:"ticket,omitempty" jsonschema:"Only events for this ticket key (e.g. INFRA-42)"`
		AfterSeq int64    `json:"after_seq,omitempty" jsonschema:"Only events with seq greater than this cursor (from a previous call)"`
		Limit    int      `json:"limit,omitempty" jsonschema:"Max events to return (default 100, max 500)"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "list_events",
		Description: "Read the append-only event log for the session's project scope (ticket, run and message changes), oldest first. Filter by event types, ticket key and after_seq; returns events and the cursor for the next call.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args listEventsArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		evs, cursor, err := s.store.ListEvents(ctx, store.EventFilter{
			Scope:     c.ProjectScope,
			TicketKey: args.Ticket,
			Types:     args.Types,
			AfterSeq:  args.AfterSeq,
			Limit:     args.Limit,
		})
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{
			"events": evs,
			"cursor": cursor,
		})
	})

	type keyArgs struct {
		Key string `json:"key" jsonschema:"Ticket key, e.g. INFRA-42"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "get_ticket",
		Description: "Get full ticket details, relations (parent, subtasks, blocked_by, blocks, dependency_blocked), lease status, active runs (each with activity_line, children_active and activity_at), audit events, and recent messages from its ticket thread. blocked_by and blocks entries carry stacked dependency metadata (stacked, stack_satisfied, stack_base_ref, stack_base_pr_url, stack_link_status; resolved remains done/wontfix only). For tickets labelled ci-main it also returns a read-only derived ci section: the project/branch main-CI state (state, why, head_sha, red_since, last_green_sha, stuck_since, unknown_reason) and each CI-Fingerprint line's status (failing/covered/cleared, current head sha, age), computed on read from ci_status/ci_failures; the ticket body keeps the static evidence. A PR in a native GitHub stack has pull_request.stack (its layer) and a stack section (the whole group, bottom first).",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args keyArgs) (*sdkmcp.CallToolResult, any, error) {
		if _, err := requireCaller(ctx); err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.Key)
		if err != nil {
			return errResult("ticket not found: " + args.Key)
		}
		s.ensureTicketThread(ctx, &t)
		events, _ := s.store.ListTicketEvents(ctx, t.ID)
		msgs, _ := s.store.ListMessages(ctx, model.OwnerTicket, t.ID, 30)
		runs, err := ticketActiveRuns(ctx, s.store, t, time.Now())
		if err != nil {
			return errResult(err.Error())
		}
		resp := map[string]any{
			"ticket":   t,
			"events":   events,
			"messages": msgs,
			"runs":     runs,
		}
		if got, err := s.store.GetPullRequestForTicket(ctx, t.ID); err == nil {
			resp["pull_request"] = got
			// A stacked PR also gets its whole stack group (INFRA-142).
			if got.IsStacked() {
				if groups, err := s.store.ListStackGroups(ctx, t.ProjectSlug); err == nil {
					for _, g := range groups {
						if g.Number == got.Stack.Number {
							resp["stack"] = g
						}
					}
				} else {
					return errResult(err.Error())
				}
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return errResult(err.Error())
		}
		if summary, err := s.ticketCISection(ctx, t); err != nil {
			return errResult(err.Error())
		} else if summary != nil {
			resp["ci"] = summary
		}
		return jsonResult(resp)
	})

	type createTicketArgs struct {
		Project   string   `json:"project" jsonschema:"Project slug"`
		EpicID    string   `json:"epic_id,omitempty" jsonschema:"Optional epic ID"`
		Title     string   `json:"title" jsonschema:"Ticket title"`
		BodyMD    string   `json:"body_md,omitempty" jsonschema:"Markdown description"`
		Status    string   `json:"status,omitempty" jsonschema:"Initial status (default triage)"`
		Priority  string   `json:"priority,omitempty" jsonschema:"low | medium | high | urgent"`
		Labels    []string `json:"labels,omitempty" jsonschema:"Labels"`
		ParentKey string   `json:"parent_key,omitempty" jsonschema:"Optional parent ticket key in the same project (creates a subtask)"`
		DependsOn []string `json:"depends_on,omitempty" jsonschema:"Optional blocker ticket keys in the same project; the new ticket is hard-blocked until they are done or wontfix"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "create_ticket",
		Description: "Create a new ticket in a project (subject to virtual role status restrictions), optionally as a subtask (parent_key) with hard-blocking dependencies (depends_on).",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args createTicketArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		st := model.TicketStatus(args.Status)
		if st == "" {
			st = model.StatusTriage
		}
		if err := c.ValidateCreateTicket(args.Project, st); err != nil {
			return errResult(err.Error())
		}
		proj, err := s.store.GetProjectBySlug(ctx, args.Project)
		if err != nil {
			return errResult("project not found")
		}
		var epicPtr *string
		if args.EpicID != "" {
			epicPtr = &args.EpicID
		}
		pid := c.Principal.ID
		t, err := s.store.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID:   proj.ID,
			EpicID:      epicPtr,
			Title:       args.Title,
			BodyMD:      args.BodyMD,
			Status:      st,
			Priority:    args.Priority,
			Labels:      args.Labels,
			SourceTrust: c.Principal.TrustTier,
			CreatedBy:   &pid,
			AssumedRole: c.Role.Name,
			ParentKey:   args.ParentKey,
			DependsOn:   args.DependsOn,
		})
		if err != nil {
			return errResult(err.Error())
		}
		s.ensureTicketThread(ctx, &t)
		return jsonResult(t)
	})

	type updateTicketArgs struct {
		Key          string   `json:"key" jsonschema:"Ticket key"`
		Title        *string  `json:"title,omitempty" jsonschema:"Updated title"`
		BodyMD       *string  `json:"body_md,omitempty" jsonschema:"Updated markdown body"`
		Priority     *string  `json:"priority,omitempty" jsonschema:"Updated priority"`
		Labels       []string `json:"labels,omitempty" jsonschema:"Replacement label list"`
		HasLabels    bool     `json:"set_labels,omitempty" jsonschema:"Set true when updating labels"`
		PRURL        *string  `json:"pr_url,omitempty" jsonschema:"Linked pull request URL"`
		CommitSHA    *string  `json:"commit_sha,omitempty" jsonschema:"Linked commit SHA"`
		AssigneeRole *string  `json:"assignee_role,omitempty" jsonschema:"Assigned role"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "update_ticket",
		Description: "Update fields on an existing ticket.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args updateTicketArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.Key)
		if err != nil {
			return errResult("ticket not found")
		}
		if err := c.ValidateEditTicket(t.ProjectSlug, t); err != nil {
			return errResult(err.Error())
		}
		pid := c.Principal.ID
		updated, err := s.store.UpdateTicket(ctx, t.ID, store.UpdateTicketParams{
			Title:       args.Title,
			BodyMD:      args.BodyMD,
			Priority:    args.Priority,
			Labels:      args.Labels,
			HasLabels:   args.HasLabels || args.Labels != nil,
			PRURL:       args.PRURL,
			CommitSHA:   args.CommitSHA,
			AssigneeRol: args.AssigneeRole,
		}, &pid, c.Role.Name)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(updated)
	})

	type setParentArgs struct {
		TicketKey string `json:"ticket_key" jsonschema:"Ticket key to move"`
		ParentKey string `json:"parent_key" jsonschema:"Parent ticket key in the same project; empty clears the parent"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "set_parent",
		Description: "Set or clear a ticket's parent (subtask link); an empty parent_key clears it. Refuses cycles, self-links, cross-project parents and edits to closed tickets.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args setParentArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.TicketKey)
		if err != nil {
			return errResult("ticket not found: " + args.TicketKey)
		}
		if err := c.ValidateEditTicket(t.ProjectSlug, t); err != nil {
			return errResult(err.Error())
		}
		pid := c.Principal.ID
		updated, err := s.store.SetTicketParent(ctx, t.ID, args.ParentKey, &pid, c.Role.Name)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(updated)
	})

	type dependencyArgs struct {
		TicketKey  string `json:"ticket_key" jsonschema:"Ticket key that depends on the blocker"`
		BlockerKey string `json:"blocker_key" jsonschema:"Blocker ticket key in the same project"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "add_dependency",
		Description: "Add a hard-blocking dependency: ticket_key cannot be dispatched or moved forward until blocker_key is done or wontfix (hard depends_on stays blocking by default; use stack_dependency to opt an eligible edge into stacked dispatch). Refuses cycles, self-links, cross-project blockers and edits to closed tickets; adding an existing edge is idempotent.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args dependencyArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.TicketKey)
		if err != nil {
			return errResult("ticket not found: " + args.TicketKey)
		}
		if err := c.ValidateEditTicket(t.ProjectSlug, t); err != nil {
			return errResult(err.Error())
		}
		pid := c.Principal.ID
		updated, err := s.store.AddTicketDependency(ctx, t.ID, args.BlockerKey, &pid, c.Role.Name)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(updated)
	})

	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "remove_dependency",
		Description: "Remove ticket_key's hard-blocking dependency on blocker_key. Refuses edits to closed tickets and reports a missing edge.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args dependencyArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.TicketKey)
		if err != nil {
			return errResult("ticket not found: " + args.TicketKey)
		}
		if err := c.ValidateEditTicket(t.ProjectSlug, t); err != nil {
			return errResult(err.Error())
		}
		pid := c.Principal.ID
		updated, err := s.store.RemoveTicketDependency(ctx, t.ID, args.BlockerKey, &pid, c.Role.Name)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(updated)
	})

	type stackDependencyArgs struct {
		TicketKey  string `json:"ticket_key" jsonschema:"Dependent ticket key"`
		BlockerKey string `json:"blocker_key" jsonschema:"Blocker ticket key on the existing dependency edge"`
		Stacked    bool   `json:"stacked" jsonschema:"True to opt the edge into stacked dispatch; false to detach and restore hard blocking"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "stack_dependency",
		Description: "Opt an existing dependency edge (ticket_key depends on blocker_key) into or out of stacked dispatch. stacked=true requires PROJECTS_STACKED_DISPATCH=on, the edge to exist, an open non-draft non-conflicting agent PR on agent/<blocker>, same repo, trust eligibility, and linear open chains of at most 3; stacked=false always restores hard depends_on blocking and never touches GitHub stacks. Refuses edits to closed tickets and invalid edges.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args stackDependencyArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.TicketKey)
		if err != nil {
			return errResult("ticket not found: " + args.TicketKey)
		}
		if err := c.ValidateEditTicket(t.ProjectSlug, t); err != nil {
			return errResult(err.Error())
		}
		pid := c.Principal.ID
		updated, err := s.store.SetDependencyStacked(ctx, t.ID, args.BlockerKey, args.Stacked, &pid, c.Role.Name)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(updated)
	})

	type transitionArgs struct {
		Key      string `json:"key" jsonschema:"Ticket key"`
		ToStatus string `json:"to_status" jsonschema:"Target column status"`
		PRURL    string `json:"pr_url,omitempty" jsonschema:"PR URL (required for workers moving to in_review)"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "transition_ticket",
		Description: "Transition a ticket between Kanban columns, enforcing virtual role transition rules and refusing forward transitions (ready, in_progress, in_review, done) while unfinished dependency blockers exist, listing the blockers.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args transitionArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.Key)
		if err != nil {
			return errResult("ticket not found")
		}
		to := model.TicketStatus(args.ToStatus)
		if err := c.ValidateTransition(t.ProjectSlug, t, to, args.PRURL); err != nil {
			return errResult(err.Error())
		}
		if to != t.Status && to.RequiresDependenciesResolved() {
			msg := dependencyBlockedMessage(t)
			if to == model.StatusDone {
				msg = dependencyBlockedMessageStrict(t)
			}
			if msg != "" {
				return errResult(msg)
			}
		}
		pid := c.Principal.ID
		updated, err := s.store.TransitionTicket(ctx, t.ID, t.Status, to, args.PRURL, &pid, c.Role.Name)
		if err != nil {
			return errResult(err.Error())
		}
		// The Discord bot reconciles the ticket's thread from the store's
		// tickets-changed hook.
		return jsonResult(updated)
	})

	type claimArgs struct {
		Key        string `json:"key" jsonschema:"Ticket key"`
		TTLMinutes int    `json:"ttl_minutes,omitempty" jsonschema:"Lease TTL in minutes (default 30, max 120)"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "claim_ticket",
		Description: "Claim or renew an exclusive work lease on a ticket to avoid agent collisions.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args claimArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.Key)
		if err != nil {
			return errResult("ticket not found")
		}
		if err := c.ValidateClaimTicket(t.ProjectSlug, t); err != nil {
			return errResult(err.Error())
		}
		mins := args.TTLMinutes
		if mins <= 0 || mins > 120 {
			mins = 30
		}
		label := fmt.Sprintf("%s (%s)", c.Principal.DisplayName, c.Role.Name)
		if c.SessionRef != "" {
			label += " " + c.SessionRef
		}
		var stsPtr *string
		if c.STSSessionID != "" {
			stsPtr = &c.STSSessionID
		}
		lease, err := s.store.ClaimLease(ctx, t.ID, stsPtr, c.Principal.ID, label, time.Duration(mins)*time.Minute)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(lease)
	})

	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "release_ticket",
		Description: "Release your active lease on a ticket.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args keyArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.Key)
		if err != nil {
			return errResult("ticket not found")
		}
		force := c.HasCap(model.CapProjectManage) || c.HasCap(model.CapRunDispatch)
		if err := s.store.ReleaseLease(ctx, t.ID, c.Principal.ID, force); err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]string{"released": t.Key})
	})

	type postMsgArgs struct {
		TargetType string `json:"target_type" jsonschema:"project | epic | ticket"`
		TargetID   string `json:"target_id" jsonschema:"Project slug, Epic ID, or Ticket key (e.g. INFRA-42)"`
		Content    string `json:"content" jsonschema:"Message text"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "post_message",
		Description: "Post a message to a project, epic, or ticket timeline and mirror it to Discord: a ticket goes to its ticket thread in the project's board channel, a project or epic to the board channel (epics prefixed [epic <slug>]).",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args postMsgArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		ownerType, ownerID, projSlug, err := s.resolveMessageTarget(ctx, args.TargetType, args.TargetID)
		if err != nil {
			return errResult(err.Error())
		}
		if err := c.RequireCap(model.CapDiscordPost, projSlug); err != nil {
			return errResult(err.Error())
		}
		pid := c.Principal.ID
		display := fmt.Sprintf("%s [%s]", c.Principal.DisplayName, c.Role.Name)
		if c.SessionRef != "" {
			display = fmt.Sprintf("%s [%s · %s]", c.Principal.DisplayName, c.Role.Name, c.SessionRef)
		}
		if s.discord != nil {
			msg, err := s.discord.Post(ctx, discord.PostTarget{OwnerType: ownerType, OwnerID: ownerID}, &pid, c.Role.Name, "", display, c.Principal.TrustTier, args.Content, false, nil)
			if err != nil {
				return errResult(err.Error())
			}
			return jsonResult(msg)
		}
		msg, err := s.store.AppendMessage(ctx, model.ChannelMessage{
			OwnerType:        ownerType,
			OwnerID:          ownerID,
			Source:           "mcp",
			ActorPrincipalID: &pid,
			AssumedRole:      c.Role.Name,
			AuthorDisplay:    display,
			TrustTier:        c.Principal.TrustTier,
			Content:          args.Content,
		})
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(msg)
	})

	type readMsgsArgs struct {
		TargetType string `json:"target_type" jsonschema:"project | epic | ticket"`
		TargetID   string `json:"target_id" jsonschema:"Project slug, Epic ID, or Ticket key"`
		Limit      int    `json:"limit,omitempty" jsonschema:"Max messages (default 30)"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "read_messages",
		Description: "Read durable message history from Postgres for a ticket thread, project board channel, or epic (including trust_tier annotations for foreign swarm messages).",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args readMsgsArgs) (*sdkmcp.CallToolResult, any, error) {
		if _, err := requireCaller(ctx); err != nil {
			return errResult(err.Error())
		}
		ownerType, ownerID, _, err := s.resolveMessageTarget(ctx, args.TargetType, args.TargetID)
		if err != nil {
			return errResult(err.Error())
		}
		msgs, err := s.store.ListMessages(ctx, ownerType, ownerID, args.Limit)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(msgs)
	})

	type pageArgs struct {
		TicketKey string `json:"ticket_key" jsonschema:"Ticket key"`
		Kind      string `json:"kind" jsonschema:"grant | blocker | review"`
		Summary   string `json:"summary" jsonschema:"Why operator attention is needed"`
		URL       string `json:"url,omitempty" jsonschema:"Optional grants.shamrock.systems approval link"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "page_operator",
		Description: "Ping the operator in the ticket's Discord thread (e.g. with a grants.shamrock.systems link), subject to role cooldown.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args pageArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.TicketKey)
		if err != nil {
			return errResult("ticket not found")
		}
		if err := c.RequireCap(model.CapDiscordPing, t.ProjectSlug); err != nil {
			return errResult(err.Error())
		}
		ok, err := s.store.CheckAndTouchPingCooldown(ctx, t.ID, c.Role.Name, time.Duration(c.Role.PingCooldownSeconds)*time.Second)
		if err != nil {
			return errResult(err.Error())
		}
		if !ok {
			return errResult(fmt.Sprintf("ping cooldown active (%ds) for %s on %s", c.Role.PingCooldownSeconds, c.Role.Name, t.Key))
		}
		pid := c.Principal.ID
		display := fmt.Sprintf("%s [%s]", c.Principal.DisplayName, c.Role.Name)
		body := fmt.Sprintf("[%s · %s] %s", t.Key, args.Kind, args.Summary)
		var emb *discord.MessageEmbed
		if args.URL != "" {
			emb = &discord.MessageEmbed{
				Title:       fmt.Sprintf("%s: %s", t.Key, args.Kind),
				URL:         args.URL,
				Description: args.Summary,
				Color:       0xd4a72c,
			}
		}
		if s.discord != nil {
			msg, err := s.discord.Post(ctx, discord.PostTarget{OwnerType: model.OwnerTicket, OwnerID: t.ID}, &pid, c.Role.Name, "", display, c.Principal.TrustTier, body, true, emb)
			if err != nil {
				return errResult(err.Error())
			}
			return jsonResult(msg)
		}
		msg, err := s.store.AppendMessage(ctx, model.ChannelMessage{
			OwnerType:        model.OwnerTicket,
			OwnerID:          t.ID,
			Source:           "mcp",
			ActorPrincipalID: &pid,
			AssumedRole:      c.Role.Name,
			AuthorDisplay:    display,
			TrustTier:        c.Principal.TrustTier,
			Content:          body + " " + args.URL,
		})
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(msg)
	})

	type dispatchArgs struct {
		Project     string `json:"project" jsonschema:"Project slug"`
		TicketKey   string `json:"ticket_key,omitempty" jsonschema:"Optional ticket key"`
		AssumedRole string `json:"assumed_role,omitempty" jsonschema:"Virtual role for the spawned session (default worker)"`
		TierMin     int    `json:"tier_min,omitempty" jsonschema:"Least model strength the task needs: 4 strong, 3 high-mid, 2 mid, 1 low-mid (see get_capacity). Default 1."`
		TierPref    int    `json:"tier_pref,omitempty" jsonschema:"Tier to try first (then stronger, then weaker down to tier_min). Default: the strongest available."`
		Trivial     bool   `json:"trivial,omitempty" jsonschema:"Mechanical, low-risk work: keep it on the cheap, plentiful tiers"`
		Backend     string `json:"backend,omitempty" jsonschema:"Leave empty to choose by tier. Otherwise a model id from get_capacity, or a raw backend spec (operator overrides)."`
		Prompt      string `json:"prompt" jsonschema:"Self-contained task brief: goal, acceptance criteria, relevant files, constraints. The agent sees nothing else but the ticket."`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name: "dispatch_run",
		Description: "Queue a herdr agent session. Choose its model by tier (tier_min, tier_pref, trivial), not by name: the server picks the strongest model " +
			"in range whose subscription has budget (get_capacity shows them). Fails with 'no model at the requested tier has budget' when nothing fits: " +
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
			"moves your ticket (pr_opened/done/no_change -> in_review; needs_info/blocked/failed -> blocked, labelled), " +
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
			"conflicts), ready (free to dispatch), unreported (runs that ended without reporting or failed), in_flight (active runs, each with activity_line, " +
			"children_active and activity_at from the run's latest activity snapshot). " +
			"Items carry parent_key and subtask_total/subtask_done when the ticket is a subtask or parent; a native stacked PR's pr.stack has its number, position, size, " +
			"base and needs_stack_rebase/stack_conflict, and stacks lists the stack groups (information only: stacked PRs are never conflict-fixed or armed automatically). Leased tickets and tickets with active " +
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
			"against the project's base branch (no stacked PRs; those go to conflicts_manual), opened by shamrock-agents), foreign tickets need swarm-eligible, no sops files and at most " +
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
		// Conflict fixes never relax satisfied stacked dependencies: stacked
		// PRs stay manual (Rebase stack / gh stack rebase).
		if msg := stackedConflictFixMessage(t); msg != "" {
			return errResult(msg)
		}
		if msg := dependencyBlockedMessageStrict(t); msg != "" {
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
// dispatch and transition paths can refuse early. Satisfied stacked edges do
// not block dispatch_run, dispatch_review or forward transitions; invalidated
// ones stay listed with a clear re-stack/unstack error. The store re-checks
// under its row lock, so a dependency that lands between the read and the
// mutation still refuses with the same message.
func dependencyBlockedMessage(t model.Ticket) string {
	return dependencyBlockedMessageFor(t, true)
}

// dependencyBlockedMessageStrict lists every unfinished blocker, including
// stack-satisfied edges. Used for transition to done and dispatch_conflict_fix
// so those stay refused/blocked even when a stacked edge is currently valid.
func dependencyBlockedMessageStrict(t model.Ticket) string {
	return dependencyBlockedMessageFor(t, false)
}

// stackedConflictFixMessage keeps dispatch_conflict_fix refused for any
// unfinished stacked dependency edge, including a currently satisfied one:
// stacked conflicts stay manual (Rebase stack / gh stack rebase).
func stackedConflictFixMessage(t model.Ticket) string {
	for _, b := range t.BlockedBy {
		if b.Status.SatisfiesDependency() || !b.Stacked {
			continue
		}
		return fmt.Sprintf("%s is blocked by stacked dependency %s (%s): stacked PR conflicts stay manual (use Rebase stack or gh stack rebase)", t.Key, b.Key, b.Status)
	}
	return ""
}

func dependencyBlockedMessageFor(t model.Ticket, allowSatisfiedStacked bool) string {
	var blockers []model.TicketDependency
	for _, b := range t.BlockedBy {
		if b.Status.SatisfiesDependency() {
			continue
		}
		if allowSatisfiedStacked && b.Stacked && b.StackSatisfied {
			continue
		}
		blockers = append(blockers, b)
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

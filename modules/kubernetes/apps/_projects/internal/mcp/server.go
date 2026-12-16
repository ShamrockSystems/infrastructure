package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/discord"
	"shamrock.systems/projects/internal/dispatch"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/store"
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
	// MaxDispatchesPerPass caps the runs one orchestrator pass may queue.
	MaxDispatchesPerPass int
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
			"capabilities":  c.Role.Capabilities,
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
		Description: "Get a compact Kanban summary for a project (epics + ticket keys, statuses, labels, leases, active run counts).",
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
		columns := map[model.TicketStatus][]model.TicketSummary{}
		for _, st := range model.AllStatuses {
			columns[st] = []model.TicketSummary{}
		}
		for _, t := range tickets {
			holder := ""
			if t.Lease != nil {
				holder = t.Lease.HolderLabel
			}
			columns[t.Status] = append(columns[t.Status], model.TicketSummary{
				Key:            t.Key,
				Title:          t.Title,
				Status:         t.Status,
				Priority:       t.Priority,
				Labels:         t.Labels,
				EpicID:         t.EpicID,
				AssigneeRole:   t.AssigneeRole,
				LeaseHolder:    holder,
				ActiveRunCount: t.ActiveRunCount,
			})
		}
		return jsonResult(map[string]any{
			"project": proj,
			"epics":   epics,
			"columns": columns,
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
		Description: "Search tickets across projects by status, label, or text query.",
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

	type keyArgs struct {
		Key string `json:"key" jsonschema:"Ticket key, e.g. INFRA-42"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "get_ticket",
		Description: "Get full ticket details, lease status, audit events, and recent channel messages.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args keyArgs) (*sdkmcp.CallToolResult, any, error) {
		if _, err := requireCaller(ctx); err != nil {
			return errResult(err.Error())
		}
		t, err := s.store.GetTicketByKey(ctx, args.Key)
		if err != nil {
			return errResult("ticket not found: " + args.Key)
		}
		events, _ := s.store.ListTicketEvents(ctx, t.ID)
		msgs, _ := s.store.ListMessages(ctx, model.OwnerTicket, t.ID, 30)
		return jsonResult(map[string]any{
			"ticket":   t,
			"events":   events,
			"messages": msgs,
		})
	})

	type createTicketArgs struct {
		Project  string   `json:"project" jsonschema:"Project slug"`
		EpicID   string   `json:"epic_id,omitempty" jsonschema:"Optional epic ID"`
		Title    string   `json:"title" jsonschema:"Ticket title"`
		BodyMD   string   `json:"body_md,omitempty" jsonschema:"Markdown description"`
		Status   string   `json:"status,omitempty" jsonschema:"Initial status (default triage)"`
		Priority string   `json:"priority,omitempty" jsonschema:"low | medium | high | urgent"`
		Labels   []string `json:"labels,omitempty" jsonschema:"Labels"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "create_ticket",
		Description: "Create a new ticket in a project (subject to virtual role status restrictions).",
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
		})
		if err != nil {
			return errResult(err.Error())
		}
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

	type transitionArgs struct {
		Key      string `json:"key" jsonschema:"Ticket key"`
		ToStatus string `json:"to_status" jsonschema:"Target column status"`
		PRURL    string `json:"pr_url,omitempty" jsonschema:"PR URL (required for workers moving to in_review)"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "transition_ticket",
		Description: "Transition a ticket between Kanban columns, enforcing virtual role transition rules.",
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
		pid := c.Principal.ID
		updated, err := s.store.TransitionTicket(ctx, t.ID, t.Status, to, args.PRURL, &pid, c.Role.Name)
		if err != nil {
			return errResult(err.Error())
		}
		if (to == model.StatusDone || to == model.StatusWontFix) && s.discord != nil && s.discord.Enabled() {
			if err := s.discord.ArchiveChannel(ctx, model.OwnerTicket, t.ID); err != nil {
				// Non-fatal; ticket already closed cleanly in Postgres.
				_ = err
			}
		}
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
		Description: "Post a message to a project, epic, or ticket timeline and mirror it to its Discord channel if present.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args postMsgArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		ownerType, ownerID, projSlug, binding, err := s.resolveMessageTarget(ctx, args.TargetType, args.TargetID)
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
			msg, err := s.discord.PostToChannel(ctx, binding, ownerType, ownerID, &pid, c.Role.Name, "", display, c.Principal.TrustTier, args.Content, false, nil)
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
		Description: "Read durable channel history from Postgres (including trust_tier annotations for foreign swarm messages).",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args readMsgsArgs) (*sdkmcp.CallToolResult, any, error) {
		if _, err := requireCaller(ctx); err != nil {
			return errResult(err.Error())
		}
		ownerType, ownerID, _, _, err := s.resolveMessageTarget(ctx, args.TargetType, args.TargetID)
		if err != nil {
			return errResult(err.Error())
		}
		msgs, err := s.store.ListMessages(ctx, ownerType, ownerID, args.Limit)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(msgs)
	})

	type createChanArgs struct {
		OwnerType string `json:"owner_type" jsonschema:"epic | ticket | project"`
		OwnerID   string `json:"owner_id" jsonschema:"Project slug, Epic ID, or Ticket key"`
		Slug      string `json:"slug,omitempty" jsonschema:"Optional Discord channel slug"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "create_channel",
		Description: "Explicitly create a dedicated Discord channel for a project, epic, or ticket.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args createChanArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		ownerType, ownerID, projSlug, _, err := s.resolveMessageTarget(ctx, args.OwnerType, args.OwnerID)
		if err != nil {
			return errResult(err.Error())
		}
		if err := c.RequireCap(model.CapDiscordCreateChan, projSlug); err != nil {
			return errResult(err.Error())
		}
		if s.discord == nil || !s.discord.Enabled() {
			return errResult("Discord bot is not connected")
		}
		slug := args.Slug
		if slug == "" {
			slug = args.OwnerID
		}
		b, err := s.discord.EnsureChannel(ctx, ownerType, ownerID, slug, s.publicURL)
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(b)
	})

	type pageArgs struct {
		TicketKey string `json:"ticket_key" jsonschema:"Ticket key"`
		Kind      string `json:"kind" jsonschema:"grant | blocker | review"`
		Summary   string `json:"summary" jsonschema:"Why operator attention is needed"`
		URL       string `json:"url,omitempty" jsonschema:"Optional grants.shamrock.systems approval link"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "page_operator",
		Description: "Ping the operator in the ticket's Discord channel (e.g. with a grants.shamrock.systems link), subject to role cooldown.",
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
		binding, _, _, _ := s.store.ResolveChannelForTicket(ctx, t)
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
			msg, err := s.discord.PostToChannel(ctx, binding, model.OwnerTicket, t.ID, &pid, c.Role.Name, "", display, c.Principal.TrustTier, body, true, emb)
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
			"defer the ticket then, don't lower tier_min. Refuses a ticket that already has an active run.",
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
		var ticketID, bindingID *string
		if args.TicketKey != "" {
			t, err := s.store.GetTicketByKey(ctx, args.TicketKey)
			if err != nil {
				return errResult("ticket not found")
			}
			if t.ActiveRunCount > 0 {
				return errResult(fmt.Sprintf("%s already has %d active run(s); wait for it to finish", t.Key, t.ActiveRunCount))
			}
			ticketID = &t.ID
			if b, _, _, err := s.store.ResolveChannelForTicket(ctx, t); err == nil {
				bindingID = &b.ID
			}
		} else if b, err := s.store.GetActiveBinding(ctx, model.OwnerProject, proj.ID); err == nil {
			bindingID = &b.ID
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
			BindingID:              bindingID,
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
			"a run that stops without it is nudged and then closed as unreported. It posts your summary to the ticket thread, " +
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
			return errResult(fmt.Sprintf("run %s already ended (status %s); nothing more to do, stop here", shortID(run.ID), run.Status))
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
			"triage, stale_reviews (PRs waiting too long for a review), changes_requested (a review asked for changes), ready (free to dispatch), " +
			"unreported (runs that ended without reporting or failed), in_flight (active runs). Leased tickets and tickets with active runs are left out.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args projectArgs) (*sdkmcp.CallToolResult, any, error) {
		if _, err := requireCaller(ctx); err != nil {
			return errResult(err.Error())
		}
		stale := s.ReviewStaleAfter
		if stale <= 0 {
			stale = 24 * time.Hour
		}
		b, err := orchestration.BuildBrief(ctx, s.store, args.Project, stale, time.Now())
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(b)
	})

	type clarifyArgs struct {
		Key       string   `json:"key" jsonschema:"Ticket key"`
		Questions []string `json:"questions" jsonschema:"1 to 5 specific questions, each answerable in a line or two, each saying why it matters"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name: "request_clarification",
		Description: "Ask the operator about a ticket whose requirements are unclear: posts numbered questions to its thread, pings the operator, " +
			"and labels it needs-info so no run picks it up until they answer (the brief lists it under answered then).",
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
		var qs []string
		for _, q := range args.Questions {
			if q = strings.TrimSpace(q); q != "" {
				qs = append(qs, q)
			}
		}
		if len(qs) == 0 || len(qs) > 5 {
			return errResult("give 1 to 5 questions")
		}
		var body strings.Builder
		fmt.Fprintf(&body, "**Questions about %s** before any work starts:\n", t.Key)
		for i, q := range qs {
			fmt.Fprintf(&body, "%d. %s\n", i+1, q)
		}
		body.WriteString("Reply in this thread; the next orchestrator pass folds the answers into the ticket.")
		labels := append([]string{}, t.Labels...)
		if !containsStr(labels, orchestration.LabelNeedsInfo) {
			labels = append(labels, orchestration.LabelNeedsInfo)
		}
		pid := c.Principal.ID
		if _, err := s.store.UpdateTicket(ctx, t.ID, store.UpdateTicketParams{Labels: labels, HasLabels: true}, &pid, c.Role.Name); err != nil {
			return errResult(err.Error())
		}
		ping, _ := s.store.CheckAndTouchPingCooldown(ctx, t.ID, c.Role.Name, time.Duration(c.Role.PingCooldownSeconds)*time.Second)
		binding, _, _, _ := s.store.ResolveChannelForTicket(ctx, t)
		display := fmt.Sprintf("%s [%s]", c.Principal.DisplayName, c.Role.Name)
		if s.discord != nil {
			if _, err := s.discord.PostToChannel(ctx, binding, model.OwnerTicket, t.ID, &pid, c.Role.Name, model.RunIDFromSessionRef(c.SessionRef), display, c.Principal.TrustTier, body.String(), ping, nil); err != nil {
				return errResult(err.Error())
			}
		} else if _, err := s.store.AppendMessage(ctx, model.ChannelMessage{
			OwnerType: model.OwnerTicket, OwnerID: t.ID, Source: "mcp", ActorPrincipalID: &pid,
			AssumedRole: c.Role.Name, AuthorDisplay: display, TrustTier: c.Principal.TrustTier, Content: body.String(),
		}); err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{"ticket": t.Key, "questions": len(qs), "operator_pinged": ping, "label": orchestration.LabelNeedsInfo})
	})

	type reviewArgs struct {
		Key string `json:"key" jsonschema:"Ticket key of a ticket in review with a PR"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name: "dispatch_review",
		Description: "Queue a review of a ticket's pull request by the strongest model with budget at or above the reviewer tier. " +
			"The reviewer reads the PR in a checkout of its head, comments on it with gh (never approving or merging), and reports a verdict, " +
			"which labels the ticket (review-approved) or sends it back to ready (changes-requested).",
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
		var bindingID *string
		if b, _, _, err := s.store.ResolveChannelForTicket(ctx, t); err == nil {
			bindingID = &b.ID
		}
		pid := c.Principal.ID
		run, err := s.store.CreateRun(ctx, model.AgentRun{
			ProjectID:              proj.ID,
			TicketID:               &t.ID,
			BindingID:              bindingID,
			RequestedByPrincipalID: &pid,
			AssumedRole:            "reviewer",
			Backend:                choice.Backend,
			Prompt:                 orchestration.ReviewPrompt(t, n),
			Status:                 model.RunQueued,
			ModelNote:              choice.Note,
			ParentRunID:            parent,
		})
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{"run_id": run.ID, "ticket": t.Key, "pr": t.PRURL, "model": choice.ModelID, "tier": choice.Tier, "why": choice.Note})
	})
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

func (s *Server) resolveMessageTarget(ctx context.Context, rawType, rawID string) (model.ChannelOwnerType, string, string, model.ChannelBinding, error) {
	switch model.ChannelOwnerType(rawType) {
	case model.OwnerProject:
		proj, err := s.store.GetProjectBySlug(ctx, rawID)
		if err != nil {
			return "", "", "", model.ChannelBinding{}, fmt.Errorf("project %q not found", rawID)
		}
		b, _ := s.store.GetActiveBinding(ctx, model.OwnerProject, proj.ID)
		return model.OwnerProject, proj.ID, proj.Slug, b, nil
	case model.OwnerEpic:
		ep, err := s.store.GetEpic(ctx, rawID)
		if err != nil {
			return "", "", "", model.ChannelBinding{}, fmt.Errorf("epic %q not found", rawID)
		}
		var slug string
		_ = s.store.Pool().QueryRow(ctx, `SELECT slug FROM projects WHERE id = $1`, ep.ProjectID).Scan(&slug)
		b, err := s.store.GetActiveBinding(ctx, model.OwnerEpic, ep.ID)
		if err != nil {
			b, _ = s.store.GetActiveBinding(ctx, model.OwnerProject, ep.ProjectID)
		}
		return model.OwnerEpic, ep.ID, slug, b, nil
	case model.OwnerTicket:
		t, err := s.store.GetTicketByKey(ctx, rawID)
		if err != nil {
			return "", "", "", model.ChannelBinding{}, fmt.Errorf("ticket %q not found", rawID)
		}
		b, _, _, _ := s.store.ResolveChannelForTicket(ctx, t)
		return model.OwnerTicket, t.ID, t.ProjectSlug, b, nil
	default:
		return "", "", "", model.ChannelBinding{}, fmt.Errorf("invalid target_type %q (expected project, epic, or ticket)", rawType)
	}
}

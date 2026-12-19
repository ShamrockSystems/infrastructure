package mcp

// MCP tools that read and change tickets.

import (
	"context"
	"errors"
	"fmt"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

// registerTicketTools registers the ticket tools: get, create, update,
// parent and dependency links, transition, claim and release.
func (s *Server) registerTicketTools() {
	type keyArgs struct {
		Key string `json:"key" jsonschema:"Ticket key, e.g. INFRA-42"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "get_ticket",
		Description: "Get full ticket details, relations (parent, subtasks, blocked_by, blocks, dependency_blocked), lease status, active runs (each with activity_line and activity_at), audit events, and recent messages from its ticket thread. For tickets labelled ci-main it also returns a read-only derived ci section: the project/branch main-CI state (state, why, head_sha, red_since, last_green_sha, stuck_since, unknown_reason) and each CI-Fingerprint line's status (failing/covered/cleared, current head sha, age), computed on read from ci_status/ci_failures; the ticket body keeps the static evidence.",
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
		Description: "Add a hard-blocking dependency: ticket_key cannot be dispatched or moved forward until blocker_key is done or wontfix. Refuses cycles, self-links, cross-project blockers and edits to closed tickets; adding an existing edge is idempotent.",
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
			if msg := dependencyBlockedMessage(t); msg != "" {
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
}

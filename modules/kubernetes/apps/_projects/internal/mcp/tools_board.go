package mcp

// MCP tools that read the board.

import (
	"context"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

// registerBoardTools registers the read-only board views: whoami,
// list_projects, get_board, search_tickets and list_events.
func (s *Server) registerBoardTools() {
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
		Description: "Get a compact Kanban summary for a project (epics + ticket keys, statuses, labels, leases, active run counts, parent keys, subtask progress and dependency-blocked state with blocker keys, plus each ticket's blocked_by entries, and each open PR's stored number, head/base SHA, draft, mergeable state and GitHub labels).",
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
			}
			columns[t.Status] = append(columns[t.Status], summary)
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
}

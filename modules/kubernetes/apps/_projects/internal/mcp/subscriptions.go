package mcp

import (
	"context"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"shamrock.systems/projects/internal/store"
)

func (s *Server) registerSubscriptionTools() {
	type listSubscriptionsArgs struct {
		Project string `json:"project,omitempty" jsonschema:"Optional project slug filter"`
		Run     string `json:"run,omitempty" jsonschema:"Optional run ID filter"`
		Ticket  string `json:"ticket,omitempty" jsonschema:"Optional ticket key filter (e.g. INFRA-37)"`
		Status  string `json:"status,omitempty" jsonschema:"Optional status filter: open | fired | cancelled | expired"`
		Limit   int    `json:"limit,omitempty" jsonschema:"Max subscriptions to return (default 100, max 500)"`
	}
	sdkmcp.AddTool(s.sdk, &sdkmcp.Tool{
		Name:        "list_subscriptions",
		Description: "List durable event subscriptions (run waits, orchestration triggers and server-side rules) in the session's project scope, newest first. Filter by project, run, ticket key or status; shows each subscription's filter, where expression, note, expiry and match state.",
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, args listSubscriptionsArgs) (*sdkmcp.CallToolResult, any, error) {
		c, err := requireCaller(ctx)
		if err != nil {
			return errResult(err.Error())
		}
		subs, err := s.store.ListSubscriptions(ctx, store.ListSubscriptionsFilter{
			Scope:     c.ProjectScope,
			Project:   args.Project,
			RunID:     args.Run,
			TicketKey: args.Ticket,
			Status:    args.Status,
			Limit:     args.Limit,
		})
		if err != nil {
			return errResult(err.Error())
		}
		return jsonResult(map[string]any{
			"subscriptions": subs,
			"count":         len(subs),
		})
	})
}

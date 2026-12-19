package mcp

// MCP tools for messages and pages.

import (
	"context"
	"fmt"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"shamrock.systems/projects/internal/discord"
	"shamrock.systems/projects/internal/model"
)

// registerMessageTools registers post_message, read_messages and
// page_operator.
func (s *Server) registerMessageTools() {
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
		Description: "Page the operator when they need to know or act (a grant to approve, a broken main, a run that can't continue): posts to the ticket's thread and pings them from the board channel. No cooldown; an identical page on the same ticket within 24h is not re-sent. For a decision, use request_clarification.",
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
		pid := c.Principal.ID
		display := fmt.Sprintf("%s [%s]", c.Principal.DisplayName, c.Role.Name)
		body := fmt.Sprintf("[%s · %s] %s", t.Key, args.Kind, args.Summary)
		if s.pagedRecently(ctx, t, body) {
			return jsonResult(map[string]any{"paged": false, "why": "the same page is already on this ticket from the last 24h"})
		}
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
			msg, err := s.discord.Post(ctx, discord.PostTarget{OwnerType: model.OwnerTicket, OwnerID: t.ID}, &pid, c.Role.Name, "", display, c.Principal.TrustTier, body, false, emb)
			if err != nil {
				return errResult(err.Error())
			}
			s.pageBoard(ctx, t, "📣", fmt.Sprintf("(%s): %s", args.Kind, args.Summary))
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
}

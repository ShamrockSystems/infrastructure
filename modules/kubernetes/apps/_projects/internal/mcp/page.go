package mcp

// Operator pages: no cooldown; the ask goes to the ticket's thread unpinged
// and lifecycle.PageBoard pings from the board channel. Only an identical
// page on the same ticket within pageDedupWindow is not sent again.

import (
	"context"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
)

// pageDedupWindow is how long an identical page on the same ticket is not
// sent again.
const pageDedupWindow = 24 * time.Hour

// pageBoard pings the operator from the board channel about t.
func (s *Server) pageBoard(ctx context.Context, t model.Ticket, icon, what string) {
	if s.lifecycle != nil {
		s.lifecycle.PageBoard(ctx, t, icon, what)
	}
}

// pagedRecently reports whether the ticket's thread already holds body,
// posted within pageDedupWindow.
func (s *Server) pagedRecently(ctx context.Context, t model.Ticket, body string) bool {
	msgs, err := s.store.ListMessages(ctx, model.OwnerTicket, t.ID, 50)
	if err != nil {
		return false
	}
	cutoff := time.Now().Add(-pageDedupWindow)
	for _, m := range msgs {
		if m.DeletedAt == nil && m.CreatedAt.After(cutoff) && strings.TrimSpace(m.Content) == strings.TrimSpace(body) {
			return true
		}
	}
	return false
}

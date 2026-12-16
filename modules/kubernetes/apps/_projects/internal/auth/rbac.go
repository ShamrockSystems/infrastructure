package auth

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"shamrock.systems/projects/internal/model"
)

type ctxKey struct{}

// Caller represents an authenticated human or scoped STS agent session.
type Caller struct {
	Principal    model.Principal
	Role         model.VirtualRole
	STSSessionID string
	ProjectScope []string // empty = all projects allowed by role binding
	SessionRef   string
}

func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, ctxKey{}, c)
}

func CallerFromContext(ctx context.Context) (Caller, bool) {
	c, ok := ctx.Value(ctxKey{}).(Caller)
	return c, ok
}

func (c Caller) HasCap(cap string) bool {
	return slices.Contains(c.Role.Capabilities, cap)
}

func (c Caller) AllowsProject(projectSlug string) bool {
	if len(c.ProjectScope) == 0 {
		return true
	}
	return slices.Contains(c.ProjectScope, projectSlug)
}

func (c Caller) RequireCap(cap string, projectSlug string) error {
	if !c.HasCap(cap) {
		return fmt.Errorf("role %q lacks capability %q", c.Role.Name, cap)
	}
	if projectSlug != "" && !c.AllowsProject(projectSlug) {
		return fmt.Errorf("session is not scoped to project %q", projectSlug)
	}
	return nil
}

func (c Caller) ValidateCreateTicket(projectSlug string, status model.TicketStatus) error {
	if err := c.RequireCap(model.CapTicketCreate, projectSlug); err != nil {
		return err
	}
	if !model.ValidStatus(status) {
		return fmt.Errorf("invalid status %q", status)
	}
	if !slices.Contains(c.Role.AllowedCreateStatuses, status) {
		return fmt.Errorf("role %q may not create tickets in status %q", c.Role.Name, status)
	}
	return nil
}

func (c Caller) ValidateEditTicket(projectSlug string, t model.Ticket) error {
	if err := c.RequireCap(model.CapTicketEdit, projectSlug); err != nil {
		return err
	}
	if c.Role.RequireSwarmEligible && !slices.Contains(t.Labels, "swarm-eligible") {
		return fmt.Errorf("role %q may only edit tickets labeled swarm-eligible", c.Role.Name)
	}
	return nil
}

func (c Caller) ValidateClaimTicket(projectSlug string, t model.Ticket) error {
	if err := c.RequireCap(model.CapTicketClaim, projectSlug); err != nil {
		return err
	}
	if c.Role.RequireSwarmEligible && !slices.Contains(t.Labels, "swarm-eligible") {
		return fmt.Errorf("role %q may only claim tickets labeled swarm-eligible", c.Role.Name)
	}
	return nil
}

func (c Caller) ValidateTransition(projectSlug string, t model.Ticket, to model.TicketStatus, prURL string) error {
	if err := c.RequireCap(model.CapTicketTransition, projectSlug); err != nil {
		return err
	}
	if !model.ValidStatus(to) {
		return fmt.Errorf("invalid target status %q", to)
	}
	if to == model.StatusDone && !c.HasCap(model.CapTicketCloseDone) {
		return fmt.Errorf("role %q cannot mark tickets done", c.Role.Name)
	}
	if c.Role.RequireSwarmEligible && !slices.Contains(t.Labels, "swarm-eligible") {
		return fmt.Errorf("role %q may only transition tickets labeled swarm-eligible", c.Role.Name)
	}
	if to == model.StatusInReview && c.Role.RequirePRForReview && prURL == "" && t.PRURL == "" {
		return errors.New("pr_url is required to move a ticket to in_review")
	}
	allowed := false
	for _, rule := range c.Role.AllowedTransitions {
		if rule.From == t.Status && rule.To == to {
			allowed = true
			break
		}
	}
	if !allowed {
		return fmt.Errorf("role %q cannot transition ticket from %q to %q", c.Role.Name, t.Status, to)
	}
	return nil
}

// Package orchestration prepares an orchestrator pass: the brief (the board
// sorted by what needs doing, by rules rather than judgement, so the model
// only makes the calls that need one) and the prompts for orchestrator and
// review runs.
package orchestration

import (
	"context"
	"sort"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

// Labels with a meaning to the orchestrator. finish_run and the watchdog
// set the agent ones (internal/lifecycle); request_clarification sets
// needs-info.
const (
	LabelNeedsInfo        = "needs-info"
	LabelNeedsTriage      = "needs-triage"
	LabelAgentFailed      = "agent-failed"
	LabelAgentBlocked     = "agent-blocked"
	LabelChangesRequested = "changes-requested"
	LabelReviewApproved   = "review-approved"
	LabelSwarmEligible    = "swarm-eligible"
)

type Item struct {
	Key         string             `json:"key"`
	Title       string             `json:"title"`
	Status      model.TicketStatus `json:"status"`
	Priority    string             `json:"priority"`
	Labels      []string           `json:"labels,omitempty"`
	AgeHours    int                `json:"age_hours"`
	PRURL       string             `json:"pr_url,omitempty"`
	BodyChars   int                `json:"body_chars"`
	Foreign     bool               `json:"foreign,omitempty"`
	LastMessage string             `json:"last_message,omitempty"`
	Why         string             `json:"why,omitempty"`
}

type RunItem struct {
	RunID     string     `json:"run_id"`
	Ticket    string     `json:"ticket,omitempty"`
	Role      string     `json:"role"`
	Backend   string     `json:"backend"`
	Status    string     `json:"status"`
	Minutes   int        `json:"minutes"`
	WaitingOn string     `json:"waiting_on,omitempty"`
	WaitUntil *time.Time `json:"wait_until,omitempty"`
}

type Brief struct {
	Project          string    `json:"project"`
	GeneratedAt      time.Time `json:"generated_at"`
	ReviewStaleAfter string    `json:"review_stale_after"`
	Answered         []Item    `json:"answered"`
	AwaitingOperator []Item    `json:"awaiting_operator"`
	Triage           []Item    `json:"triage"`
	StaleReviews     []Item    `json:"stale_reviews"`
	ChangesRequested []Item    `json:"changes_requested"`
	Ready            []Item    `json:"ready"`
	Unreported       []Item    `json:"unreported"`
	InFlight         []RunItem `json:"in_flight"`
	Skipped          []Item    `json:"skipped,omitempty"`
}

func has(labels []string, l string) bool {
	for _, x := range labels {
		if x == l {
			return true
		}
	}
	return false
}

var priorityRank = map[string]int{"urgent": 0, "high": 1, "medium": 2, "low": 3}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// BuildBrief sorts a project's open tickets for an orchestrator pass.
func BuildBrief(ctx context.Context, st *store.Store, projectSlug string, reviewStaleAfter time.Duration, now time.Time) (Brief, error) {
	b := Brief{Project: projectSlug, GeneratedAt: now, ReviewStaleAfter: reviewStaleAfter.String()}
	tickets, err := st.ListTickets(ctx, projectSlug, "", "", "", false)
	if err != nil {
		return b, err
	}
	sort.SliceStable(tickets, func(i, j int) bool {
		pi, pj := priorityRank[tickets[i].Priority], priorityRank[tickets[j].Priority]
		if pi != pj {
			return pi < pj
		}
		return tickets[i].CreatedAt.Before(tickets[j].CreatedAt)
	})

	for _, t := range tickets {
		it := Item{
			Key: t.Key, Title: t.Title, Status: t.Status, Priority: t.Priority, Labels: t.Labels,
			AgeHours: int(now.Sub(t.CreatedAt).Hours()), PRURL: t.PRURL, BodyChars: len(t.BodyMD),
			Foreign: t.SourceTrust == model.TrustForeign,
		}
		if t.ActiveRunCount > 0 || t.Lease != nil {
			continue // in flight; listed below
		}
		if it.Foreign && !has(t.Labels, LabelSwarmEligible) {
			it.Why = "foreign ticket without " + LabelSwarmEligible
			b.Skipped = append(b.Skipped, it)
			continue
		}

		if has(t.Labels, LabelNeedsInfo) {
			msgs, _ := st.ListMessages(ctx, model.OwnerTicket, t.ID, 1)
			if len(msgs) > 0 {
				it.LastMessage = clip(msgs[len(msgs)-1].AuthorDisplay+": "+msgs[len(msgs)-1].Content, 400)
			}
			if len(msgs) > 0 && msgs[len(msgs)-1].TrustTier == model.TrustOperator {
				it.Why = "the operator replied last"
				b.Answered = append(b.Answered, it)
			} else {
				it.Why = "waiting for the operator's answer; leave it"
				b.AwaitingOperator = append(b.AwaitingOperator, it)
			}
			continue
		}

		switch t.Status {
		case model.StatusTriage:
			b.Triage = append(b.Triage, it)
		case model.StatusReady:
			if has(t.Labels, LabelChangesRequested) {
				it.Why = "a review asked for changes"
				b.ChangesRequested = append(b.ChangesRequested, it)
			} else {
				b.Ready = append(b.Ready, it)
			}
		case model.StatusInReview:
			if t.PRURL == "" || has(t.Labels, LabelReviewApproved) {
				continue
			}
			since := t.UpdatedAt
			if at, err := st.LastTransitionTo(ctx, t.ID, model.StatusInReview); err == nil && at != nil {
				since = *at
			}
			if now.Sub(since) < reviewStaleAfter {
				continue
			}
			if last, err := st.LastRunAt(ctx, t.ID, "reviewer"); err == nil && last != nil && last.After(since) {
				continue // reviewed since it last came into review
			}
			it.Why = "in review for " + now.Sub(since).Round(time.Hour).String() + " without a review"
			b.StaleReviews = append(b.StaleReviews, it)
		case model.StatusBlocked:
			for _, l := range []string{LabelAgentFailed, LabelAgentBlocked, LabelNeedsTriage} {
				if has(t.Labels, l) {
					msgs, _ := st.ListMessages(ctx, model.OwnerTicket, t.ID, 1)
					if len(msgs) > 0 {
						it.LastMessage = clip(msgs[len(msgs)-1].Content, 600)
					}
					// An agent-blocked or agent-failed ticket is waiting on
					// the operator; a reply from the operator is its answer,
					// just like a needs-info ticket.
					if l != LabelNeedsTriage && len(msgs) > 0 && msgs[len(msgs)-1].TrustTier == model.TrustOperator {
						it.Why = "the operator replied last"
						b.Answered = append(b.Answered, it)
						break
					}
					it.Why = "last run: " + l
					b.Unreported = append(b.Unreported, it)
					break
				}
			}
		}
	}

	runs, err := st.ListRuns(ctx, projectSlug, true, 50)
	if err != nil {
		return b, err
	}
	for _, r := range runs {
		started := r.CreatedAt
		if r.StartedAt != nil {
			started = *r.StartedAt
		}
		b.InFlight = append(b.InFlight, RunItem{
			RunID: r.ID, Ticket: r.TicketKey, Role: r.AssumedRole, Backend: r.Backend,
			Status: string(r.Status), Minutes: int(now.Sub(started).Minutes()),
			WaitingOn: r.WaitingOn, WaitUntil: r.WaitUntil,
		})
	}
	return b, nil
}

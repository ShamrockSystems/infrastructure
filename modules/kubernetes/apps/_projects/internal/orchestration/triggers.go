package orchestration

import (
	"context"
	"fmt"
	"strings"
	"time"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

// Trigger subscription notes and the event set from the INFRA-37 plan
// (part 2): a reactive project gets one recurring trigger subscription per
// entry. The note identifies the trigger for reconciliation and the action's
// extra eligibility checks (loop guard applies to all of them).
const (
	TriggerNotePrefix = "orchestration:trigger:"

	TriggerTicketCreated   = TriggerNotePrefix + "ticket_created"
	TriggerRunEnded        = TriggerNotePrefix + "run_ended"
	TriggerOperatorMessage = TriggerNotePrefix + "operator_message"
	TriggerReviewVerdict   = TriggerNotePrefix + "review_verdict"
	TriggerPRClosed        = TriggerNotePrefix + "pr_closed"
	TriggerCapacityChanged = TriggerNotePrefix + "capacity_changed"
)

// triggerDuration is deliberately long: these are server-side subscriptions
// that stay open (recurring) for the life of the project's reactive mode and
// are cancelled when it leaves it.
const triggerDuration = 100 * 365 * 24 * time.Hour

// TriggerSpec is one server-side orchestration trigger subscription.
type TriggerSpec struct {
	Note   string
	Filter subscriptions.Filter
	Where  string
}

// TriggerSpecs returns the orchestration event set from INFRA-37 part 2 for
// a project:
//   - ticket.created in triage;
//   - run.finished (any outcome) and run.abandoned;
//   - an operator message.posted on a needs-info/blocked ticket or the
//     project board channel;
//   - a review verdict (github.pull_request_review.submitted; reviewer run
//     finishes also arrive as run.finished);
//   - github.pull_request.closed;
//   - capacity.changed (the action only keeps it when a tier gained budget
//     and a pass was capacity-deferred).
func TriggerSpecs(projectSlug string) []TriggerSpec {
	return []TriggerSpec{
		{
			Note: TriggerTicketCreated,
			Filter: subscriptions.Filter{
				Types:   []string{events.TypeTicketCreated},
				Project: projectSlug,
				Source:  events.SourceProjects,
			},
			Where: "event.data.status == 'triage'",
		},
		{
			Note: TriggerRunEnded,
			Filter: subscriptions.Filter{
				Types:   []string{events.TypeRunFinished, events.TypeRunAbandoned},
				Project: projectSlug,
				Source:  events.SourceProjects,
			},
		},
		{
			Note: TriggerOperatorMessage,
			Filter: subscriptions.Filter{
				Types:    []string{events.TypeMessagePosted},
				Project:  projectSlug,
				Source:   events.SourceProjects,
				MinTrust: model.TrustOperator,
			},
			Where: "event.data.owner == 'project' || event.data.owner == 'ticket'",
		},
		{
			Note: TriggerReviewVerdict,
			Filter: subscriptions.Filter{
				Types:   []string{events.TypeGithubPullRequestReviewSubmitted},
				Project: projectSlug,
				Source:  events.SourceGitHub,
			},
		},
		{
			Note: TriggerPRClosed,
			Filter: subscriptions.Filter{
				Types:   []string{events.TypeGithubPullRequestClosed},
				Project: projectSlug,
				Source:  events.SourceGitHub,
			},
		},
		{
			Note: TriggerCapacityChanged,
			Filter: subscriptions.Filter{
				Types:   []string{events.TypeCapacityChanged},
				Project: projectSlug,
				Source:  events.SourceProjects,
			},
		},
	}
}

// SyncProjectTriggers reconciles a project's open orchestration trigger
// subscriptions with its mode: reactive and resident projects get the full
// recurring set (created from the latest event seq, so enabling the mode
// does not replay old history), scheduled or archived projects lose them and
// their pending agenda. Resident keeps the triggers as the fallback path if
// its long-lived run dies. It is idempotent and safe to call on startup and
// after a settings change.
func SyncProjectTriggers(ctx context.Context, st *store.Store, proj model.Project, now time.Time) error {
	subs, err := st.ListSubscriptions(ctx, store.ListSubscriptionsFilter{
		Project: proj.Slug,
		Status:  subscriptions.StatusOpen,
		Limit:   store.MaxSubscriptionLimit,
	})
	if err != nil {
		return err
	}
	open := make(map[string]int)
	for _, sub := range subs {
		if sub.OwnerKind != subscriptions.OwnerTrigger || !strings.HasPrefix(sub.Note, TriggerNotePrefix) {
			continue
		}
		open[sub.Note]++
	}

	reactive := (proj.OrchestrationMode == model.OrchestrationModeReactive || proj.OrchestrationMode == model.OrchestrationModeResident) && proj.ArchivedAt == nil
	wanted := map[string]bool{}
	if reactive {
		latest, err := st.LatestEventSeq(ctx, proj.ID)
		if err != nil {
			return err
		}
		for _, spec := range TriggerSpecs(proj.Slug) {
			wanted[spec.Note] = true
			if open[spec.Note] > 0 {
				continue
			}
			// New triggers start at the current end of the log, so enabling
			// reactive mode only reacts to events from here on.
			if _, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
				ProjectID: proj.ID,
				OwnerKind: subscriptions.OwnerTrigger,
				Filter:    spec.Filter,
				WhereExpr: spec.Where,
				AfterSeq:  latest,
				ExpiresAt: now.Add(triggerDuration),
				Note:      spec.Note,
				Recurring: true,
			}); err != nil {
				return fmt.Errorf("create %s: %w", spec.Note, err)
			}
		}
	} else if err := st.DeleteOrchestrationPending(ctx, proj.ID); err != nil {
		return err
	}

	for _, sub := range subs {
		if sub.OwnerKind != subscriptions.OwnerTrigger || !strings.HasPrefix(sub.Note, TriggerNotePrefix) {
			continue
		}
		if open[sub.Note] > 1 {
			// Drop duplicate open rows, keeping the first.
			open[sub.Note]--
			if err := st.CancelSubscription(ctx, sub.ID); err != nil && err != store.ErrConflict {
				return err
			}
			continue
		}
		if !wanted[sub.Note] {
			if err := st.CancelSubscription(ctx, sub.ID); err != nil && err != store.ErrConflict {
				return err
			}
		}
	}
	return nil
}

// SyncAllProjectTriggers reconciles every project (including archived ones,
// whose leftover triggers are cancelled).
func SyncAllProjectTriggers(ctx context.Context, st *store.Store, now time.Time) error {
	projects, err := st.ListProjects(ctx, true)
	if err != nil {
		return err
	}
	for _, proj := range projects {
		if err := SyncProjectTriggers(ctx, st, proj, now); err != nil {
			return fmt.Errorf("project %s: %w", proj.Slug, err)
		}
	}
	return nil
}

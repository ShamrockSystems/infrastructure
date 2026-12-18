package orchestration

import (
	"context"
	"fmt"
	"slices"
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
	// TriggerCIChanged wakes a pass on canonical main-CI state transitions
	// (INFRA-136): into failing, effects_failing or stuck, and into green
	// only when from was non-green. Raw github.check_run.*/check_suite.* and
	// push events never trigger passes; only the derived ci.main.changed
	// event does.
	TriggerCIChanged = TriggerNotePrefix + "ci_changed"
	// TriggerReviewLabel wakes a pass when the ticket's review-approved or
	// changes-requested label is added (INFRA-131): the orchestrator marks the
	// PR near-merge (ci:ready) on approval and removes the mark on changes.
	TriggerReviewLabel = TriggerNotePrefix + "review_label"
	// TriggerPRMergeability (INFRA-77, part E of INFRA-70): the runner's PR
	// probe found a ticket's PR became (or stopped being) CONFLICTING, or its
	// conflicting files changed. The store only emits the event on such a
	// change, so it needs no where; coalescing still caps it at one pass per
	// window however many PRs a merge to main breaks.
	TriggerPRMergeability = TriggerNotePrefix + "pr_mergeability"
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

// TriggerSpecs returns the orchestration event set for a project: the
// INFRA-37 part 2 set plus the INFRA-131 near-merge/refresh wakes:
//   - ticket.created in triage;
//   - run.finished (any outcome) and run.abandoned;
//   - an operator message.posted on a needs-info/blocked ticket or the
//     project board channel;
//   - an internal/operator review verdict
//     (github.pull_request_review.submitted; foreign public reviewers cannot
//     wake passes; reviewer run finishes also arrive as run.finished);
//   - github.pull_request.closed;
//   - capacity.changed (the action only keeps it when a tier gained budget
//     and a pass was capacity-deferred);
//   - ci.main.changed into an actionable state (failing, effects_failing,
//     stuck, or green from a non-green state), never raw check/push events;
//   - ticket.updated adding review-approved or changes-requested, so the
//     orchestrator marks the PR ci:ready or removes the mark promptly;
//   - github.pull_request.mergeability, the probe's synthetic event
//     (INFRA-77), so a conflict found after a merge starts a pass.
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
				Types:    []string{events.TypeGithubPullRequestReviewSubmitted},
				Project:  projectSlug,
				Source:   events.SourceGitHub,
				MinTrust: model.TrustInternal,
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
		{
			Note: TriggerCIChanged,
			Filter: subscriptions.Filter{
				Types:   []string{events.TypeCIMainChanged},
				Project: projectSlug,
				Source:  events.SourceProjects,
			},
			Where: "(event.data.to in ['failing', 'effects_failing', 'stuck']) || (event.data.to == 'green' && event.data.from != 'green')",
		},
		{
			Note: TriggerReviewLabel,
			Filter: subscriptions.Filter{
				Types:    []string{events.TypeTicketUpdated},
				Project:  projectSlug,
				Source:   events.SourceProjects,
				MinTrust: model.TrustInternal,
			},
			Where: "has(event.data.labels_added) && ('review-approved' in event.data.labels_added || 'changes-requested' in event.data.labels_added)",
		},
		{
			Note: TriggerPRMergeability,
			Filter: subscriptions.Filter{
				Types:   []string{events.TypeGithubPullRequestMergeability},
				Project: projectSlug,
				Source:  events.SourceGitHub,
			},
		},
	}
}

// subscriptionMatchesSpec reports whether sub already carries filter and
// where exactly. Normalized filters are compared field by field so a filter
// change (for example adding a MinTrust floor to review verdicts) is detected
// and reconciled.
func subscriptionMatchesSpec(sub subscriptions.Subscription, filter subscriptions.Filter, where string) bool {
	if strings.TrimSpace(sub.WhereExpr) != strings.TrimSpace(where) {
		return false
	}
	got, want := sub.Filter.Normalize(), filter.Normalize()
	return slices.Equal(got.Types, want.Types) &&
		got.Project == want.Project && got.Ticket == want.Ticket &&
		got.Subject == want.Subject && got.Source == want.Source &&
		got.MinTrust == want.MinTrust
}

// triggerSpecMatches reports whether an open trigger subscription already
// carries spec's exact note, filter and where expression.
func triggerSpecMatches(sub subscriptions.Subscription, spec TriggerSpec) bool {
	if sub.Note != spec.Note {
		return false
	}
	return subscriptionMatchesSpec(sub, spec.Filter, spec.Where)
}

// SyncProjectTriggers reconciles a project's open orchestration trigger
// subscriptions with its mode: reactive and resident projects get the full
// recurring set, scheduled or archived projects lose them and their pending
// agenda. Resident keeps the triggers as the fallback path if its long-lived
// run dies.
//
// Reconciliation replaces an open trigger whose filter or where expression
// changed (INFRA-131): an old review_verdict subscription without the
// MinTrust floor is cancelled and recreated with the current spec at the
// latest event seq, so existing reactive projects pick up filter changes on
// startup instead of silently keeping the old filter. Unchanged triggers are
// left untouched (same subscription id and cursor); duplicate rows and notes
// no longer in TriggerSpecs are cancelled. New triggers start at the current
// end of the log, so enabling reactive mode or upgrading does not replay old
// history. It is idempotent and safe to call on startup and after a settings
// change.
func SyncProjectTriggers(ctx context.Context, st *store.Store, proj model.Project, now time.Time) error {
	subs, err := st.ListSubscriptions(ctx, store.ListSubscriptionsFilter{
		Project: proj.Slug,
		Status:  subscriptions.StatusOpen,
		Limit:   store.MaxSubscriptionLimit,
	})
	if err != nil {
		return err
	}
	open := make(map[string][]subscriptions.Subscription)
	for _, sub := range subs {
		if sub.OwnerKind != subscriptions.OwnerTrigger || !strings.HasPrefix(sub.Note, TriggerNotePrefix) {
			continue
		}
		open[sub.Note] = append(open[sub.Note], sub)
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
			existing := open[spec.Note]
			matched := false
			for _, sub := range existing {
				if !matched && triggerSpecMatches(sub, spec) {
					matched = true
					continue
				}
				// Changed filter/where or a duplicate: drop it and recreate
				// below when no matching subscription remains.
				if err := st.CancelSubscription(ctx, sub.ID); err != nil && err != store.ErrConflict {
					return err
				}
			}
			if matched {
				continue
			}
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
		if wanted[sub.Note] {
			continue // kept, or already replaced above
		}
		if err := st.CancelSubscription(ctx, sub.ID); err != nil && err != store.ErrConflict {
			return err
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

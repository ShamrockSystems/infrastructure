package orchestration

// Server-side event rules (INFRA-62, sub-ticket L of INFRA-37).
//
// Some brief steps need no model at all: a rule is an ordinary recurring event
// subscription (INFRA-37-B) whose owner_kind is rule and whose matcher Action
// does the work directly inside the matcher transaction. Projects opt in per
// rule through projects.event_rules; SyncProjectRules reconciles one recurring
// rule subscription per enabled rule so the subscription, its filter and its
// match count are visible (and cancellable) in the subscriptions table beside
// run waits and orchestration triggers.
//
// The first rule is review_on_in_review: when a ticket with a pull request
// enters in_review it queues the same reviewer run dispatch_review would, with
// the same delta-review prompt when work happened since the last review. The
// rule only queues that review run; it never approves, merges, enqueues or
// arms anything. If the ticket already has an active run, is dependency
// blocked or no reviewer model has budget, the rule skips the event instead
// of retrying the whole matcher cursor; the orchestrator brief still lists
// stale in-review PRs.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/catalog"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
	"shamrock.systems/projects/internal/workspace"
)

const (
	// RuleNotePrefix identifies a rule subscription by note. The note is
	// also what the subscriptions UI shows as the rule.
	RuleNotePrefix = "rule:"

	// RuleReviewOnInReview queues a reviewer run when a ticket with a PR
	// enters in_review.
	RuleReviewOnInReview = model.EventRuleReviewOnInReview

	// RuleConflictFixOnConflict queues a conflict-fix run when the PR probe
	// finds a ticket's PR newly CONFLICTING.
	RuleConflictFixOnConflict = model.EventRuleConflictFixOnConflict
)

// RuleSpec is one server-side rule's recurring subscription.
type RuleSpec struct {
	Rule   string
	Note   string
	Filter subscriptions.Filter
	Where  string
}

// RuleNote returns the subscription note for rule.
func RuleNote(rule string) string { return RuleNotePrefix + rule }

// RuleFromNote parses a rule subscription note (rule:<id>).
func RuleFromNote(note string) (string, bool) {
	id, ok := strings.CutPrefix(strings.TrimSpace(note), RuleNotePrefix)
	if !ok || id == "" {
		return "", false
	}
	return id, true
}

func ruleSpecFor(projectSlug, rule string) (RuleSpec, bool) {
	switch rule {
	case RuleReviewOnInReview:
		return RuleSpec{
			Rule: rule,
			Note: RuleNote(rule),
			Filter: subscriptions.Filter{
				Types:   []string{events.TypeTicketTransitioned},
				Project: projectSlug,
				Source:  events.SourceProjects,
			},
			// TicketTransitionedData carries the ticket's PR URL after the
			// move, so a no-PR ticket never reaches the action. The Go guard
			// repeats the check in case the stored filter is old.
			Where: "event.data.from != 'in_review' && event.data.to == 'in_review' && has(event.data.pr_url) && event.data.pr_url != ''",
		}, true
	case RuleConflictFixOnConflict:
		return RuleSpec{
			Rule: rule,
			Note: RuleNote(rule),
			Filter: subscriptions.Filter{
				Types:   []string{events.TypeGithubPullRequestMergeability},
				Project: projectSlug,
				Source:  events.SourceGitHub,
			},
			// The probe emits on a change of mergeability or of the
			// conflicting files, so a PR still conflicting in the same
			// files after a failed attempt does not re-fire.
			Where: "event.data.mergeable == 'CONFLICTING'",
		}, true
	default:
		return RuleSpec{}, false
	}
}

// RuleSpecs returns the recurring subscriptions for projectSlug's enabled
// rules, in the order listed, dropping empty/duplicate/unknown entries.
func RuleSpecs(projectSlug string, enabled []string) []RuleSpec {
	out := []RuleSpec{}
	seen := map[string]bool{}
	for _, raw := range enabled {
		rule := strings.TrimSpace(raw)
		if rule == "" || seen[rule] {
			continue
		}
		seen[rule] = true
		if spec, ok := ruleSpecFor(projectSlug, rule); ok {
			out = append(out, spec)
		}
	}
	return out
}

// SyncProjectRules reconciles a project's open rule subscriptions with
// projects.event_rules: enabled rules on an active project get one recurring
// subscription starting at the current end of the log (so enabling never
// replays old transitions), changed filters are replaced, and disabled,
// unknown or archived projects' rule subscriptions are cancelled. It is
// idempotent and safe on startup and after a settings change.
func SyncProjectRules(ctx context.Context, st *store.Store, proj model.Project, now time.Time) error {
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
		if sub.OwnerKind != subscriptions.OwnerRule {
			continue
		}
		open[sub.Note] = append(open[sub.Note], sub)
	}

	wanted := map[string]bool{}
	if proj.ArchivedAt == nil {
		latest, err := st.LatestEventSeq(ctx, proj.ID)
		if err != nil {
			return err
		}
		for _, spec := range RuleSpecs(proj.Slug, proj.EventRules) {
			wanted[spec.Note] = true
			existing := open[spec.Note]
			matched := false
			for _, sub := range existing {
				if !matched && subscriptionMatchesSpec(sub, spec.Filter, spec.Where) {
					matched = true
					continue
				}
				if err := st.CancelSubscription(ctx, sub.ID); err != nil && err != store.ErrConflict {
					return err
				}
			}
			if matched {
				continue
			}
			if _, err := st.CreateSubscription(ctx, store.CreateSubscriptionParams{
				ProjectID: proj.ID,
				OwnerKind: subscriptions.OwnerRule,
				Filter:    spec.Filter,
				WhereExpr: spec.Where,
				AfterSeq:  latest,
				ExpiresAt: now.Add(triggerDuration),
				Note:      spec.Note,
				Recurring: true,
			}); err != nil {
				return fmt.Errorf("create rule %s: %w", spec.Rule, err)
			}
		}
	}
	for _, sub := range subs {
		if sub.OwnerKind != subscriptions.OwnerRule || wanted[sub.Note] {
			continue
		}
		if err := st.CancelSubscription(ctx, sub.ID); err != nil && err != store.ErrConflict {
			return err
		}
	}
	return nil
}

// SyncAllProjectRules reconciles every project (including archived ones,
// whose leftover rule subscriptions are cancelled).
func SyncAllProjectRules(ctx context.Context, st *store.Store, now time.Time) error {
	projects, err := st.ListProjects(ctx, true)
	if err != nil {
		return err
	}
	for _, proj := range projects {
		if err := SyncProjectRules(ctx, st, proj, now); err != nil {
			return fmt.Errorf("project %s: %w", proj.Slug, err)
		}
	}
	return nil
}

// RuleAction is the matcher Action for owner_kind=rule subscriptions. It runs
// inside the matcher transaction, so a failed rule action rolls back the
// event delivery and a skipped rule still records the delivery.
type RuleAction struct {
	Store *store.Store
	// Dispatch resolves the reviewer model (the dispatcher in production);
	// nil skips rule dispatch with a log.
	Dispatch PassResolver
}

// NewRuleAction builds the rule action for the server.
func NewRuleAction(st *store.Store, dp PassResolver) *RuleAction {
	return &RuleAction{Store: st, Dispatch: dp}
}

// Deliver implements subscriptions.Action.
func (a *RuleAction) Deliver(ctx context.Context, tx pgx.Tx, sub subscriptions.Subscription, ev events.Event) error {
	if sub.OwnerKind != subscriptions.OwnerRule {
		slog.Info("subscriptions: delivered", "subscription_id", sub.ID, "event_seq", ev.Seq, "event_type", ev.Type)
		return nil
	}
	rule, ok := RuleFromNote(sub.Note)
	if !ok {
		slog.Warn("rules: subscription note is not a rule", "subscription_id", sub.ID, "note", sub.Note)
		return nil
	}
	if a == nil || a.Store == nil {
		return errors.New("event rules: no store")
	}
	enabled, err := a.Store.ProjectHasEventRuleTx(ctx, tx, sub.ProjectID, rule)
	if err != nil {
		return err
	}
	if !enabled {
		slog.Info("rules: skipped event for disabled rule", "rule", rule, "subscription_id", sub.ID, "event_seq", ev.Seq)
		return nil
	}
	switch rule {
	case RuleReviewOnInReview:
		return a.deliverReviewOnInReview(ctx, tx, sub, ev)
	case RuleConflictFixOnConflict:
		return a.deliverConflictFix(ctx, tx, sub, ev)
	default:
		slog.Warn("rules: unknown rule ignored", "rule", rule, "subscription_id", sub.ID)
		return nil
	}
}

func (a *RuleAction) deliverReviewOnInReview(ctx context.Context, tx pgx.Tx, sub subscriptions.Subscription, ev events.Event) error {
	// Belt and braces: the subscription's CEL where already enforces both,
	// and the ticket row is re-checked under lock below.
	var d events.TicketTransitionedData
	if !decodeEventData(ev, &d) || d.From == model.StatusInReview || d.To != model.StatusInReview || strings.TrimSpace(d.PRURL) == "" {
		return nil
	}
	if ev.TicketID == "" {
		return nil
	}
	cand, ok, reason, err := a.Store.LockRuleReviewCandidateTx(ctx, tx, sub.ProjectID, ev.TicketID)
	if err != nil {
		return err
	}
	if !ok {
		slog.Info("rules: review skipped",
			"rule", RuleReviewOnInReview, "subscription_id", sub.ID, "event_seq", ev.Seq,
			"ticket_id", ev.TicketID, "reason", reason)
		return nil
	}
	if a.Dispatch == nil {
		slog.Warn("rules: review skipped: no dispatcher", "ticket", cand.Ticket.Key, "subscription_id", sub.ID)
		return nil
	}
	choice, err := a.Dispatch.Resolve(ctx, catalog.Request{Role: "reviewer"})
	if err != nil {
		if errors.Is(err, catalog.ErrNoCapacity) {
			slog.Info("rules: review skipped: no reviewer capacity",
				"ticket", cand.Ticket.Key, "subscription_id", sub.ID, "event_seq", ev.Seq)
		} else {
			slog.Warn("rules: review skipped: resolving reviewer model failed",
				"ticket", cand.Ticket.Key, "subscription_id", sub.ID, "err", err)
		}
		return nil
	}

	t := cand.Ticket
	prNumber := workspace.PRNumber(t.PRURL)
	if prNumber == "" {
		return nil
	}
	prompt := ReviewPrompt(t, prNumber)
	if delta, ok, err := DeltaReviewFor(ctx, a.Store, t, cand.PR); err != nil {
		slog.Warn("rules: delta review context unavailable; using base review prompt", "ticket", t.Key, "err", err)
	} else if ok {
		prompt = ReviewPrompt(t, prNumber, delta)
	}
	var head string
	if cand.PR != nil {
		head = cand.PR.HeadSHA
	}
	ticketID := t.ID
	run, err := a.Store.CreateRunTx(ctx, tx, model.AgentRun{
		ProjectID:     t.ProjectID,
		TicketID:      &ticketID,
		AssumedRole:   "reviewer",
		Backend:       choice.Backend,
		Prompt:        prompt,
		Status:        model.RunQueued,
		ModelNote:     choice.Note,
		ReviewHeadSHA: head,
	})
	if err != nil {
		var blocked *store.DependencyBlockedError
		if errors.As(err, &blocked) {
			slog.Info("rules: review skipped: dependency blocked", "ticket", t.Key, "why", blocked.Error())
			return nil
		}
		return err
	}
	slog.Info("rules: queued review run",
		"rule", RuleReviewOnInReview, "subscription_id", sub.ID, "event_seq", ev.Seq,
		"ticket", t.Key, "run_id", run.ID, "model", choice.ModelID)
	return nil
}

// deliverConflictFix queues the conflict fix dispatch_conflict_fix would, as
// soon as the probe sees the PR conflict. The orchestrator path waits out a
// settle period and then needs another pass to notice; the reactive trigger
// on this same event fired while the conflict was still hidden, so fixes
// took 27 minutes to 2.5 hours (survey, 2026-12-18). Waves of merges cost at most the attempt
// budget: a PR that becomes MERGEABLE again starts over, and a third
// conflict in a row goes to a human as before.
func (a *RuleAction) deliverConflictFix(ctx context.Context, tx pgx.Tx, sub subscriptions.Subscription, ev events.Event) error {
	var d events.PullRequestMergeabilityData
	if !decodeEventData(ev, &d) || d.Mergeable != string(model.MergeableConflicting) || ev.TicketID == "" {
		return nil
	}
	skip := func(why string) error {
		slog.Info("rules: conflict fix skipped",
			"rule", RuleConflictFixOnConflict, "subscription_id", sub.ID, "event_seq", ev.Seq,
			"ticket_id", ev.TicketID, "reason", why)
		return nil
	}
	cand, ok, reason, err := a.Store.RuleConflictCandidateTx(ctx, tx, sub.ProjectID, ev.TicketID)
	if err != nil {
		return err
	}
	if !ok {
		return skip(reason)
	}
	t := cand.Ticket
	plan, err := CheckConflictFix(t, cand.BaseBranch, cand.PR)
	if err != nil {
		// Manual refusals are already in the brief's conflicts_manual for
		// the operator; the rest wait for the orchestrator's next look.
		return skip(err.Error())
	}
	if len(t.BlockedBy) > 0 {
		return skip("blocked by unfinished dependencies")
	}
	if a.Dispatch == nil {
		return skip("no dispatcher")
	}
	choice, err := a.Dispatch.Resolve(ctx, catalog.Request{Role: "worker", TierMin: plan.TierMin, TierPref: plan.TierPref})
	if err != nil {
		if !errors.Is(err, catalog.ErrNoCapacity) {
			slog.Warn("rules: resolving conflict-fix model failed", "ticket", t.Key, "err", err)
		}
		return skip("no worker model at tier " + fmt.Sprint(plan.TierMin) + " has budget")
	}
	note := plan.Why
	if choice.Note != "" {
		note += "; " + choice.Note
	}
	pr := *cand.PR
	run, recorded, err := a.Store.CreateConflictFixRunTx(ctx, tx, model.AgentRun{
		ProjectID:   t.ProjectID,
		TicketID:    &t.ID,
		AssumedRole: "worker",
		Backend:     choice.Backend,
		Prompt:      ConflictPrompt(t, pr),
		Status:      model.RunQueued,
		ModelNote:   note,
	}, store.ConflictFixExpect{PRURL: pr.PRURL, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA, Attempts: pr.Attempts})
	if errors.Is(err, store.ErrConflict) {
		return skip(err.Error())
	}
	if err != nil {
		return err
	}
	slog.Info("rules: queued conflict fix",
		"rule", RuleConflictFixOnConflict, "subscription_id", sub.ID, "event_seq", ev.Seq,
		"ticket", t.Key, "run_id", run.ID, "attempt", recorded.Attempts, "model", choice.ModelID)
	return nil
}

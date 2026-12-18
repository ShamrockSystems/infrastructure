// Package lifecycle ends agent runs and applies what their outcome means for
// the ticket, the same way whichever side ends them: the agent itself
// (finish_run over MCP), the herdr runner's watchdog (an agent that went
// idle, exited or overran without reporting), or the stale-run sweeper here
// (a runner that stopped reporting at all).
//
// The ticket effects are fixed by the server, not by the agent's role rules:
// a worker can't move a ticket to in_review without a PR by itself, but a
// worker that delivered a written proposal (OutcomeDone) still needs the
// operator to look at it, so finishing puts it there. Labels say why a
// ticket stopped, so the orchestrator and the operator can find it:
// needs-info (a question for the operator), agent-blocked, agent-failed,
// needs-triage (the agent never said).
package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"shamrock.systems/projects/internal/ci"
	"shamrock.systems/projects/internal/discord"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/metrics"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

type Service struct {
	store   *store.Store
	discord discord.ChannelManager
	metrics *metrics.Metrics
}

func New(st *store.Store, dc discord.ChannelManager) *Service {
	return &Service{store: st, discord: dc}
}

// SetMetrics attaches Prometheus metrics to the lifecycle service.
func (s *Service) SetMetrics(m *metrics.Metrics) { s.metrics = m }

// Actor is who closes a run, for the audit trail and the message author.
type Actor struct {
	PrincipalID *string
	Role        string
	Display     string
	Trust       model.TrustTier
}

var systemActor = Actor{Role: "system", Display: "herdr-runner [watchdog]", Trust: model.TrustInternal}

// ciActor is the author of server-generated main-CI state notes (INFRA-136).
var ciActor = Actor{Role: "system", Display: "Projects", Trust: model.TrustInternal}

// ErrAlreadyClosed means the run had already ended (or reported) when a
// second closer arrived.
var ErrAlreadyClosed = errors.New("run already ended")

// ticketEffect is what an outcome does to a worker's ticket.
type ticketEffect struct {
	to    model.TicketStatus
	label string
}

// conflictFixFailure reports whether a conflict-fix run's outcome leaves its
// PR for a human: failed, blocked, or a run that never reported. These add
// merge-conflict-manual instead of the ordinary worker failure labels, since
// the ticket stays in_review and the ticket's own work did not fail.
func conflictFixFailure(o model.RunOutcome) bool {
	switch o {
	case model.OutcomeFailed, model.OutcomeBlocked, model.OutcomeUnreported:
		return true
	}
	return false
}

func effectFor(o model.RunOutcome) ticketEffect {
	switch o {
	case model.OutcomePROpened, model.OutcomeDone, model.OutcomeNoChange:
		return ticketEffect{to: model.StatusInReview}
	case model.OutcomeNeedsInfo:
		return ticketEffect{to: model.StatusBlocked, label: "needs-info"}
	case model.OutcomeBlocked:
		return ticketEffect{to: model.StatusBlocked, label: "agent-blocked"}
	case model.OutcomeFailed:
		return ticketEffect{to: model.StatusBlocked, label: "agent-failed"}
	default: // unreported
		return ticketEffect{to: model.StatusBlocked, label: "needs-triage"}
	}
}

// movableFrom are the statuses a worker's outcome may move a ticket out of.
// A ticket already in review or closed (by the operator, or a second run)
// keeps its status; the outcome is still recorded and posted.
func movableFrom(s model.TicketStatus) bool {
	switch s {
	case model.StatusTriage, model.StatusBacklog, model.StatusReady, model.StatusInProgress, model.StatusBlocked:
		return true
	}
	return false
}

// ValidPRURL accepts a GitHub pull request URL.
func ValidPRURL(u string) bool {
	return strings.HasPrefix(u, "https://github.com/") && strings.Contains(u, "/pull/")
}

// Finish records an agent's own report and applies it.
func (s *Service) Finish(ctx context.Context, run model.AgentRun, actor Actor, outcome model.RunOutcome, summary, prURL string, verdict model.ReviewVerdict) (model.AgentRun, string, error) {
	if !model.ValidAgentOutcome(outcome) {
		return model.AgentRun{}, "", fmt.Errorf("invalid outcome %q", outcome)
	}
	switch {
	case run.AssumedRole == "reviewer" && outcome == model.OutcomeDone:
		if verdict != model.VerdictApprove && verdict != model.VerdictChangesRequested && verdict != model.VerdictComment {
			return model.AgentRun{}, "", errors.New("a review run that finishes done needs verdict approve, changes_requested or comment")
		}
	case verdict != "" && run.AssumedRole != "reviewer":
		return model.AgentRun{}, "", errors.New("verdict is only for review runs")
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return model.AgentRun{}, "", errors.New("summary is required: say what you did, what is left, and anything the operator must decide")
	}
	prURL = strings.TrimSpace(prURL)
	if outcome == model.OutcomePROpened && !ValidPRURL(prURL) {
		return model.AgentRun{}, "", errors.New("pr_opened needs pr_url, a https://github.com/<owner>/<repo>/pull/<n> link")
	}
	if prURL != "" && !ValidPRURL(prURL) {
		return model.AgentRun{}, "", errors.New("pr_url must be a https://github.com/<owner>/<repo>/pull/<n> link")
	}
	var ticketNote string
	closed, err := s.store.CloseRunWithEffects(ctx, run.ID, model.RunFinished, outcome, summary, "", func(ctx context.Context, tx *store.Tx, closed model.AgentRun) error {
		var err error
		ticketNote, err = applyTicket(ctx, tx, closed, actor, outcome, summary, prURL, verdict)
		return err
	}, verdict)
	if errors.Is(err, store.ErrConflict) {
		return model.AgentRun{}, "", ErrAlreadyClosed
	}
	if err != nil {
		return model.AgentRun{}, "", err
	}
	s.metrics.RecordRunOutcome(string(outcome), closed.AssumedRole, string(model.RunFinished))

	var b strings.Builder
	head := string(outcome)
	if verdict != "" {
		head = "review " + string(verdict)
	}
	fmt.Fprintf(&b, "**Run finished: %s** (`%s`, run `%s`)\n%s", head, closed.Backend, short(closed.ID), summary)
	if prURL != "" {
		fmt.Fprintf(&b, "\nPR: %s", prURL)
	}
	if ticketNote != "" {
		fmt.Fprintf(&b, "\n%s", ticketNote)
	}
	ping := outcome == model.OutcomeNeedsInfo
	if closed.Purpose == model.PurposeConflictFix && conflictFixFailure(outcome) && s.pageConflictManualOnce(ctx, closed) {
		ping = true
	}
	s.post(ctx, closed, actor, b.String(), ping)
	return closed, ticketNote, nil
}

// Abandon closes a run whose agent never reported: status is RunAbandoned,
// RunFailed or RunLost; tail is the end of its terminal (cleaned and redacted
// by the runner), possibly empty; activity is the run's final snapshot, if
// the runner had one.
func (s *Service) Abandon(ctx context.Context, run model.AgentRun, status model.RunStatus, reason, tail string, activity *model.RunActivity) (model.AgentRun, error) {
	if status != model.RunAbandoned && status != model.RunFailed && status != model.RunLost {
		return model.AgentRun{}, fmt.Errorf("invalid abandon status %q", status)
	}
	var ticketNote string
	closed, err := s.store.CloseRunWithEffects(ctx, run.ID, status, model.OutcomeUnreported, "", reason, func(ctx context.Context, tx *store.Tx, closed model.AgentRun) error {
		var err error
		ticketNote, err = applyTicket(ctx, tx, closed, systemActor, model.OutcomeUnreported, reason, "", "")
		return err
	})
	if errors.Is(err, store.ErrConflict) {
		return model.AgentRun{}, ErrAlreadyClosed
	}
	if err != nil {
		return model.AgentRun{}, err
	}
	s.metrics.RecordRunOutcome(string(model.OutcomeUnreported), closed.AssumedRole, string(status))
	ping := closed.Purpose == model.PurposeConflictFix && s.pageConflictManualOnce(ctx, closed)
	s.post(ctx, closed, systemActor, abandonMessage(closed, status, reason, ticketNote, tail, activity), ping)
	return closed, nil
}

// conflictManualPingCooldown is effectively forever for the existing
// ping-cooldown table: a ticket/PR pages the operator once when a conflict
// fix goes manual, however many retries follow (INFRA-70 decision 6). The
// PR URL is part of the key so a later PR on the same ticket pages again.
const conflictManualPingCooldown = 100 * 365 * 24 * time.Hour

// pageConflictManualOnce reports whether this failure may page the operator:
// true the first time for a ticket/PR, false after that. A store error is
// logged and allowed through, so a failed cooldown write never swallows the
// page.
func (s *Service) pageConflictManualOnce(ctx context.Context, run model.AgentRun) bool {
	if run.TicketID == nil || *run.TicketID == "" {
		return true
	}
	key := "conflict-fix-manual"
	if url := model.CanonicalPRURL(run.TicketPRURL); url != "" {
		key += ":" + url
	}
	ok, err := s.store.CheckAndTouchPingCooldown(ctx, *run.TicketID, key, conflictManualPingCooldown)
	if err != nil {
		slog.Warn("lifecycle: conflict manual ping cooldown failed", "ticket", run.TicketKey, "err", err)
		return true
	}
	return ok
}

// abandonMessage renders the thread message for a run the watchdog closed:
// what happened, the ticket consequences, and the "Last activity" block from
// the final snapshot. The cleaned screen tail is only a fallback, shown when
// there is no snapshot or its confidence is "screen" (and no block otherwise).
func abandonMessage(run model.AgentRun, status model.RunStatus, reason, ticketNote, tail string, activity *model.RunActivity) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Run %s without reporting:** %s (`%s`, run `%s`", status, reason, run.Backend, short(run.ID))
	if run.NudgeCount > 0 {
		fmt.Fprintf(&b, ", nudged %d×", run.NudgeCount)
	}
	b.WriteString(")")
	if ticketNote != "" {
		fmt.Fprintf(&b, "\n%s", ticketNote)
	}
	tail = strings.TrimSpace(tail)
	showActivity := activity != nil && (activity.Source.Confidence != model.ConfidenceScreen || tail == "")
	if showActivity {
		if block := activityBlock(activity); block != "" {
			fmt.Fprintf(&b, "\nLast activity:\n```\n%s\n```", strings.ReplaceAll(block, "```", "'''"))
		}
		return b.String()
	}
	if tail != "" {
		if len(tail) > abandonBlockMax {
			tail = "…" + tail[len(tail)-abandonBlockMax:]
		}
		fmt.Fprintf(&b, "\nLast terminal output:\n```\n%s\n```", strings.ReplaceAll(tail, "```", "'''"))
	}
	return b.String()
}

// applyTicket moves a worker run's ticket and labels it, and releases the
// run's lease, inside the close transaction. It returns a line for the
// message, or "". A missing ticket is a no-op (the close still commits); any
// other failure aborts the transaction so the close can be retried whole.
//
// A conflict-fix run (run.Purpose conflict_fix, INFRA-70-D) never moves its
// ticket out of in_review: the PR's own review state decides that. On
// success it drops review-approved/changes-requested so the PR gets a delta
// review; on failed/blocked/unreported it labels merge-conflict-manual and
// records the reason on the PR instead of adding agent-failed/agent-blocked;
// needs_info stays as for any worker.
func applyTicket(ctx context.Context, tx *store.Tx, run model.AgentRun, actor Actor, outcome model.RunOutcome, detail, prURL string, verdict model.ReviewVerdict) (string, error) {
	if run.TicketID == nil || run.TicketKey == "" {
		return "", nil
	}
	t, err := tx.GetTicketByKey(ctx, run.TicketKey)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// Drop the lease the run's agent took: claim_ticket labels it with the
	// run's session_ref; the agent finishing may also hold it under its
	// principal.
	if l, err := tx.GetActiveLease(ctx, t.ID); err == nil {
		mine := strings.Contains(l.HolderLabel, model.RunSessionRef(run.ID))
		if mine || (actor.PrincipalID != nil && l.HolderPrincipalID == *actor.PrincipalID) {
			if err := tx.ReleaseLease(ctx, t.ID, "", true); err != nil {
				return "", err
			}
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}

	var (
		to     model.TicketStatus
		add    []string
		remove []string
	)
	if run.Purpose == model.PurposeConflictFix {
		switch {
		case conflictFixFailure(outcome):
			add = append(add, model.LabelMergeConflictManual)
			reason := strings.TrimSpace(detail)
			if reason == "" {
				reason = "conflict-fix run " + string(outcome)
			}
			if err := tx.SetPullRequestManualReason(ctx, t.ID, t.PRURL, reason); err != nil {
				return "", err
			}
		case outcome == model.OutcomeNeedsInfo:
			add = append(add, "needs-info")
		default:
			// Delivered (pr_opened/done/no_change): the conflict fix changed
			// the PR, so an old approval no longer stands and a delta review
			// must run. The ticket stays in_review; the brief lists it in
			// stale_reviews without waiting.
			remove = append(remove, "changes-requested", "review-approved", "needs-triage", "agent-failed", "agent-blocked", "needs-info")
		}
	} else {
		switch run.AssumedRole {
		case "worker":
			eff := effectFor(outcome)
			if movableFrom(t.Status) {
				to = eff.to
			}
			if eff.label != "" {
				add = append(add, eff.label)
			}
			if eff.to == model.StatusInReview {
				// Delivered: whatever stopped it before no longer applies
				// (including an answered clarification), and the new work
				// needs a new review.
				remove = append(remove, "changes-requested", "review-approved", "needs-triage", "agent-failed", "agent-blocked", "needs-info")
			}
		case "reviewer":
			if outcome != model.OutcomeDone {
				break
			}
			// Remember the PR head this review saw, if the run was not
			// queued with one, so a later delta review can range-diff it.
			if run.ReviewHeadSHA == "" {
				if head, err := tx.PRHeadForTicket(ctx, t.ID, t.PRURL); err == nil {
					if err := tx.SetRunReviewHead(ctx, run.ID, head); err != nil {
						return "", err
					}
				} else if !errors.Is(err, store.ErrNotFound) {
					return "", err
				}
			}
			switch verdict {
			case model.VerdictChangesRequested:
				add, remove = []string{"changes-requested"}, []string{"review-approved"}
				if t.Status == model.StatusInReview {
					to = model.StatusReady // the orchestrator dispatches the fix-up
				}
			case model.VerdictApprove:
				add, remove = []string{"review-approved"}, []string{"changes-requested"}
			}
		default:
			return "", nil
		}
	}

	var notes []string
	if labels, changed := relabel(t.Labels, add, remove); changed {
		if _, err := tx.UpdateTicket(ctx, t.ID, store.UpdateTicketParams{Labels: labels, HasLabels: true}, actor.PrincipalID, actor.Role); err != nil {
			return "", err
		}
		for _, l := range add {
			if !contains(t.Labels, l) {
				notes = append(notes, "labelled `"+l+"`")
			}
		}
	}
	if to != "" && t.Status != to {
		if _, err := tx.TransitionTicketSystem(ctx, t.ID, t.Status, to, prURL, actor.PrincipalID, actor.Role); err != nil {
			slog.Warn("lifecycle: ticket transition failed", "ticket", t.Key, "err", err)
			return "", err
		}
		notes = append(notes, fmt.Sprintf("%s: %s → %s", t.Key, t.Status, to))
	} else if prURL != "" && t.PRURL != prURL {
		pr := prURL
		if _, err := tx.UpdateTicket(ctx, t.ID, store.UpdateTicketParams{PRURL: &pr}, actor.PrincipalID, actor.Role); err != nil {
			return "", err
		}
	}
	if len(notes) == 0 {
		return "", nil
	}
	return "Ticket " + strings.Join(notes, ", ") + ".", nil
}

// relabel adds and removes labels, keeping order; changed reports a change.
func relabel(labels, add, remove []string) ([]string, bool) {
	out := []string{}
	changed := false
	for _, l := range labels {
		if contains(remove, l) {
			changed = true
			continue
		}
		out = append(out, l)
	}
	for _, l := range add {
		if !contains(out, l) {
			out = append(out, l)
			changed = true
		}
	}
	return out, changed
}

// NixbotPublicURL is where nixbot's build pages live. The ticket message for
// a merge-queue ejection links the repository's build list there; the check
// run events don't carry a build number.
const NixbotPublicURL = "https://nixbot.shamrock.systems"

// QueueFailedMessage renders the ticket-thread message for a PR removed from
// the merge queue: the PR number, the reason, the failing queue check names
// (when the queue check_run events recorded any) and a nixbot builds link.
func QueueFailedMessage(prNumber int, reason string, checks []string, repo string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "UNKNOWN"
	}
	pr := "PR"
	if prNumber > 0 {
		pr = fmt.Sprintf("PR #%d", prNumber)
	}
	checksText := "none recorded"
	if len(checks) > 0 {
		checksText = strings.Join(checks, ", ")
	}
	link := NixbotPublicURL
	if repo = strings.Trim(strings.TrimSpace(repo), "/"); repo != "" {
		link = NixbotPublicURL + "/repos/github/" + repo + "/builds"
	}
	return fmt.Sprintf("**%s removed from merge queue:** %s\n- Failing queue checks: %s\n- Build: %s", pr, reason, checksText, link)
}

// MarkQueueFailed labels a ticket queue-failed and posts the dequeue reason
// to its thread, leaving the ticket in in_review. The webhook handler calls
// it once per new delivery (EmitEventOnce dedupes replays by GUID), so a
// replayed dequeue does not post twice; the label write itself is idempotent.
func (s *Service) MarkQueueFailed(ctx context.Context, key, prURL, repo string, prNumber int, reason string, checks []string) (bool, error) {
	return s.MarkQueueFailedWithNote(ctx, key, prURL, repo, prNumber, reason, checks, "")
}

// QueueStackLayer is one known layer of a stacked PR's stack for the
// queue-failure note (INFRA-142): its PR number, ticket, position, and the
// failing checks of its own latest queue branch.
type QueueStackLayer struct {
	Number        int
	TicketKey     string
	Position      int
	FailingChecks []string
}

// QueueStackNote renders the extra lines of a stacked PR's queue-failure
// note: which layer this PR is, the known layers, and the failing queue
// checks recorded on the other layers' own queue branches, so the layer
// whose branch failed is named rather than the whole group. GitHub removes
// every layer above a removed one, while layers below can still merge
// (INFRA-141 pilot). It returns "" for a PR that is not stacked.
func QueueStackNote(st *model.PRStack, prNumber int, layers []QueueStackLayer) string {
	if !st.Valid() {
		return ""
	}
	size := ""
	if st.Size > 0 {
		size = fmt.Sprintf(" of %d", st.Size)
	}
	base := ""
	if st.BaseRef != "" {
		base = " (base " + st.BaseRef + ")"
	}
	lines := []string{fmt.Sprintf("- Stack #%d: this PR is layer %d%s%s. GitHub removes every layer above a removed layer from the queue; layers below can still merge.", st.Number, st.Position, size, base)}
	var known, failing []string
	for _, l := range layers {
		label := fmt.Sprintf("#%d", l.Number)
		if l.TicketKey != "" {
			label += " " + l.TicketKey
		}
		where := fmt.Sprintf("%d", l.Position)
		if l.Number == prNumber {
			where += ", this PR"
		}
		known = append(known, fmt.Sprintf("%s (%s)", label, where))
		if l.Number != prNumber && len(l.FailingChecks) > 0 {
			failing = append(failing, label+": "+strings.Join(l.FailingChecks, ", "))
		}
	}
	if len(known) > 0 {
		lines = append(lines, "- Known layers: "+strings.Join(known, ", "))
	}
	if len(failing) > 0 {
		lines = append(lines, "- Failing queue checks on other layers: "+strings.Join(failing, "; "))
	}
	return strings.Join(lines, "\n")
}

// MarkQueueFailedWithNote is MarkQueueFailed with extra lines appended to
// the thread note (QueueStackNote for a stacked PR; "" for none).
func (s *Service) MarkQueueFailedWithNote(ctx context.Context, key, prURL, repo string, prNumber int, reason string, checks []string, extra string) (bool, error) {
	t, err := s.store.GetTicketByKey(ctx, key)
	if err != nil {
		return false, err
	}
	if t.Status == model.StatusDone || t.Status == model.StatusWontFix {
		return false, nil
	}
	_, changed, err := s.store.SetQueueFailedLabel(ctx, t.ID, true)
	if err != nil {
		return false, err
	}
	if prNumber <= 0 {
		prNumber = prNumberFromPRURL(firstNonEmptyString(prURL, t.PRURL))
	}
	if repo == "" {
		repo = repoFromPRURL(firstNonEmptyString(prURL, t.PRURL))
	}
	msg := QueueFailedMessage(prNumber, reason, checks, repo)
	if extra = strings.TrimSpace(extra); extra != "" {
		msg += "\n" + extra
	}
	s.Note(ctx, t, msg)
	return changed, nil
}

// ClearQueueFailed removes the queue-failed label from a ticket (a new head,
// an enqueue, or a merged close). It is a no-op when the label is absent.
func (s *Service) ClearQueueFailed(ctx context.Context, key string) (bool, error) {
	t, err := s.store.GetTicketByKey(ctx, key)
	if err != nil {
		return false, err
	}
	_, changed, err := s.store.SetQueueFailedLabel(ctx, t.ID, false)
	return changed, err
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func prNumberFromPRURL(raw string) int {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return 0
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 4 || parts[2] != "pull" {
		return 0
	}
	n, err := strconv.Atoi(parts[3])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func repoFromPRURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return parts[0] + "/" + strings.TrimSuffix(parts[1], ".git")
}

// MarkMerged closes a ticket in review whose PR merged. It is driven only by
// a signed github.pull_request.closed {merged:true} webhook event, or by the
// same delivery recovered through INFRA-93 redelivery (which preserves the
// original payload: merge_sha, actor, data.reconciled=true). There is no
// runner/sweep endpoint for merged closes: sweepWorkspaces no longer closes
// merged tickets, and legacy runner-reconciled:<prURL> synthetic events are
// historical only. It does nothing if the ticket moved on or carries another
// PR.
func (s *Service) MarkMerged(ctx context.Context, key, prURL string) (bool, error) {
	t, err := s.store.GetTicketByKey(ctx, key)
	if err != nil {
		return false, err
	}
	if t.Status != model.StatusInReview || t.PRURL == "" || t.PRURL != prURL {
		return false, nil
	}
	if _, err := s.store.TransitionTicketSystem(ctx, t.ID, t.Status, model.StatusDone, "", nil, "system"); err != nil {
		return false, err
	}
	// The note lands after the close: the Discord bot reopens the closed
	// thread for it and archives and locks it again (its tickets-changed
	// hook does the close itself).
	s.Note(ctx, t, fmt.Sprintf("**PR merged:** %s. %s: in_review → done; its worktree is removed.", prURL, t.Key))
	return true, nil
}

// Note posts a system message to a ticket's thread.
func (s *Service) Note(ctx context.Context, t model.Ticket, content string) {
	s.noteAs(ctx, t, systemActor, content)
}

// ProjectNote posts one internal system note to the project's board channel
// (used for the one-time webhook-health notice, INFRA-137). It carries no
// ticket key, so it cannot wake an operator-reply trigger or steer a run.
func (s *Service) ProjectNote(ctx context.Context, projectID, content string) {
	if strings.TrimSpace(content) == "" {
		return
	}
	pseudo := model.AgentRun{ProjectID: projectID}
	s.post(ctx, pseudo, ciActor, content, false)
}

func (s *Service) noteAs(ctx context.Context, t model.Ticket, actor Actor, content string) {
	pseudo := model.AgentRun{ProjectID: t.ProjectID, TicketKey: t.Key}
	s.post(ctx, pseudo, actor, content, false)
}

// CIChanged posts the minimal server-generated state notes for a canonical
// ci.main.changed event (INFRA-136) to the open ci-main tickets in the
// project whose fingerprints the transition concerns. The reducer only calls
// it once per emitted state-change event, so duplicates of the webhook or
// reconciler tick are already deduped; posting is best effort and logs
// failures without rolling back the recorded event.
func (s *Service) CIChanged(ctx context.Context, projectID string, data events.CIMainChangedData) error {
	tickets, err := s.store.ListOpenCIMainTickets(ctx, projectID)
	if err != nil {
		return err
	}
	if len(tickets) == 0 {
		return nil
	}
	byID := make(map[string]model.Ticket, len(tickets))
	plans := make([]ci.TicketFingerprints, 0, len(tickets))
	for _, t := range tickets {
		byID[t.ID] = t
		var fps []string
		for _, fp := range model.ExtractCIFingerprints(t.BodyMD) {
			fps = append(fps, fp.Raw)
		}
		plans = append(plans, ci.TicketFingerprints{ID: t.ID, Key: t.Key, Fingerprints: fps})
	}
	for _, note := range ci.TransitionNotes(data, plans) {
		t, ok := byID[note.TicketID]
		if !ok {
			continue
		}
		s.noteAs(ctx, t, ciActor, note.Content)
	}
	return nil
}

func (s *Service) post(ctx context.Context, run model.AgentRun, actor Actor, content string, ping bool) {
	var (
		ownerType = model.OwnerProject
		ownerID   = run.ProjectID
	)
	if run.TicketKey != "" {
		t, err := s.store.GetTicketByKey(ctx, run.TicketKey)
		if err != nil {
			slog.Warn("lifecycle: ticket lookup for post failed", "run", run.ID, "ticket", run.TicketKey, "err", err)
			return
		}
		ownerType, ownerID = model.OwnerTicket, t.ID
	}
	if s.discord != nil {
		target := discord.PostTarget{OwnerType: ownerType, OwnerID: ownerID}
		if _, err := s.discord.Post(ctx, target, actor.PrincipalID, actor.Role, run.ID, actor.Display, actor.Trust, content, ping, nil); err != nil {
			slog.Warn("lifecycle: post failed", "run", run.ID, "err", err)
		}
		return
	}
	var sessionID *string
	if run.ID != "" {
		sessionID = &run.ID
	}
	if _, err := s.store.AppendMessage(ctx, model.ChannelMessage{
		OwnerType:        ownerType,
		OwnerID:          ownerID,
		Source:           "system",
		ActorPrincipalID: actor.PrincipalID,
		AssumedRole:      actor.Role,
		SessionID:        sessionID,
		AuthorDisplay:    actor.Display,
		TrustTier:        actor.Trust,
		Content:          content,
	}); err != nil {
		slog.Warn("lifecycle: append message failed", "run", run.ID, "err", err)
	}
}

// StaleAfter is how long a launched run may go without the runner
// reporting on it before the sweeper marks it lost. A runner restart (a
// deploy) takes seconds; ten minutes is a runner that is down.
const StaleAfter = 10 * time.Minute

// Sweep requeues orphaned never-launched claims and marks launched runs the
// runner stopped reporting on as lost, once a minute. The runner kills their
// terminals if it comes back.
func (s *Service) Sweep(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.SweepOnce(ctx)
	}
}

// SweepOnce runs one reconciliation pass: lost claim responses go back to
// queued (so they are never stuck or needing triage), then launched runs the
// runner has not reported on for StaleAfter are marked lost.
func (s *Service) SweepOnce(ctx context.Context) {
	if n, err := s.store.RequeueOrphanedClaims(ctx); err != nil {
		slog.Warn("lifecycle: requeue orphaned claims failed", "err", err)
	} else if n > 0 {
		slog.Info("lifecycle: requeued orphaned claims", "runs", n)
	}
	if n, err := s.store.ExtendWaitingRunLeases(ctx); err != nil {
		slog.Warn("lifecycle: extending waiting run leases failed", "err", err)
	} else if n > 0 {
		slog.Info("lifecycle: extended leases of waiting runs", "leases", n)
	}
	runs, err := s.store.ListStaleRuns(ctx, time.Now().Add(-StaleAfter))
	if err != nil {
		slog.Warn("lifecycle: stale sweep failed", "err", err)
		return
	}
	for _, r := range runs {
		if _, err := s.Abandon(ctx, r, model.RunLost, fmt.Sprintf("the herdr runner stopped reporting on it for %s", StaleAfter), "", nil); err != nil && !errors.Is(err, ErrAlreadyClosed) {
			slog.Warn("lifecycle: mark lost failed", "run", r.ID, "err", err)
		}
	}
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

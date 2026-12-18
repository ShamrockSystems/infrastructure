package store

// Native GitHub stacked-PR awareness (INFRA-142, part B of INFRA-140).
//
// Read-only: the probe (POST /v1/runner/prs) and signed pull_request
// webhooks record each ticket PR's stack layer on its pull_requests row
// (migration 033); this file adds the reads the brief, get_board,
// get_ticket, the UI API and the queue handlers need, the webhook refresh,
// and the stack half of the probe's ejection backstop. Nothing here
// dispatches, arms, fixes or talks to GitHub.
//
// Queue attribution for stacks, from the INFRA-141 pilot (stack #223/#234):
//   - Each layer is its own merge-queue entry with its own
//     gh-readonly-queue/<base>/pr-<N>-<sha> branch and checks, and GitHub
//     sends pull_request.enqueued/dequeued/closed for each layer. So check
//     runs, dequeues and merged closes already map to exactly one PR and
//     ticket; MarkMerged closes every layer's ticket from its own merged
//     close (a top-layer merge closes the whole downstack, one closed event
//     per layer). No fan-out closes a ticket on another PR's event: a stale
//     stored stack would otherwise close a ticket whose PR did not merge.
//   - Removing a layer from the queue removes every layer above it, while
//     layers below can still merge. The dequeue note of a stacked PR names
//     the stack and the failing queue checks of the other layers, so the
//     layer whose own branch failed is the one blamed.
//   - The probe's ejection backstop (a missed dequeue webhook) only sees
//     the armed PR: arming a layer covers it and every layer below it (it
//     cannot merge without them). When the armed layer at position p is
//     ejected, every open layer below p that is no longer in the merge queue
//     is labelled queue-failed too, with a reason naming the armed layer.
//     A layer still queued is left alone (it may still merge), and one
//     already labelled gets no second note.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

// StackEjectedReason is the backstop's dequeue reason for a lower stack
// layer whose armed upper layer left the queue without a webhook.
func StackEjectedReason(stackNumber, armedPR int) string {
	return fmt.Sprintf("stack #%d: armed layer #%d left the queue (missed webhook)", stackNumber, armedPR)
}

// fanOutStackEjections returns the extra ejections for the lower layers of
// each stacked PR the probe found ejected in this report, after labelling
// them queue-failed and emitting their reconciled dequeue event.
func (s *Store) fanOutStackEjections(ctx context.Context, projectID string, r model.PRReport, ejected []PRQueueEjection) ([]PRQueueEjection, error) {
	if len(ejected) == 0 {
		return nil, nil
	}
	byURL := map[string]model.PRObservation{}
	for _, o := range r.PRs {
		if u := model.CanonicalPRURL(o.URL); u != "" {
			byURL[u] = o
		}
	}
	done := map[string]bool{}
	for _, ej := range ejected {
		done[model.CanonicalPRURL(ej.PRURL)] = true
	}
	var out []PRQueueEjection
	for _, ej := range ejected {
		top, ok := byURL[model.CanonicalPRURL(ej.PRURL)]
		if !ok || !top.StackKnown || !top.Stack.Valid() {
			continue
		}
		for _, o := range r.PRs {
			u := model.CanonicalPRURL(o.URL)
			if u == "" || done[u] || !o.StackKnown || !o.Stack.Valid() {
				continue
			}
			if o.Stack.Number != top.Stack.Number || o.Stack.Position >= top.Stack.Position || o.InMergeQueue {
				continue
			}
			reason := StackEjectedReason(top.Stack.Number, top.Number)
			ok, err := s.markStackLayerEjected(ctx, projectID, o, reason)
			if err != nil {
				return out, fmt.Errorf("%s: %w", o.URL, err)
			}
			done[u] = true
			if ok {
				out = append(out, PRQueueEjection{TicketKey: o.TicketKey, PRURL: u, Number: o.Number, Reason: reason})
			}
		}
	}
	return out, nil
}

// markStackLayerEjected labels one lower stack layer's open ticket
// queue-failed and emits a reconciled dequeue event for it. ok is false when
// the ticket is gone, closed, names another PR, or already carries the
// label (its own dequeue webhook or an earlier probe handled it).
func (s *Store) markStackLayerEjected(ctx context.Context, projectID string, o model.PRObservation, reason string) (bool, error) {
	url := model.CanonicalPRURL(o.URL)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	t, err := lockTicket(ctx, tx, "upper(key) = upper($1) AND project_id = $2", o.TicketKey, projectID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if model.CanonicalPRURL(t.PRURL) != url || !t.open() || slices.Contains(t.Labels, model.LabelQueueFailed) {
		return false, nil
	}
	added, err := setQueueFailedLabelTx(ctx, tx, &t, true)
	if err != nil || !added {
		return false, err
	}
	if _, err := events.Emit(ctx, tx, events.Event{
		Type:      events.TypeGithubPullRequestDequeued,
		Source:    events.SourceGitHub,
		ProjectID: t.ProjectID,
		TicketID:  t.ID,
		Subject:   t.Key,
		TrustTier: model.TrustInternal,
		Data: events.PullRequestData{
			Number:     o.Number,
			HeadSHA:    o.HeadSHA,
			Reason:     reason,
			Reconciled: true,
			Stack:      o.Stack.Clean(),
		},
	}); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	s.notifyTicketsChanged(t.ID)
	return true, nil
}

// RecordPullRequestWebhookState refreshes a stored PR row from a signed
// pull_request webhook (INFRA-142): its direct base after a retarget
// (baseRef non-empty) and its stack membership when the payload carried one
// (stack non-nil). It only updates an existing row of the project (rows are
// created by the probe for ticket PRs); a nil stack never clears the stored
// membership, the probe does that. changed reports whether a row changed.
func (s *Store) RecordPullRequestWebhookState(ctx context.Context, projectID, prURL, baseRef, baseSHA string, stack *model.PRStack) (bool, error) {
	url := model.CanonicalPRURL(prURL)
	baseRef = strings.TrimSpace(baseRef)
	stack = stack.Clean()
	if url == "" || (baseRef == "" && stack == nil) {
		return false, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var inProject bool
	err = tx.QueryRow(ctx, `
		SELECT true FROM pull_requests pr JOIN tickets t ON t.id = pr.ticket_id
		WHERE pr.pr_url = $1 AND t.project_id = $2
	`, url, projectID).Scan(&inProject)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	prev, ok, err := getPullRequestTx(ctx, tx, url)
	if err != nil || !ok {
		return false, err
	}
	changed := false
	var stackedNotices []StackedDepNotice
	var stackedTouched []string
	if baseRef != "" && (prev.BaseRef != baseRef || (baseSHA != "" && prev.BaseSHA != baseSHA)) {
		sha := baseSHA
		if sha == "" && prev.BaseRef == baseRef {
			sha = prev.BaseSHA
		}
		if _, err := tx.Exec(ctx, `UPDATE pull_requests SET base_ref = $2, base_sha = $3, updated_at = now() WHERE pr_url = $1`, url, baseRef, sha); err != nil {
			return false, err
		}
		if prev.BaseRef != "" && prev.BaseRef != baseRef {
			expectedBase, err := expectedBlockerBaseTx(ctx, tx, prev.TicketID)
			if err != nil {
				return false, err
			}
			if baseRef != expectedBase {
				ns, ts, err := stackedBlockerPRNoticesTx(ctx, tx, prev.TicketID, prev.TicketKey, url, func(dep stackedDependentRow) string {
					return fmt.Sprintf("Stacked blocker %s PR %s retargeted from %s to %s (expected %s). Dependent %s is re-blocked until this is inspected or unstacked. In-flight runs continue.", prev.TicketKey, url, prev.BaseRef, baseRef, expectedBase, dep.Key)
				})
				if err != nil {
					return false, err
				}
				stackedNotices = append(stackedNotices, ns...)
				stackedTouched = append(stackedTouched, ts...)
			}
		}
		changed = true
	}
	if stack != nil {
		// GitHub's REST/webhook stack base sha is often null: keep a known
		// one rather than blanking it.
		if stack.BaseSHA == "" && prev.Stack != nil && prev.Stack.Number == stack.Number {
			stack.BaseSHA = prev.Stack.BaseSHA
		}
		if !prev.Stack.Equal(stack) {
			if err := writePullRequestStackTx(ctx, tx, url, stack); err != nil {
				return false, err
			}
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	for _, id := range stackedTouched {
		s.notifyTicketsChanged(id)
	}
	s.postStackedDepNotices(ctx, stackedNotices)
	return true, nil
}

// ListStackPullRequests returns the stored open-PR rows of a project's
// stack (by GitHub stack number), bottom layer first.
func (s *Store) ListStackPullRequests(ctx context.Context, projectID string, stackNumber int) ([]model.PullRequest, error) {
	if stackNumber <= 0 {
		return []model.PullRequest{}, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+pullRequestColumns+`
		FROM pull_requests pr JOIN tickets t ON t.id = pr.ticket_id
		WHERE t.project_id = $1 AND pr.stack_number = $2
		ORDER BY pr.stack_position ASC, pr.number ASC
	`, projectID, stackNumber)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.PullRequest{}
	for rows.Next() {
		pr, err := scanPullRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, pr)
	}
	return out, rows.Err()
}

// ListStackGroups returns a project's stack groups (model.StackGroups over
// its stored open PRs), ordered by stack number; empty when none.
func (s *Store) ListStackGroups(ctx context.Context, projectSlug string) ([]model.StackGroup, error) {
	prs, err := s.ListPullRequestsForProject(ctx, projectSlug)
	if err != nil {
		return nil, err
	}
	list := make([]model.PullRequest, 0, len(prs))
	for _, pr := range prs {
		list = append(list, pr)
	}
	return model.StackGroups(list), nil
}

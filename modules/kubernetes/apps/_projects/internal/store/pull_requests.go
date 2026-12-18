package store

// PR mergeability (INFRA-73, part A of INFRA-70). The herdr runner probes
// GitHub (it has `gh` as shamrock-agents and the project's bare clone; the
// server has no GitHub credential) and reports here; the server records the
// state per PR, keeps the server-managed merge-conflict label in step with
// it, and emits github.pull_request.mergeability when it changes.
//
// Rules:
//   - A PR is only recorded for the ticket the runner names, and only if that
//     ticket's pr_url is the same PR (compared canonically). PRs without a
//     ticket are never stored.
//   - UNKNOWN (GitHub still computing) keeps the previous state: it creates a
//     row the first time a PR is seen and otherwise changes nothing.
//   - The label is reconciled on every report, not only on a change, so an
//     edit that slipped past keepServerLabels (or a lost report) heals on the
//     next probe: a ticket carries merge-conflict exactly when it is open and
//     the row for its current pr_url says CONFLICTING.
//   - The event fires when a PR starts or stops conflicting, or its
//     conflicting files change. Going from no row (or UNKNOWN) to MERGEABLE is
//     not a change: nothing was known to conflict.
//
// Each PR is its own transaction, with the ticket row locked first (the order
// lifecycle's run close uses), so one bad report doesn't lose the others.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

// ListPRProbeTargets returns every active project with a repo_url and its
// tickets with a PR that may need a conflict check: in_review, or ready with
// changes-requested (a review sent it back; its PR is still open). Projects
// without targets are listed too, so the runner's report still reconciles
// their labels.
func (s *Store) ListPRProbeTargets(ctx context.Context) ([]model.PRProbeProject, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT p.id, p.slug, p.repo_url, p.base_branch
		FROM projects p
		WHERE p.archived_at IS NULL AND p.repo_url <> ''
		ORDER BY p.created_at ASC
	`)
	if err != nil {
		return nil, err
	}
	var out []model.PRProbeProject
	index := map[string]int{}
	for rows.Next() {
		var id string
		var p model.PRProbeProject
		if err := rows.Scan(&id, &p.Slug, &p.RepoURL, &p.BaseBranch); err != nil {
			rows.Close()
			return nil, err
		}
		p.Targets = []model.PRProbeTarget{}
		index[id] = len(out)
		out = append(out, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return []model.PRProbeProject{}, nil
	}

	rows, err = s.pool.Query(ctx, `
		SELECT t.project_id, t.key, t.pr_url, t.status, t.source_trust, t.labels
		FROM tickets t
		JOIN projects p ON p.id = t.project_id
		WHERE p.archived_at IS NULL AND p.repo_url <> '' AND t.pr_url <> ''
		  AND (t.status = 'in_review' OR (t.status = 'ready' AND t.labels @> '["changes-requested"]'::jsonb))
		ORDER BY t.number ASC
	`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var projectID string
		var tg model.PRProbeTarget
		var labels []byte
		if err := rows.Scan(&projectID, &tg.Key, &tg.PRURL, &tg.Status, &tg.SourceTrust, &labels); err != nil {
			rows.Close()
			return nil, err
		}
		_ = json.Unmarshal(labels, &tg.Labels)
		if tg.Labels == nil {
			tg.Labels = []string{}
		}
		if i, ok := index[projectID]; ok {
			out[i].Targets = append(out[i].Targets, tg)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// The last armed head per PR row (INFRA-126): the probe reports
	// queue_state=ejected when GitHub has no autoMergeRequest for it.
	armed := map[string]string{}
	rows, err = s.pool.Query(ctx, `
		SELECT pr.pr_url, pr.armed_head_sha
		FROM pull_requests pr
		JOIN tickets t ON t.id = pr.ticket_id
		JOIN projects p ON p.id = t.project_id
		WHERE p.archived_at IS NULL AND p.repo_url <> '' AND pr.armed_head_sha <> ''
	`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var url, head string
		if err := rows.Scan(&url, &head); err != nil {
			rows.Close()
			return nil, err
		}
		armed[url] = head
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		for j := range out[i].Targets {
			out[i].Targets[j].ArmedHeadSHA = armed[model.CanonicalPRURL(out[i].Targets[j].PRURL)]
		}
	}
	return out, nil
}

// PRChange is what a report changed for one ticket.
type PRChange struct {
	TicketKey          string          `json:"ticket_key"`
	PRURL              string          `json:"pr_url"`
	Number             int             `json:"number,omitempty"`
	From               model.Mergeable `json:"from,omitempty"`
	To                 model.Mergeable `json:"to"`
	FilesCount         int             `json:"files_count"`
	Event              bool            `json:"event,omitempty"`
	LabelAdded         bool            `json:"label_added,omitempty"`
	LabelRemoved       bool            `json:"label_removed,omitempty"`
	ManualLabelRemoved bool            `json:"manual_label_removed,omitempty"`
	QueueLabelAdded    bool            `json:"queue_label_added,omitempty"`
	QueueLabelRemoved  bool            `json:"queue_label_removed,omitempty"`
	QueueEjected       bool            `json:"queue_ejected,omitempty"`
}

// PRQueueEjection is the probe's first report that an armed head is no longer
// armed (no autoMergeRequest): the backstop for a missed dequeue webhook.
// The handler posts the ticket thread message; the store has already added
// queue-failed and marked the head ejected.
type PRQueueEjection struct {
	TicketKey string `json:"ticket_key"`
	PRURL     string `json:"pr_url"`
	Number    int    `json:"number"`
	// Reason is the dequeue reason for the note; empty means
	// QueueMissedWebhookReason. A lower stack layer ejected with its armed
	// upper layer carries StackEjectedReason (INFRA-142).
	Reason string `json:"reason,omitempty"`
}

// PRReportResult summarizes RecordPullRequests.
type PRReportResult struct {
	Recorded       int               `json:"recorded"`
	Skipped        []string          `json:"skipped"`
	Changes        []PRChange        `json:"changes"`
	QueueEjections []PRQueueEjection `json:"queue_ejections,omitempty"`
}

// RecordPullRequests applies a runner report for one project: upserts each
// observed PR, deletes the rows of closed ones, reconciles the
// merge-conflict label on every ticket involved or carrying it, and emits
// github.pull_request.mergeability for each change. Observations that don't
// map to a ticket of the project are skipped with a reason.
func (s *Store) RecordPullRequests(ctx context.Context, r model.PRReport) (PRReportResult, error) {
	res := PRReportResult{Skipped: []string{}, Changes: []PRChange{}, QueueEjections: []PRQueueEjection{}}
	project, err := s.GetProjectBySlug(ctx, r.Project)
	if err != nil {
		return res, fmt.Errorf("project %q: %w", r.Project, err)
	}
	done := map[string]bool{} // ticket ids already reconciled
	for _, o := range r.PRs {
		ch, ticketID, skip, err := s.recordPullRequest(ctx, project.ID, o)
		if err != nil {
			return res, fmt.Errorf("%s: %w", o.URL, err)
		}
		if skip != "" {
			res.Skipped = append(res.Skipped, fmt.Sprintf("%s (%s): %s", o.URL, o.TicketKey, skip))
			continue
		}
		res.Recorded++
		done[ticketID] = true
		if ch.Event || ch.LabelAdded || ch.LabelRemoved || ch.ManualLabelRemoved ||
			ch.QueueLabelAdded || ch.QueueLabelRemoved || ch.QueueEjected {
			res.Changes = append(res.Changes, ch)
		}
		if ch.QueueEjected {
			res.QueueEjections = append(res.QueueEjections, PRQueueEjection{
				TicketKey: ch.TicketKey, PRURL: ch.PRURL, Number: ch.Number,
			})
		}
	}
	// An ejected armed stack layer takes the layers below it that its arm
	// covered (INFRA-142): label those no longer queued as well.
	stackEjections, err := s.fanOutStackEjections(ctx, project.ID, r, res.QueueEjections)
	if err != nil {
		return res, err
	}
	for _, ej := range stackEjections {
		res.QueueEjections = append(res.QueueEjections, ej)
		res.Changes = append(res.Changes, PRChange{
			TicketKey: ej.TicketKey, PRURL: ej.PRURL, Number: ej.Number,
			QueueLabelAdded: true, QueueEjected: true,
		})
	}
	for _, raw := range r.Closed {
		ch, ticketID, ok, err := s.closePullRequest(ctx, project.ID, raw)
		if err != nil {
			return res, fmt.Errorf("closed %s: %w", raw, err)
		}
		if ok {
			done[ticketID] = true
			if ch.LabelRemoved || ch.ManualLabelRemoved {
				res.Changes = append(res.Changes, ch)
			}
		}
	}

	// Tickets that carry the label but weren't in this report: closed
	// tickets, tickets whose pr_url changed, or a label that outlived its
	// row. Reconcile them from the stored state.
	rows, err := s.pool.Query(ctx, `
		SELECT id FROM tickets WHERE project_id = $1 AND labels @> $2::jsonb
	`, project.ID, labelJSON(model.LabelMergeConflict))
	if err != nil {
		return res, err
	}
	var stale []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return res, err
		}
		if !done[id] {
			stale = append(stale, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	for _, id := range stale {
		ch, err := s.reconcileTicketLabel(ctx, id)
		if err != nil {
			return res, err
		}
		if ch.LabelAdded || ch.LabelRemoved || ch.ManualLabelRemoved {
			res.Changes = append(res.Changes, ch)
		}
	}
	return res, nil
}

func labelJSON(l string) string {
	b, _ := json.Marshal([]string{l})
	return string(b)
}

// lockedTicket is the part of a ticket the PR reconciler needs, read with
// the row locked.
type lockedTicket struct {
	ID, ProjectID, Key, PRURL string
	Status                    model.TicketStatus
	Labels                    []string
}

func lockTicket(ctx context.Context, tx pgx.Tx, where string, args ...any) (lockedTicket, error) {
	var t lockedTicket
	var labels []byte
	err := tx.QueryRow(ctx, `
		SELECT id, project_id, key, pr_url, status, labels FROM tickets WHERE `+where+` FOR UPDATE
	`, args...).Scan(&t.ID, &t.ProjectID, &t.Key, &t.PRURL, &t.Status, &labels)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, err
	}
	_ = json.Unmarshal(labels, &t.Labels)
	return t, nil
}

func (t lockedTicket) open() bool {
	return t.Status != model.StatusDone && t.Status != model.StatusWontFix
}

func (s *Store) recordPullRequest(ctx context.Context, projectID string, o model.PRObservation) (PRChange, string, string, error) {
	url := model.CanonicalPRURL(o.URL)
	switch {
	case url == "":
		return PRChange{}, "", "not a pull request URL", nil
	case o.Number <= 0:
		return PRChange{}, "", "no PR number", nil
	case !o.Mergeable.Valid():
		return PRChange{}, "", fmt.Sprintf("unknown mergeable %q", o.Mergeable), nil
	case o.TicketKey == "":
		return PRChange{}, "", "no ticket", nil
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PRChange{}, "", "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	t, err := lockTicket(ctx, tx, "upper(key) = upper($1) AND project_id = $2", o.TicketKey, projectID)
	if errors.Is(err, ErrNotFound) {
		return PRChange{}, "", "ticket not found in the project", nil
	}
	if err != nil {
		return PRChange{}, "", "", err
	}
	if model.CanonicalPRURL(t.PRURL) != url {
		return PRChange{}, "", "the ticket's pr_url is another PR", nil
	}

	prev, hadRow, err := getPullRequestTx(ctx, tx, url)
	if err != nil {
		return PRChange{}, "", "", err
	}
	// Labels are optional on the wire: an older runner omits the field and
	// must not wipe the stored labels, while the current probe always sends
	// the list (possibly empty) so a removed ci:ready label is cleared.
	labelsProvided := o.GitHubLabels != nil
	githubLabels := normalizeLabels(o.GitHubLabels)
	ch := PRChange{TicketKey: t.Key, PRURL: url, Number: o.Number, To: o.Mergeable}
	if hadRow {
		ch.From = prev.Mergeable
	}
	// A probe-reported ejection is only trusted for the head we armed (the
	// stored last armed head, propagated to the probe target). It is a
	// transition only the first time for that head, so a repeated 10-min
	// probe neither reposts the ticket message nor re-labels.
	probeEjected := o.QueueState == queueStateEjected && hadRow &&
		prev.ArmedHeadSHA != "" && prev.ArmedHeadSHA == o.HeadSHA && o.HeadSHA != ""
	// The backstop action (label already missing, message, event) fires only
	// when the dequeue webhook's queue-failed label wasn't already there;
	// a webhook-handled ejection still marks the head ejected so it is not
	// re-armed, without posting a second message.
	alreadyQueueLabel := slices.Contains(t.Labels, model.LabelQueueFailed)
	firstEject := probeEjected && (prev.QueueState != queueStateEjected || prev.HeadSHA != o.HeadSHA) && !alreadyQueueLabel
	headChanged := hadRow && prev.HeadSHA != o.HeadSHA

	if o.Mergeable == model.MergeableUnknown {
		// Keep the previous state; only make the PR known, or follow it to
		// the ticket that now names it.
		if !hadRow {
			if _, err := tx.Exec(ctx, `
				INSERT INTO pull_requests (pr_url, ticket_id, number, head_ref, head_sha, base_ref, base_sha, cross_repo, author, draft, mergeable, github_labels)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'UNKNOWN', $11)
			`, url, t.ID, o.Number, o.HeadRef, o.HeadSHA, o.BaseRef, o.BaseSHA, o.CrossRepo, o.Author, o.Draft, githubLabels); err != nil {
				return PRChange{}, "", "", err
			}
		} else if labelsProvided {
			if _, err := tx.Exec(ctx, `UPDATE pull_requests SET ticket_id = $2, github_labels = $3, updated_at = now() WHERE pr_url = $1`, url, t.ID, githubLabels); err != nil {
				return PRChange{}, "", "", err
			}
		} else if prev.TicketID != t.ID {
			if _, err := tx.Exec(ctx, `UPDATE pull_requests SET ticket_id = $2, updated_at = now() WHERE pr_url = $1`, url, t.ID); err != nil {
				return PRChange{}, "", "", err
			}
		}
		if probeEjected {
			if _, err := tx.Exec(ctx, `UPDATE pull_requests SET queue_state = $2, updated_at = now() WHERE pr_url = $1`, url, queueStateEjected); err != nil {
				return PRChange{}, "", "", err
			}
		}
		ch.To = model.MergeableUnknown
		if hadRow {
			ch.To = prev.Mergeable
			ch.FilesCount = len(prev.ConflictFiles)
		}
	} else {
		files := []string{}
		if o.Mergeable == model.MergeableConflicting {
			files = normalizeFiles(o.ConflictFiles)
		}
		ch.FilesCount = len(files)
		wasConflicting := hadRow && prev.Mergeable == model.MergeableConflicting
		isConflicting := o.Mergeable == model.MergeableConflicting
		ch.Event = wasConflicting != isConflicting || (isConflicting && !slices.Equal(prev.ConflictFiles, files))

		// conflict_since: kept while the PR stays conflicting, set when it
		// starts, cleared when it stops.
		if _, err := tx.Exec(ctx, `
			INSERT INTO pull_requests (pr_url, ticket_id, number, head_ref, head_sha, base_ref, base_sha, cross_repo, author, draft,
			                           mergeable, conflict_files, github_labels, conflict_since, checked_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13,
			        CASE WHEN $11 = 'CONFLICTING' THEN now() END, now())
			ON CONFLICT (pr_url) DO UPDATE SET
			  ticket_id = EXCLUDED.ticket_id, number = EXCLUDED.number,
			  head_ref = EXCLUDED.head_ref, head_sha = EXCLUDED.head_sha,
			  base_ref = EXCLUDED.base_ref, base_sha = EXCLUDED.base_sha,
			  cross_repo = EXCLUDED.cross_repo, author = EXCLUDED.author, draft = EXCLUDED.draft,
			  mergeable = EXCLUDED.mergeable, conflict_files = EXCLUDED.conflict_files,
			  github_labels = CASE WHEN $14 THEN EXCLUDED.github_labels ELSE pull_requests.github_labels END,
			  conflict_since = CASE
			    WHEN EXCLUDED.mergeable <> 'CONFLICTING' THEN NULL
			    WHEN pull_requests.mergeable = 'CONFLICTING' THEN COALESCE(pull_requests.conflict_since, now())
			    ELSE now() END,
			  attempts = CASE WHEN EXCLUDED.mergeable = 'MERGEABLE' THEN 0 ELSE pull_requests.attempts END,
			  last_attempt_head = CASE WHEN EXCLUDED.mergeable = 'MERGEABLE' THEN '' ELSE pull_requests.last_attempt_head END,
			  last_attempt_base = CASE WHEN EXCLUDED.mergeable = 'MERGEABLE' THEN '' ELSE pull_requests.last_attempt_base END,
			  last_attempt_run_id = CASE WHEN EXCLUDED.mergeable = 'MERGEABLE' THEN NULL ELSE pull_requests.last_attempt_run_id END,
			  manual_reason = CASE WHEN EXCLUDED.mergeable = 'MERGEABLE' THEN '' ELSE pull_requests.manual_reason END,
			  queue_state = CASE WHEN EXCLUDED.head_sha <> pull_requests.head_sha THEN '' ELSE pull_requests.queue_state END,
			  checked_at = now(), updated_at = now()
		`, url, t.ID, o.Number, o.HeadRef, o.HeadSHA, o.BaseRef, o.BaseSHA, o.CrossRepo, o.Author, o.Draft,
			string(o.Mergeable), files, githubLabels, labelsProvided); err != nil {
			return PRChange{}, "", "", err
		}
		if probeEjected {
			if _, err := tx.Exec(ctx, `UPDATE pull_requests SET queue_state = $2, updated_at = now() WHERE pr_url = $1`, url, queueStateEjected); err != nil {
				return PRChange{}, "", "", err
			}
		}

		if ch.Event {
			previous := ""
			if hadRow {
				previous = string(prev.Mergeable)
			}
			if _, err := events.Emit(ctx, tx, events.Event{
				Type:      events.TypeGithubPullRequestMergeability,
				Source:    events.SourceGitHub,
				ProjectID: t.ProjectID,
				TicketID:  t.ID,
				Subject:   t.Key,
				TrustTier: model.TrustInternal,
				Data: events.PullRequestMergeabilityData{
					Number:     o.Number,
					Mergeable:  string(o.Mergeable),
					Previous:   previous,
					HeadSHA:    o.HeadSHA,
					BaseSHA:    o.BaseSHA,
					FilesCount: len(files),
					Reconciled: true,
				},
			}); err != nil {
				return PRChange{}, "", "", err
			}
		}
	}

	// Stack membership (INFRA-142) follows the probe only when it read it;
	// an older runner or a failed stack read keeps the stored membership.
	if o.StackKnown {
		var want *model.PRStack
		if o.Stack != nil {
			want = o.Stack.Clean()
		}
		if !hadRow || !prev.Stack.Equal(want) {
			if err := writePullRequestStackTx(ctx, tx, url, want); err != nil {
				return PRChange{}, "", "", err
			}
		}
	}

	// Remember the head GitHub reports armed as the last armed head even if
	// the runner's arm report was lost (backstop for a missed report), so a
	// later ejection on that head can still be detected.
	if o.AutoMergeRequested && o.HeadSHA != "" && (!hadRow || prev.ArmedHeadSHA != o.HeadSHA) {
		if _, err := tx.Exec(ctx, `
			UPDATE pull_requests SET armed_head_sha = $2, armed_at = now(), queue_state = '', updated_at = now()
			WHERE pr_url = $1
		`, url, o.HeadSHA); err != nil {
			return PRChange{}, "", "", err
		}
	}
	// queue-failed follows the probe as the backstop: an ejection adds it
	// (once the armed head has no autoMergeRequest) and a new head clears
	// it, like INFRA-124's synchronize webhook. Both go through the
	// server-managed label write so the merge-conflict reconcile below sees
	// the updated label set.
	var queueAdded, queueRemoved bool
	if t.open() {
		if headChanged {
			queueRemoved, err = setQueueFailedLabelTx(ctx, tx, &t, false)
			if err != nil {
				return PRChange{}, "", "", err
			}
		}
		if probeEjected {
			queueAdded, err = setQueueFailedLabelTx(ctx, tx, &t, true)
			if err != nil {
				return PRChange{}, "", "", err
			}
		}
	}
	added, removed, manualRemoved, err := reconcileLabelTx(ctx, tx, t)
	if err != nil {
		return PRChange{}, "", "", err
	}
	if firstEject && t.open() {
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
				Reason:     QueueMissedWebhookReason,
				Reconciled: true,
			},
		}); err != nil {
			return PRChange{}, "", "", err
		}
	}
	ch.LabelAdded, ch.LabelRemoved, ch.ManualLabelRemoved = added, removed, manualRemoved
	ch.QueueLabelAdded, ch.QueueLabelRemoved = queueAdded, queueRemoved
	ch.QueueEjected = firstEject && t.open()

	var stackedNotices []StackedDepNotice
	var stackedTouched []string
	if t.open() {
		if o.Draft && (!hadRow || !prev.Draft) {
			ns, ts, err := stackedBlockerPRNoticesTx(ctx, tx, t.ID, t.Key, url, func(dep stackedDependentRow) string {
				return fmt.Sprintf("Stacked blocker %s PR %s became a draft. Dependent %s is re-blocked for new dispatches and forward transitions until it is ready for review again (or unstack). In-flight runs continue.", t.Key, url, dep.Key)
			})
			if err != nil {
				return PRChange{}, "", "", err
			}
			stackedNotices = append(stackedNotices, ns...)
			stackedTouched = append(stackedTouched, ts...)
		}
		if hadRow && o.BaseRef != "" && prev.BaseRef != "" && o.BaseRef != prev.BaseRef {
			expectedBase, err := expectedBlockerBaseTx(ctx, tx, t.ID)
			if err != nil {
				return PRChange{}, "", "", err
			}
			if o.BaseRef != expectedBase {
				ns, ts, err := stackedBlockerPRNoticesTx(ctx, tx, t.ID, t.Key, url, func(dep stackedDependentRow) string {
					return fmt.Sprintf("Stacked blocker %s PR %s retargeted from %s to %s (expected %s). Dependent %s is re-blocked until this is inspected or unstacked. In-flight runs continue.", t.Key, url, prev.BaseRef, o.BaseRef, expectedBase, dep.Key)
				})
				if err != nil {
					return PRChange{}, "", "", err
				}
				stackedNotices = append(stackedNotices, ns...)
				stackedTouched = append(stackedTouched, ts...)
			}
		}
		if o.Mergeable == model.MergeableConflicting && (!hadRow || prev.Mergeable != model.MergeableConflicting) {
			ns, ts, err := stackedBlockerPRNoticesTx(ctx, tx, t.ID, t.Key, url, func(dep stackedDependentRow) string {
				return fmt.Sprintf("Stacked blocker %s PR %s is now conflicting with %s. Dependent %s is re-blocked for new dispatches and forward transitions until resolved. In-flight runs continue.", t.Key, url, o.BaseRef, dep.Key)
			})
			if err != nil {
				return PRChange{}, "", "", err
			}
			stackedNotices = append(stackedNotices, ns...)
			stackedTouched = append(stackedTouched, ts...)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return PRChange{}, "", "", err
	}
	if added || removed || manualRemoved || queueAdded || queueRemoved {
		s.notifyTicketsChanged(t.ID)
	}
	for _, id := range stackedTouched {
		s.notifyTicketsChanged(id)
	}
	s.postStackedDepNotices(ctx, stackedNotices)
	return ch, t.ID, "", nil
}

// closePullRequest forgets a PR that is no longer open and reconciles its
// ticket's label. ok is false when no row of the project had that URL.
func (s *Store) closePullRequest(ctx context.Context, projectID, raw string) (PRChange, string, bool, error) {
	url := model.CanonicalPRURL(raw)
	if url == "" {
		return PRChange{}, "", false, nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PRChange{}, "", false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var ticketID string
	err = tx.QueryRow(ctx, `
		SELECT pr.ticket_id FROM pull_requests pr JOIN tickets t ON t.id = pr.ticket_id
		WHERE pr.pr_url = $1 AND t.project_id = $2
	`, url, projectID).Scan(&ticketID)
	if errors.Is(err, pgx.ErrNoRows) {
		return PRChange{}, "", false, nil
	}
	if err != nil {
		return PRChange{}, "", false, err
	}
	t, err := lockTicket(ctx, tx, "id = $1", ticketID)
	if err != nil {
		return PRChange{}, "", false, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM pull_requests WHERE pr_url = $1`, url); err != nil {
		return PRChange{}, "", false, err
	}
	added, removed, manualRemoved, err := reconcileLabelTx(ctx, tx, t)
	if err != nil {
		return PRChange{}, "", false, err
	}
	var stackedNotices []StackedDepNotice
	var stackedTouched []string
	if t.open() {
		stackedNotices, stackedTouched, err = stackedBlockerPRNoticesTx(ctx, tx, t.ID, t.Key, url, func(dep stackedDependentRow) string {
			return fmt.Sprintf("Stacked blocker %s PR %s closed. Dependent %s is re-blocked for new dispatches and forward transitions until a new PR is stacked or the edge is unstacked. In-flight runs continue.", t.Key, url, dep.Key)
		})
		if err != nil {
			return PRChange{}, "", false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return PRChange{}, "", false, err
	}
	if added || removed || manualRemoved {
		s.notifyTicketsChanged(t.ID)
	}
	for _, id := range stackedTouched {
		s.notifyTicketsChanged(id)
	}
	s.postStackedDepNotices(ctx, stackedNotices)
	return PRChange{TicketKey: t.Key, PRURL: url, LabelAdded: added, LabelRemoved: removed, ManualLabelRemoved: manualRemoved}, t.ID, true, nil
}

// reconcileTicketLabel sets a ticket's merge-conflict label from the stored
// state in a transaction of its own.
func (s *Store) reconcileTicketLabel(ctx context.Context, ticketID string) (PRChange, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PRChange{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	t, err := lockTicket(ctx, tx, "id = $1", ticketID)
	if errors.Is(err, ErrNotFound) {
		return PRChange{}, nil
	}
	if err != nil {
		return PRChange{}, err
	}
	added, removed, manualRemoved, err := reconcileLabelTx(ctx, tx, t)
	if err != nil {
		return PRChange{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return PRChange{}, err
	}
	if added || removed || manualRemoved {
		s.notifyTicketsChanged(t.ID)
	}
	return PRChange{TicketKey: t.Key, PRURL: model.CanonicalPRURL(t.PRURL), LabelAdded: added, LabelRemoved: removed, ManualLabelRemoved: manualRemoved}, nil
}

// reconcileLabelTx gives the locked ticket t the merge-conflict label exactly
// when it is open and the row for its current pr_url is CONFLICTING. It also
// clears merge-conflict-manual once the PR is MERGEABLE (INFRA-70-D): a
// conflict resolved by hand or by a later rebase clears the manual marker,
// just as attempts reset in the row.
func reconcileLabelTx(ctx context.Context, tx pgx.Tx, t lockedTicket) (added, removed, manualRemoved bool, err error) {
	want, clearManual := false, false
	if url := model.CanonicalPRURL(t.PRURL); url != "" {
		pr, ok, err := getPullRequestTx(ctx, tx, url)
		if err != nil {
			return false, false, false, err
		}
		if ok && pr.TicketID == t.ID {
			want = t.open() && pr.Mergeable == model.MergeableConflicting
			clearManual = pr.Mergeable == model.MergeableMergeable && slices.Contains(t.Labels, model.LabelMergeConflictManual)
		}
	}
	has := slices.Contains(t.Labels, model.LabelMergeConflict)
	if want == has && !clearManual {
		return false, false, false, nil
	}
	labels := []string{}
	for _, l := range t.Labels {
		if l == model.LabelMergeConflict {
			continue
		}
		if clearManual && l == model.LabelMergeConflictManual {
			continue
		}
		labels = append(labels, l)
	}
	if want {
		labels = append(labels, model.LabelMergeConflict)
	}
	if _, err := updateTicket(ctx, tx, t.ID, UpdateTicketParams{Labels: labels, HasLabels: true, ServerLabels: true}, nil, "system"); err != nil {
		return false, false, false, err
	}
	return want && !has, has && !want, clearManual, nil
}

// writePullRequestStackTx stores st as the row's stack membership, or clears
// it (stack_number 0) when st is nil.
func writePullRequestStackTx(ctx context.Context, tx pgx.Tx, url string, st *model.PRStack) error {
	var s model.PRStack
	if st != nil {
		s = *st
	}
	_, err := tx.Exec(ctx, `
		UPDATE pull_requests
		SET stack_number = $2, stack_position = $3, stack_size = $4, stack_base_ref = $5, stack_base_sha = $6,
		    updated_at = now()
		WHERE pr_url = $1
	`, url, s.Number, s.Position, s.Size, s.BaseRef, s.BaseSHA)
	return err
}

// normalizeLabels trims, drops empties and duplicates, and sorts GitHub PR
// labels, so equal sets compare equal.
func normalizeLabels(in []string) []string {
	out := []string{}
	for _, l := range in {
		l = strings.TrimSpace(l)
		if l != "" && !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	sort.Strings(out)
	return out
}

// normalizeFiles trims, drops empties and duplicates, and sorts, so equal
// sets compare equal.
func normalizeFiles(in []string) []string {
	out := []string{}
	for _, f := range in {
		f = strings.TrimSpace(f)
		if f != "" && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}

const pullRequestColumns = `
	pr.pr_url, pr.ticket_id, t.key, pr.number, pr.head_ref, pr.head_sha, pr.base_ref, pr.base_sha,
	pr.cross_repo, pr.author, pr.draft, pr.mergeable, COALESCE(pr.github_labels, '{}'), pr.conflict_files,
	pr.conflict_since, pr.checked_at,
	pr.attempts, pr.last_attempt_head, pr.last_attempt_base, COALESCE(pr.last_attempt_run_id, ''),
	pr.manual_reason, pr.armed_head_sha, pr.armed_at, pr.queue_state, pr.updated_at,
	pr.stack_number, pr.stack_position, pr.stack_size, pr.stack_base_ref, pr.stack_base_sha`

func scanPullRequest(row pgx.Row) (model.PullRequest, error) {
	var pr model.PullRequest
	var st model.PRStack
	err := row.Scan(&pr.PRURL, &pr.TicketID, &pr.TicketKey, &pr.Number, &pr.HeadRef, &pr.HeadSHA, &pr.BaseRef, &pr.BaseSHA,
		&pr.CrossRepo, &pr.Author, &pr.Draft, &pr.Mergeable, &pr.GitHubLabels, &pr.ConflictFiles, &pr.ConflictSince, &pr.CheckedAt,
		&pr.Attempts, &pr.LastAttemptHead, &pr.LastAttemptBase, &pr.LastAttemptRunID,
		&pr.ManualReason, &pr.ArmedHeadSHA, &pr.ArmedAt, &pr.QueueState, &pr.UpdatedAt,
		&st.Number, &st.Position, &st.Size, &st.BaseRef, &st.BaseSHA)
	if errors.Is(err, pgx.ErrNoRows) {
		return pr, ErrNotFound
	}
	if st.Number > 0 {
		pr.Stack = &st
	}
	if pr.ConflictFiles == nil {
		pr.ConflictFiles = []string{}
	}
	if pr.GitHubLabels == nil {
		pr.GitHubLabels = []string{}
	}
	return pr, err
}

func getPullRequestTx(ctx context.Context, q querier, url string) (model.PullRequest, bool, error) {
	pr, err := scanPullRequest(q.QueryRow(ctx, `
		SELECT `+pullRequestColumns+`
		FROM pull_requests pr JOIN tickets t ON t.id = pr.ticket_id
		WHERE pr.pr_url = $1 FOR UPDATE OF pr
	`, url))
	if errors.Is(err, ErrNotFound) {
		return pr, false, nil
	}
	return pr, err == nil, err
}

// GetPullRequest returns the recorded state of a PR by URL (any spelling).
func (s *Store) GetPullRequest(ctx context.Context, prURL string) (model.PullRequest, error) {
	url := model.CanonicalPRURL(prURL)
	if url == "" {
		return model.PullRequest{}, ErrNotFound
	}
	return scanPullRequest(s.pool.QueryRow(ctx, `
		SELECT `+pullRequestColumns+`
		FROM pull_requests pr JOIN tickets t ON t.id = pr.ticket_id
		WHERE pr.pr_url = $1
	`, url))
}

// ListPullRequestsForProject returns the stored rows of a project's open PRs,
// keyed by ticket id, in one query. get_board uses it to attach the PR
// summary (number, head/base SHA, mergeable, GitHub labels) without per-PR
// GitHub calls (INFRA-131).
func (s *Store) ListPullRequestsForProject(ctx context.Context, projectSlug string) (map[string]model.PullRequest, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+pullRequestColumns+`
		FROM pull_requests pr
		JOIN tickets t ON t.id = pr.ticket_id
		JOIN projects p ON p.id = t.project_id
		WHERE p.slug = $1
	`, projectSlug)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]model.PullRequest{}
	for rows.Next() {
		pr, err := scanPullRequest(rows)
		if err != nil {
			return nil, err
		}
		out[pr.TicketID] = pr
	}
	return out, rows.Err()
}

// GetPullRequestForTicket returns the recorded state of the ticket's current
// PR (its pr_url), or ErrNotFound if it has none or it was never probed.
func (s *Store) GetPullRequestForTicket(ctx context.Context, ticketID string) (model.PullRequest, error) {
	var prURL string
	if err := s.pool.QueryRow(ctx, `SELECT pr_url FROM tickets WHERE id = $1`, ticketID).Scan(&prURL); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return model.PullRequest{}, ErrNotFound
		}
		return model.PullRequest{}, err
	}
	pr, err := s.GetPullRequest(ctx, prURL)
	if err == nil && pr.TicketID != ticketID {
		return model.PullRequest{}, ErrNotFound
	}
	return pr, err
}

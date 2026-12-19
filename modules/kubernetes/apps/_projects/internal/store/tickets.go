package store

// Tickets: create, read, list, update and status transitions, and
// their audit events.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

// ── Tickets & Leases ─────────────────────────────────────────────────────────

type CreateTicketParams struct {
	ProjectID   string
	EpicID      *string
	Title       string
	BodyMD      string
	Status      model.TicketStatus
	Priority    string
	Labels      []string
	SourceTrust model.TrustTier
	CreatedBy   *string
	AssumedRole string
	// ParentKey links the new ticket as a subtask (same project, open
	// ticket). DependsOn adds hard-blocking dependencies on existing tickets
	// in the same project. Both are validated and written in the creation
	// transaction.
	ParentKey string
	DependsOn []string
}

func (s *Store) CreateTicket(ctx context.Context, p CreateTicketParams) (model.Ticket, error) {
	if p.Priority == "" {
		p.Priority = "medium"
	}
	if p.Status == "" {
		p.Status = model.StatusTriage
	}
	// Server-managed labels are set by the server's reconcilers only, never
	// at creation.
	p.Labels = keepServerLabels(nil, p.Labels)
	ciFingerprints, err := ciTicketFingerprints(p.Labels, p.BodyMD)
	if err != nil {
		return model.Ticket{}, err
	}
	labelsJSON, _ := json.Marshal(p.Labels)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Ticket{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var num int
	var prefix, slug string
	if err := tx.QueryRow(ctx, `
		UPDATE projects
		SET next_ticket_number = next_ticket_number + 1
		WHERE id = $1
		RETURNING next_ticket_number - 1, key_prefix, slug
	`, p.ProjectID).Scan(&num, &prefix, &slug); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return model.Ticket{}, ErrNotFound
		}
		return model.Ticket{}, err
	}
	key := fmt.Sprintf("%s-%d", prefix, num)

	// The project row lock above serializes ci-main coverage/cap checks with
	// other creates and relabels in this project.
	if err := checkCITicketRules(ctx, tx, s.ciSettings(), p.ProjectID, slug, ciFingerprints, "", time.Now().UTC(), true); err != nil {
		return model.Ticket{}, err
	}

	plan, err := planCreateTicketLinks(ctx, tx, p.ProjectID, p.Status, p.ParentKey, p.DependsOn)
	if err != nil {
		return model.Ticket{}, err
	}
	var parentArg any
	if plan.ParentID != nil {
		parentArg = *plan.ParentID
	}

	var t model.Ticket
	var gotLabels []byte
	err = tx.QueryRow(ctx, `
		INSERT INTO tickets (project_id, epic_id, number, key, title, body_md, status, priority, labels, source_trust, created_by, parent_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10, $11, $12)
		RETURNING id, project_id, epic_id, number, key, title, body_md, status, priority, labels,
		          assignee_principal_id, assignee_role, pr_url, commit_sha, source_trust, created_by, created_at, updated_at, closed_at
	`, p.ProjectID, p.EpicID, num, key, p.Title, p.BodyMD, string(p.Status), p.Priority, string(labelsJSON), string(p.SourceTrust), p.CreatedBy, parentArg).Scan(
		&t.ID, &t.ProjectID, &t.EpicID, &t.Number, &t.Key, &t.Title, &t.BodyMD, &t.Status, &t.Priority, &gotLabels,
		&t.AssigneePrincipalID, &t.AssigneeRole, &t.PRURL, &t.CommitSHA, &t.SourceTrust, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt, &t.ClosedAt,
	)
	if err != nil {
		return model.Ticket{}, err
	}
	t.ProjectSlug = slug
	_ = json.Unmarshal(gotLabels, &t.Labels)

	for _, dep := range plan.DependsOn {
		if _, err := tx.Exec(ctx, `
			INSERT INTO ticket_dependencies (ticket_id, blocker_id, created_by)
			VALUES ($1, $2, $3)
		`, t.ID, dep.ID, p.CreatedBy); err != nil {
			return model.Ticket{}, err
		}
	}

	evPayload, _ := json.Marshal(map[string]any{"status": t.Status, "title": t.Title})
	if _, err := tx.Exec(ctx, `
		INSERT INTO ticket_events (ticket_id, actor_principal_id, assumed_role, kind, payload)
		VALUES ($1, $2, $3, 'created', $4::jsonb)
	`, t.ID, p.CreatedBy, p.AssumedRole, string(evPayload)); err != nil {
		return model.Ticket{}, err
	}

	trust := p.SourceTrust
	if trust == "" {
		trust = eventTrust(ctx, model.TrustInternal)
	}
	if _, err := events.Emit(ctx, tx, events.Event{
		Type:             events.TypeTicketCreated,
		Source:           events.SourceProjects,
		ProjectID:        t.ProjectID,
		TicketID:         t.ID,
		Subject:          t.Key,
		ActorPrincipalID: ptrString(p.CreatedBy),
		TrustTier:        trust,
		CausedByRunID:    eventCausedByRunID(ctx),
		Data: events.TicketCreatedData{
			Title:    t.Title,
			Status:   t.Status,
			Priority: t.Priority,
			Labels:   t.Labels,
		},
	}); err != nil {
		return model.Ticket{}, err
	}

	if plan.ParentKey != "" || len(plan.DependsOn) > 0 {
		changes := map[string]any{}
		if plan.ParentKey != "" {
			changes["parent_id"] = map[string]any{"from": "", "to": plan.ParentKey}
		}
		if len(plan.DependsOn) > 0 {
			depKeys := make([]string, len(plan.DependsOn))
			for i, dep := range plan.DependsOn {
				depKeys[i] = dep.Key
			}
			changes["dependencies"] = map[string]any{"from": []string{}, "to": depKeys}
		}
		if err := recordTicketLinkChange(ctx, tx, linkChangeTarget{
			ID: t.ID, ProjectID: t.ProjectID, Key: t.Key, PRURL: t.PRURL,
		}, p.CreatedBy, p.AssumedRole, changes); err != nil {
			return model.Ticket{}, err
		}
	}

	if t, err = getTicketBy(ctx, tx, "t.id = $1", t.ID); err != nil {
		return model.Ticket{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Ticket{}, err
	}
	s.notifyTicketsChanged(t.ID)
	return t, nil
}

func (s *Store) getTicketBy(ctx context.Context, where string, arg any) (model.Ticket, error) {
	return getTicketBy(ctx, s.pool, where, arg)
}

func getTicketBy(ctx context.Context, q querier, where string, arg any) (model.Ticket, error) {
	var t model.Ticket
	var labels []byte
	var guildID string
	err := q.QueryRow(ctx, `
		SELECT t.id, t.project_id, p.slug, t.epic_id, t.number, t.key, t.title, t.body_md, t.status, t.priority, t.labels,
		       t.assignee_principal_id, t.assignee_role, t.pr_url, t.commit_sha, t.source_trust, t.created_by, t.created_at, t.updated_at, t.closed_at,
		       COALESCE(cb.discord_channel_id, ''), COALESCE(cb.discord_guild_id, ''),
		       (SELECT count(*) FROM agent_runs r WHERE r.ticket_id = t.id AND r.status IN `+activeRunStatusesSQL+`)
		FROM tickets t
		JOIN projects p ON p.id = t.project_id
		LEFT JOIN channel_bindings cb ON cb.owner_type='ticket' AND cb.owner_id=t.id AND cb.state='active' AND cb.kind='thread'
		WHERE `+where, arg).Scan(
		&t.ID, &t.ProjectID, &t.ProjectSlug, &t.EpicID, &t.Number, &t.Key, &t.Title, &t.BodyMD, &t.Status, &t.Priority, &labels,
		&t.AssigneePrincipalID, &t.AssigneeRole, &t.PRURL, &t.CommitSHA, &t.SourceTrust, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt, &t.ClosedAt,
		&t.DiscordThreadID, &guildID, &t.ActiveRunCount,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, ErrNotFound
	}
	if err != nil {
		return model.Ticket{}, err
	}
	_ = json.Unmarshal(labels, &t.Labels)
	t.DiscordURL = model.DiscordChannelURL(guildID, t.DiscordThreadID)
	if lease, err := getActiveLease(ctx, q, t.ID); err == nil {
		t.Lease = &lease
	}
	if err := populateTicketWait(ctx, q, &t); err != nil {
		return model.Ticket{}, err
	}
	if err := populateTicketRelations(ctx, q, &t); err != nil {
		return model.Ticket{}, err
	}
	return t, nil
}

func (s *Store) GetTicketByKey(ctx context.Context, key string) (model.Ticket, error) {
	return s.getTicketBy(ctx, "upper(t.key) = upper($1)", key)
}

func (s *Store) GetTicketByID(ctx context.Context, id string) (model.Ticket, error) {
	return s.getTicketBy(ctx, "t.id = $1", id)
}

func (s *Store) ListTickets(ctx context.Context, projectSlug, status, label, query string, includeClosed bool) ([]model.Ticket, error) {
	var args []any
	var conds []string
	idx := 1
	if projectSlug != "" {
		conds = append(conds, fmt.Sprintf("p.slug = $%d", idx))
		args = append(args, projectSlug)
		idx++
	}
	if status != "" {
		conds = append(conds, fmt.Sprintf("t.status = $%d", idx))
		args = append(args, status)
		idx++
	} else if !includeClosed {
		conds = append(conds, "t.status NOT IN ('done', 'wontfix')")
	}
	if label != "" {
		b, _ := json.Marshal([]string{label})
		conds = append(conds, fmt.Sprintf("t.labels @> $%d::jsonb", idx))
		args = append(args, string(b))
		idx++
	}
	if query != "" {
		conds = append(conds, fmt.Sprintf("(t.key ILIKE $%d OR t.title ILIKE $%d OR t.body_md ILIKE $%d)", idx, idx, idx))
		args = append(args, "%"+query+"%")
		idx++
	}
	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}
	sql := fmt.Sprintf(`
		SELECT t.id, t.project_id, p.slug, t.epic_id, t.number, t.key, t.title, t.body_md, t.status, t.priority, t.labels,
		       t.assignee_principal_id, t.assignee_role, t.pr_url, t.commit_sha, t.source_trust, t.created_by, t.created_at, t.updated_at, t.closed_at,
		       COALESCE(cb.discord_channel_id, ''), COALESCE(cb.discord_guild_id, ''),
		       (SELECT count(*) FROM agent_runs r WHERE r.ticket_id = t.id AND r.status IN `+activeRunStatusesSQL+`),
		       COALESCE(l.holder_label, ''), COALESCE(parent.key, '')
		FROM tickets t
		JOIN projects p ON p.id = t.project_id
		LEFT JOIN channel_bindings cb ON cb.owner_type='ticket' AND cb.owner_id=t.id AND cb.state='active' AND cb.kind='thread'
		LEFT JOIN ticket_leases l ON l.ticket_id = t.id AND l.expires_at > now()
		LEFT JOIN tickets parent ON parent.id = t.parent_id
		%s
		ORDER BY CASE t.priority WHEN 'urgent' THEN 1 WHEN 'high' THEN 2 WHEN 'medium' THEN 3 ELSE 4 END, t.created_at DESC
	`, where)

	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Ticket
	for rows.Next() {
		var t model.Ticket
		var labels []byte
		var guildID, leaseHolder string
		if err := rows.Scan(
			&t.ID, &t.ProjectID, &t.ProjectSlug, &t.EpicID, &t.Number, &t.Key, &t.Title, &t.BodyMD, &t.Status, &t.Priority, &labels,
			&t.AssigneePrincipalID, &t.AssigneeRole, &t.PRURL, &t.CommitSHA, &t.SourceTrust, &t.CreatedBy, &t.CreatedAt, &t.UpdatedAt, &t.ClosedAt,
			&t.DiscordThreadID, &guildID, &t.ActiveRunCount, &leaseHolder, &t.ParentKey,
		); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(labels, &t.Labels)
		t.DiscordURL = model.DiscordChannelURL(guildID, t.DiscordThreadID)
		if leaseHolder != "" {
			t.Lease = &model.TicketLease{TicketID: t.ID, HolderLabel: leaseHolder}
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	if err := populateTicketSummaries(ctx, s.pool, out); err != nil {
		return nil, err
	}
	if err := populateTicketWaits(ctx, s.pool, out); err != nil {
		return nil, err
	}
	return out, nil
}

type UpdateTicketParams struct {
	Title       *string
	BodyMD      *string
	Priority    *string
	Labels      []string
	HasLabels   bool
	EpicID      *string
	ClearEpic   bool
	PRURL       *string
	CommitSHA   *string
	AssigneeRol *string
	// ServerLabels lets this update add or remove the server-managed labels
	// (model.ServerManagedLabels). Only the server's own reconcilers set it:
	// any other label edit keeps those labels as they were.
	ServerLabels bool
}

func (s *Store) UpdateTicket(ctx context.Context, ticketID string, p UpdateTicketParams, actorID *string, assumedRole string) (model.Ticket, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Ticket{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cur, err := updateTicket(ctx, tx, ticketID, p, actorID, assumedRole, s.ciSettings())
	if err != nil {
		return model.Ticket{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Ticket{}, err
	}
	s.notifyTicketsChanged(cur.ID)
	return cur, nil
}

func updateTicket(ctx context.Context, tx pgx.Tx, ticketID string, p UpdateTicketParams, actorID *string, assumedRole string, cis ...CISettings) (model.Ticket, error) {
	settings := defaultCISettings()
	if len(cis) > 0 {
		settings = cis[0]
	}
	var cur model.Ticket
	var curLabels []byte
	var err error
	err = tx.QueryRow(ctx, `
		SELECT t.id, t.project_id, pr.slug, t.epic_id, t.number, t.key, t.title, t.body_md, t.status, t.priority, t.labels,
		       t.assignee_principal_id, t.assignee_role, t.pr_url, t.commit_sha, t.source_trust, t.created_by, t.created_at, t.updated_at, t.closed_at
		FROM tickets t JOIN projects pr ON pr.id = t.project_id
		WHERE t.id = $1 FOR UPDATE
	`, ticketID).Scan(
		&cur.ID, &cur.ProjectID, &cur.ProjectSlug, &cur.EpicID, &cur.Number, &cur.Key, &cur.Title, &cur.BodyMD, &cur.Status, &cur.Priority, &curLabels,
		&cur.AssigneePrincipalID, &cur.AssigneeRole, &cur.PRURL, &cur.CommitSHA, &cur.SourceTrust, &cur.CreatedBy, &cur.CreatedAt, &cur.UpdatedAt, &cur.ClosedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, ErrNotFound
	}
	if err != nil {
		return model.Ticket{}, err
	}
	_ = json.Unmarshal(curLabels, &cur.Labels)
	before := cur

	if p.Title != nil {
		cur.Title = *p.Title
	}
	if p.BodyMD != nil {
		cur.BodyMD = *p.BodyMD
	}
	if p.Priority != nil {
		cur.Priority = *p.Priority
	}
	if p.HasLabels {
		if p.Labels == nil {
			p.Labels = []string{}
		}
		cur.Labels = p.Labels
		if !p.ServerLabels {
			cur.Labels = keepServerLabels(before.Labels, p.Labels)
		}
	}
	if p.ClearEpic {
		cur.EpicID = nil
	} else if p.EpicID != nil {
		cur.EpicID = p.EpicID
	}
	if p.PRURL != nil {
		cur.PRURL = *p.PRURL
	}
	if p.CommitSHA != nil {
		cur.CommitSHA = *p.CommitSHA
	}
	if p.AssigneeRol != nil {
		cur.AssigneeRole = *p.AssigneeRol
	}

	// ci-main is reserved: updates cannot strip the label or a fingerprint,
	// and adding the label (or editing a ci-main ticket) goes through the
	// same fingerprint/coverage/cap rules as create_ticket (INFRA-71-C).
	wasCIMain := containsLabel(before.Labels, model.LabelCIMain)
	nowCIMain := containsLabel(cur.Labels, model.LabelCIMain)
	if wasCIMain || nowCIMain {
		if wasCIMain && !nowCIMain {
			return model.Ticket{}, fmt.Errorf("label %q is reserved: update_ticket cannot remove it from %s", model.LabelCIMain, cur.Key)
		}
		fps, err := ciTicketFingerprints(cur.Labels, cur.BodyMD)
		if err != nil {
			return model.Ticket{}, err
		}
		if wasCIMain {
			nowSet := make(map[string]bool, len(fps))
			for _, fp := range fps {
				nowSet[fp.Raw] = true
			}
			for _, old := range model.ExtractCIFingerprints(before.BodyMD) {
				if !nowSet[old.Raw] {
					return model.Ticket{}, fmt.Errorf("update cannot remove CI fingerprint %s from ci-main ticket %s; close the ticket instead", old.Raw, cur.Key)
				}
			}
		}
		if err := lockProjectForCITicket(ctx, tx, cur.ProjectID); err != nil {
			return model.Ticket{}, err
		}
		if err := checkCITicketRules(ctx, tx, settings, cur.ProjectID, cur.ProjectSlug, fps, cur.ID, time.Now().UTC(), !wasCIMain); err != nil {
			return model.Ticket{}, err
		}
	}

	lblBytes, _ := json.Marshal(cur.Labels)
	err = tx.QueryRow(ctx, `
		UPDATE tickets
		SET title=$2, body_md=$3, priority=$4, labels=$5::jsonb, epic_id=$6, pr_url=$7, commit_sha=$8, assignee_role=$9, updated_at=now()
		WHERE id=$1
		RETURNING updated_at
	`, cur.ID, cur.Title, cur.BodyMD, cur.Priority, string(lblBytes), cur.EpicID, cur.PRURL, cur.CommitSHA, cur.AssigneeRole).Scan(&cur.UpdatedAt)
	if err != nil {
		return model.Ticket{}, err
	}

	ev, _ := json.Marshal(map[string]any{"title": cur.Title, "priority": cur.Priority, "pr_url": cur.PRURL, "changes": ticketChanges(before, cur)})
	if _, err := tx.Exec(ctx, `
		INSERT INTO ticket_events (ticket_id, actor_principal_id, assumed_role, kind, payload)
		VALUES ($1, $2, $3, 'updated', $4::jsonb)
	`, cur.ID, actorID, assumedRole, string(ev)); err != nil {
		return model.Ticket{}, err
	}
	// Removing merge-conflict-manual lets a later automatic attempt run; clear
	// the stored reason with it, or the PR would still be refused as manual.
	if slices.Contains(before.Labels, model.LabelMergeConflictManual) && !slices.Contains(cur.Labels, model.LabelMergeConflictManual) {
		if _, err := tx.Exec(ctx, `UPDATE pull_requests SET manual_reason = '', updated_at = now() WHERE ticket_id = $1`, cur.ID); err != nil {
			return model.Ticket{}, err
		}
	}

	if _, err := events.Emit(ctx, tx, events.Event{
		Type:             events.TypeTicketUpdated,
		Source:           events.SourceProjects,
		ProjectID:        cur.ProjectID,
		TicketID:         cur.ID,
		Subject:          cur.Key,
		ActorPrincipalID: ptrString(actorID),
		TrustTier:        eventTrust(ctx, model.TrustInternal),
		CausedByRunID:    eventCausedByRunID(ctx),
		Data:             ticketUpdatedEventData(before, cur),
	}); err != nil {
		return model.Ticket{}, err
	}
	return cur, nil
}

// keepServerLabels returns requested with the server-managed labels as they
// are in before: a server label requested but not in before is dropped, one
// in before but not requested is kept (appended at the end), and one in both
// keeps its requested position. It never returns nil.
func keepServerLabels(before, requested []string) []string {
	out := []string{}
	for _, l := range requested {
		if model.IsServerManagedLabel(l) && !slices.Contains(before, l) {
			continue
		}
		out = append(out, l)
	}
	for _, l := range before {
		if model.IsServerManagedLabel(l) && !slices.Contains(out, l) {
			out = append(out, l)
		}
	}
	return out
}

// ticketChanges lists the fields an update changed, as {"from", "to"}
// (the description only as changed: it can be long).
func ticketChanges(a, b model.Ticket) map[string]any {
	ch := map[string]any{}
	add := func(k string, from, to any) { ch[k] = map[string]any{"from": from, "to": to} }
	if a.Title != b.Title {
		add("title", a.Title, b.Title)
	}
	if a.BodyMD != b.BodyMD {
		ch["body_md"] = true
	}
	if a.Priority != b.Priority {
		add("priority", a.Priority, b.Priority)
	}
	if strings.Join(a.Labels, "\x00") != strings.Join(b.Labels, "\x00") {
		add("labels", a.Labels, b.Labels)
	}
	ae, be := "", ""
	if a.EpicID != nil {
		ae = *a.EpicID
	}
	if b.EpicID != nil {
		be = *b.EpicID
	}
	if ae != be {
		add("epic_id", ae, be)
	}
	if a.PRURL != b.PRURL {
		add("pr_url", a.PRURL, b.PRURL)
	}
	if a.AssigneeRole != b.AssigneeRole {
		add("assignee_role", a.AssigneeRole, b.AssigneeRole)
	}
	return ch
}

func (s *Store) TransitionTicket(ctx context.Context, ticketID string, from, to model.TicketStatus, prURL string, actorID *string, assumedRole string) (model.Ticket, error) {
	return s.transitionTicket(ctx, ticketID, from, to, prURL, actorID, assumedRole, false)
}

// TransitionTicketSystem is TransitionTicket for lifecycle's server-driven
// transitions (finish_run/abandon/watchdog and MarkMerged). It bypasses the
// unfinished-blocker guard so delivered work and real merges are still
// recorded when a dependency was added or reopened while the run was in
// flight; the ticket is then surfaced as dependency-blocked and cannot be
// dispatched or moved forward further until blockers resolve.
func (s *Store) TransitionTicketSystem(ctx context.Context, ticketID string, from, to model.TicketStatus, prURL string, actorID *string, assumedRole string) (model.Ticket, error) {
	return s.transitionTicket(ctx, ticketID, from, to, prURL, actorID, assumedRole, true)
}

func (s *Store) transitionTicket(ctx context.Context, ticketID string, from, to model.TicketStatus, prURL string, actorID *string, assumedRole string, allowBlocked bool) (model.Ticket, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Ticket{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	cur, err := transitionTicketTx(ctx, tx, ticketID, from, to, prURL, actorID, assumedRole, allowBlocked)
	if err != nil {
		return model.Ticket{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Ticket{}, err
	}
	s.notifyTicketsChanged(cur.ID)
	return cur, nil
}

func transitionTicketTx(ctx context.Context, tx pgx.Tx, ticketID string, from, to model.TicketStatus, prURL string, actorID *string, assumedRole string, allowBlocked bool) (model.Ticket, error) {
	// Lock the ticket row first so a concurrent dependency link edit either
	// commits before this check (and blocks the transition) or waits behind
	// the transition and sees its result. Read the current status to keep the
	// existing compare-and-swap behavior for a stale "from".
	var lockKey string
	var lockStatus model.TicketStatus
	err := tx.QueryRow(ctx, `SELECT key, status FROM tickets WHERE id = $1 FOR UPDATE`, ticketID).Scan(&lockKey, &lockStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, ErrConflict
	}
	if err != nil {
		return model.Ticket{}, err
	}
	if lockStatus != from {
		return model.Ticket{}, ErrConflict
	}
	if !allowBlocked && to != lockStatus && to.RequiresDependenciesResolved() {
		blockers, err := unresolvedBlockers(ctx, tx, ticketID)
		if err != nil {
			return model.Ticket{}, err
		}
		if len(blockers) > 0 {
			return model.Ticket{}, &DependencyBlockedError{TicketKey: lockKey, Blockers: blockers}
		}
	}

	var closedExpr string
	if to == model.StatusDone || to == model.StatusWontFix {
		closedExpr = "COALESCE(closed_at, now())"
	} else {
		closedExpr = "NULL"
	}

	var cur model.Ticket
	var labels []byte
	err = tx.QueryRow(ctx, fmt.Sprintf(`
		UPDATE tickets
		SET status = $2,
		    pr_url = CASE WHEN $4 <> '' THEN $4 ELSE pr_url END,
		    updated_at = now(),
		    closed_at = %s
		WHERE id = $1 AND status = $3
		RETURNING id, project_id, epic_id, number, key, title, body_md, status, priority, labels,
		          assignee_principal_id, assignee_role, pr_url, commit_sha, source_trust, created_by, created_at, updated_at, closed_at
	`, closedExpr), ticketID, string(to), string(from), prURL).Scan(
		&cur.ID, &cur.ProjectID, &cur.EpicID, &cur.Number, &cur.Key, &cur.Title, &cur.BodyMD, &cur.Status, &cur.Priority, &labels,
		&cur.AssigneePrincipalID, &cur.AssigneeRole, &cur.PRURL, &cur.CommitSHA, &cur.SourceTrust, &cur.CreatedBy, &cur.CreatedAt, &cur.UpdatedAt, &cur.ClosedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, ErrConflict
	}
	if err != nil {
		return model.Ticket{}, err
	}
	_ = json.Unmarshal(labels, &cur.Labels)

	ev, _ := json.Marshal(map[string]any{"from": from, "to": to, "pr_url": cur.PRURL})
	if _, err := tx.Exec(ctx, `
		INSERT INTO ticket_events (ticket_id, actor_principal_id, assumed_role, kind, payload)
		VALUES ($1, $2, $3, 'transition', $4::jsonb)
	`, cur.ID, actorID, assumedRole, string(ev)); err != nil {
		return model.Ticket{}, err
	}

	if _, err := events.Emit(ctx, tx, events.Event{
		Type:             events.TypeTicketTransitioned,
		Source:           events.SourceProjects,
		ProjectID:        cur.ProjectID,
		TicketID:         cur.ID,
		Subject:          cur.Key,
		ActorPrincipalID: ptrString(actorID),
		TrustTier:        eventTrust(ctx, model.TrustInternal),
		CausedByRunID:    eventCausedByRunID(ctx),
		Data:             events.TicketTransitionedData{From: from, To: to, PRURL: cur.PRURL},
	}); err != nil {
		return model.Ticket{}, err
	}
	return cur, nil
}

func (s *Store) ListTicketEvents(ctx context.Context, ticketID string) ([]model.TicketEvent, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT e.id, e.ticket_id, e.actor_principal_id, COALESCE(p.display_name, ''), e.assumed_role, e.kind, e.payload, e.created_at
		FROM ticket_events e
		LEFT JOIN principals p ON p.id = e.actor_principal_id
		WHERE e.ticket_id = $1
		ORDER BY e.created_at ASC
	`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.TicketEvent
	for rows.Next() {
		var ev model.TicketEvent
		if err := rows.Scan(&ev.ID, &ev.TicketID, &ev.ActorPrincipalID, &ev.ActorDisplay, &ev.AssumedRole, &ev.Kind, &ev.Payload, &ev.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// LastTransitionTo returns when a ticket last moved into a status.
func (s *Store) LastTransitionTo(ctx context.Context, ticketID string, to model.TicketStatus) (*time.Time, error) {
	var t *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT max(created_at) FROM ticket_events
		WHERE ticket_id = $1 AND kind = 'transition' AND payload->>'to' = $2
	`, ticketID, string(to)).Scan(&t)
	return t, err
}

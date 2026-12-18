package store

// Ticket relationships (INFRA-96-A): parent/subtask links and hard-blocking
// dependencies. The store owns validation and enforcement so every surface
// (web, MCP, Discord, lifecycle) sees the same rules:
//
//   - Parent and dependency links are within one project only, with no
//     self-links or cycles (checked with recursive CTEs while the ticket rows
//     are locked). One ticket has at most one parent; clearing it is an
//     explicit SetTicketParent(ticketID, "", ...).
//   - Link edits on done/wontfix tickets are refused; reads are fine. Adding
//     an existing dependency is idempotent. Every actual link change writes a
//     ticket_events audit row and a ticket.updated event in the same
//     transaction as the change.
//   - Dependency direction: ticket_id depends on blocker_id. Only done and
//     wontfix satisfy a dependency; every other status (including an
//     in-flight blocker) blocks. Blocking is computed from blocker status, so
//     reopening a blocker re-blocks dependents automatically.
//   - createRunTx and transitionTicket lock the ticket row and check
//     unfinished blockers, returning *DependencyBlockedError (which wraps
//     ErrDependencyBlocked). Adding a link to a ticket that already has an
//     active run or is in review is allowed and does not cancel work or
//     change its status; lifecycle's system transitions bypass the guard so
//     delivered work and merges are still recorded.
//
// Detail and list enrichment is set-based: GetTicketByKey runs the relation
// queries for one ticket, while ListTickets bulk-loads summaries for all
// returned tickets instead of querying per row (the web UI polls it).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

var (
	// ErrDependencyBlocked is wrapped by *DependencyBlockedError when a
	// dispatch or forward transition is refused because of unfinished
	// blockers.
	ErrDependencyBlocked = errors.New("ticket is blocked by unfinished dependencies")
	// ErrTicketClosed rejects link edits on done/wontfix tickets.
	ErrTicketClosed = errors.New("ticket is closed")
	// ErrSelfRelation rejects a parent or dependency edge to the ticket itself.
	ErrSelfRelation = errors.New("a ticket cannot be linked to itself")
	// ErrRelationCycle rejects a parent or dependency edge that would cycle.
	ErrRelationCycle = errors.New("ticket relation would create a cycle")
	// ErrCrossProject rejects links across projects.
	ErrCrossProject = errors.New("tickets must be in the same project")
)

// DependencyBlockedError is the typed refusal for dispatch and forward
// transitions when a ticket has unfinished blockers. Blockers carries the
// unresolved blockers with their statuses and in-flight flags.
type DependencyBlockedError struct {
	TicketKey string
	Blockers  []model.TicketDependency
}

func (e *DependencyBlockedError) Error() string {
	if len(e.Blockers) == 0 {
		return e.TicketKey + " is blocked by unfinished dependencies"
	}
	parts := make([]string, 0, len(e.Blockers))
	for _, b := range e.Blockers {
		ref := fmt.Sprintf("%s (%s)", b.Key, b.Status)
		if b.Stacked {
			if b.StackSatisfied {
				ref = fmt.Sprintf("%s (%s, stacked dependency satisfied; done still requires the blocker to be done or wontfix)", b.Key, b.Status)
			} else {
				ref = fmt.Sprintf("%s (%s, stacked dependency invalidated: re-stack with stack_dependency or unstack)", b.Key, b.Status)
			}
		}
		parts = append(parts, ref)
	}
	return fmt.Sprintf("%s is blocked by %s", e.TicketKey, strings.Join(parts, ", "))
}

// Unwrap makes errors.Is(err, ErrDependencyBlocked) true.
func (e *DependencyBlockedError) Unwrap() error { return ErrDependencyBlocked }

// linkTicketRow is the locked ticket projection the link mutations need.
type linkTicketRow struct {
	ID        string
	ProjectID string
	Key       string
	PRURL     string
	Status    model.TicketStatus
	ParentID  *string
}

func scanLinkTicketRow(row rowScanner) (linkTicketRow, error) {
	var t linkTicketRow
	err := row.Scan(&t.ID, &t.ProjectID, &t.Key, &t.PRURL, &t.Status, &t.ParentID)
	return t, err
}

// lookupTicketByID reads a ticket without locking (used only to discover the
// rows to lock in deterministic order; the locked read is authoritative).
func lookupTicketByID(ctx context.Context, q querier, id string) (linkTicketRow, error) {
	t, err := scanLinkTicketRow(q.QueryRow(ctx, `
		SELECT id, project_id, key, pr_url, status, parent_id FROM tickets WHERE id = $1
	`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return linkTicketRow{}, fmt.Errorf("%w: ticket %s", ErrNotFound, id)
	}
	return t, err
}

// lookupTicketByKey reads a ticket by key without locking (same purpose).
func lookupTicketByKey(ctx context.Context, q querier, key string) (linkTicketRow, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return linkTicketRow{}, fmt.Errorf("%w: empty ticket key", ErrNotFound)
	}
	t, err := scanLinkTicketRow(q.QueryRow(ctx, `
		SELECT id, project_id, key, pr_url, status, parent_id FROM tickets WHERE upper(key) = upper($1)
	`, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return linkTicketRow{}, fmt.Errorf("%w: ticket %s", ErrNotFound, key)
	}
	return t, err
}

// lockLinkTickets locks the given ticket rows in id order so concurrent link
// edits, transitions and dispatches serialize without deadlocking. The
// returned map has the fresh locked rows.
func lockLinkTickets(ctx context.Context, tx pgx.Tx, ids ...string) (map[string]linkTicketRow, error) {
	uniq := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		uniq = append(uniq, id)
	}
	sort.Strings(uniq)
	out := make(map[string]linkTicketRow, len(uniq))
	for _, id := range uniq {
		t, err := scanLinkTicketRow(tx.QueryRow(ctx, `
			SELECT id, project_id, key, pr_url, status, parent_id FROM tickets WHERE id = $1 FOR UPDATE
		`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, fmt.Errorf("%w: ticket %s", ErrNotFound, id)
		}
		if err != nil {
			return nil, err
		}
		out[id] = t
	}
	return out, nil
}

func closedLinkError(t linkTicketRow) error {
	return fmt.Errorf("%w: %s is %s", ErrTicketClosed, t.Key, t.Status)
}

// listDependencyKeys returns a ticket's direct blocker keys in key order.
// The result is never nil so audit JSON writes [] rather than null.
func listDependencyKeys(ctx context.Context, q querier, ticketID string) ([]string, error) {
	rows, err := q.Query(ctx, `
		SELECT b.key
		FROM ticket_dependencies d
		JOIN tickets b ON b.id = d.blocker_id
		WHERE d.ticket_id = $1
		ORDER BY b.key
	`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		out = append(out, key)
	}
	return out, rows.Err()
}

// linkChangeTarget is what the audit/event writer needs from the changed
// ticket.
type linkChangeTarget struct {
	ID        string
	ProjectID string
	Key       string
	PRURL     string
}

// recordTicketLinkChange writes the ticket_events audit row and emits the
// existing ticket.updated event for a link mutation, in the caller's
// transaction. changes has the same {"from","to"} shape as updateTicket's
// ticketChanges.
func recordTicketLinkChange(ctx context.Context, tx pgx.Tx, t linkChangeTarget, actorID *string, assumedRole string, changes map[string]any) error {
	payload, err := json.Marshal(map[string]any{"changes": changes})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO ticket_events (ticket_id, actor_principal_id, assumed_role, kind, payload)
		VALUES ($1, $2, $3, 'updated', $4::jsonb)
	`, t.ID, actorID, assumedRole, string(payload)); err != nil {
		return err
	}
	fields := make([]string, 0, len(changes))
	for name := range changes {
		fields = append(fields, name)
	}
	sort.Strings(fields)
	_, err = events.Emit(ctx, tx, events.Event{
		Type:             events.TypeTicketUpdated,
		Source:           events.SourceProjects,
		ProjectID:        t.ProjectID,
		TicketID:         t.ID,
		Subject:          t.Key,
		ActorPrincipalID: ptrString(actorID),
		TrustTier:        eventTrust(ctx, model.TrustInternal),
		CausedByRunID:    eventCausedByRunID(ctx),
		Data: events.TicketUpdatedData{
			Fields: fields,
			PRURL:  t.PRURL,
		},
	})
	return err
}

// unresolvedBlockers returns the ticket's blockers whose status is not
// done/wontfix and that are not currently stack-satisfied, ordered by key.
// These are the dependencies that block dispatch and forward transitions
// other than done.
func unresolvedBlockers(ctx context.Context, q querier, ticketID string) ([]model.TicketDependency, error) {
	return unresolvedBlockersFor(ctx, q, ticketID, true)
}

// unresolvedBlockersFor returns unfinished blockers ordered by key. When
// allowStacked is false (used when transitioning to done), even a satisfied
// stacked edge still blocks until the blocker is done/wontfix.
func unresolvedBlockersFor(ctx context.Context, q querier, ticketID string, allowStacked bool) ([]model.TicketDependency, error) {
	rows, err := q.Query(ctx, `
		SELECT b.key, b.title, b.status,
		       EXISTS(SELECT 1 FROM agent_runs r WHERE r.ticket_id = b.id AND r.status IN `+activeRunStatusesSQL+`),
		       d.stacked,
		       `+stackSatisfiedSQL+`,
		       d.stack_base_ref,
		       d.stack_base_pr_url,
		       d.stack_link_status
		FROM ticket_dependencies d
		JOIN tickets b ON b.id = d.blocker_id
		JOIN projects bp ON bp.id = b.project_id
		LEFT JOIN pull_requests bpr ON bpr.ticket_id = b.id AND bpr.pr_url = d.stack_base_pr_url
		LEFT JOIN ticket_dependencies bd ON bd.ticket_id = b.id AND bd.stacked
		WHERE d.ticket_id = $1
		  AND b.status NOT IN ('done', 'wontfix')
		  AND (NOT $2 OR NOT `+stackSatisfiedSQL+`)
		ORDER BY b.key
	`, ticketID, allowStacked)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.TicketDependency
	for rows.Next() {
		var d model.TicketDependency
		if err := rows.Scan(&d.Key, &d.Title, &d.Status, &d.InFlight, &d.Stacked, &d.StackSatisfied, &d.StackBaseRef, &d.StackBasePRURL, &d.StackLinkStatus); err != nil {
			return nil, err
		}
		d.Resolved = d.Status.SatisfiesDependency()
		out = append(out, d)
	}
	return out, rows.Err()
}

// getTicketParent returns the ticket's direct parent, or nil when it has none.
func getTicketParent(ctx context.Context, q querier, ticketID string) (*model.TicketRef, error) {
	var key, title, status string
	err := q.QueryRow(ctx, `
		SELECT COALESCE(p.key, ''), COALESCE(p.title, ''), COALESCE(p.status, '')
		FROM tickets t
		LEFT JOIN tickets p ON p.id = t.parent_id
		WHERE t.id = $1
	`, ticketID).Scan(&key, &title, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: ticket %s", ErrNotFound, ticketID)
	}
	if err != nil {
		return nil, err
	}
	if key == "" {
		return nil, nil
	}
	return &model.TicketRef{Key: key, Title: title, Status: model.TicketStatus(status)}, nil
}

func listTicketSubtasks(ctx context.Context, q querier, ticketID string) ([]model.TicketRef, error) {
	rows, err := q.Query(ctx, `
		SELECT key, title, status
		FROM tickets
		WHERE parent_id = $1
		ORDER BY number
	`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.TicketRef
	for rows.Next() {
		var r model.TicketRef
		if err := rows.Scan(&r.Key, &r.Title, &r.Status); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func listTicketBlockedBy(ctx context.Context, q querier, ticketID string) ([]model.TicketDependency, error) {
	rows, err := q.Query(ctx, `
		SELECT b.key, b.title, b.status,
		       EXISTS(SELECT 1 FROM agent_runs r WHERE r.ticket_id = b.id AND r.status IN `+activeRunStatusesSQL+`),
		       d.stacked,
		       `+stackSatisfiedSQL+`,
		       d.stack_base_ref,
		       d.stack_base_pr_url,
		       d.stack_link_status
		FROM ticket_dependencies d
		JOIN tickets b ON b.id = d.blocker_id
		JOIN projects bp ON bp.id = b.project_id
		LEFT JOIN pull_requests bpr ON bpr.ticket_id = b.id AND bpr.pr_url = d.stack_base_pr_url
		LEFT JOIN ticket_dependencies bd ON bd.ticket_id = b.id AND bd.stacked
		WHERE d.ticket_id = $1
		ORDER BY b.key
	`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.TicketDependency
	for rows.Next() {
		var d model.TicketDependency
		if err := rows.Scan(&d.Key, &d.Title, &d.Status, &d.InFlight, &d.Stacked, &d.StackSatisfied, &d.StackBaseRef, &d.StackBasePRURL, &d.StackLinkStatus); err != nil {
			return nil, err
		}
		d.Resolved = d.Status.SatisfiesDependency()
		out = append(out, d)
	}
	return out, rows.Err()
}

func listTicketBlocks(ctx context.Context, q querier, ticketID string) ([]model.TicketDependency, error) {
	rows, err := q.Query(ctx, `
		SELECT t.key, t.title, t.status,
		       EXISTS(SELECT 1 FROM agent_runs r WHERE r.ticket_id = t.id AND r.status IN `+activeRunStatusesSQL+`),
		       d.stacked,
		       `+stackSatisfiedSQL+`,
		       d.stack_base_ref,
		       d.stack_base_pr_url,
		       d.stack_link_status
		FROM ticket_dependencies d
		JOIN tickets t ON t.id = d.ticket_id
		JOIN tickets b ON b.id = d.blocker_id
		JOIN projects bp ON bp.id = b.project_id
		LEFT JOIN pull_requests bpr ON bpr.ticket_id = b.id AND bpr.pr_url = d.stack_base_pr_url
		LEFT JOIN ticket_dependencies bd ON bd.ticket_id = b.id AND bd.stacked
		WHERE d.blocker_id = $1
		ORDER BY t.key
	`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.TicketDependency
	for rows.Next() {
		var d model.TicketDependency
		if err := rows.Scan(&d.Key, &d.Title, &d.Status, &d.InFlight, &d.Stacked, &d.StackSatisfied, &d.StackBaseRef, &d.StackBasePRURL, &d.StackLinkStatus); err != nil {
			return nil, err
		}
		d.Resolved = d.Status.SatisfiesDependency()
		out = append(out, d)
	}
	return out, rows.Err()
}

// populateTicketRelations fills a detail ticket with its parent, direct
// subtasks, blocked_by and blocks lists plus the summary fields derived from
// them. Set-based across the ticket's relations; used for a single ticket.
func populateTicketRelations(ctx context.Context, q querier, t *model.Ticket) error {
	parent, err := getTicketParent(ctx, q, t.ID)
	if err != nil {
		return err
	}
	t.Parent = parent
	subtasks, err := listTicketSubtasks(ctx, q, t.ID)
	if err != nil {
		return err
	}
	t.Subtasks = subtasks
	blockedBy, err := listTicketBlockedBy(ctx, q, t.ID)
	if err != nil {
		return err
	}
	t.BlockedBy = blockedBy
	blocks, err := listTicketBlocks(ctx, q, t.ID)
	if err != nil {
		return err
	}
	t.Blocks = blocks

	t.ParentKey = ""
	if t.Parent != nil {
		t.ParentKey = t.Parent.Key
	}
	t.SubtaskTotal = len(t.Subtasks)
	t.SubtaskDone = 0
	for _, s := range t.Subtasks {
		if s.Status.SatisfiesDependency() {
			t.SubtaskDone++
		}
	}
	t.DependencyBlocked = false
	t.BlockedByKeys = nil
	t.BlockedByCount = 0
	for _, b := range t.BlockedBy {
		if !b.Status.SatisfiesDependency() && !b.StackSatisfied {
			t.DependencyBlocked = true
			t.BlockedByKeys = append(t.BlockedByKeys, b.Key)
			t.BlockedByCount++
		}
	}
	return nil
}

// populateTicketSummaries bulk-loads list summary fields for tickets in a
// fixed number of queries (no per-ticket N+1): subtask progress, blocked_by
// summaries with stacked dependency metadata, and unresolved blocker
// keys/count/flag. ListTickets has already filled ParentKey from its parent
// join.
func populateTicketSummaries(ctx context.Context, q querier, tickets []model.Ticket) error {
	if len(tickets) == 0 {
		return nil
	}
	ids := make([]string, len(tickets))
	index := make(map[string]int, len(tickets))
	for i := range tickets {
		ids[i] = tickets[i].ID
		index[tickets[i].ID] = i
		tickets[i].DependencyBlocked = false
		tickets[i].BlockedBy = nil
		tickets[i].BlockedByKeys = nil
		tickets[i].BlockedByCount = 0
	}

	rows, err := q.Query(ctx, `
		SELECT parent_id, count(*), count(*) FILTER (WHERE status IN ('done', 'wontfix'))
		FROM tickets
		WHERE parent_id = ANY($1)
		GROUP BY parent_id
	`, ids)
	if err != nil {
		return err
	}
	for rows.Next() {
		var parentID string
		var total, done int
		if err := rows.Scan(&parentID, &total, &done); err != nil {
			rows.Close()
			return err
		}
		if i, ok := index[parentID]; ok {
			tickets[i].SubtaskTotal = total
			tickets[i].SubtaskDone = done
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	rows, err = q.Query(ctx, `
		SELECT d.ticket_id, b.key, b.title, b.status,
		       EXISTS(SELECT 1 FROM agent_runs r WHERE r.ticket_id = b.id AND r.status IN `+activeRunStatusesSQL+`),
		       d.stacked,
		       `+stackSatisfiedSQL+`,
		       d.stack_base_ref,
		       d.stack_base_pr_url,
		       d.stack_link_status
		FROM ticket_dependencies d
		JOIN tickets b ON b.id = d.blocker_id
		JOIN projects bp ON bp.id = b.project_id
		LEFT JOIN pull_requests bpr ON bpr.ticket_id = b.id AND bpr.pr_url = d.stack_base_pr_url
		LEFT JOIN ticket_dependencies bd ON bd.ticket_id = b.id AND bd.stacked
		WHERE d.ticket_id = ANY($1)
		ORDER BY d.ticket_id, b.key
	`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var ticketID string
		var d model.TicketDependency
		if err := rows.Scan(&ticketID, &d.Key, &d.Title, &d.Status, &d.InFlight, &d.Stacked, &d.StackSatisfied, &d.StackBaseRef, &d.StackBasePRURL, &d.StackLinkStatus); err != nil {
			return err
		}
		d.Resolved = d.Status.SatisfiesDependency()
		if i, ok := index[ticketID]; ok {
			tickets[i].BlockedBy = append(tickets[i].BlockedBy, d)
			if !d.Resolved && !d.StackSatisfied {
				tickets[i].DependencyBlocked = true
				tickets[i].BlockedByKeys = append(tickets[i].BlockedByKeys, d.Key)
				tickets[i].BlockedByCount++
			}
		}
	}
	return rows.Err()
}

// ── Exported read helpers ────────────────────────────────────────────────────

// GetTicketParent returns a ticket's direct parent, or nil if it is top-level.
func (s *Store) GetTicketParent(ctx context.Context, ticketID string) (*model.TicketRef, error) {
	return getTicketParent(ctx, s.pool, ticketID)
}

// ListTicketSubtasks returns a ticket's direct subtasks in creation order.
func (s *Store) ListTicketSubtasks(ctx context.Context, ticketID string) ([]model.TicketRef, error) {
	return listTicketSubtasks(ctx, s.pool, ticketID)
}

// ListTicketBlockedBy returns every ticket this ticket directly depends on
// (resolved and unresolved), ordered by key.
func (s *Store) ListTicketBlockedBy(ctx context.Context, ticketID string) ([]model.TicketDependency, error) {
	return listTicketBlockedBy(ctx, s.pool, ticketID)
}

// ListTicketBlocks returns every ticket that directly depends on this ticket,
// ordered by key.
func (s *Store) ListTicketBlocks(ctx context.Context, ticketID string) ([]model.TicketDependency, error) {
	return listTicketBlocks(ctx, s.pool, ticketID)
}

// ListUnresolvedTicketBlockers returns only the ticket's unfinished blockers
// (everything except done/wontfix), ordered by key.
func (s *Store) ListUnresolvedTicketBlockers(ctx context.Context, ticketID string) ([]model.TicketDependency, error) {
	return unresolvedBlockers(ctx, s.pool, ticketID)
}

// ── Link mutations ───────────────────────────────────────────────────────────

// SetTicketParent sets or clears a ticket's parent. An empty parentKey clears
// it explicitly; a parent must be in the same project, not the ticket itself
// and not one of its descendants. Returns the updated detail ticket.
func (s *Store) SetTicketParent(ctx context.Context, ticketID, parentKey string, actorID *string, assumedRole string) (model.Ticket, error) {
	parentKey = strings.TrimSpace(parentKey)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Ticket{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	subjectLookup, err := lookupTicketByID(ctx, tx, ticketID)
	if err != nil {
		return model.Ticket{}, err
	}
	parentID := ""
	if parentKey != "" {
		p, err := lookupTicketByKey(ctx, tx, parentKey)
		if err != nil {
			return model.Ticket{}, err
		}
		if p.ID == subjectLookup.ID {
			return model.Ticket{}, fmt.Errorf("%w: %s", ErrSelfRelation, subjectLookup.Key)
		}
		if p.ProjectID != subjectLookup.ProjectID {
			return model.Ticket{}, fmt.Errorf("%w: %s is in another project", ErrCrossProject, p.Key)
		}
		parentID = p.ID
	}

	locked, err := lockLinkTickets(ctx, tx, subjectLookup.ID, parentID)
	if err != nil {
		return model.Ticket{}, err
	}
	subject := locked[subjectLookup.ID]
	if subject.Status.SatisfiesDependency() {
		return model.Ticket{}, closedLinkError(subject)
	}
	if parentID != "" {
		p := locked[parentID]
		if p.ProjectID != subject.ProjectID {
			return model.Ticket{}, fmt.Errorf("%w: %s is in another project", ErrCrossProject, p.Key)
		}
		var cycle bool
		if err := tx.QueryRow(ctx, `
			WITH RECURSIVE ancestors(id) AS (
				SELECT parent_id FROM tickets WHERE id = $1 AND parent_id IS NOT NULL
				UNION
				SELECT t.parent_id
				FROM tickets t
				JOIN ancestors a ON t.id = a.id
				WHERE t.parent_id IS NOT NULL
			)
			SELECT EXISTS(SELECT 1 FROM ancestors WHERE id = $2)
		`, parentID, subject.ID).Scan(&cycle); err != nil {
			return model.Ticket{}, err
		}
		if cycle {
			return model.Ticket{}, fmt.Errorf("%w: %s cannot be a subtask of its descendant %s", ErrRelationCycle, subject.Key, p.Key)
		}
	}

	oldParentID := ""
	if subject.ParentID != nil {
		oldParentID = *subject.ParentID
	}
	if oldParentID == parentID {
		// Idempotent no-op; still return the current detail ticket.
		return getTicketBy(ctx, tx, "t.id = $1", subject.ID)
	}

	oldKey := ""
	if oldParentID != "" {
		if err := tx.QueryRow(ctx, `SELECT key FROM tickets WHERE id = $1`, oldParentID).Scan(&oldKey); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return model.Ticket{}, err
		}
	}
	newKey := ""
	if parentID != "" {
		newKey = locked[parentID].Key
	}
	var parentArg any
	if parentID != "" {
		parentArg = parentID
	}
	if _, err := tx.Exec(ctx, `UPDATE tickets SET parent_id = $2, updated_at = now() WHERE id = $1`, subject.ID, parentArg); err != nil {
		return model.Ticket{}, err
	}
	changes := map[string]any{
		"parent_id": map[string]any{"from": oldKey, "to": newKey},
	}
	if err := recordTicketLinkChange(ctx, tx, linkChangeTarget{
		ID: subject.ID, ProjectID: subject.ProjectID, Key: subject.Key, PRURL: subject.PRURL,
	}, actorID, assumedRole, changes); err != nil {
		return model.Ticket{}, err
	}
	updated, err := getTicketBy(ctx, tx, "t.id = $1", subject.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Ticket{}, err
	}
	s.notifyTicketsChanged(updated.ID)
	return updated, nil
}

// AddTicketDependency records that ticketID depends on blockerKey (same
// project, not itself, no cycle). Adding an existing edge is idempotent and
// writes no duplicate audit/event. Returns the updated detail ticket.
func (s *Store) AddTicketDependency(ctx context.Context, ticketID, blockerKey string, actorID *string, assumedRole string) (model.Ticket, error) {
	blockerKey = strings.TrimSpace(blockerKey)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Ticket{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	subjectLookup, err := lookupTicketByID(ctx, tx, ticketID)
	if err != nil {
		return model.Ticket{}, err
	}
	blockerLookup, err := lookupTicketByKey(ctx, tx, blockerKey)
	if err != nil {
		return model.Ticket{}, err
	}
	if blockerLookup.ID == subjectLookup.ID {
		return model.Ticket{}, fmt.Errorf("%w: %s", ErrSelfRelation, subjectLookup.Key)
	}
	if blockerLookup.ProjectID != subjectLookup.ProjectID {
		return model.Ticket{}, fmt.Errorf("%w: %s is in another project", ErrCrossProject, blockerLookup.Key)
	}

	locked, err := lockLinkTickets(ctx, tx, subjectLookup.ID, blockerLookup.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	subject := locked[subjectLookup.ID]
	blocker := locked[blockerLookup.ID]
	if subject.Status.SatisfiesDependency() {
		return model.Ticket{}, closedLinkError(subject)
	}
	if blocker.ProjectID != subject.ProjectID {
		return model.Ticket{}, fmt.Errorf("%w: %s is in another project", ErrCrossProject, blocker.Key)
	}

	var exists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM ticket_dependencies WHERE ticket_id = $1 AND blocker_id = $2)
	`, subject.ID, blocker.ID).Scan(&exists); err != nil {
		return model.Ticket{}, err
	}
	if exists {
		return getTicketBy(ctx, tx, "t.id = $1", subject.ID)
	}

	var cycle bool
	if err := tx.QueryRow(ctx, `
		WITH RECURSIVE blockers(id) AS (
			SELECT blocker_id FROM ticket_dependencies WHERE ticket_id = $1
			UNION
			SELECT d.blocker_id
			FROM ticket_dependencies d
			JOIN blockers b ON d.ticket_id = b.id
		)
		SELECT EXISTS(SELECT 1 FROM blockers WHERE id = $2)
	`, blocker.ID, subject.ID).Scan(&cycle); err != nil {
		return model.Ticket{}, err
	}
	if cycle {
		return model.Ticket{}, fmt.Errorf("%w: %s already depends on %s", ErrRelationCycle, blocker.Key, subject.Key)
	}

	oldKeys, err := listDependencyKeys(ctx, tx, subject.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO ticket_dependencies (ticket_id, blocker_id, created_by)
		VALUES ($1, $2, $3)
	`, subject.ID, blocker.ID, actorID); err != nil {
		return model.Ticket{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE tickets SET updated_at = now() WHERE id = $1`, subject.ID); err != nil {
		return model.Ticket{}, err
	}
	newKeys, err := listDependencyKeys(ctx, tx, subject.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	changes := map[string]any{
		"dependencies": map[string]any{"from": oldKeys, "to": newKeys},
	}
	if err := recordTicketLinkChange(ctx, tx, linkChangeTarget{
		ID: subject.ID, ProjectID: subject.ProjectID, Key: subject.Key, PRURL: subject.PRURL,
	}, actorID, assumedRole, changes); err != nil {
		return model.Ticket{}, err
	}
	updated, err := getTicketBy(ctx, tx, "t.id = $1", subject.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Ticket{}, err
	}
	s.notifyTicketsChanged(updated.ID)
	return updated, nil
}

// RemoveTicketDependency removes ticketID's dependency on blockerKey.
// Removing an edge that does not exist returns ErrNotFound; link edits on
// done/wontfix tickets are refused. Returns the updated detail ticket.
func (s *Store) RemoveTicketDependency(ctx context.Context, ticketID, blockerKey string, actorID *string, assumedRole string) (model.Ticket, error) {
	blockerKey = strings.TrimSpace(blockerKey)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return model.Ticket{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	subjectLookup, err := lookupTicketByID(ctx, tx, ticketID)
	if err != nil {
		return model.Ticket{}, err
	}
	blockerLookup, err := lookupTicketByKey(ctx, tx, blockerKey)
	if err != nil {
		return model.Ticket{}, err
	}
	if blockerLookup.ID == subjectLookup.ID {
		return model.Ticket{}, fmt.Errorf("%w: %s", ErrSelfRelation, subjectLookup.Key)
	}
	if blockerLookup.ProjectID != subjectLookup.ProjectID {
		return model.Ticket{}, fmt.Errorf("%w: %s is in another project", ErrCrossProject, blockerLookup.Key)
	}

	locked, err := lockLinkTickets(ctx, tx, subjectLookup.ID, blockerLookup.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	subject := locked[subjectLookup.ID]
	blocker := locked[blockerLookup.ID]
	if subject.Status.SatisfiesDependency() {
		return model.Ticket{}, closedLinkError(subject)
	}
	if blocker.ProjectID != subject.ProjectID {
		return model.Ticket{}, fmt.Errorf("%w: %s is in another project", ErrCrossProject, blocker.Key)
	}

	oldKeys, err := listDependencyKeys(ctx, tx, subject.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	var wasStacked bool
	var prevLinkStatus string
	err = tx.QueryRow(ctx, `
		SELECT stacked, stack_link_status
		FROM ticket_dependencies WHERE ticket_id = $1 AND blocker_id = $2
	`, subject.ID, blocker.ID).Scan(&wasStacked, &prevLinkStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		return model.Ticket{}, fmt.Errorf("%w: %s does not depend on %s", ErrNotFound, subject.Key, blocker.Key)
	}
	if err != nil {
		return model.Ticket{}, err
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM ticket_dependencies WHERE ticket_id = $1 AND blocker_id = $2
	`, subject.ID, blocker.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	if tag.RowsAffected() == 0 {
		return model.Ticket{}, fmt.Errorf("%w: %s does not depend on %s", ErrNotFound, subject.Key, blocker.Key)
	}
	if _, err := tx.Exec(ctx, `UPDATE tickets SET updated_at = now() WHERE id = $1`, subject.ID); err != nil {
		return model.Ticket{}, err
	}
	newKeys, err := listDependencyKeys(ctx, tx, subject.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	changes := map[string]any{
		"dependencies": map[string]any{"from": oldKeys, "to": newKeys},
	}
	if err := recordTicketLinkChange(ctx, tx, linkChangeTarget{
		ID: subject.ID, ProjectID: subject.ProjectID, Key: subject.Key, PRURL: subject.PRURL,
	}, actorID, assumedRole, changes); err != nil {
		return model.Ticket{}, err
	}
	updated, err := getTicketBy(ctx, tx, "t.id = $1", subject.ID)
	if err != nil {
		return model.Ticket{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return model.Ticket{}, err
	}
	s.notifyTicketsChanged(updated.ID)
	if wasStacked {
		msg := fmt.Sprintf("Stacked dependency %s -> %s removed.", subject.Key, blocker.Key)
		if prevLinkStatus == StackLinkStatusLinked {
			msg += " Projects does not automatically run gh stack unstack on GitHub—unstack manually there if desired."
		}
		s.postStackedDepNotices(ctx, []StackedDepNotice{{
			ProjectID:    subject.ProjectID,
			DependentID:  subject.ID,
			DependentKey: subject.Key,
			BlockerKey:   blocker.Key,
			Content:      msg,
		}})
	}
	return updated, nil
}

// createTicketLinkPlan is the resolved/locked link input for CreateTicket.
type createTicketLinkPlan struct {
	ParentID  *string
	ParentKey string
	DependsOn []createTicketDependency
}

type createTicketDependency struct {
	ID  string
	Key string
}

// planCreateTicketLinks resolves and locks CreateTicket's initial parent and
// dependencies inside the creation transaction. The new ticket has no row
// yet, so self/cycle checks are impossible here; only same-project, existence
// and open-status validation apply. Referenced rows are locked in id order so
// creation serializes with link edits/transitions on existing tickets.
func planCreateTicketLinks(ctx context.Context, tx pgx.Tx, projectID string, status model.TicketStatus, parentKey string, dependsOn []string) (createTicketLinkPlan, error) {
	parentKey = strings.TrimSpace(parentKey)
	rawDeps := make([]string, 0, len(dependsOn))
	for _, k := range dependsOn {
		if k = strings.TrimSpace(k); k != "" {
			rawDeps = append(rawDeps, k)
		}
	}
	var plan createTicketLinkPlan
	if parentKey == "" && len(rawDeps) == 0 {
		return plan, nil
	}
	if status.SatisfiesDependency() {
		return plan, fmt.Errorf("%w: cannot add links to a new %s ticket", ErrTicketClosed, status)
	}

	lookupParent := func() (linkTicketRow, error) {
		if parentKey == "" {
			return linkTicketRow{}, nil
		}
		return lookupTicketByKey(ctx, tx, parentKey)
	}
	parentRow, err := lookupParent()
	if err != nil {
		return plan, err
	}
	if parentRow.ID != "" && parentRow.ProjectID != projectID {
		return plan, fmt.Errorf("%w: %s is in another project", ErrCrossProject, parentRow.Key)
	}
	depRows := make(map[string]linkTicketRow, len(rawDeps))
	ids := make([]string, 0, len(rawDeps)+1)
	if parentRow.ID != "" {
		ids = append(ids, parentRow.ID)
	}
	for _, k := range rawDeps {
		row, ok := depRows[strings.ToUpper(k)]
		if !ok {
			row, err = lookupTicketByKey(ctx, tx, k)
			if err != nil {
				return plan, err
			}
			if row.ProjectID != projectID {
				return plan, fmt.Errorf("%w: %s is in another project", ErrCrossProject, row.Key)
			}
			depRows[strings.ToUpper(k)] = row
			ids = append(ids, row.ID)
		}
	}

	locked, err := lockLinkTickets(ctx, tx, ids...)
	if err != nil {
		return plan, err
	}
	if parentRow.ID != "" {
		row := locked[parentRow.ID]
		if row.ProjectID != projectID {
			return plan, fmt.Errorf("%w: %s is in another project", ErrCrossProject, row.Key)
		}
		id := row.ID
		plan.ParentID = &id
		plan.ParentKey = row.Key
	}
	seen := map[string]bool{}
	for _, k := range rawDeps {
		row := depRows[strings.ToUpper(k)]
		row = locked[row.ID]
		if row.ProjectID != projectID {
			return plan, fmt.Errorf("%w: %s is in another project", ErrCrossProject, row.Key)
		}
		if seen[row.ID] {
			continue
		}
		seen[row.ID] = true
		plan.DependsOn = append(plan.DependsOn, createTicketDependency{ID: row.ID, Key: row.Key})
	}
	sort.Slice(plan.DependsOn, func(i, j int) bool { return plan.DependsOn[i].Key < plan.DependsOn[j].Key })
	return plan, nil
}

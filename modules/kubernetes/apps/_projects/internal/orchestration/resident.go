package orchestration

// Resident orchestrator (INFRA-37-H): an opt-in long-lived orchestrator run
// per project.
//
// The resident run works the brief like an ordinary pass, then instead of
// calling finish_run it waits on the orchestration filter with
// wait_for_event. While it is parked, the matcher action batches every
// orchestration event since its last wake (resident_seq) into one agenda and
// wakes it with that agenda; the runner compacts the context first when the
// wait outlived the model's cache_ttl (INFRA-37-D). After 12 hours or 20
// wakes the server finishes the run and queues a fresh resident run with the
// pending events as its agenda.
//
// Trigger subscriptions stay installed as in reactive mode. While a resident
// run is alive they do not queue pending agendas (its cursor covers the
// event log); if the resident run dies, the triggers fall back to ordinary
// reactive passes until the reactor can start a fresh resident run.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

const (
	// ResidentMaxLifetime is how long one resident orchestrator run lives
	// before it is finished and replaced by a fresh one.
	ResidentMaxLifetime = 12 * time.Hour
	// ResidentMaxWakes caps how many wake/agenda batches one resident run
	// handles before it is finished and replaced.
	ResidentMaxWakes = 20
)

// OrchestrationWhere is the CEL expression of the resident orchestrator's
// wait: the union of the reactive trigger event set (INFRA-37 part 2).
// Each branch checks event.type first so CEL's && short-circuits before a
// branch touches data fields that only exist on that event type.
const OrchestrationWhere = `(event.type == 'ticket.created' && event.source == 'projects' && event.data.status == 'triage') || ` +
	`(event.type == 'ticket.updated' && event.source == 'projects' && (event.trust_tier == 'internal' || event.trust_tier == 'operator') && has(event.data.labels_added) && ('review-approved' in event.data.labels_added || 'changes-requested' in event.data.labels_added)) || ` +
	`(event.type == 'run.finished' && event.source == 'projects') || ` +
	`(event.type == 'run.abandoned' && event.source == 'projects') || ` +
	`(event.type == 'message.posted' && event.source == 'projects' && event.trust_tier == 'operator' && (event.data.owner == 'project' || event.data.owner == 'ticket')) || ` +
	`(event.type == 'github.pull_request_review.submitted' && event.source == 'github' && (event.trust_tier == 'internal' || event.trust_tier == 'operator')) || ` +
	`(event.type == 'github.pull_request.closed' && event.source == 'github') || ` +
	`(event.type == 'ci.main.changed' && event.source == 'projects' && ((event.data.to in ['failing', 'effects_failing', 'stuck']) || (event.data.to == 'green' && event.data.from != 'green'))) || ` +
	`(event.type == 'capacity.changed' && event.source == 'projects') || ` +
	`(event.type == 'github.pull_request.mergeability' && event.source == 'github')`

// OrchestrationFilter is the structured prefilter of the resident
// orchestrator's wait on the orchestration event set for projectSlug. The
// type list covers every type in TriggerSpecs; OrchestrationWhere narrows
// source, status and trust per type.
func OrchestrationFilter(projectSlug string) subscriptions.Filter {
	return subscriptions.Filter{
		Types: []string{
			events.TypeTicketCreated,
			events.TypeTicketUpdated,
			events.TypeRunFinished,
			events.TypeRunAbandoned,
			events.TypeMessagePosted,
			events.TypeGithubPullRequestReviewSubmitted,
			events.TypeGithubPullRequestClosed,
			events.TypeCIMainChanged,
			events.TypeCapacityChanged,
			events.TypeGithubPullRequestMergeability,
		},
		Project: projectSlug,
	}
}

// ResidentWaitSection returns the resident prompt's "4. Wait" section: the
// run calls wait_for_event on the orchestration filter instead of finish_run
// at the end of a pass.
func ResidentWaitSection(project string) string {
	filter := OrchestrationFilter(project)
	return fmt.Sprintf(`## 4. Wait
This is a resident orchestrator session: keep it alive between event batches. At the end of each pass do NOT call finish_run (section 3's summary shape is for an ordinary one-shot pass; in resident mode nobody needs that report each pass). Instead call wait_for_event on the orchestration filter:
- types: %s
- where: %s
- timeout: 2h
- note: %s
(project %s is filled in automatically, and you may omit after_seq: the server starts from your last wake.)
When wait_for_event returns parked: true, END YOUR TURN now: do not call finish_run and do not answer with a message. Your run is marked waiting, frees its model lane, and you will be woken in this session with every event since your last wake as the agenda; a long wait is cold-parked (compacted with pi-vcc, pi exited and terminal removed, worktree kept) and resumed as the same session on wake (use vcc_recall for details). If wait_for_event returns an agenda immediately, handle it first and then wait again.
The server rotates this session after 12h or 20 wakes: it finishes this run and queues a fresh resident run with the pending events as its agenda. If wait_for_event reports that the resident session rotated, end your turn. Call finish_run only if you must stop the session early (blocked, failed or needs_info).`,
		strings.Join(filter.Types, ", "), OrchestrationWhere, subscriptions.ResidentWaitNote, project)
}

// RenderResidentOrchestratorPrompt renders an orchestrator prompt and
// appends the resident "4. Wait" section. A project's custom prompt gets the
// same section appended (unless it already has one), so resident mode always
// knows how to park instead of finishing.
func RenderResidentOrchestratorPrompt(tmpl, project string, maxDispatches, maxConflictFixes int, agenda ...string) string {
	if maxDispatches <= 0 {
		maxDispatches = 6
	}
	if maxConflictFixes <= 0 {
		maxConflictFixes = DefaultMaxConflictFixes
	}
	base := RenderOrchestratorPrompt(tmpl, project, maxDispatches, maxConflictFixes, agenda...)
	if strings.Contains(base, "## 4. Wait") {
		return base
	}
	return strings.TrimRight(base, "\n") + "\n\n" + ResidentWaitSection(project) + "\n"
}

// BuildResidentRun builds the run row for a resident orchestrator session
// (initial or replacement). old is the run being replaced, if any.
func BuildResidentRun(proj model.Project, old *model.AgentRun, entries []store.AgendaEntry, lastSeq int64, backend, modelNote string, maxDispatches, maxConflictFixes int) model.AgentRun {
	agendaText := RenderAgenda(entries)
	promptTmpl := strings.TrimSpace(proj.OrchestratorPrompt)
	if promptTmpl == "" {
		promptTmpl = DefaultOrchestratorPrompt
	}
	prompt := RenderResidentOrchestratorPrompt(promptTmpl, proj.Slug, maxDispatches, maxConflictFixes, agendaText)
	run := model.AgentRun{
		ProjectID:   proj.ID,
		AssumedRole: "orchestrator",
		Backend:     backend,
		ModelNote:   modelNote,
		Prompt:      prompt,
		Agenda:      agendaText,
		Status:      model.RunQueued,
		Resident:    true,
		ResidentSeq: lastSeq,
		WakeCount:   0,
	}
	if old != nil {
		if run.Backend == "" {
			run.Backend = old.Backend
		}
		if run.ModelNote == "" {
			run.ModelNote = old.ModelNote
		}
		run.RequestedByPrincipalID = old.RequestedByPrincipalID
	}
	return run
}

func residentRotationBuilder(maxDispatches, maxConflictFixes int) store.ResidentRotationBuilder {
	return func(old model.AgentRun, proj model.Project, entries []store.AgendaEntry, lastSeq int64) (model.AgentRun, error) {
		return BuildResidentRun(proj, &old, entries, lastSeq, old.Backend, old.ModelNote, maxDispatches, maxConflictFixes), nil
	}
}

func residentRotationSummary(reason string) string {
	return "Resident orchestrator session rotated " + reason + "; a fresh resident run was queued."
}

// RotateResidentNow finishes run and queues its replacement with entries as
// the new run's agenda.
func RotateResidentNow(ctx context.Context, st *store.Store, run model.AgentRun, entries []store.AgendaEntry, lastSeq int64, reason string, maxDispatches, maxConflictFixes int) (model.AgentRun, error) {
	return st.RotateResidentRun(ctx, run.ID, residentRotationSummary(reason), entries, lastSeq, residentRotationBuilder(maxDispatches, maxConflictFixes))
}

// RotateResidentNowTx is RotateResidentNow inside the matcher's transaction.
func RotateResidentNowTx(ctx context.Context, tx pgx.Tx, st *store.Store, run model.AgentRun, entries []store.AgendaEntry, lastSeq int64, reason string, maxDispatches, maxConflictFixes int) (model.AgentRun, error) {
	return st.RotateResidentRunTx(ctx, tx, run.ID, residentRotationSummary(reason), entries, lastSeq, residentRotationBuilder(maxDispatches, maxConflictFixes))
}

// ResidentRotationReason reports whether a resident run is due for rotation
// (12h lifetime or 20 wakes), and why.
func ResidentRotationReason(run model.AgentRun, now time.Time) (bool, string) {
	start := run.CreatedAt
	if run.StartedAt != nil && !run.StartedAt.IsZero() {
		start = *run.StartedAt
	}
	if !start.IsZero() && now.Sub(start) >= ResidentMaxLifetime {
		return true, "after 12h"
	}
	if run.WakeCount >= ResidentMaxWakes {
		return true, "after 20 wakes"
	}
	return false, ""
}

// ResidentWakeText renders the batched wake steering message: the wake
// number and session age, then the agenda of every event since the last wake
// (structured fields only, rendered by RenderAgenda and capped there).
func ResidentWakeText(entries []store.AgendaEntry, wakeNumber int, age time.Duration, timedOut bool) string {
	var b strings.Builder
	if timedOut && len(entries) == 0 {
		fmt.Fprintf(&b, "Resident orchestrator wait timed out (session age %s).\n", age.Round(time.Minute))
	} else {
		fmt.Fprintf(&b, "Resident orchestrator wake %d of %d (session age %s).\n", wakeNumber, ResidentMaxWakes, age.Round(time.Minute))
	}
	b.WriteString(RenderAgenda(entries))
	b.WriteString("\nWhen this pass is done, call wait_for_event again as in section 4.")
	return b.String()
}

func (a *TriggerAction) maxDispatches() int {
	if a.MaxDispatchesPerPass > 0 {
		return a.MaxDispatchesPerPass
	}
	return 6
}

func (a *TriggerAction) maxConflictFixes() int {
	if a.MaxConflictFixesPerPass > 0 {
		return a.MaxConflictFixesPerPass
	}
	return DefaultMaxConflictFixes
}

// deliverResidentWait handles a matched event for a resident orchestrator's
// orchestration wait. It gathers every matching event since the run's last
// wake into one agenda, rotates the run when its 12h/20-wake limit is up,
// and otherwise writes one batched wake steering row.
func (a *TriggerAction) deliverResidentWait(ctx context.Context, tx pgx.Tx, sub subscriptions.Subscription, ev events.Event) (bool, error) {
	if a.Store == nil {
		return false, errors.New("resident orchestration: no store")
	}
	var (
		status    model.RunStatus
		resident  bool
		projectID string
		wakeCount int
		seq       int64
		createdAt time.Time
		startedAt *time.Time
		backend   string
		modelNote string
	)
	err := tx.QueryRow(ctx, `
		SELECT status, resident, project_id, wake_count, resident_seq, created_at, started_at, backend, model_note
		FROM agent_runs WHERE id = $1 FOR UPDATE
	`, sub.RunID).Scan(&status, &resident, &projectID, &wakeCount, &seq, &createdAt, &startedAt, &backend, &modelNote)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !resident {
		return false, nil
	}
	if !status.IsActive() {
		return true, nil
	}
	if status == model.RunWaking {
		// Already woken (for example by direct board-channel steering); the
		// event stays after resident_seq for the next wait's agenda.
		return true, nil
	}

	entries, lastSeq, err := a.Store.GatherResidentAgendaTx(ctx, tx, projectID, OrchestrationFilter(sub.ProjectSlug), OrchestrationWhere, seq)
	if err != nil {
		return false, err
	}
	now := a.currentTime()
	start := createdAt
	if startedAt != nil && !startedAt.IsZero() {
		start = *startedAt
	}
	age := now.Sub(start)
	due, reason := ResidentRotationReason(model.AgentRun{
		CreatedAt: createdAt, StartedAt: startedAt, WakeCount: wakeCount,
	}, now)
	if due {
		_, err := RotateResidentNowTx(ctx, tx, a.Store, model.AgentRun{
			ID: sub.RunID, ProjectID: projectID, Backend: backend, ModelNote: modelNote, Resident: true,
		}, entries, lastSeq, reason, a.maxDispatches(), a.maxConflictFixes())
		if errors.Is(err, store.ErrConflict) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		slog.Info("orchestration: rotated resident run on wake",
			"project_id", projectID, "run_id", sub.RunID, "reason", reason, "events", len(entries))
		return true, nil
	}

	timedOut := ev.Type == events.TypeWaitTimeout
	if len(entries) == 0 && !timedOut {
		// Only loop-guard echoes matched; leave the cursor for the next wait.
		return true, nil
	}
	agendaText := RenderAgenda(entries)
	text := ResidentWakeText(entries, wakeCount+1, age, timedOut)
	if _, err := a.Store.DeliverResidentWakeTx(ctx, tx, store.ResidentWakeParams{
		RunID:          sub.RunID,
		SubscriptionID: sub.ID,
		EventSeq:       ev.Seq,
		Text:           text,
		Agenda:         agendaText,
		Seq:            lastSeq,
	}); err != nil {
		return false, err
	}
	slog.Info("orchestration: woke resident run",
		"project_id", projectID, "run_id", sub.RunID, "wake", wakeCount+1, "events", len(entries), "event_type", ev.Type)
	return true, nil
}

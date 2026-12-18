package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"

	"shamrock.systems/projects/internal/ci"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/github"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
)

// MaxGitHubWebhookBody caps one GitHub webhook delivery at 10 MiB.
const MaxGitHubWebhookBody = 10 << 20

// githubEventStore is the slice of *store.Store the GitHub webhook needs. A
// test can supply a fake in UIServer.githubStore.
type githubEventStore interface {
	FindGitHubProject(ctx context.Context, repo string) (model.Project, bool, error)
	FindGitHubTicket(ctx context.Context, projectID, prURL, branch string) (model.Ticket, bool, error)
	WebhookDeliveryRedeliveryRequested(ctx context.Context, projectID, guid string) (bool, error)
	EmitEventOnce(ctx context.Context, ev events.Event) (events.Event, bool, error)
	QueueCheckFailures(ctx context.Context, ticketID string, limit int) ([]string, error)
}

// githubEventTxStore is the optional transactional insert the CI reducer
// needs (*store.Store implements it): the event insert and the reducer's
// writes share one transaction. A fake without it records events alone.
type githubEventTxStore interface {
	EmitEventOnceWith(ctx context.Context, ev events.Event, then func(context.Context, pgx.Tx, events.Event) error) (events.Event, bool, error)
}

// githubStackStore is the optional slice of *store.Store for native stacked
// PRs (INFRA-142): refreshing a stored PR row's base/stack from a webhook,
// and reading a stack's stored layers for the queue-failure note. A fake
// without it keeps the pre-stack behaviour.
type githubStackStore interface {
	RecordPullRequestWebhookState(ctx context.Context, projectID, prURL, baseRef, baseSHA string, stack *model.PRStack) (bool, error)
	GetPullRequest(ctx context.Context, prURL string) (model.PullRequest, error)
	ListStackPullRequests(ctx context.Context, projectID string, stackNumber int) ([]model.PullRequest, error)
}

// githubQueueNoteHandler is the optional lifecycle method that appends the
// stack lines to a queue-failure note (*lifecycle.Service implements it).
type githubQueueNoteHandler interface {
	MarkQueueFailedWithNote(ctx context.Context, key, prURL, repo string, prNumber int, reason string, checks []string, extra string) (bool, error)
}

// githubTicketMerger is the lifecycle action a merged pull_request.closed
// event drives. *lifecycle.Service implements it; tests can fake it.
type githubTicketMerger interface {
	MarkMerged(ctx context.Context, key, prURL string) (bool, error)
}

// githubQueueHandler is the slice of *lifecycle.Service the merge-queue
// events drive (INFRA-124): a failed dequeue labels the ticket queue-failed
// and posts its reason, while a new head, enqueue or merged close clears it.
type githubQueueHandler interface {
	MarkQueueFailed(ctx context.Context, key, prURL, repo string, prNumber int, reason string, checks []string) (bool, error)
	ClearQueueFailed(ctx context.Context, key string) (bool, error)
}

// ConfigureGitHubWebhook enables POST /webhooks/github with secret and the
// operator's GitHub login (from keys/default.nix via PROJECTS_GITHUB_OPERATOR_LOGIN).
// With no secret configured the endpoint answers 404.
func (s *UIServer) ConfigureGitHubWebhook(secret []byte, operatorLogin string) {
	s.githubWebhookSecret = append([]byte(nil), secret...)
	s.githubOperatorLogin = strings.TrimSpace(operatorLogin)
}

// LoadWebhookSecret reads the mounted secret file. It trims a trailing CR/LF
// so a secret written as a YAML scalar or file line compares identically to
// the value GitHub signs with. A missing or empty file is "unconfigured".
func LoadWebhookSecret(path string) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return bytes.TrimRight(raw, "\r\n"), nil
}

// ConfigureCI enables the main-branch CI reducer (INFRA-134) on push and
// check webhooks. A nil or disabled reducer (no PROJECTS_CI_APP_ID) leaves
// the webhook recording events only.
func (s *UIServer) ConfigureCI(r *ci.Reducer) {
	s.ciReducer = r
}

// ConfigureCINotes sets the notifier for server-generated CI state notes
// (INFRA-136); main passes the shared lifecycle.Service.
func (s *UIServer) ConfigureCINotes(n ci.ChangeNotifier) {
	s.ciNotes = n
}

func (s *UIServer) webhookCINotes() ci.ChangeNotifier {
	if s.ciNotes != nil {
		return s.ciNotes
	}
	if s.store == nil {
		return nil
	}
	return lifecycle.New(s.store, s.discord)
}

func (s *UIServer) webhookStore() githubEventStore {
	if s.githubStore != nil {
		return s.githubStore
	}
	return s.store
}

func (s *UIServer) webhookMerger() githubTicketMerger {
	if s.githubMerger != nil {
		return s.githubMerger
	}
	if s.store == nil {
		return nil
	}
	return lifecycle.New(s.store, s.discord)
}

func (s *UIServer) webhookQueue() githubQueueHandler {
	if s.githubQueue != nil {
		return s.githubQueue
	}
	if s.store == nil {
		return nil
	}
	return lifecycle.New(s.store, s.discord)
}

// handleGitHubWebhook accepts POST /webhooks/github. Verification happens
// before parsing: the raw body is read under a 10 MiB cap and its
// X-Hub-Signature-256 HMAC-SHA256 is compared in constant time. Only typed,
// normalized fields are written to the event log, deduped on
// X-GitHub-Delivery; the webhook secret never appears in env, logs or events.
func (s *UIServer) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	if len(s.githubWebhookSecret) == 0 {
		s.metrics.RecordGitHubWebhook("unverified", "not_configured")
		apiErr(w, http.StatusNotFound, "github webhook not configured")
		return
	}
	sig := strings.TrimSpace(r.Header.Get("X-Hub-Signature-256"))
	if sig == "" {
		s.metrics.RecordGitHubWebhook("unverified", "invalid_signature")
		apiErr(w, http.StatusUnauthorized, "missing signature")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxGitHubWebhookBody))
	if err != nil {
		s.metrics.RecordGitHubWebhook("unverified", "bad_request")
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			apiErr(w, http.StatusRequestEntityTooLarge, "payload too large")
			return
		}
		apiErr(w, http.StatusBadRequest, "cannot read payload")
		return
	}
	if !verifyGitHubSignature(sig, raw, s.githubWebhookSecret) {
		slog.Warn("github webhook: signature rejected")
		s.metrics.RecordGitHubWebhook("unverified", "invalid_signature")
		apiErr(w, http.StatusUnauthorized, "invalid signature")
		return
	}

	eventName := strings.TrimSpace(r.Header.Get("X-GitHub-Event"))
	normalized, handled, err := github.Normalize(eventName, raw, s.githubOperatorLogin)
	if err != nil {
		s.metrics.RecordGitHubWebhook("unknown", "bad_request")
		apiErr(w, http.StatusBadRequest, "invalid payload")
		return
	}
	if !handled {
		s.metrics.RecordGitHubWebhook("other", "ignored")
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "ignored"})
		return
	}
	if normalized.Type == github.EventPing {
		s.metrics.RecordGitHubWebhook(normalized.Type, "ping")
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "ok"})
		return
	}

	st := s.webhookStore()
	if st == nil {
		s.metrics.RecordGitHubWebhook(normalized.Type, "error")
		apiErr(w, http.StatusInternalServerError, "event store unavailable")
		return
	}
	proj, ok, err := st.FindGitHubProject(r.Context(), normalized.RepoKey)
	if err != nil {
		slog.Error("github webhook: project lookup failed", "type", normalized.Type, "err", err)
		s.metrics.RecordGitHubWebhook(normalized.Type, "error")
		apiErr(w, http.StatusInternalServerError, "could not resolve repository")
		return
	}
	if !ok {
		s.metrics.RecordGitHubWebhook(normalized.Type, "ignored")
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "ignored"})
		return
	}

	// A reconciler-requested redelivery shares the original X-GitHub-Delivery
	// GUID; the server writes the recovery marker before the runner asks GitHub
	// to redeliver, so a marked delivery is the recovered event. A marker
	// lookup failure must not reject the webhook: record it unreconciled. If the
	// original delivery was already stored, EmitEventOnce dedupes on the same
	// GUID and the earlier row keeps reconciled=false (first-write-wins).
	deliveryGUID := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))
	reconciled := false
	if deliveryGUID != "" {
		requested, markerErr := st.WebhookDeliveryRedeliveryRequested(r.Context(), proj.ID, deliveryGUID)
		if markerErr != nil {
			slog.Warn("github webhook: recovery marker lookup failed",
				"type", normalized.Type, "project", proj.Slug, "err", markerErr)
		} else if requested {
			reconciled = github.MarkReconciled(&normalized)
		}
	}

	ticket, hasTicket, err := st.FindGitHubTicket(r.Context(), proj.ID, normalized.PRURL, normalized.Branch)
	if err != nil {
		slog.Error("github webhook: ticket lookup failed", "type", normalized.Type, "project", proj.Slug, "err", err)
		s.metrics.RecordGitHubWebhook(normalized.Type, "error")
		apiErr(w, http.StatusInternalServerError, "could not resolve ticket")
		return
	}

	subject := normalized.Subject
	if subject == "" {
		subject = normalized.Repo
	}
	ev := events.Event{
		Type:      normalized.Type,
		Source:    events.SourceGitHub,
		ProjectID: proj.ID,
		Subject:   subject,
		TrustTier: normalized.TrustTier,
		Data:      normalized.Data,
		DedupeKey: deliveryGUID,
	}
	ticketKey := ""
	if hasTicket {
		ev.TicketID = ticket.ID
		ticketKey = ticket.Key
	}
	var inserted bool
	var ciRes ci.Result
	txStore, canTx := st.(githubEventTxStore)
	if s.ciReducer.Enabled() && canTx && ci.Handles(normalized.Type) {
		// One transaction: the github.* event, the CI rows and any
		// ci.main.changed event. A duplicate GUID never reapplies (then is
		// not called); a reducer error rolls the event back and answers 500
		// so the delivery is retried (INFRA-93 recovery marks it
		// reconciled).
		_, inserted, err = txStore.EmitEventOnceWith(r.Context(), ev, func(ctx context.Context, tx pgx.Tx, recorded events.Event) error {
			res, err := s.ciReducer.ApplyEvent(ctx, tx, ci.EventInput{
				Project: proj, Repo: normalized.Repo, Event: recorded, Data: normalized.Data,
			})
			if err != nil {
				return err
			}
			ciRes = res
			if res.Ignored != "" {
				slog.Debug("github webhook: ci reducer skipped event", "type", normalized.Type, "why", res.Ignored)
			}
			return nil
		})
	} else {
		_, inserted, err = st.EmitEventOnce(r.Context(), ev)
	}
	if err != nil {
		slog.Error("github webhook: event insert failed", "type", normalized.Type, "project", proj.Slug, "err", err)
		s.metrics.RecordGitHubWebhook(normalized.Type, "error")
		apiErr(w, http.StatusInternalServerError, "could not record event")
		return
	}
	slog.Info("github webhook: event recorded",
		"type", normalized.Type, "project", proj.Slug, "ticket", ticketKey,
		"trust", string(normalized.TrustTier), "reconciled", reconciled, "inserted", inserted)

	// Server-generated CI state notes are tied to the emitted canonical
	// ci.main.changed event (once per delivery, after the transaction
	// committed); failures are logged and do not fail the webhook.
	if inserted && ciRes.Changed && ciRes.Emitted != nil {
		if data, ok := ci.DecodeChangedData(*ciRes.Emitted); ok {
			if notifier := s.webhookCINotes(); notifier != nil {
				if err := notifier.CIChanged(r.Context(), proj.ID, data); err != nil {
					slog.Warn("github webhook: posting CI state notes failed", "project", proj.Slug, "err", err)
				}
			}
		}
	}

	// A stacked/edited/stack-carrying PR event refreshes the stored row's
	// stack membership and (on a retarget) its base between probes
	// (INFRA-142). Best effort: the event is recorded and the probe
	// converges within 10 minutes.
	if inserted {
		s.applyGitHubStackState(r.Context(), st, proj.ID, normalized)
	}

	// Queue side effects run once per delivery: EmitEventOnce dedupes on the
	// delivery GUID, so a replay neither re-posts the failure nor clears a
	// label a later event set. MarkMerged below is unconditional and
	// idempotent, so a merged close still recovers a crash between insert
	// and close.
	if inserted && hasTicket {
		s.applyGitHubQueueEffects(r.Context(), st, normalized, ticket)
	}

	// A merged pull_request.closed drives MarkMerged. Call it even on a
	// replayed delivery: MarkMerged is idempotent, so a retry after a crash
	// between the event insert and the ticket transition still closes it.
	if normalized.Type == events.TypeGithubPullRequestClosed && normalized.Merged && hasTicket {
		if merger := s.webhookMerger(); merger != nil {
			if _, err := merger.MarkMerged(r.Context(), ticket.Key, normalized.PRURL); err != nil {
				slog.Warn("github webhook: mark merged failed", "ticket", ticket.Key, "err", err)
				s.metrics.RecordGitHubWebhook(normalized.Type, "error")
				apiErr(w, http.StatusInternalServerError, "could not close ticket")
				return
			}
		}
	}

	if inserted {
		s.metrics.RecordGitHubWebhook(normalized.Type, "accepted")
	} else {
		s.metrics.RecordGitHubWebhook(normalized.Type, "duplicate")
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

// applyGitHubQueueEffects applies what a newly recorded merge-queue PR event
// means for its ticket: a failed dequeue adds queue-failed and posts the
// reason (with failing queue check names and a nixbot link); a synchronize,
// enqueue or merged close clears the label. Failures are logged and leave
// the accepted webhook response alone because the event is already in the
// log; the orchestrator brief and ticket label/message are the observable
// surface.
func (s *UIServer) applyGitHubQueueEffects(ctx context.Context, st githubEventStore, n github.Normalized, ticket model.Ticket) {
	qh := s.webhookQueue()
	if qh == nil {
		return
	}
	switch n.Type {
	case events.TypeGithubPullRequestSynchronize, events.TypeGithubPullRequestEnqueued:
		if _, err := qh.ClearQueueFailed(ctx, ticket.Key); err != nil {
			slog.Warn("github webhook: clear queue-failed failed", "ticket", ticket.Key, "err", err)
		}
	case events.TypeGithubPullRequestClosed:
		if n.Merged {
			if _, err := qh.ClearQueueFailed(ctx, ticket.Key); err != nil {
				slog.Warn("github webhook: clear queue-failed on merge failed", "ticket", ticket.Key, "err", err)
			}
		}
	case events.TypeGithubPullRequestDequeued:
		data, _ := n.Data.(events.PullRequestData)
		reason := data.Reason
		if queueDequeueMerged(reason) {
			return
		}
		checks, err := st.QueueCheckFailures(ctx, ticket.ID, 10)
		if err != nil {
			slog.Warn("github webhook: queue check failures lookup failed", "ticket", ticket.Key, "err", err)
			checks = nil
		}
		// Every stack layer gets its own dequeued delivery (INFRA-141
		// pilot), so each layer's ticket is labelled from its own event;
		// the note adds the stack and the other layers' failing checks.
		if extra := s.queueStackNote(ctx, st, ticket, n, data); extra != "" {
			if nh, ok := qh.(githubQueueNoteHandler); ok {
				if _, err := nh.MarkQueueFailedWithNote(ctx, ticket.Key, n.PRURL, n.Repo, n.Number, reason, checks, extra); err != nil {
					slog.Warn("github webhook: mark queue-failed failed", "ticket", ticket.Key, "err", err)
				}
				return
			}
		}
		if _, err := qh.MarkQueueFailed(ctx, ticket.Key, n.PRURL, n.Repo, n.Number, reason, checks); err != nil {
			slog.Warn("github webhook: mark queue-failed failed", "ticket", ticket.Key, "err", err)
		}
	}
}

// applyGitHubStackState refreshes the stored PR row from a pull_request
// event: its stack membership when the payload carried one, and its direct
// base on a stacked or edited (retarget) event.
func (s *UIServer) applyGitHubStackState(ctx context.Context, st githubEventStore, projectID string, n github.Normalized) {
	data, ok := n.Data.(events.PullRequestData)
	if !ok || n.PRURL == "" {
		return
	}
	baseRef, baseSHA := "", ""
	if n.Type == events.TypeGithubPullRequestStacked || n.Type == events.TypeGithubPullRequestEdited {
		baseRef, baseSHA = data.BaseRef, data.BaseSHA
	}
	if data.Stack == nil && baseRef == "" {
		return
	}
	ss, ok := st.(githubStackStore)
	if !ok {
		return
	}
	if _, err := ss.RecordPullRequestWebhookState(ctx, projectID, n.PRURL, baseRef, baseSHA, data.Stack); err != nil {
		slog.Warn("github webhook: recording PR stack state failed", "pr", n.PRURL, "err", err)
	}
}

// queueStackNote builds the stack lines of a dequeued stacked PR's note
// from the event's stack (else the stored row's) and the stored layers.
func (s *UIServer) queueStackNote(ctx context.Context, st githubEventStore, ticket model.Ticket, n github.Normalized, data events.PullRequestData) string {
	ss, ok := st.(githubStackStore)
	if !ok {
		return ""
	}
	stack := data.Stack
	if stack == nil {
		pr, err := ss.GetPullRequest(ctx, n.PRURL)
		if err != nil || !pr.IsStacked() {
			return ""
		}
		stack = pr.Stack
	}
	rows, err := ss.ListStackPullRequests(ctx, ticket.ProjectID, stack.Number)
	if err != nil {
		slog.Warn("github webhook: stack layers lookup failed", "pr", n.PRURL, "err", err)
		rows = nil
	}
	layers := make([]lifecycle.QueueStackLayer, 0, len(rows))
	for _, pr := range rows {
		l := lifecycle.QueueStackLayer{Number: pr.Number, TicketKey: pr.TicketKey, Position: pr.Stack.Position}
		if pr.Number != n.Number && pr.TicketID != "" {
			if checks, err := st.QueueCheckFailures(ctx, pr.TicketID, 10); err == nil {
				l.FailingChecks = checks
			}
		}
		layers = append(layers, l)
	}
	return lifecycle.QueueStackNote(stack, n.Number, layers)
}

// queueDequeueMerged reports whether a pull_request.dequeued reason means the
// PR left the queue because it merged, not because it failed. Those values
// must not add queue-failed.
func queueDequeueMerged(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "MERGED", "ALREADY_MERGED":
		return true
	}
	return false
}

func verifyGitHubSignature(header string, body, secret []byte) bool {
	const prefix = "sha256="
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	encoded := strings.TrimPrefix(header, prefix)
	if len(encoded) != sha256.Size*2 {
		return false
	}
	got, err := hex.DecodeString(encoded)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

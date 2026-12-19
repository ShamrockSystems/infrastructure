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
	EmitEventOnce(ctx context.Context, ev events.Event) (events.Event, bool, error)
	QueueCheckFailures(ctx context.Context, ticketID string, limit int) ([]string, error)
}

// githubEventTxStore is the optional transactional insert the CI reducer
// needs (*store.Store implements it): the event insert and the reducer's
// writes share one transaction. A fake without it records events alone.
type githubEventTxStore interface {
	EmitEventOnceWith(ctx context.Context, ev events.Event, then func(context.Context, pgx.Tx, events.Event) error) (events.Event, bool, error)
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

	// GitHub keeps X-GitHub-Delivery across manual redeliveries, so it
	// dedupes the event.
	deliveryGUID := strings.TrimSpace(r.Header.Get("X-GitHub-Delivery"))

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
		// so GitHub records the delivery as failed.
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
		"trust", string(normalized.TrustTier), "inserted", inserted)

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
// enqueue or any close clears the label. Failures are logged and leave
// the accepted webhook response alone because the event is already in the
// log; the orchestrator brief and ticket label/message are the observable
// surface.
func (s *UIServer) applyGitHubQueueEffects(ctx context.Context, st githubEventStore, n github.Normalized, ticket model.Ticket) {
	qh := s.webhookQueue()
	if qh == nil {
		return
	}
	switch n.Type {
	case events.TypeGithubPullRequestSynchronize, events.TypeGithubPullRequestEnqueued,
		events.TypeGithubPullRequestClosed:
		// A closed PR, merged or not, is out of the queue for good.
		if _, err := qh.ClearQueueFailed(ctx, ticket.Key); err != nil {
			slog.Warn("github webhook: clear queue-failed failed", "ticket", ticket.Key, "err", err)
		}
	case events.TypeGithubPullRequestDequeued:
		data, _ := n.Data.(events.PullRequestData)
		reason := data.Reason
		if !queueDequeueFailed(reason) {
			return
		}
		checks, err := st.QueueCheckFailures(ctx, ticket.ID, 10)
		if err != nil {
			slog.Warn("github webhook: queue check failures lookup failed", "ticket", ticket.Key, "err", err)
			checks = nil
		}
		if _, err := qh.MarkQueueFailed(ctx, ticket.Key, n.PRURL, n.Repo, n.Number, reason, checks); err != nil {
			slog.Warn("github webhook: mark queue-failed failed", "ticket", ticket.Key, "err", err)
		}
	}
}

// queueDequeueFailed reports whether a pull_request.dequeued reason means the
// PR failed in the queue. GitHub sends MERGE (not MERGED) when the queue
// merged it; MANUAL is the operator removing it and QUEUE_CLEARED is the
// queue being emptied, neither of which the PR caused. Only failures add
// queue-failed.
func queueDequeueFailed(reason string) bool {
	switch strings.ToUpper(strings.TrimSpace(reason)) {
	case "MERGE", "MERGED", "ALREADY_MERGED", "MANUAL", "QUEUE_CLEARED":
		return false
	}
	return true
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

package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/github"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/workspace"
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
}

// githubTicketMerger is the lifecycle action a merged pull_request.closed
// event drives. *lifecycle.Service implements it; tests can fake it.
type githubTicketMerger interface {
	MarkMerged(ctx context.Context, key, prURL string) (bool, error)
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

// handleGitHubWebhook accepts POST /webhooks/github. Verification happens
// before parsing: the raw body is read under a 10 MiB cap and its
// X-Hub-Signature-256 HMAC-SHA256 is compared in constant time. Only typed,
// normalized fields are written to the event log, deduped on
// X-GitHub-Delivery; the webhook secret never appears in env, logs or events.
func (s *UIServer) handleGitHubWebhook(w http.ResponseWriter, r *http.Request) {
	if len(s.githubWebhookSecret) == 0 {
		apiErr(w, http.StatusNotFound, "github webhook not configured")
		return
	}
	sig := strings.TrimSpace(r.Header.Get("X-Hub-Signature-256"))
	if sig == "" {
		apiErr(w, http.StatusUnauthorized, "missing signature")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxGitHubWebhookBody))
	if err != nil {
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
		apiErr(w, http.StatusUnauthorized, "invalid signature")
		return
	}

	eventName := strings.TrimSpace(r.Header.Get("X-GitHub-Event"))
	normalized, handled, err := github.Normalize(eventName, raw, s.githubOperatorLogin)
	if err != nil {
		apiErr(w, http.StatusBadRequest, "invalid payload")
		return
	}
	if !handled {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "ignored"})
		return
	}
	if normalized.Type == github.EventPing {
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "ok"})
		return
	}

	st := s.webhookStore()
	if st == nil {
		apiErr(w, http.StatusInternalServerError, "event store unavailable")
		return
	}
	proj, ok, err := st.FindGitHubProject(r.Context(), normalized.RepoKey)
	if err != nil {
		slog.Error("github webhook: project lookup failed", "type", normalized.Type, "err", err)
		apiErr(w, http.StatusInternalServerError, "could not resolve repository")
		return
	}
	if !ok {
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
	_, inserted, err := st.EmitEventOnce(r.Context(), ev)
	if err != nil {
		slog.Error("github webhook: event insert failed", "type", normalized.Type, "project", proj.Slug, "err", err)
		apiErr(w, http.StatusInternalServerError, "could not record event")
		return
	}
	slog.Info("github webhook: event recorded",
		"type", normalized.Type, "project", proj.Slug, "ticket", ticketKey,
		"trust", string(normalized.TrustTier), "reconciled", reconciled, "inserted", inserted)

	// A merged pull_request.closed drives MarkMerged. Call it even on a
	// replayed delivery: MarkMerged is idempotent, so a retry after a crash
	// between the event insert and the ticket transition still closes it.
	if normalized.Type == events.TypeGithubPullRequestClosed && normalized.Merged && hasTicket {
		if merger := s.webhookMerger(); merger != nil {
			if _, err := merger.MarkMerged(r.Context(), ticket.Key, normalized.PRURL); err != nil {
				slog.Warn("github webhook: mark merged failed", "ticket", ticket.Key, "err", err)
				apiErr(w, http.StatusInternalServerError, "could not close ticket")
				return
			}
		}
	}

	writeJSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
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

// reconcileMergedGitHubEvent builds the synthetic github.pull_request.closed
// event the runner's gh pr view sweep records when it observes a merged PR a
// missed webhook delivery never reported. data.reconciled=true tells
// consumers it came from the safety-net sweep, not a signed delivery.
func reconcileMergedGitHubEvent(proj model.Project, t model.Ticket, prURL string) events.Event {
	number, _ := strconv.Atoi(workspace.PRNumber(prURL))
	repo := github.RepoName(proj.RepoURL)
	subject := repo
	if repo != "" && number > 0 {
		subject = fmt.Sprintf("%s#%d", repo, number)
	}
	return events.Event{
		Type:      events.TypeGithubPullRequestClosed,
		Source:    events.SourceGitHub,
		ProjectID: t.ProjectID,
		TicketID:  t.ID,
		Subject:   subject,
		TrustTier: model.TrustInternal,
		DedupeKey: "runner-reconciled:" + strings.TrimSpace(prURL),
		Data: events.PullRequestData{
			Number:     number,
			Merged:     true,
			HeadSHA:    t.CommitSHA,
			Branch:     "agent/" + strings.ToLower(t.Key),
			Reconciled: true,
		},
	}
}

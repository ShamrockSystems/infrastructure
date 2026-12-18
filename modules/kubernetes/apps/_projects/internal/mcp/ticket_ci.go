package mcp

// Derived read-only CI section for ci-main tickets (INFRA-136): get_ticket
// computes the current project/branch state and each CI-Fingerprint line's
// status on read from ci_status/ci_failures and the shared coverage helper,
// never from a GitHub call. The ticket body keeps the static evidence.

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"time"

	"shamrock.systems/projects/internal/ci"
	"shamrock.systems/projects/internal/model"
)

// ticketCISection returns the derived ci section for t, or nil when t is not
// labelled ci-main.
func (s *Server) ticketCISection(ctx context.Context, t model.Ticket) (*ci.TicketCI, error) {
	if !slices.Contains(t.Labels, model.LabelCIMain) {
		return nil, nil
	}
	proj, err := s.store.GetProjectBySlug(ctx, t.ProjectSlug)
	if err != nil {
		return nil, err
	}
	branch := proj.BaseBranch
	if branch == "" {
		branch = "main"
	}
	now := time.Now().UTC()
	snap, ok, err := ci.Load(ctx, s.store.Pool(), proj.ID, branch)
	if err != nil {
		return nil, err
	}
	coverage, err := s.store.FingerprintCoverage(ctx, proj.Slug, now)
	if err != nil {
		return nil, err
	}
	history, err := ci.LoadFailureStates(ctx, s.store.Pool(), proj.ID, branch)
	if err != nil {
		return nil, err
	}
	summary := ci.BuildTicketCI(branch, snap, ok, model.ExtractCIFingerprints(t.BodyMD), coverage, history, now)
	if summary.Repo == "" {
		summary.Repo = repoPath(proj.RepoURL)
	}
	return &summary, nil
}

// repoPath turns a repository URL into owner/repo for display; empty when it
// does not name a GitHub repository.
func repoPath(repoURL string) string {
	u, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return parts[0] + "/" + strings.TrimSuffix(parts[1], ".git")
}

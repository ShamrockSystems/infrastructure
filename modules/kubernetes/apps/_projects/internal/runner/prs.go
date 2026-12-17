package runner

// PR mergeability probe (INFRA-73, part A of INFRA-70).
//
// GitHub sends no webhook when a PR *becomes* conflicting: that happens when
// its base branch moves, and GitHub computes `mergeable` lazily. The server
// has no GitHub credential, so the runner (on herdr, with `gh` as
// shamrock-agents and each project's bare clone) asks instead, every
// PRProbeInterval (10 min):
//
//  1. POST /v1/runner/prs/targets: the projects with a repository, and their
//     tickets whose PR may need checking.
//  2. Per repository, one `gh pr list --state open --limit 100 --json ...`:
//     a single GraphQL request for every open PR, not one `gh pr view` each.
//  3. For each target PR that is CONFLICTING, `git merge-tree --write-tree
//     --name-only origin/<base> origin/<head>` in the bare clone (fetched
//     first) for the exact files, without touching any worktree.
//  4. POST /v1/runner/prs with the results; the server records them, keeps
//     the merge-conflict label in step and emits the mergeability event.
//
// UNKNOWN (GitHub still computing) is sent as is: the server keeps the
// previous state, and the next probe usually has the answer (asking is what
// starts GitHub's computation). A CONFLICTING PR whose files merge-tree
// can't tell (a failed fetch, or a clean merge-tree against GitHub's
// verdict, which means the clone is behind) is sent as UNKNOWN too, so a
// partial answer never replaces a full one.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
)

// prListLimit is gh pr list's --limit: a page large enough for every open PR
// of a repository here. At the limit, "not in the list" no longer means
// "closed", so closed PRs are only reported below it.
const prListLimit = 100

// prListFields are the gh pr list --json fields the probe reads.
const prListFields = "url,number,headRefName,headRefOid,baseRefName,baseRefOid,isCrossRepository,author,isDraft,mergeable,mergeStateStatus"

// ghPR is one entry of `gh pr list --json <prListFields>`.
type ghPR struct {
	URL               string `json:"url"`
	Number            int    `json:"number"`
	HeadRefName       string `json:"headRefName"`
	HeadRefOid        string `json:"headRefOid"`
	BaseRefName       string `json:"baseRefName"`
	BaseRefOid        string `json:"baseRefOid"`
	IsCrossRepository bool   `json:"isCrossRepository"`
	Author            struct {
		Login string `json:"login"`
		IsBot bool   `json:"is_bot"`
	} `json:"author"`
	IsDraft          bool   `json:"isDraft"`
	Mergeable        string `json:"mergeable"`
	MergeStateStatus string `json:"mergeStateStatus"`
}

// parsePRList decodes gh pr list's JSON output.
func parsePRList(raw []byte) ([]ghPR, error) {
	var prs []ghPR
	if err := json.Unmarshal(raw, &prs); err != nil {
		return nil, fmt.Errorf("gh pr list: %w", err)
	}
	return prs, nil
}

// ghRepoArg turns a project's repo_url into gh's --repo form,
// HOST/OWNER/REPO.
func ghRepoArg(repoURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("repo_url %q is not a URL", repoURL)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("repo_url %q is not a host/owner/repo URL", repoURL)
	}
	return u.Host + "/" + parts[0] + "/" + strings.TrimSuffix(parts[1], ".git"), nil
}

// conflictFunc lists the files that conflict when the PR is merged into its
// base. clean is true for a merge without conflicts.
type conflictFunc func(ctx context.Context, pr ghPR) (files []string, clean bool, err error)

// buildPRReport matches the open PRs to the project's targets (by canonical
// URL) and asks conflicts for the files of each CONFLICTING one. complete
// says the PR list held every open PR, so a target missing from it is no
// longer open.
func buildPRReport(ctx context.Context, project string, targets []model.PRProbeTarget, prs []ghPR, complete bool, conflicts conflictFunc) model.PRReport {
	rep := model.PRReport{Project: project, PRs: []model.PRObservation{}}
	open := map[string]ghPR{}
	for _, pr := range prs {
		if u := model.CanonicalPRURL(pr.URL); u != "" {
			open[u] = pr
		}
	}
	seen := map[string]bool{}
	for _, tg := range targets {
		u := model.CanonicalPRURL(tg.PRURL)
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		pr, ok := open[u]
		if !ok {
			if complete {
				rep.Closed = append(rep.Closed, u)
			}
			continue
		}
		obs := model.PRObservation{
			TicketKey:        tg.Key,
			URL:              pr.URL,
			Number:           pr.Number,
			HeadRef:          pr.HeadRefName,
			HeadSHA:          pr.HeadRefOid,
			BaseRef:          pr.BaseRefName,
			BaseSHA:          pr.BaseRefOid,
			CrossRepo:        pr.IsCrossRepository,
			Author:           pr.Author.Login,
			Draft:            pr.IsDraft,
			Mergeable:        model.Mergeable(strings.ToUpper(pr.Mergeable)),
			MergeStateStatus: pr.MergeStateStatus,
		}
		if !obs.Mergeable.Valid() {
			obs.Mergeable = model.MergeableUnknown
		}
		if obs.Mergeable == model.MergeableConflicting {
			files, clean, err := conflicts(ctx, pr)
			switch {
			case err != nil:
				slog.Warn("runner: pr probe: merge-tree failed; reporting UNKNOWN", "pr", pr.URL, "err", err)
				obs.Mergeable = model.MergeableUnknown
			case clean || len(files) == 0:
				slog.Info("runner: pr probe: GitHub says CONFLICTING but merge-tree merges cleanly; reporting UNKNOWN", "pr", pr.URL)
				obs.Mergeable = model.MergeableUnknown
			default:
				obs.ConflictFiles = files
			}
		}
		rep.PRs = append(rep.PRs, obs)
	}
	return rep
}

// prProbeLoop runs probePRs every PRProbeInterval until ctx ends.
func (r *Runner) prProbeLoop(ctx context.Context) {
	interval := r.cfg.PRProbeInterval
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	for {
		r.probePRs(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// probePRs probes every project's ticket PRs once and reports them.
func (r *Runner) probePRs(ctx context.Context) {
	var out struct {
		Projects []model.PRProbeProject `json:"projects"`
	}
	if _, err := r.apiPost(ctx, "/v1/runner/prs/targets", map[string]any{}, &out); err != nil {
		slog.Warn("runner: pr probe: targets failed", "err", err)
		return
	}
	for _, p := range out.Projects {
		rep, err := r.probeProjectPRs(ctx, p)
		if err != nil {
			slog.Warn("runner: pr probe failed", "project", p.Slug, "err", err)
			continue
		}
		var res struct {
			Recorded int      `json:"recorded"`
			Skipped  []string `json:"skipped"`
			Changes  []struct {
				TicketKey string `json:"ticket_key"`
				To        string `json:"to"`
				Files     int    `json:"files_count"`
			} `json:"changes"`
		}
		if _, err := r.apiPost(ctx, "/v1/runner/prs", rep, &res); err != nil {
			slog.Warn("runner: pr probe: report failed", "project", p.Slug, "err", err)
			continue
		}
		for _, c := range res.Changes {
			slog.Info("runner: pr probe: changed", "project", p.Slug, "ticket", c.TicketKey, "mergeable", c.To, "files", c.Files)
		}
		for _, s := range res.Skipped {
			slog.Info("runner: pr probe: skipped", "project", p.Slug, "why", s)
		}
	}
}

// probeProjectPRs builds one project's report. A project without targets
// still gets an (empty) report, so the server reconciles its labels.
func (r *Runner) probeProjectPRs(ctx context.Context, p model.PRProbeProject) (model.PRReport, error) {
	if len(p.Targets) == 0 {
		return model.PRReport{Project: p.Slug, PRs: []model.PRObservation{}}, nil
	}
	repo, err := ghRepoArg(p.RepoURL)
	if err != nil {
		return model.PRReport{}, err
	}
	raw, err := r.gh(ctx, "pr", "list", "--repo", repo, "--state", "open",
		"--limit", fmt.Sprint(prListLimit), "--json", prListFields)
	if err != nil {
		return model.PRReport{}, err
	}
	prs, err := parsePRList(raw)
	if err != nil {
		return model.PRReport{}, err
	}

	// Fetch the clone once, after the list, so its refs are at least as new
	// as what GitHub judged; only when something conflicts.
	fetched, fetchErr := false, error(nil)
	conflicts := func(ctx context.Context, pr ghPR) ([]string, bool, error) {
		if !fetched {
			fetched, fetchErr = true, r.ws.Fetch(ctx, p.Slug, p.RepoURL)
		}
		if fetchErr != nil {
			return nil, false, fetchErr
		}
		base := pr.BaseRefName
		if base == "" {
			base = p.BaseBranch
		}
		number := 0
		if pr.IsCrossRepository {
			number = pr.Number
		}
		return r.ws.ConflictFiles(ctx, p.Slug, base, pr.HeadRefName, number)
	}
	return buildPRReport(ctx, p.Slug, p.Targets, prs, len(prs) < prListLimit, conflicts), nil
}

// gh runs the gh CLI (as shamrock-agents on herdr) and returns its stdout.
func (r *Runner) gh(ctx context.Context, args ...string) ([]byte, error) {
	if r.ghFn != nil {
		return r.ghFn(ctx, args...)
	}
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "gh", args...).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			// Keep stdout: `gh api --include` prints the HTTP status line
			// even when the request fails, which the webhook recovery loop
			// needs to classify 404/422/429 responses.
			return out, fmt.Errorf("gh %s: %w: %s", strings.Join(args[:2], " "), err, strings.TrimSpace(string(ee.Stderr)))
		}
		return out, fmt.Errorf("gh %s: %w", strings.Join(args[:2], " "), err)
	}
	return out, nil
}

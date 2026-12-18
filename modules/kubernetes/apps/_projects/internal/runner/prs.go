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
//     Then one read-only `gh api graphql` for every open PR's native stack
//     membership and merge-queue presence (INFRA-142; gh pr list has no
//     stack field).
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
	"strconv"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
)

// prListLimit is gh pr list's --limit: a page large enough for every open PR
// of a repository here. At the limit, "not in the list" no longer means
// "closed", so closed PRs are only reported below it.
const prListLimit = 100

// prListFields are the gh pr list --json fields the probe reads. labels is
// included so Projects stores GitHub labels (e.g. nixbot's ci:ready) from the
// same single list request (INFRA-131).
const prListFields = "url,number,headRefName,headRefOid,baseRefName,baseRefOid,isCrossRepository,author,isDraft,mergeable,mergeStateStatus,autoMergeRequest,labels"

// ghAutoMergeRequest is GitHub's PullRequest.autoMergeRequest, non-nil only
// while auto-merge is armed (INFRA-126).
type ghAutoMergeRequest struct {
	EnabledAt string `json:"enabledAt"`
}

type ghLabel struct {
	Name string `json:"name"`
}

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
	IsDraft          bool      `json:"isDraft"`
	Mergeable        string    `json:"mergeable"`
	MergeStateStatus string    `json:"mergeStateStatus"`
	Labels           []ghLabel `json:"labels"`
	// AutoMergeRequest is null unless auto-merge is armed.
	AutoMergeRequest *ghAutoMergeRequest `json:"autoMergeRequest"`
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

// ── Native stack membership (INFRA-142, part B of INFRA-140) ─────────────
//
// gh pr list has no stack field, so after the list the probe makes one more
// read-only request per repository: a GraphQL query for every open PR's
// PullRequestStack (number, size, baseRefName), its stackEntry position and
// isInMergeQueue. The result rides on each observation (stack_known=true);
// if the query fails (an older GitHub schema, a transient error) the
// observations say stack_known=false and the server keeps what it had, so
// a failed read never unstacks a PR. GitHub's GraphQL stack has no base
// commit: the stack's base SHA is the base commit of its lowest open layer
// that targets the stack's base branch, from the same PR list.

const stackReadQuery = `query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    pullRequests(states: OPEN, first: 100) {
      nodes {
        number
        isInMergeQueue
        stack { number size baseRefName }
        stackEntry { position }
      }
    }
  }
}`

type ghStackNode struct {
	Number         int  `json:"number"`
	IsInMergeQueue bool `json:"isInMergeQueue"`
	Stack          *struct {
		Number      int    `json:"number"`
		Size        int    `json:"size"`
		BaseRefName string `json:"baseRefName"`
	} `json:"stack"`
	StackEntry *struct {
		Position int `json:"position"`
	} `json:"stackEntry"`
}

type ghStackResponse struct {
	Data struct {
		Repository struct {
			PullRequests struct {
				Nodes []ghStackNode `json:"nodes"`
			} `json:"pullRequests"`
		} `json:"repository"`
	} `json:"data"`
	Errors []ghGraphQLError `json:"errors"`
}

// prStackInfo is one open PR's stack read: its membership (nil when
// standalone) and whether it is in the merge queue.
type prStackInfo struct {
	Stack        *model.PRStack
	InMergeQueue bool
}

// parseStackRead decodes the stack query's output into stack info by PR
// number.
func parseStackRead(raw []byte) (map[int]prStackInfo, error) {
	var resp ghStackResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("gh api graphql: %w", err)
	}
	if len(resp.Errors) > 0 {
		return nil, fmt.Errorf("gh api graphql: %s", resp.Errors[0].Message)
	}
	out := map[int]prStackInfo{}
	for _, n := range resp.Data.Repository.PullRequests.Nodes {
		if n.Number <= 0 {
			continue
		}
		info := prStackInfo{InMergeQueue: n.IsInMergeQueue}
		if n.Stack != nil && n.StackEntry != nil {
			st := &model.PRStack{
				Number: n.Stack.Number, Position: n.StackEntry.Position, Size: n.Stack.Size,
				BaseRef: strings.TrimSpace(n.Stack.BaseRefName),
			}
			info.Stack = st.Clean()
		}
		out[n.Number] = info
	}
	return out, nil
}

// stackBaseSHAs returns, per stack number, the base commit of the stack's
// lowest open layer that targets the stack's base branch.
func stackBaseSHAs(prs []ghPR, stacks map[int]prStackInfo) map[int]string {
	lowest := map[int]int{}
	out := map[int]string{}
	for _, pr := range prs {
		info, ok := stacks[pr.Number]
		if !ok || info.Stack == nil || pr.BaseRefName != info.Stack.BaseRef || pr.BaseRefOid == "" {
			continue
		}
		n := info.Stack.Number
		if p, seen := lowest[n]; !seen || info.Stack.Position < p {
			lowest[n] = info.Stack.Position
			out[n] = pr.BaseRefOid
		}
	}
	return out
}

// conflictFunc lists the files that conflict when the PR is merged into its
// base. clean is true for a merge without conflicts.
type conflictFunc func(ctx context.Context, pr ghPR) (files []string, clean bool, err error)

// buildPRReport matches the open PRs to the project's targets (by canonical
// URL) and asks conflicts for the files of each CONFLICTING one. complete
// says the PR list held every open PR, so a target missing from it is no
// longer open.
// stacks is the stack read by PR number, nil when it failed or wasn't made
// (then every observation says stack_known=false).
func buildPRReport(ctx context.Context, project string, targets []model.PRProbeTarget, prs []ghPR, complete bool, conflicts conflictFunc, stacks map[int]prStackInfo) model.PRReport {
	rep := model.PRReport{Project: project, PRs: []model.PRObservation{}}
	baseSHAs := stackBaseSHAs(prs, stacks)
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
		labels := make([]string, 0, len(pr.Labels))
		for _, l := range pr.Labels {
			if name := strings.TrimSpace(l.Name); name != "" {
				labels = append(labels, name)
			}
		}
		obs := model.PRObservation{
			TicketKey:          tg.Key,
			URL:                pr.URL,
			Number:             pr.Number,
			HeadRef:            pr.HeadRefName,
			HeadSHA:            pr.HeadRefOid,
			BaseRef:            pr.BaseRefName,
			BaseSHA:            pr.BaseRefOid,
			CrossRepo:          pr.IsCrossRepository,
			Author:             pr.Author.Login,
			Draft:              pr.IsDraft,
			Mergeable:          model.Mergeable(strings.ToUpper(pr.Mergeable)),
			GitHubLabels:       labels,
			MergeStateStatus:   pr.MergeStateStatus,
			AutoMergeRequested: pr.AutoMergeRequest != nil,
		}
		if !obs.Mergeable.Valid() {
			obs.Mergeable = model.MergeableUnknown
		}
		if stacks != nil {
			obs.StackKnown = true
			if info, ok := stacks[pr.Number]; ok {
				obs.InMergeQueue = info.InMergeQueue
				if info.Stack != nil {
					st := *info.Stack
					st.BaseSHA = baseSHAs[st.Number]
					obs.Stack = &st
				}
			} else {
				// Not in the stack read (opened after the list, or past its
				// page): say nothing rather than unstack it.
				obs.StackKnown = false
			}
		}
		// Probe ejection backstop (INFRA-126): we armed this head and
		// GitHub now has no autoMergeRequest for it, so it left the queue
		// (normally a dequeue webhook labels it; this catches a missed one).
		if tg.ArmedHeadSHA != "" && pr.HeadRefOid == tg.ArmedHeadSHA && pr.AutoMergeRequest == nil {
			obs.QueueState = queueStateEjected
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

// ── Probe now (INFRA-77, part E of INFRA-70) ──────────────────────────────
//
// Waiting for the 10-minute round meant a conflict was found up to 10
// minutes after the merge that caused it, and a conflict fix's push was only
// confirmed on the next round. Two things now ask for a probe at once:
//
//   - the heartbeat's pr_probe flag: the server saw a github.push to a
//     project's base branch since the runner's cursor
//     (store.BasePushesSince);
//   - a worker run on a ticket ending (a conflict fix, or any worker that may
//     have pushed to the ticket's PR): the runner probes that project.
//
// A requested probe covers only the named projects, and is repeated once
// after prProbeFollowUp: GitHub computes `mergeable` lazily, so the first ask
// right after a push often gets UNKNOWN (which the server ignores) and is
// what starts the computation; the follow-up gets the answer, well inside a
// minute. Requests that arrive while a probe runs are merged and served right
// after it; the regular round still runs every PRProbeInterval and covers
// every project.

// prProbeFollowUp is how long after a requested probe it is repeated.
const prProbeFollowUp = 30 * time.Second

// requestProbe asks the probe loop to probe these projects now.
func (r *Runner) requestProbe(reason string, projects ...string) {
	if len(projects) == 0 {
		return
	}
	r.probeMu.Lock()
	if r.probeWant == nil {
		r.probeWant = map[string]bool{}
	}
	for _, p := range projects {
		if p != "" {
			r.probeWant[p] = true
		}
	}
	kick := r.probeKick
	r.probeMu.Unlock()
	slog.Info("runner: pr probe requested", "reason", reason, "projects", projects)
	select {
	case kick <- struct{}{}:
	default: // a kick is already pending; it serves this request too
	}
}

// takeProbeRequests returns and clears the requested projects.
func (r *Runner) takeProbeRequests() map[string]bool {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	want := r.probeWant
	r.probeWant = nil
	return want
}

// probeAfterRun requests a probe of the run's project when a worker run on a
// ticket ends: a conflict fix (or a fix-up) has just pushed to the PR.
func (r *Runner) probeAfterRun(run model.AgentRun) {
	if run.ProjectSlug == "" || run.TicketKey == "" {
		return
	}
	if run.Purpose != model.PurposeConflictFix && run.AssumedRole != "worker" {
		return
	}
	r.requestProbe("run ended: "+run.TicketKey, run.ProjectSlug)
}

// probeSchedule decides when the probe loop probes, and what: every project
// on the regular round, or only the requested ones now and once more after
// the follow-up delay.
type probeSchedule struct {
	interval time.Duration
	followUp time.Duration
	nextFull time.Time
	follow   map[string]bool
	followAt time.Time
}

// next returns whether to probe at now and, if so, the projects (nil: all).
// requested is what was asked for since the last call.
func (s *probeSchedule) next(now time.Time, requested map[string]bool) (bool, map[string]bool) {
	if len(requested) > 0 {
		// Whatever runs now, ask these again after the follow-up delay.
		if s.follow == nil {
			s.follow = map[string]bool{}
		}
		for p := range requested {
			s.follow[p] = true
		}
		s.followAt = now.Add(s.followUp)
	}
	if !now.Before(s.nextFull) {
		s.nextFull = now.Add(s.interval)
		if len(requested) == 0 && s.follow != nil && !now.Before(s.followAt) {
			s.follow = nil // the full round is the follow-up
		}
		return true, nil
	}
	if len(requested) > 0 {
		return true, requested
	}
	if s.follow != nil && !now.Before(s.followAt) {
		only := s.follow
		s.follow = nil
		return true, only
	}
	return false, nil
}

// wait returns how long until the next scheduled probe.
func (s *probeSchedule) wait(now time.Time) time.Duration {
	at := s.nextFull
	if s.follow != nil && s.followAt.Before(at) {
		at = s.followAt
	}
	if d := at.Sub(now); d > 0 {
		return d
	}
	return 0
}

// prProbeLoop runs probePRs every PRProbeInterval, and at once for the
// projects requestProbe names, until ctx ends.
func (r *Runner) prProbeLoop(ctx context.Context) {
	interval := r.cfg.PRProbeInterval
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	r.probeMu.Lock()
	kick := r.probeKick
	r.probeMu.Unlock()
	sched := &probeSchedule{interval: interval, followUp: prProbeFollowUp, nextFull: r.now()}
	for {
		if ok, only := sched.next(r.now(), r.takeProbeRequests()); ok {
			r.probePRs(ctx, only)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(sched.wait(r.now())):
		case <-kick:
		}
	}
}

// probePRs probes the ticket PRs of the projects in only (every project when
// nil) once and reports them.
func (r *Runner) probePRs(ctx context.Context, only map[string]bool) {
	var out struct {
		Projects []model.PRProbeProject `json:"projects"`
	}
	if _, err := r.apiPost(ctx, "/v1/runner/prs/targets", map[string]any{}, &out); err != nil {
		slog.Warn("runner: pr probe: targets failed", "err", err)
		return
	}
	for _, p := range out.Projects {
		if only != nil && !only[p.Slug] {
			continue
		}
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
	r.armReviewedPRs(ctx)
	r.linkPendingStacks(ctx)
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
	return buildPRReport(ctx, p.Slug, p.Targets, prs, len(prs) < prListLimit, conflicts, r.readStacks(ctx, p)), nil
}

// readStacks makes the probe's stack read for p's repository; nil (keep
// the stored membership) when it fails or the repository isn't on
// github.com.
func (r *Runner) readStacks(ctx context.Context, p model.PRProbeProject) map[int]prStackInfo {
	owner, name, err := ghOwnerRepo(p.RepoURL)
	if err != nil {
		return nil
	}
	raw, err := r.gh(ctx, "api", "graphql",
		"-f", "query="+stackReadQuery,
		"-f", "owner="+owner,
		"-f", "name="+name)
	if err != nil {
		slog.Warn("runner: pr probe: stack read failed; keeping stored stacks", "project", p.Slug, "err", err)
		return nil
	}
	stacks, err := parseStackRead(raw)
	if err != nil {
		slog.Warn("runner: pr probe: stack read unreadable; keeping stored stacks", "project", p.Slug, "err", err)
		return nil
	}
	return stacks
}

// ── Merge-queue auto-merge arming (INFRA-126, part C of INFRA-122) ─────────
//
// After the agent reviewer approves (review-approved label), the server
// returns the PRs the runner may arm: the ticket is in_review with a PR,
// none of merge-conflict / merge-conflict-manual / queue-failed, the PR is
// open, same-repo, not a draft, authored by shamrock-agents, based on the
// project's base branch, and its head is the head the approving review saw.
// For each target the runner re-reads GitHub's live PR state with one
// `gh api graphql` query and calls only enablePullRequestAutoMerge with
// mergeMethod MERGE and expectedHeadOid pinned to that reviewed head, and
// only when isMergeQueueEnabled is true and autoMergeRequest is null.
//
// It never merges, enqueues, approves or uses admin: there is no other
// mutation in this file. The feature is dormant behind PROJECTS_ARM_AUTO_MERGE
// on the server; with it off arm-targets returns no projects.

const (
	queueStateEjected = "ejected"

	armReadQuery = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      id
      number
      url
      state
      isDraft
      isCrossRepository
      author { login }
      baseRefName
      headRefOid
      isMergeQueueEnabled
      autoMergeRequest { enabledAt }
    }
  }
}`

	armMutationQuery = `mutation($pullRequestId: ID!, $expectedHeadOid: GitObjectID!) {
  enablePullRequestAutoMerge(input: {pullRequestId: $pullRequestId, mergeMethod: MERGE, expectedHeadOid: $expectedHeadOid}) {
    pullRequest { id number }
  }
}`
)

type ghGraphQLError struct {
	Message string `json:"message"`
}

type ghArmPR struct {
	ID                string `json:"id"`
	Number            int    `json:"number"`
	URL               string `json:"url"`
	State             string `json:"state"`
	IsDraft           bool   `json:"isDraft"`
	IsCrossRepository bool   `json:"isCrossRepository"`
	Author            *struct {
		Login string `json:"login"`
	} `json:"author"`
	BaseRefName         string              `json:"baseRefName"`
	HeadRefOid          string              `json:"headRefOid"`
	IsMergeQueueEnabled bool                `json:"isMergeQueueEnabled"`
	AutoMergeRequest    *ghAutoMergeRequest `json:"autoMergeRequest"`
}

type ghArmResponse struct {
	Data struct {
		Repository struct {
			PullRequest *ghArmPR `json:"pullRequest"`
		} `json:"repository"`
	} `json:"data"`
	Errors []ghGraphQLError `json:"errors"`
}

// ghOwnerRepo turns a project's repo_url into GitHub's owner and name for
// GraphQL. Only github.com repositories can be armed.
func ghOwnerRepo(repoURL string) (owner, name string, err error) {
	arg, err := ghRepoArg(repoURL)
	if err != nil {
		return "", "", err
	}
	parts := strings.Split(arg, "/")
	if len(parts) != 3 || !strings.EqualFold(parts[0], "github.com") {
		return "", "", fmt.Errorf("repo_url %q is not a github.com owner/repo URL", repoURL)
	}
	return parts[1], parts[2], nil
}

// isAgentPRAuthor matches gh's app-prefixed login and GraphQL's bare login
// for PRs opened by the Shamrock Agents GitHub App.
func isAgentPRAuthor(login string) bool {
	return strings.EqualFold(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(login)), "app/"), "shamrock-agents")
}

// armReviewedPRs lists the server's arm targets and arms each after checking
// GitHub's live state.
func (r *Runner) armReviewedPRs(ctx context.Context) {
	var out struct {
		Projects []model.ArmTargetProject `json:"projects"`
	}
	code, err := r.apiPost(ctx, "/v1/runner/prs/arm-targets", map[string]any{}, &out)
	if err != nil {
		slog.Warn("runner: arm targets failed", "code", code, "err", err)
		return
	}
	for _, p := range out.Projects {
		if len(p.Targets) == 0 {
			continue
		}
		if err := r.armProjectPRs(ctx, p); err != nil {
			slog.Warn("runner: arming PRs failed", "project", p.Slug, "err", err)
		}
	}
}

func (r *Runner) armProjectPRs(ctx context.Context, p model.ArmTargetProject) error {
	owner, name, err := ghOwnerRepo(p.RepoURL)
	if err != nil {
		return err
	}
	base := strings.TrimSpace(p.BaseBranch)
	if base == "" {
		base = "main"
	}
	for _, tg := range p.Targets {
		armed, err := r.armTarget(ctx, p.Slug, owner, name, base, tg)
		if err != nil {
			slog.Warn("runner: arm target failed", "project", p.Slug, "ticket", tg.Key, "pr", tg.PRURL, "err", err)
			continue
		}
		if armed {
			slog.Info("runner: armed PR", "project", p.Slug, "ticket", tg.Key, "pr", tg.PRURL, "head", tg.HeadSHA)
		}
	}
	return nil
}

// armTarget re-checks one target against GitHub's live state and, if every
// guard passes, calls enablePullRequestAutoMerge pinned to the reviewed head
// and reports the arm to the server. It returns true only when it called the
// mutation and the server recorded it.
func (r *Runner) armTarget(ctx context.Context, project, owner, name, base string, tg model.ArmTarget) (bool, error) {
	if model.CanonicalPRURL(tg.PRURL) == "" || tg.Number <= 0 || strings.TrimSpace(tg.HeadSHA) == "" {
		return false, fmt.Errorf("invalid arm target")
	}
	pr, err := r.readArmState(ctx, owner, name, tg.Number)
	if err != nil {
		return false, err
	}
	if !strings.EqualFold(pr.State, "OPEN") {
		return false, nil
	}
	if pr.ID == "" || pr.IsDraft || pr.IsCrossRepository || pr.Author == nil || !isAgentPRAuthor(pr.Author.Login) {
		return false, nil
	}
	if pr.Number != 0 && pr.Number != tg.Number {
		return false, nil
	}
	if pr.BaseRefName != base || pr.HeadRefOid != tg.HeadSHA {
		return false, nil
	}
	if pr.URL == "" || model.CanonicalPRURL(pr.URL) != model.CanonicalPRURL(tg.PRURL) {
		return false, nil
	}
	if !pr.IsMergeQueueEnabled || pr.AutoMergeRequest != nil {
		return false, nil
	}
	if err := r.enableAutoMerge(ctx, pr.ID, tg.HeadSHA); err != nil {
		return false, err
	}
	var res struct {
		Armed   bool `json:"armed"`
		Changed bool `json:"changed"`
		Number  int  `json:"number"`
	}
	if _, err := r.apiPost(ctx, "/v1/runner/prs/armed", map[string]any{
		"project":    project,
		"ticket_key": tg.Key,
		"pr_url":     tg.PRURL,
		"head_sha":   tg.HeadSHA,
	}, &res); err != nil {
		return false, fmt.Errorf("record arm: %w", err)
	}
	return true, nil
}

func (r *Runner) readArmState(ctx context.Context, owner, name string, number int) (*ghArmPR, error) {
	raw, err := r.gh(ctx, "api", "graphql",
		"-f", "query="+armReadQuery,
		"-f", "owner="+owner,
		"-f", "name="+name,
		"-F", "number="+strconv.Itoa(number))
	if err != nil {
		return nil, err
	}
	var resp ghArmResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("gh api graphql: %w", err)
	}
	if len(resp.Errors) > 0 {
		return nil, fmt.Errorf("gh api graphql: %s", resp.Errors[0].Message)
	}
	if resp.Data.Repository.PullRequest == nil {
		return nil, fmt.Errorf("gh api graphql: PR #%d not found", number)
	}
	return resp.Data.Repository.PullRequest, nil
}

// enableAutoMerge is the only GitHub mutation in the runner: merge-queue
// auto-merge with a merge commit, pinned to the reviewed head.
func (r *Runner) enableAutoMerge(ctx context.Context, pullRequestID, headSHA string) error {
	raw, err := r.gh(ctx, "api", "graphql",
		"-f", "query="+armMutationQuery,
		"-f", "pullRequestId="+pullRequestID,
		"-f", "expectedHeadOid="+headSHA)
	if err != nil {
		return err
	}
	var resp struct {
		Data struct {
			EnablePullRequestAutoMerge struct {
				PullRequest *struct {
					ID string `json:"id"`
				} `json:"pullRequest"`
			} `json:"enablePullRequestAutoMerge"`
		} `json:"data"`
		Errors []ghGraphQLError `json:"errors"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return fmt.Errorf("gh api graphql: %w", err)
	}
	if len(resp.Errors) > 0 {
		return fmt.Errorf("gh api graphql: %s", resp.Errors[0].Message)
	}
	if resp.Data.EnablePullRequestAutoMerge.PullRequest == nil ||
		resp.Data.EnablePullRequestAutoMerge.PullRequest.ID == "" {
		return errors.New("gh api graphql: enablePullRequestAutoMerge returned no pull request")
	}
	return nil
}

// gh runs the gh CLI (as shamrock-agents on herdr) and returns its stdout.
func (r *Runner) gh(ctx context.Context, args ...string) ([]byte, error) {
	return r.ghAt(ctx, "", args...)
}

// ghAt runs gh in dir (the runner's cwd when empty). `gh stack link` resolves
// the repository from the cwd's git remote, so the stack linker runs it in
// the project's worktree or bare clone.
func (r *Runner) ghAt(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if r.ghDirFn != nil {
		return r.ghDirFn(ctx, dir, args...)
	}
	if r.ghFn != nil {
		return r.ghFn(ctx, args...)
	}
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, "gh", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			// Keep stdout: `gh api --include` prints the HTTP status line
			// even when the request fails, which the webhook recovery loop
			// needs to classify 404/422/429 responses.
			return out, fmt.Errorf("gh %s: %w: %s", strings.Join(firstArgs(args), " "), err, strings.TrimSpace(string(ee.Stderr)))
		}
		return out, fmt.Errorf("gh %s: %w", strings.Join(firstArgs(args), " "), err)
	}
	return out, nil
}

func firstArgs(args []string) []string {
	if len(args) <= 2 {
		return args
	}
	return args[:2]
}

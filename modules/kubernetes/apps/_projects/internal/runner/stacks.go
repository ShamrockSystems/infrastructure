package runner

// Native GitHub stack linking (INFRA-151, sub-ticket 4 of INFRA-143).
//
// After the worker opens its PR against the blocker's branch
// (agent/<lower>), the runner links the two PRs into a native GitHub stack.
// The server lists pending edges (POST /v1/runner/stacks/link-targets, empty
// while PROJECTS_STACKED_DISPATCH is off); for each target the runner
// re-reads both PRs live, checks both are open, non-draft, same-repo,
// app/shamrock-agents PRs with U.baseRefName == B.headRefName and an open
// chain of at most 3, then runs:
//
//   gh stack link <stack-number-or-B-url> <U-url>
//
// PR URLs (or a stack number first) only — never branch names, never
// `--open` (branch arguments make gh-stack push branches). When `gh stack`
// is missing or fails with a non-validation error, the REST fallback is
// `gh api -X POST -H "X-GitHub-Api-Version: 2026-03-10"` on
// /repos/{owner}/{repo}/stacks (create with B then U) or
// /repos/{owner}/{repo}/stacks/{stack_number}/add (append U). `gh stack
// link` resolves the repository from the cwd's git remote: verified against
// gh-stack v0.3.0 on herdr that both a worktree and a bare clone with an
// origin remote work, while a non-git cwd fails, so the runner runs it in
// the ticket worktree when present, else the project's bare repo.git, and
// falls back to REST when neither exists.
//
// Transient errors ("Another stack operation is in progress", 409/5xx,
// network timeouts) are retried with a bounded backoff. The outcome is
// reported to POST /v1/runner/stacks/linked. The only GitHub mutations in
// this file are those two link operations: never merge, submit, push, sync,
// unstack, approve or arm auto-merge.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/redact"
)

const (
	stackLinkMaxTries = 3
	stackLinkTimeout  = 60 * time.Second
)

// stackLinkReadQuery reads both PRs' live state and their stack membership
// (with the stack's entries so the open-layer count is known; never
// stack.size, which includes merged layers).
const stackLinkReadQuery = `query($owner: String!, $name: String!, $base: Int!, $pr: Int!) {
  repository(owner: $owner, name: $name) {
    base: pullRequest(number: $base) {
      number
      url
      state
      isDraft
      isCrossRepository
      author { login }
      baseRefName
      headRefName
      stackEntry { position }
      stack {
        number
        size
        baseRefName
        entries(first: 20) {
          nodes {
            position
            pullRequest { number state }
          }
        }
      }
    }
    pr: pullRequest(number: $pr) {
      number
      url
      state
      isDraft
      isCrossRepository
      author { login }
      baseRefName
      headRefName
      stackEntry { position }
      stack {
        number
        size
        baseRefName
        entries(first: 20) {
          nodes {
            position
            pullRequest { number state }
          }
        }
      }
    }
  }
}`

type ghStackLinkEntry struct {
	Position    int `json:"position"`
	PullRequest *struct {
		Number int    `json:"number"`
		State  string `json:"state"`
	} `json:"pullRequest"`
}

type ghStackLinkStack struct {
	Number      int    `json:"number"`
	Size        int    `json:"size"`
	BaseRefName string `json:"baseRefName"`
	Entries     *struct {
		Nodes []ghStackLinkEntry `json:"nodes"`
	} `json:"entries"`
}

type ghStackLinkPR struct {
	Number            int    `json:"number"`
	URL               string `json:"url"`
	State             string `json:"state"`
	IsDraft           bool   `json:"isDraft"`
	IsCrossRepository bool   `json:"isCrossRepository"`
	Author            *struct {
		Login string `json:"login"`
	} `json:"author"`
	BaseRefName string `json:"baseRefName"`
	HeadRefName string `json:"headRefName"`
	StackEntry  *struct {
		Position int `json:"position"`
	} `json:"stackEntry"`
	Stack *ghStackLinkStack `json:"stack"`
}

type ghStackLinkResponse struct {
	Data struct {
		Repository struct {
			Base *ghStackLinkPR `json:"base"`
			PR   *ghStackLinkPR `json:"pr"`
		} `json:"repository"`
	} `json:"data"`
	Errors []ghGraphQLError `json:"errors"`
}

// linkPendingStacks lists the server's pending stack-link targets and links
// each after re-checking GitHub's live state. Mirrors armReviewedPRs.
func (r *Runner) linkPendingStacks(ctx context.Context) {
	var out struct {
		Projects []model.StackLinkTargetProject `json:"projects"`
	}
	code, err := r.apiPost(ctx, "/v1/runner/stacks/link-targets", map[string]any{}, &out)
	if err != nil {
		slog.Warn("runner: stack link targets failed", "code", code, "err", err)
		return
	}
	for _, p := range out.Projects {
		if len(p.Targets) == 0 {
			continue
		}
		if err := r.linkProjectStacks(ctx, p); err != nil {
			slog.Warn("runner: stack link failed", "project", p.Slug, "err", err)
		}
	}
}

func (r *Runner) linkProjectStacks(ctx context.Context, p model.StackLinkTargetProject) error {
	owner, name, err := ghOwnerRepo(p.RepoURL)
	if err != nil {
		return err
	}
	trunk := strings.TrimSpace(p.BaseBranch)
	if trunk == "" {
		trunk = "main"
	}
	for _, tg := range p.Targets {
		linked, err := r.linkTarget(ctx, p.Slug, owner, name, trunk, tg)
		if err != nil {
			slog.Warn("runner: stack link target failed", "project", p.Slug, "ticket", tg.Key, "blocker", tg.BlockerKey, "pr", tg.PRURL, "err", err)
			continue
		}
		if linked {
			slog.Info("runner: linked PR into stack", "project", p.Slug, "ticket", tg.Key, "blocker", tg.BlockerKey, "pr", tg.PRURL)
		}
	}
	return nil
}

// linkTarget re-checks one stacked edge against GitHub's live APIs, links it
// with gh stack link (or the REST fallback) and reports the outcome to the
// server. Invalid live state (closed/draft/wrong author/base/head/stack or
// an open chain >3) makes it skip without mutating or reporting, like
// armTarget.
func (r *Runner) linkTarget(ctx context.Context, project, owner, name, trunk string, tg model.StackLinkTarget) (bool, error) {
	prURL := model.CanonicalPRURL(tg.PRURL)
	basePRURL := model.CanonicalPRURL(tg.BasePRURL)
	baseNum, prNum := stackTargetNumbers(tg)
	if prURL == "" || basePRURL == "" || baseNum <= 0 || prNum <= 0 {
		return false, nil
	}
	b, u, err := r.readStackLinkState(ctx, owner, name, baseNum, prNum)
	if err != nil {
		return false, err
	}
	if b == nil || u == nil {
		return false, nil
	}
	if model.CanonicalPRURL(b.URL) != basePRURL || model.CanonicalPRURL(u.URL) != prURL ||
		b.Number != baseNum || u.Number != prNum {
		return false, nil
	}
	if !strings.EqualFold(b.State, "OPEN") || !strings.EqualFold(u.State, "OPEN") {
		return false, nil
	}
	if b.IsDraft || u.IsDraft || b.IsCrossRepository || u.IsCrossRepository {
		return false, nil
	}
	if b.Author == nil || !isAgentPRAuthor(b.Author.Login) || u.Author == nil || !isAgentPRAuthor(u.Author.Login) {
		return false, nil
	}
	if u.BaseRefName == "" || !strings.EqualFold(u.BaseRefName, b.HeadRefName) {
		return false, nil
	}
	if tg.BaseRef != "" && b.HeadRefName != tg.BaseRef {
		return false, nil
	}
	if tg.HeadRef != "" && u.HeadRefName != tg.HeadRef {
		return false, nil
	}

	// Already linked: report success without another mutation.
	if u.Stack != nil {
		if b.Stack != nil && u.Stack.Number == b.Stack.Number && stackLinkAdjacent(b, u) {
			if err := r.reportStackLink(ctx, project, tg, true, u.Stack.Number, model.StackLinkMethodGhStack, ""); err != nil {
				return false, err
			}
			return true, nil
		}
		return false, nil
	}

	existingStack := 0
	if b.Stack != nil {
		if b.Stack.Number <= 0 {
			return false, nil
		}
		if b.Stack.BaseRefName != "" && b.Stack.BaseRefName != trunk {
			return false, nil
		}
		openCount, topNumber, haveEntries := stackOpenInfo(b.Stack)
		if haveEntries {
			if topNumber != b.Number || openCount+1 > model.MaxStackChainLength {
				return false, nil
			}
		} else if b.Stack.Size >= model.MaxStackChainLength {
			// No entries in the answer (older GitHub schema): fail closed on a
			// full-or-larger stack rather than risk a chain above the cap.
			return false, nil
		}
		existingStack = b.Stack.Number
	} else {
		// The blocker must be a bottom layer (on the trunk) before it can
		// start a stack. A stacked lower edge not linked yet leaves its
		// blocker's PR based on agent/<lower>; skip until that link lands.
		if b.BaseRefName != trunk {
			return false, nil
		}
		if tg.StackNumber > 0 {
			return false, nil
		}
	}

	// PR URLs only (never branch names or --open). A stack number first
	// appends U to the existing stack; otherwise B (bottom) then U (top)
	// creates it.
	var args []string
	if existingStack > 0 {
		args = []string{strconv.Itoa(existingStack), prURL}
	} else {
		args = []string{basePRURL, prURL}
	}
	method, stackNumber, linkErr := r.performStackLink(ctx, project, tg, owner, name, existingStack, args)
	if linkErr != nil {
		msg := truncateLinkError(redact.Redact(linkErr.Error()))
		if err := r.reportStackLink(ctx, project, tg, false, 0, "", msg); err != nil {
			slog.Warn("runner: stack link failure report failed", "project", project, "ticket", tg.Key, "err", err)
		}
		return false, linkErr
	}
	if err := r.reportStackLink(ctx, project, tg, true, stackNumber, method, ""); err != nil {
		return false, err
	}
	return true, nil
}

func (r *Runner) readStackLinkState(ctx context.Context, owner, name string, baseNum, prNum int) (*ghStackLinkPR, *ghStackLinkPR, error) {
	raw, err := r.gh(ctx, "api", "graphql",
		"-f", "query="+stackLinkReadQuery,
		"-f", "owner="+owner,
		"-f", "name="+name,
		"-F", "base="+strconv.Itoa(baseNum),
		"-F", "pr="+strconv.Itoa(prNum))
	if err != nil {
		return nil, nil, err
	}
	var resp ghStackLinkResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, nil, fmt.Errorf("gh api graphql: %w", err)
	}
	if len(resp.Errors) > 0 {
		return nil, nil, fmt.Errorf("gh api graphql: %s", resp.Errors[0].Message)
	}
	return resp.Data.Repository.Base, resp.Data.Repository.PR, nil
}

// stackTargetNumbers resolves the two PR numbers from the target or its PR
// URLs (older callers may omit the explicit numbers).
func stackTargetNumbers(tg model.StackLinkTarget) (baseNum, prNum int) {
	baseNum, prNum = tg.BaseNumber, tg.Number
	if baseNum <= 0 {
		baseNum = stackPRNumberFromURL(tg.BasePRURL)
	}
	if prNum <= 0 {
		prNum = stackPRNumberFromURL(tg.PRURL)
	}
	return baseNum, prNum
}

func stackPRNumberFromURL(raw string) int {
	u := model.CanonicalPRURL(raw)
	i := strings.LastIndex(u, "/pull/")
	if i < 0 {
		return 0
	}
	n, err := strconv.Atoi(u[i+len("/pull/"):])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func stackLinkAdjacent(b, u *ghStackLinkPR) bool {
	bp, okb := stackPRPosition(b)
	up, oku := stackPRPosition(u)
	return okb && oku && up == bp+1
}

func stackPRPosition(pr *ghStackLinkPR) (int, bool) {
	if pr.StackEntry != nil && pr.StackEntry.Position > 0 {
		return pr.StackEntry.Position, true
	}
	if pr.Stack == nil || pr.Stack.Entries == nil {
		return 0, false
	}
	for _, n := range pr.Stack.Entries.Nodes {
		if n.PullRequest != nil && n.PullRequest.Number == pr.Number && n.Position > 0 {
			return n.Position, true
		}
	}
	return 0, false
}

// stackOpenInfo counts open layers in st and returns the highest open
// layer's position and PR number. haveEntries is false when the answer did
// not include stack entries.
func stackOpenInfo(st *ghStackLinkStack) (openCount, topNumber int, haveEntries bool) {
	if st == nil || st.Entries == nil || len(st.Entries.Nodes) == 0 {
		return 0, 0, false
	}
	topPos := 0
	for _, n := range st.Entries.Nodes {
		if n.PullRequest == nil || !strings.EqualFold(n.PullRequest.State, "OPEN") {
			continue
		}
		openCount++
		if n.Position > topPos {
			topPos = n.Position
			topNumber = n.PullRequest.Number
		}
	}
	return openCount, topNumber, true
}

// performStackLink runs gh stack link with bounded transient retries, then
// falls back to the REST stacks API when gh-stack is missing or fails with a
// non-validation error. It returns the method ("gh-stack" or "rest") and
// stack number (existingStack when the output names none).
func (r *Runner) performStackLink(ctx context.Context, project string, tg model.StackLinkTarget, owner, name string, existingStack int, primaryArgs []string) (string, int, error) {
	var primaryErr error
	missing := false
	for attempt := 0; attempt < stackLinkMaxTries; attempt++ {
		out, err := r.runGhStackLink(ctx, project, tg.Key, primaryArgs...)
		if err == nil {
			return model.StackLinkMethodGhStack, parseStackNumber(out, existingStack), nil
		}
		primaryErr = err
		if isStackLinkMissingErr(err) {
			missing = true
			break
		}
		if isStackLinkValidationErr(err) {
			return "", 0, err
		}
		if isStackLinkTransientErr(err) && attempt+1 < stackLinkMaxTries {
			if err := r.waitStackRetry(ctx); err != nil {
				return "", 0, primaryErr
			}
			continue
		}
		break
	}
	if missing {
		slog.Info("runner: gh stack unavailable; using REST stacks fallback", "project", project, "ticket", tg.Key)
	} else if primaryErr != nil && isStackLinkTransientErr(primaryErr) {
		// A transient race is retried on the next probe cycle; do not race
		// the REST fallback against it in the same pass.
		return "", 0, primaryErr
	}

	baseNum, prNum := stackTargetNumbers(tg)
	endpoint := fmt.Sprintf("/repos/%s/%s/stacks", owner, name)
	var nums []string
	if existingStack > 0 {
		endpoint = fmt.Sprintf("/repos/%s/%s/stacks/%d/add", owner, name, existingStack)
		nums = []string{strconv.Itoa(prNum)}
	} else {
		nums = []string{strconv.Itoa(baseNum), strconv.Itoa(prNum)}
	}
	restArgs := []string{"api", "-X", "POST", "-H", "X-GitHub-Api-Version: 2026-03-10", endpoint}
	for _, n := range nums {
		restArgs = append(restArgs, "-F", "pull_requests[]="+n)
	}
	var restErr error
	for attempt := 0; attempt < stackLinkMaxTries; attempt++ {
		out, err := r.gh(ctx, restArgs...)
		if err == nil {
			return model.StackLinkMethodREST, parseStackNumber(out, existingStack), nil
		}
		restErr = err
		if isStackLinkValidationErr(err) {
			return "", 0, err
		}
		if isStackLinkTransientErr(err) && attempt+1 < stackLinkMaxTries {
			if err := r.waitStackRetry(ctx); err != nil {
				return "", 0, restErr
			}
			continue
		}
		break
	}
	if primaryErr != nil && restErr != nil {
		return "", 0, fmt.Errorf("gh stack link: %v; REST stacks fallback: %v", primaryErr, restErr)
	}
	if restErr != nil {
		return "", 0, restErr
	}
	return "", 0, errors.New("stack link failed")
}

func (r *Runner) runGhStackLink(ctx context.Context, project, ticketKey string, args ...string) ([]byte, error) {
	full := append([]string{"stack", "link"}, args...)
	dir := r.stackLinkDir(project, ticketKey)
	if r.ghFn == nil && r.ghDirFn == nil && dir == "" {
		return nil, fmt.Errorf("gh stack link: no git checkout for project %s", project)
	}
	cctx, cancel := context.WithTimeout(ctx, stackLinkTimeout)
	defer cancel()
	return r.ghAt(cctx, dir, full...)
}

// stackLinkDir picks the directory `gh stack link` runs in: the ticket's
// worktree when present, else the project's bare repo.git (gh-stack resolves
// the repository from the cwd's git remote; verified v0.3.0 works in a bare
// clone with an origin remote too). Empty means REST fallback.
func (r *Runner) stackLinkDir(project, ticketKey string) string {
	if r.ws == nil || r.ws.Root == "" || project == "" {
		return ""
	}
	if ticketKey != "" {
		wt := filepath.Join(r.ws.Root, project, "wt", ticketKey)
		if _, err := os.Stat(filepath.Join(wt, ".git")); err == nil {
			return wt
		}
	}
	repo := filepath.Join(r.ws.Root, project, "repo.git")
	if _, err := os.Stat(filepath.Join(repo, "HEAD")); err == nil {
		return repo
	}
	return ""
}

func (r *Runner) waitStackRetry(ctx context.Context) error {
	delay := r.stackRetryDelay
	if delay <= 0 {
		delay = 100 * time.Millisecond
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (r *Runner) reportStackLink(ctx context.Context, project string, tg model.StackLinkTarget, linked bool, stackNumber int, method, errMsg string) error {
	payload := model.StackLinkReport{
		Project:     project,
		TicketKey:   tg.Key,
		BlockerKey:  tg.BlockerKey,
		PRURL:       model.CanonicalPRURL(tg.PRURL),
		BasePRURL:   model.CanonicalPRURL(tg.BasePRURL),
		Linked:      linked,
		StackNumber: stackNumber,
		Method:      method,
		Error:       errMsg,
	}
	var res model.StackLinkResult
	if _, err := r.apiPost(ctx, "/v1/runner/stacks/linked", payload, &res); err != nil {
		return fmt.Errorf("record stack link: %w", err)
	}
	return nil
}

func isStackLinkMissingErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, needle := range []string{
		"is available as an official extension",
		"unknown command \"stack\"",
		"unknown command `stack`",
		"not a gh command",
		"extension install github/gh-stack",
		"executable file not found",
		"no such file or directory",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

func isStackLinkValidationErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if hasStatusCode(s, "422") {
		return true
	}
	for _, needle := range []string{
		"validation failed", "unprocessable",
		"not a valid stack", "cannot be added", "cannot be appended",
		"must match the previous", "base ref must match",
		"already belongs to stack", "already in stack",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

func isStackLinkTransientErr(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if hasStatusCode(s, "409", "429", "500", "502", "503", "504") {
		return true
	}
	for _, needle := range []string{
		"another stack operation is in progress",
		"another gh-stack process may be running",
		"being modified by another request",
		"temporarily unavailable", "timeout", "timed out",
		"connection reset", "connection refused", "unexpected eof",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}

// hasStatusCode reports whether s contains code as a standalone number (so
// "pull/1500" does not look like HTTP 500).
func hasStatusCode(s string, codes ...string) bool {
	for _, code := range codes {
		for i := 0; i < len(s); {
			j := strings.Index(s[i:], code)
			if j < 0 {
				break
			}
			j += i
			before := j == 0 || s[j-1] < '0' || s[j-1] > '9'
			afterIdx := j + len(code)
			after := afterIdx >= len(s) || s[afterIdx] < '0' || s[afterIdx] > '9'
			if before && after {
				return true
			}
			i = j + 1
		}
	}
	return false
}

var stackNumberRe = regexp.MustCompile(`(?i)(?:stack\s*#?\s*(\d+)|/stack/(\d+))`)

// parseStackNumber pulls the stack number out of gh-stack's text output or
// the REST JSON response; fallback (the existing stack or 0) when absent.
func parseStackNumber(out []byte, fallback int) int {
	trimmed := strings.TrimSpace(string(out))
	if strings.HasPrefix(trimmed, "{") {
		var obj struct {
			Number int `json:"number"`
		}
		if json.Unmarshal([]byte(trimmed), &obj) == nil && obj.Number > 0 {
			return obj.Number
		}
	}
	for _, m := range stackNumberRe.FindAllStringSubmatch(trimmed, -1) {
		for i := 1; i < len(m); i++ {
			if m[i] == "" {
				continue
			}
			if n, err := strconv.Atoi(m[i]); err == nil && n > 0 {
				return n
			}
		}
	}
	return fallback
}

func truncateLinkError(s string) string {
	const max = 1000
	if len(s) <= max {
		return s
	}
	return strings.TrimSpace(s[:max]) + "…"
}

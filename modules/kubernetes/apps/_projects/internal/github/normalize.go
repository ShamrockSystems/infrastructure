// Package github normalizes GitHub webhook deliveries into the structured
// event-log events defined in internal/events (INFRA-37-E).
//
// Only the fields the event log needs are decoded, and only typed, normalized
// fields leave this package: raw payload bytes, PR/issue bodies, commit
// messages and comment text are never carried into an event. Trust is derived
// from the actor's GitHub login and author_association: the operator's login
// (passed from keys/default.nix through the service environment) is operator
// trust, OWNER/MEMBER/COLLABORATOR and our two GitHub bot apps are internal,
// and everyone else is foreign.
package github

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

// GitHub webhook event names (X-GitHub-Event).
const (
	EventPing              = "ping"
	EventPullRequest       = "pull_request"
	EventPullRequestReview = "pull_request_review"
	EventCheckRun          = "check_run"
	EventCheckSuite        = "check_suite"
	EventIssueComment      = "issue_comment"
	EventPush              = "push"
)

// Our two GitHub App bot logins. They are public identities, not secrets.
const (
	BotShamrockAgents = "shamrock-agents[bot]"
	BotShamrockCI     = "shamrock-ci[bot]"
)

// Normalized is one webhook event ready to be written to the event log, plus
// the identifiers the store uses to find its project and ticket.
type Normalized struct {
	Type      string
	Subject   string
	TrustTier model.TrustTier
	Data      any
	Repo      string // owner/repo as GitHub names it, for the event subject
	RepoKey   string // normalized owner/repo, lower case, for project matching
	PRURL     string
	Branch    string
	Number    int
	Merged    bool
	Event     string // X-GitHub-Event value
}

// Normalize decodes one GitHub webhook payload. handled is false for event
// types or actions this source does not record; err is non-nil only for a
// malformed JSON payload. operatorLogin is the operator's GitHub login, or "".
func Normalize(eventName string, raw []byte, operatorLogin string) (Normalized, bool, error) {
	eventName = strings.TrimSpace(eventName)
	switch eventName {
	case EventPing:
		return Normalized{Type: EventPing, Event: eventName, TrustTier: model.TrustInternal}, true, nil

	case EventPullRequest:
		var p pullRequestPayload
		if err := unmarshalStrictType(raw, &p); err != nil {
			return Normalized{}, false, err
		}
		typ := pullRequestType(p.Action)
		if typ == "" {
			return Normalized{}, false, nil
		}
		pr := p.PullRequest
		n := base(p.Repository, eventName)
		n.Type = typ
		n.Number = firstNonZero(pr.Number, p.Number)
		n.Branch = pr.Head.Ref
		n.Merged = pr.Merged
		n.PRURL = firstNonEmpty(pr.HTMLURL, BuildPRURL(n.Repo, n.Number))
		n.Subject = subject(n.Repo, n.Number)
		login := actorLogin(p.Sender, pr.User)
		n.TrustTier = ClassifyTrust(login, pr.AuthorAssociation, operatorLogin)
		mergeSHA := ""
		mergedAt := ""
		if pr.Merged {
			mergeSHA = strings.TrimSpace(pr.MergeCommitSHA)
			mergedAt = strings.TrimSpace(pr.MergedAt)
		}
		n.Data = events.PullRequestData{
			Number:         n.Number,
			Merged:         n.Merged,
			HeadSHA:        pr.Head.SHA,
			MergeSHA:       mergeSHA,
			MergeCommitSHA: mergeSHA,
			MergedAt:       mergedAt,
			Actor:          login,
			Branch:         n.Branch,
			Reason:         clipPullRequestReason(firstNonEmpty(p.Reason, pr.Reason)),
		}
		return n, true, nil

	case EventPullRequestReview:
		var p pullRequestReviewPayload
		if err := unmarshalStrictType(raw, &p); err != nil {
			return Normalized{}, false, err
		}
		if !strings.EqualFold(p.Action, "submitted") {
			return Normalized{}, false, nil
		}
		pr := p.PullRequest
		n := base(p.Repository, eventName)
		n.Type = events.TypeGithubPullRequestReviewSubmitted
		n.Number = firstNonZero(pr.Number, p.Number)
		n.Branch = pr.Head.Ref
		n.PRURL = firstNonEmpty(pr.HTMLURL, BuildPRURL(n.Repo, n.Number))
		n.Subject = subject(n.Repo, n.Number)
		login := actorLogin(p.Sender, p.Review.User)
		n.TrustTier = ClassifyTrust(login, p.Review.AuthorAssociation, operatorLogin)
		n.Data = events.PullRequestReviewData{State: p.Review.State}
		return n, true, nil

	case EventCheckRun:
		var p checkRunPayload
		if err := unmarshalStrictType(raw, &p); err != nil {
			return Normalized{}, false, err
		}
		var typ string
		switch strings.ToLower(strings.TrimSpace(p.Action)) {
		case "created":
			typ = events.TypeGithubCheckRunCreated
		case "completed":
			typ = events.TypeGithubCheckRunCompleted
		default:
			return Normalized{}, false, nil
		}
		cr := p.CheckRun
		// A real check_run payload has no head_branch of its own: GitHub
		// puts it on the run's check_suite (seen in every check_run event
		// recorded since INFRA-55; INFRA-134). The top-level field is kept
		// first for older fixtures and in case GitHub adds it.
		if strings.TrimSpace(cr.HeadBranch) == "" {
			cr.HeadBranch = cr.CheckSuite.HeadBranch
		}
		n := base(p.Repository, eventName)
		n.Type = typ
		n.Branch = strings.TrimSpace(cr.HeadBranch)
		queueBranch := ""
		if len(cr.PullRequests) > 0 {
			n.Number = cr.PullRequests[0].Number
			if n.Branch == "" {
				n.Branch = cr.PullRequests[0].Head.Ref
			}
		} else if num := mergeQueuePRNumber(cr.HeadBranch); num > 0 {
			n.Number = num
			queueBranch = strings.TrimSpace(cr.HeadBranch)
		}
		n.PRURL = BuildPRURL(n.Repo, n.Number)
		n.Subject = subject(n.Repo, n.Number)
		n.TrustTier = ClassifyTrust(p.Sender.Login, "", operatorLogin)
		n.Data = events.CheckData{
			Name:        cr.Name,
			Conclusion:  cr.Conclusion,
			HeadSHA:     cr.HeadSHA,
			HeadBranch:  n.Branch,
			AppID:       cr.App.ID,
			Status:      strings.ToLower(strings.TrimSpace(cr.Status)),
			StartedAt:   strings.TrimSpace(cr.StartedAt),
			CompletedAt: strings.TrimSpace(cr.CompletedAt),
			DetailsURL:  strings.TrimSpace(cr.DetailsURL),
			QueueBranch: queueBranch,
		}
		return n, true, nil

	case EventCheckSuite:
		var p checkSuitePayload
		if err := unmarshalStrictType(raw, &p); err != nil {
			return Normalized{}, false, err
		}
		var typ string
		switch strings.ToLower(strings.TrimSpace(p.Action)) {
		case "requested":
			typ = events.TypeGithubCheckSuiteRequested
		case "completed":
			typ = events.TypeGithubCheckSuiteCompleted
		default:
			return Normalized{}, false, nil
		}
		cs := p.CheckSuite
		n := base(p.Repository, eventName)
		n.Type = typ
		n.Branch = strings.TrimSpace(cs.HeadBranch)
		queueBranch := ""
		if len(cs.PullRequests) > 0 {
			n.Number = cs.PullRequests[0].Number
			if n.Branch == "" {
				n.Branch = cs.PullRequests[0].Head.Ref
			}
		} else if num := mergeQueuePRNumber(cs.HeadBranch); num > 0 {
			n.Number = num
			queueBranch = strings.TrimSpace(cs.HeadBranch)
		}
		n.PRURL = BuildPRURL(n.Repo, n.Number)
		n.Subject = subject(n.Repo, n.Number)
		n.TrustTier = ClassifyTrust(p.Sender.Login, "", operatorLogin)
		n.Data = events.CheckData{
			Name:        cs.App.Name,
			Conclusion:  cs.Conclusion,
			HeadSHA:     cs.HeadSHA,
			HeadBranch:  n.Branch,
			AppID:       cs.App.ID,
			Status:      strings.ToLower(strings.TrimSpace(cs.Status)),
			StartedAt:   strings.TrimSpace(cs.StartedAt),
			CompletedAt: strings.TrimSpace(cs.CompletedAt),
			DetailsURL:  strings.TrimSpace(cs.DetailsURL),
			QueueBranch: queueBranch,
		}
		return n, true, nil

	case EventIssueComment:
		var p issueCommentPayload
		if err := unmarshalStrictType(raw, &p); err != nil {
			return Normalized{}, false, err
		}
		if !strings.EqualFold(p.Action, "created") {
			return Normalized{}, false, nil
		}
		n := base(p.Repository, eventName)
		n.Type = events.TypeGithubIssueCommentCreated
		n.Number = p.Issue.Number
		if p.Issue.PullRequest != nil {
			n.PRURL = firstNonEmpty(p.Issue.HTMLURL, BuildPRURL(n.Repo, n.Number))
		}
		n.Subject = subject(n.Repo, n.Number)
		author := p.Comment.User.Login
		if author == "" {
			author = p.Sender.Login
		}
		login := p.Sender.Login
		if login == "" {
			login = author
		}
		n.TrustTier = ClassifyTrust(login, p.Comment.AuthorAssociation, operatorLogin)
		n.Data = events.IssueCommentData{Author: author, AuthorAssociation: p.Comment.AuthorAssociation}
		return n, true, nil

	case EventPush:
		var p pushPayload
		if err := unmarshalStrictType(raw, &p); err != nil {
			return Normalized{}, false, err
		}
		n := base(p.Repository, eventName)
		n.Type = events.TypeGithubPush
		n.Branch = branchFromRef(p.Ref)
		n.Subject = n.Repo
		login := p.Sender.Login
		if login == "" {
			login = p.Pusher.Name
		}
		assoc := ""
		if login != "" && p.Repository.Owner.Login != "" && strings.EqualFold(login, p.Repository.Owner.Login) {
			assoc = "OWNER"
		}
		n.TrustTier = ClassifyTrust(login, assoc, operatorLogin)
		n.Data = events.PushData{Ref: p.Ref, After: p.After}
		return n, true, nil

	default:
		return Normalized{}, false, nil
	}
}

// MarkReconciled sets Reconciled=true on the normalized event data for the
// accepted GitHub event types. The webhook handler calls it when the server's
// recovery marker exists for the delivery GUID (a reconciler-requested
// redelivery, INFRA-93-B). It reports whether n.Data was a recorded GitHub
// event payload.
func MarkReconciled(n *Normalized) bool {
	if n == nil {
		return false
	}
	switch d := n.Data.(type) {
	case events.PullRequestData:
		d.Reconciled = true
		n.Data = d
	case events.PullRequestReviewData:
		d.Reconciled = true
		n.Data = d
	case events.CheckData:
		d.Reconciled = true
		n.Data = d
	case events.IssueCommentData:
		d.Reconciled = true
		n.Data = d
	case events.PushData:
		d.Reconciled = true
		n.Data = d
	default:
		return false
	}
	return true
}

// ClassifyTrust returns the event's trust tier from the actor login, GitHub's
// author_association (may be empty for check and push events), and the
// operator's GitHub login.
func ClassifyTrust(login, association, operatorLogin string) model.TrustTier {
	login = strings.TrimSpace(login)
	if operatorLogin != "" && login != "" && strings.EqualFold(login, strings.TrimSpace(operatorLogin)) {
		return model.TrustOperator
	}
	if IsBotLogin(login) {
		return model.TrustInternal
	}
	switch strings.ToUpper(strings.TrimSpace(association)) {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return model.TrustInternal
	}
	return model.TrustForeign
}

// IsBotLogin reports whether login is one of our two GitHub App bots.
func IsBotLogin(login string) bool {
	login = strings.TrimSpace(login)
	return strings.EqualFold(login, BotShamrockAgents) || strings.EqualFold(login, BotShamrockCI)
}

// RepoName extracts "owner/repo" from a GitHub repository URL or a plain
// "owner/repo" name, preserving case and trimming a trailing ".git".
func RepoName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			p := strings.Trim(u.Path, "/")
			if p != "" {
				s = p
			}
		}
	}
	s = strings.Trim(s, "/")
	s = strings.TrimSuffix(s, ".git")
	parts := strings.Split(s, "/")
	if len(parts) >= 2 {
		return parts[len(parts)-2] + "/" + parts[len(parts)-1]
	}
	return s
}

// RepoKey is RepoName normalized for case-insensitive matching against a
// project's repo_url.
func RepoKey(raw string) string {
	return strings.ToLower(RepoName(raw))
}

// BuildPRURL builds the canonical GitHub PR URL for repo and number.
func BuildPRURL(repo string, number int) string {
	if repo == "" || number <= 0 {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/pull/%d", repo, number)
}

// TicketKeyFromBranch maps an agent branch (agent/<key>, case-insensitive)
// back to the ticket key, or "" when branch is not an agent branch.
func TicketKeyFromBranch(branch string) string {
	b := strings.TrimSpace(branch)
	if len(b) < len("agent/") || !strings.EqualFold(b[:len("agent/")], "agent/") {
		return ""
	}
	key := strings.TrimSpace(b[len("agent/"):])
	if key == "" || strings.ContainsAny(key, "/ \t\r\n") {
		return ""
	}
	return strings.ToUpper(key)
}

func pullRequestType(action string) string {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case "opened":
		return events.TypeGithubPullRequestOpened
	case "closed":
		return events.TypeGithubPullRequestClosed
	case "reopened":
		return events.TypeGithubPullRequestReopened
	case "synchronize":
		return events.TypeGithubPullRequestSynchronize
	case "ready_for_review":
		return events.TypeGithubPullRequestReadyForReview
	case "enqueued":
		return events.TypeGithubPullRequestEnqueued
	case "dequeued":
		return events.TypeGithubPullRequestDequeued
	case "auto_merge_enabled":
		return events.TypeGithubPullRequestAutoMergeEnabled
	case "auto_merge_disabled":
		return events.TypeGithubPullRequestAutoMergeDisabled
	default:
		return ""
	}
}

// maxPullRequestReason bounds PullRequestData.Reason. GitHub's dequeue
// reasons are short enum strings; the cap keeps an unexpected or malicious
// value from bloating the event log and ticket message.
const maxPullRequestReason = 64

// clipPullRequestReason trims and bounds a webhook reason string.
func clipPullRequestReason(raw string) string {
	s := []rune(strings.TrimSpace(raw))
	if len(s) > maxPullRequestReason {
		s = s[:maxPullRequestReason]
	}
	return string(s)
}

var mergeQueueBranchPattern = regexp.MustCompile(`^gh-readonly-queue/(.+)/pr-([0-9]+)-([0-9a-fA-F]+)$`)

// mergeQueuePRNumber parses PR N from a merge-group head branch
// gh-readonly-queue/<base>/pr-<N>-<sha>. The branch names the merge group's
// last PR, which is exact only while the queue's maximum group size is 1
// (INFRA-121's initial setting); larger groups cannot be mapped from the
// branch alone. A check_run/check_suite on the queue commit arrives with an
// empty pull_requests list, so this is how its result attaches to PR N and
// its ticket. No merge_group webhook subscription is needed for that.
func mergeQueuePRNumber(branch string) int {
	m := mergeQueueBranchPattern.FindStringSubmatch(strings.TrimSpace(branch))
	if len(m) != 4 {
		return 0
	}
	n, err := strconv.Atoi(m[2])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func base(r repository, eventName string) Normalized {
	name := strings.TrimSpace(r.FullName)
	if name == "" {
		name = firstNonEmpty(RepoName(r.HTMLURL), RepoName(r.URL))
	}
	return Normalized{Event: eventName, Repo: name, RepoKey: RepoKey(name), TrustTier: model.TrustForeign}
}

func subject(repo string, number int) string {
	if repo == "" {
		return ""
	}
	if number > 0 {
		return fmt.Sprintf("%s#%d", repo, number)
	}
	return repo
}

func actorLogin(sender user, fallback user) string {
	if login := strings.TrimSpace(sender.Login); login != "" {
		return login
	}
	return strings.TrimSpace(fallback.Login)
}

func branchFromRef(ref string) string {
	ref = strings.TrimSpace(ref)
	if after, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return after
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func firstNonZero(vals ...int) int {
	for _, v := range vals {
		if v != 0 {
			return v
		}
	}
	return 0
}

// unmarshalStrictType decodes JSON into dst. It deliberately does not use
// DisallowUnknownFields: GitHub adds fields over time and omits others; the
// typed destination is what keeps raw payload content out of events.
func unmarshalStrictType(raw []byte, dst any) error {
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("github: invalid JSON payload: %w", err)
	}
	return nil
}

// The small subset of GitHub webhook payloads this package reads. Fields not
// listed here (bodies, titles, commit messages, comment text, diffs) are
// decoded away by encoding/json and never reach the event log.
type repository struct {
	FullName string `json:"full_name"`
	HTMLURL  string `json:"html_url"`
	URL      string `json:"url"`
	Owner    struct {
		Login string `json:"login"`
	} `json:"owner"`
}

type user struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

type head struct {
	Ref string `json:"ref"`
	SHA string `json:"sha"`
}

type pullRequest struct {
	Number            int    `json:"number"`
	HTMLURL           string `json:"html_url"`
	Merged            bool   `json:"merged"`
	MergeCommitSHA    string `json:"merge_commit_sha"`
	MergedAt          string `json:"merged_at"`
	AuthorAssociation string `json:"author_association"`
	Reason            string `json:"reason"`
	User              user   `json:"user"`
	Head              head   `json:"head"`
}

type pullRequestPayload struct {
	Action      string      `json:"action"`
	Number      int         `json:"number"`
	Reason      string      `json:"reason"`
	PullRequest pullRequest `json:"pull_request"`
	Repository  repository  `json:"repository"`
	Sender      user        `json:"sender"`
}

type review struct {
	State             string `json:"state"`
	AuthorAssociation string `json:"author_association"`
	User              user   `json:"user"`
}

type pullRequestReviewPayload struct {
	Action      string      `json:"action"`
	Number      int         `json:"number"`
	Review      review      `json:"review"`
	PullRequest pullRequest `json:"pull_request"`
	Repository  repository  `json:"repository"`
	Sender      user        `json:"sender"`
}

type prRef struct {
	Number int  `json:"number"`
	Head   head `json:"head"`
}

type app struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type checkRun struct {
	Name         string  `json:"name"`
	Status       string  `json:"status"`
	Conclusion   string  `json:"conclusion"`
	HeadSHA      string  `json:"head_sha"`
	HeadBranch   string  `json:"head_branch"`
	StartedAt    string  `json:"started_at"`
	CompletedAt  string  `json:"completed_at"`
	DetailsURL   string  `json:"details_url"`
	PullRequests []prRef `json:"pull_requests"`
	App          app     `json:"app"`
	CheckSuite   struct {
		HeadBranch string `json:"head_branch"`
	} `json:"check_suite"`
}

type checkRunPayload struct {
	Action     string     `json:"action"`
	CheckRun   checkRun   `json:"check_run"`
	Repository repository `json:"repository"`
	Sender     user       `json:"sender"`
}

type checkSuite struct {
	Status       string  `json:"status"`
	Conclusion   string  `json:"conclusion"`
	HeadSHA      string  `json:"head_sha"`
	HeadBranch   string  `json:"head_branch"`
	StartedAt    string  `json:"started_at"`
	CompletedAt  string  `json:"completed_at"`
	DetailsURL   string  `json:"details_url"`
	PullRequests []prRef `json:"pull_requests"`
	App          app     `json:"app"`
}

type checkSuitePayload struct {
	Action     string     `json:"action"`
	CheckSuite checkSuite `json:"check_suite"`
	Repository repository `json:"repository"`
	Sender     user       `json:"sender"`
}

type issue struct {
	Number      int       `json:"number"`
	HTMLURL     string    `json:"html_url"`
	PullRequest *struct{} `json:"pull_request"`
	User        user      `json:"user"`
}

type comment struct {
	User              user   `json:"user"`
	AuthorAssociation string `json:"author_association"`
}

type issueCommentPayload struct {
	Action     string     `json:"action"`
	Issue      issue      `json:"issue"`
	Comment    comment    `json:"comment"`
	Repository repository `json:"repository"`
	Sender     user       `json:"sender"`
}

type pushPayload struct {
	Ref        string     `json:"ref"`
	After      string     `json:"after"`
	Repository repository `json:"repository"`
	Sender     user       `json:"sender"`
	Pusher     struct {
		Name string `json:"name"`
	} `json:"pusher"`
}

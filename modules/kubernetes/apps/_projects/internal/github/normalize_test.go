package github

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

const testOperatorLogin = "GreenCappuccino"

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestNormalizeFixtures(t *testing.T) {
	const repo = "ShamrockSystems/infrastructure"
	const repoKey = "shamrocksystems/infrastructure"
	const prURL = "https://github.com/ShamrockSystems/infrastructure/pull/135"
	const mergedSHA = "merge789mergedsha"
	const mergedAt = "2026-12-17T15:00:00Z"
	const queueBranchFixture = "gh-readonly-queue/main/pr-135-abc123def456"
	const mainSHA = "main123headsha789"
	const ciAppID = int64(6092523)

	tests := []struct {
		fixture      string
		event        string
		wantType     string
		wantTrust    model.TrustTier
		wantData     any
		wantMergeSHA string
		wantMergedAt string
		wantPRURL    string
		wantBranch   string
		wantNumber   int
		wantMerged   bool
	}{
		{
			fixture: "pull_request_opened.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestOpened, wantTrust: model.TrustOperator,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "abc123headsha456", Actor: "GreenCappuccino", Branch: "agent/infra-55", BaseRef: "main"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_closed_merged.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestClosed, wantTrust: model.TrustOperator,
			wantData:     events.PullRequestData{Number: 135, Merged: true, HeadSHA: "abc123headsha456", MergeSHA: mergedSHA, MergeCommitSHA: mergedSHA, MergedAt: mergedAt, Actor: "GreenCappuccino", Branch: "agent/infra-55", BaseRef: "main"},
			wantMergeSHA: mergedSHA, wantMergedAt: mergedAt, wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135, wantMerged: true,
		},
		{
			fixture: "pull_request_closed_unmerged.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestClosed, wantTrust: model.TrustInternal,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "abc123headsha456", Actor: "shamrock-agents[bot]", Branch: "agent/infra-55", BaseRef: "main"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_reopened.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestReopened, wantTrust: model.TrustInternal,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "abc123headsha456", Actor: "org-member", Branch: "agent/infra-55", BaseRef: "main"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_synchronize.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestSynchronize, wantTrust: model.TrustInternal,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "def456newsha", Actor: "org-collaborator", Branch: "agent/infra-55", BaseRef: "main"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_ready_for_review.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestReadyForReview, wantTrust: model.TrustForeign,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "abc123headsha456", Actor: "random-contributor", Branch: "agent/infra-55", BaseRef: "main"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_enqueued.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestEnqueued, wantTrust: model.TrustInternal,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "abc123headsha456", Actor: "shamrock-agents[bot]", Branch: "agent/infra-55", BaseRef: "main"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_dequeued.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestDequeued, wantTrust: model.TrustInternal,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "abc123headsha456", Actor: "shamrock-ci[bot]", Branch: "agent/infra-55", Reason: "CI_FAILURE", BaseRef: "main"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_auto_merge_enabled.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestAutoMergeEnabled, wantTrust: model.TrustInternal,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "abc123headsha456", Actor: "shamrock-agents[bot]", Branch: "agent/infra-55", BaseRef: "main"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_auto_merge_disabled.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestAutoMergeDisabled, wantTrust: model.TrustOperator,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "abc123headsha456", Actor: "GreenCappuccino", Branch: "agent/infra-55", BaseRef: "main"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_review_submitted.json", event: EventPullRequestReview,
			wantType: events.TypeGithubPullRequestReviewSubmitted, wantTrust: model.TrustInternal,
			wantData:  events.PullRequestReviewData{State: "approved"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "check_run_created.json", event: EventCheckRun,
			wantType: events.TypeGithubCheckRunCreated, wantTrust: model.TrustInternal,
			wantData: events.CheckData{
				Name: "nixbot/nix-build", HeadSHA: mainSHA, HeadBranch: "main", AppID: ciAppID,
				Status: "in_progress", StartedAt: "2026-12-17T15:05:00Z",
				DetailsURL: "https://github.com/ShamrockSystems/infrastructure/runs/13505",
			},
			wantBranch: "main",
		},
		{
			fixture: "check_run_main_completed.json", event: EventCheckRun,
			wantType: events.TypeGithubCheckRunCompleted, wantTrust: model.TrustInternal,
			wantData: events.CheckData{
				Name: "nixbot/nix-build", Conclusion: "failure", HeadSHA: mainSHA, HeadBranch: "main", AppID: ciAppID,
				Status: "completed", StartedAt: "2026-12-17T15:05:00Z", CompletedAt: "2026-12-17T15:07:00Z",
				DetailsURL: "https://github.com/ShamrockSystems/infrastructure/runs/13506",
			},
			wantBranch: "main",
		},
		{
			fixture: "check_run_completed.json", event: EventCheckRun,
			wantType: events.TypeGithubCheckRunCompleted, wantTrust: model.TrustInternal,
			wantData: events.CheckData{
				Name: "build", Conclusion: "success", HeadSHA: "abc123headsha456", HeadBranch: "agent/infra-55", AppID: ciAppID,
				Status: "completed", StartedAt: "2026-12-17T14:55:00Z", CompletedAt: "2026-12-17T14:57:00Z",
				DetailsURL: "https://github.com/ShamrockSystems/infrastructure/runs/13501",
			},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "check_suite_requested.json", event: EventCheckSuite,
			wantType: events.TypeGithubCheckSuiteRequested, wantTrust: model.TrustInternal,
			wantData: events.CheckData{
				Name: "Shamrock CI", HeadSHA: mainSHA, HeadBranch: "main", AppID: ciAppID,
				Status: "queued", DetailsURL: "https://github.com/ShamrockSystems/infrastructure/checks/13507",
			},
			wantBranch: "main",
		},
		{
			fixture: "check_suite_completed.json", event: EventCheckSuite,
			wantType: events.TypeGithubCheckSuiteCompleted, wantTrust: model.TrustInternal,
			wantData: events.CheckData{
				Name: "Shamrock CI", Conclusion: "failure", HeadSHA: "abc123headsha456", HeadBranch: "agent/infra-55", AppID: ciAppID,
				Status: "completed", StartedAt: "2026-12-17T14:54:00Z", CompletedAt: "2026-12-17T14:58:00Z",
				DetailsURL: "https://github.com/ShamrockSystems/infrastructure/checks/13503",
			},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "check_run_queue_failed.json", event: EventCheckRun,
			wantType: events.TypeGithubCheckRunCompleted, wantTrust: model.TrustInternal,
			wantData: events.CheckData{
				Name: "nixbot/nix-build", Conclusion: "failure", HeadSHA: "abc123def456", HeadBranch: queueBranchFixture, AppID: ciAppID,
				Status: "completed", StartedAt: "2026-12-17T14:50:00Z", CompletedAt: "2026-12-17T14:58:00Z",
				DetailsURL:  "https://github.com/ShamrockSystems/infrastructure/runs/13502",
				QueueBranch: queueBranchFixture,
			},
			wantPRURL: prURL, wantBranch: queueBranchFixture, wantNumber: 135,
		},
		{
			fixture: "check_suite_queue_completed.json", event: EventCheckSuite,
			wantType: events.TypeGithubCheckSuiteCompleted, wantTrust: model.TrustInternal,
			wantData: events.CheckData{
				Name: "Shamrock CI", Conclusion: "failure", HeadSHA: "abc123def456", HeadBranch: queueBranchFixture, AppID: ciAppID,
				Status: "completed", StartedAt: "2026-12-17T14:51:00Z", CompletedAt: "2026-12-17T14:59:00Z",
				DetailsURL:  "https://github.com/ShamrockSystems/infrastructure/checks/13504",
				QueueBranch: queueBranchFixture,
			},
			wantPRURL: prURL, wantBranch: queueBranchFixture, wantNumber: 135,
		},
		{
			fixture: "issue_comment_created.json", event: EventIssueComment,
			wantType: events.TypeGithubIssueCommentCreated, wantTrust: model.TrustForeign,
			wantData:  events.IssueCommentData{Author: "random-contributor", AuthorAssociation: "CONTRIBUTOR"},
			wantPRURL: prURL, wantNumber: 135,
		},
		{
			fixture: "push.json", event: EventPush,
			wantType: events.TypeGithubPush, wantTrust: model.TrustOperator,
			wantData:   events.PushData{Ref: "refs/heads/agent/infra-55", After: "after1234567890"},
			wantBranch: "agent/infra-55",
		},
	}

	for _, tc := range tests {
		t.Run(tc.fixture, func(t *testing.T) {
			raw := readFixture(t, tc.fixture)
			n, handled, err := Normalize(tc.event, raw, testOperatorLogin)
			if err != nil {
				t.Fatalf("Normalize: %v", err)
			}
			if !handled {
				t.Fatal("fixture was not handled")
			}
			if n.Type != tc.wantType {
				t.Fatalf("type = %q, want %q", n.Type, tc.wantType)
			}
			if n.TrustTier != tc.wantTrust {
				t.Fatalf("trust = %q, want %q", n.TrustTier, tc.wantTrust)
			}
			if n.Repo != repo || n.RepoKey != repoKey {
				t.Fatalf("repo = %q/%q", n.Repo, n.RepoKey)
			}
			if n.PRURL != tc.wantPRURL {
				t.Fatalf("pr_url = %q, want %q", n.PRURL, tc.wantPRURL)
			}
			if n.Branch != tc.wantBranch {
				t.Fatalf("branch = %q, want %q", n.Branch, tc.wantBranch)
			}
			if n.Number != tc.wantNumber || n.Merged != tc.wantMerged {
				t.Fatalf("number/merged = %d/%v, want %d/%v", n.Number, n.Merged, tc.wantNumber, tc.wantMerged)
			}
			if !reflect.DeepEqual(n.Data, tc.wantData) {
				t.Fatalf("data = %#v, want %#v", n.Data, tc.wantData)
			}
			encoded, err := json.Marshal(n.Data)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(encoded, &fields); err != nil {
				t.Fatal(err)
			}
			if tc.wantMergeSHA != "" {
				for _, key := range []string{"merge_sha", "merge_commit_sha"} {
					if got, ok := fields[key]; !ok || got != tc.wantMergeSHA {
						t.Fatalf("data.%s = %v (present %v), want %q: %s", key, got, ok, tc.wantMergeSHA, encoded)
					}
				}
			} else {
				for _, key := range []string{"merge_sha", "merge_commit_sha"} {
					if _, ok := fields[key]; ok {
						t.Fatalf("normalized data unexpectedly has %s: %s", key, encoded)
					}
				}
			}
			if tc.wantMergedAt != "" {
				if got, ok := fields["merged_at"]; !ok || got != tc.wantMergedAt {
					t.Fatalf("data.merged_at = %v (present %v), want %q: %s", got, ok, tc.wantMergedAt, encoded)
				}
			} else if _, ok := fields["merged_at"]; ok {
				t.Fatalf("normalized data unexpectedly has merged_at: %s", encoded)
			}
			if pr, ok := tc.wantData.(events.PullRequestData); ok {
				if pr.Actor != "" {
					if got, ok := fields["actor"]; !ok || got != pr.Actor {
						t.Fatalf("data.actor = %v (present %v), want %q: %s", got, ok, pr.Actor, encoded)
					}
				} else if _, ok := fields["actor"]; ok {
					t.Fatalf("normalized data unexpectedly has actor: %s", encoded)
				}
			}
			if n.Subject == "" || !strings.HasPrefix(n.Subject, repo) {
				t.Fatalf("subject = %q", n.Subject)
			}
		})
	}
}

func TestMarkReconciledFixtures(t *testing.T) {
	cases := []struct {
		fixture string
		event   string
	}{
		{"pull_request_opened.json", EventPullRequest},
		{"pull_request_closed_merged.json", EventPullRequest},
		{"pull_request_closed_unmerged.json", EventPullRequest},
		{"pull_request_reopened.json", EventPullRequest},
		{"pull_request_synchronize.json", EventPullRequest},
		{"pull_request_ready_for_review.json", EventPullRequest},
		{"pull_request_enqueued.json", EventPullRequest},
		{"pull_request_dequeued.json", EventPullRequest},
		{"pull_request_auto_merge_enabled.json", EventPullRequest},
		{"pull_request_auto_merge_disabled.json", EventPullRequest},
		{"pull_request_stacked.json", EventPullRequest},
		{"pull_request_edited_base.json", EventPullRequest},
		{"pull_request_dequeued_stacked.json", EventPullRequest},
		{"pull_request_review_submitted.json", EventPullRequestReview},
		{"check_run_created.json", EventCheckRun},
		{"check_run_main_completed.json", EventCheckRun},
		{"check_run_completed.json", EventCheckRun},
		{"check_run_queue_failed.json", EventCheckRun},
		{"check_suite_requested.json", EventCheckSuite},
		{"check_suite_completed.json", EventCheckSuite},
		{"check_suite_queue_completed.json", EventCheckSuite},
		{"issue_comment_created.json", EventIssueComment},
		{"push.json", EventPush},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			raw := readFixture(t, tc.fixture)
			n, handled, err := Normalize(tc.event, raw, testOperatorLogin)
			if err != nil || !handled {
				t.Fatalf("Normalize: handled=%v err=%v", handled, err)
			}
			normal, err := json.Marshal(n.Data)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(normal), `"reconciled"`) {
				t.Fatalf("normal delivery data has reconciled flag: %s", normal)
			}
			if !MarkReconciled(&n) {
				t.Fatal("MarkReconciled returned false")
			}
			reconciled, err := json.Marshal(n.Data)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(reconciled, &fields); err != nil {
				t.Fatal(err)
			}
			if got, ok := fields["reconciled"]; !ok || got != true {
				t.Fatalf("reconciled data = %s, want reconciled=true", reconciled)
			}
		})
	}

	ping, handled, err := Normalize(EventPing, readFixture(t, "ping.json"), testOperatorLogin)
	if err != nil || !handled {
		t.Fatalf("ping: handled=%v err=%v", handled, err)
	}
	if MarkReconciled(&ping) {
		t.Fatal("MarkReconciled marked ping data")
	}
	if MarkReconciled(nil) {
		t.Fatal("MarkReconciled(nil) = true")
	}
}

func TestNormalizePingAndUnsupported(t *testing.T) {
	raw := readFixture(t, "ping.json")
	n, handled, err := Normalize(EventPing, raw, testOperatorLogin)
	if err != nil || !handled || n.Type != EventPing {
		t.Fatalf("ping: %+v handled=%v err=%v", n, handled, err)
	}

	for name, tc := range map[string]struct {
		event string
		raw   string
	}{
		"unknown event":                             {"installation", `{}`},
		"pull_request labeled":                      {EventPullRequest, `{"action":"labeled","pull_request":{"number":1},"repository":{"full_name":"ShamrockSystems/infrastructure"}}`},
		"review dismissed":                          {EventPullRequestReview, `{"action":"dismissed","review":{"state":"dismissed"}}`},
		"check_run rerequested":                     {EventCheckRun, `{"action":"rerequested","check_run":{"name":"build"}}`},
		"check_suite rerequested":                   {EventCheckSuite, `{"action":"rerequested","check_suite":{"app":{"name":"CI"}}}`},
		"issue_comment edited":                      {EventIssueComment, `{"action":"edited","comment":{"body":"x"}}`},
		"pull_request edited without a base change": {EventPullRequest, string(readFixture(t, "pull_request_edited_title.json"))},
	} {
		_, handled, err := Normalize(tc.event, []byte(tc.raw), testOperatorLogin)
		if err != nil {
			t.Errorf("%s: unexpected error %v", name, err)
		}
		if handled {
			t.Errorf("%s: handled = true, want false", name)
		}
	}

	if _, handled, err := Normalize(EventPullRequest, []byte(`{"action":`), testOperatorLogin); err == nil || handled {
		t.Fatalf("malformed JSON: handled=%v err=%v, want error", handled, err)
	}
}

func TestPullRequestReasonBounded(t *testing.T) {
	long := strings.Repeat("A", maxPullRequestReason+20)
	body := `{"action":"dequeued","reason":"` + long + `","pull_request":{"number":135,"html_url":"https://github.com/ShamrockSystems/infrastructure/pull/135","head":{"ref":"agent/infra-55","sha":"sha"}},"repository":{"full_name":"ShamrockSystems/infrastructure"},"sender":{"login":"shamrock-ci[bot]"}}`
	n, handled, err := Normalize(EventPullRequest, []byte(body), testOperatorLogin)
	if err != nil || !handled {
		t.Fatalf("Normalize: handled=%v err=%v", handled, err)
	}
	data, ok := n.Data.(events.PullRequestData)
	if !ok {
		t.Fatalf("data type = %T", n.Data)
	}
	if len([]rune(data.Reason)) != maxPullRequestReason {
		t.Fatalf("reason length = %d, want %d", len([]rune(data.Reason)), maxPullRequestReason)
	}
	if data.Reason != long[:maxPullRequestReason] {
		t.Fatalf("reason = %q", data.Reason)
	}
}

func TestMergeQueueBranchMapping(t *testing.T) {
	cases := map[string]int{
		"gh-readonly-queue/main/pr-135-abcdef123456":        135,
		"gh-readonly-queue/release/1.2/pr-7-0123abcd":       7,
		"gh-readonly-queue/main/pr-42-0123456789abcdef0123": 42,
		"gh-readonly-queue/main/pr-135":                     0,
		"gh-readonly-queue/main/pr-x-abc":                   0,
		"gh-readonly-queue/main/pr-0-abc":                   0,
		"gh-readonly-queue/main/pr-135-nothex":              0,
		"agent/infra-55":                                    0,
		"":                                                  0,
	}
	for branch, want := range cases {
		if got := mergeQueuePRNumber(branch); got != want {
			t.Errorf("mergeQueuePRNumber(%q) = %d, want %d", branch, got, want)
		}
	}

	// A queue-branch check without pull_requests maps to PR N; one whose branch
	// does not match the queue pattern stays unattached.
	body := `{"action":"completed","check_run":{"name":"nixbot/nix-build","conclusion":"failure","head_sha":"abc","head_branch":"gh-readonly-queue/main/pr-135-abcdef","pull_requests":[],"app":{"name":"Shamrock CI"}},"repository":{"full_name":"ShamrockSystems/infrastructure"},"sender":{"login":"shamrock-ci[bot]"}}`
	n, handled, err := Normalize(EventCheckRun, []byte(body), testOperatorLogin)
	if err != nil || !handled {
		t.Fatalf("queue check: handled=%v err=%v", handled, err)
	}
	if n.Number != 135 || n.PRURL != "https://github.com/ShamrockSystems/infrastructure/pull/135" {
		t.Fatalf("queue check mapping = number %d url %q", n.Number, n.PRURL)
	}
	if !strings.Contains(n.Data.(events.CheckData).QueueBranch, "gh-readonly-queue/main/pr-135-abcdef") {
		t.Fatalf("queue branch not recorded: %+v", n.Data)
	}
	bad := strings.Replace(body, "gh-readonly-queue/main/pr-135-abcdef", "gh-readonly-queue/main/pr-135", 1)
	badN, handled, err := Normalize(EventCheckRun, []byte(bad), testOperatorLogin)
	if err != nil || !handled {
		t.Fatalf("bad queue check: handled=%v err=%v", handled, err)
	}
	if badN.Number != 0 || badN.PRURL != "" {
		t.Fatalf("malformed queue branch mapped to %d %q", badN.Number, badN.PRURL)
	}
}

func TestClassifyTrust(t *testing.T) {
	tests := []struct {
		login, assoc, operator string
		want                   model.TrustTier
	}{
		{"GreenCappuccino", "NONE", "GreenCappuccino", model.TrustOperator},
		{"greencappuccino", "CONTRIBUTOR", "GreenCappuccino", model.TrustOperator},
		{"GreenCappuccino", "NONE", "", model.TrustForeign},
		{"someone", "OWNER", "GreenCappuccino", model.TrustInternal},
		{"someone", "MEMBER", "GreenCappuccino", model.TrustInternal},
		{"someone", "COLLABORATOR", "GreenCappuccino", model.TrustInternal},
		{"someone", "CONTRIBUTOR", "GreenCappuccino", model.TrustForeign},
		{"someone", "FIRST_TIME_CONTRIBUTOR", "GreenCappuccino", model.TrustForeign},
		{"someone", "NONE", "GreenCappuccino", model.TrustForeign},
		{"", "NONE", "GreenCappuccino", model.TrustForeign},
		{"shamrock-agents[bot]", "NONE", "GreenCappuccino", model.TrustInternal},
		{"SHAMROCK-CI[BOT]", "", "GreenCappuccino", model.TrustInternal},
		{"other[bot]", "NONE", "GreenCappuccino", model.TrustForeign},
	}
	for _, tc := range tests {
		if got := ClassifyTrust(tc.login, tc.assoc, tc.operator); got != tc.want {
			t.Errorf("ClassifyTrust(%q, %q, %q) = %q, want %q", tc.login, tc.assoc, tc.operator, got, tc.want)
		}
	}
}

func TestRepositoryAndBranchHelpers(t *testing.T) {
	for _, raw := range []string{
		"https://github.com/ShamrockSystems/infrastructure.git",
		"https://github.com/ShamrockSystems/infrastructure",
		"https://github.com/ShamrockSystems/infrastructure/",
		"https://api.github.com/repos/ShamrockSystems/infrastructure",
		"ShamrockSystems/infrastructure",
	} {
		if name := RepoName(raw); name != "ShamrockSystems/infrastructure" {
			t.Errorf("RepoName(%q) = %q", raw, name)
		}
		if key := RepoKey(raw); key != "shamrocksystems/infrastructure" {
			t.Errorf("RepoKey(%q) = %q", raw, key)
		}
	}
	if got := TicketKeyFromBranch("agent/infra-55"); got != "INFRA-55" {
		t.Fatalf("TicketKeyFromBranch agent/infra-55 = %q", got)
	}
	if got := TicketKeyFromBranch("AGENT/gh-7"); got != "GH-7" {
		t.Fatalf("TicketKeyFromBranch AGENT/gh-7 = %q", got)
	}
	for _, branch := range []string{"", "main", "agent/", "agent/a/b", "feature/agent/x", "agent /x"} {
		if got := TicketKeyFromBranch(branch); got != "" {
			t.Errorf("TicketKeyFromBranch(%q) = %q, want empty", branch, got)
		}
	}
	if got := BuildPRURL("ShamrockSystems/infrastructure", 135); got != "https://github.com/ShamrockSystems/infrastructure/pull/135" {
		t.Fatalf("BuildPRURL = %q", got)
	}
}

// Raw webhook payloads (PR titles/bodies, review/comment text, commit
// messages) must never reach an event's data.
func TestNormalizedDataHasNoRawPayload(t *testing.T) {
	fixtures := map[string]string{
		"pull_request_opened.json":           EventPullRequest,
		"pull_request_closed_merged.json":    EventPullRequest,
		"pull_request_dequeued.json":         EventPullRequest,
		"pull_request_stacked.json":          EventPullRequest,
		"pull_request_edited_base.json":      EventPullRequest,
		"pull_request_dequeued_stacked.json": EventPullRequest,
		"pull_request_review_submitted.json": EventPullRequestReview,
		"check_run_created.json":             EventCheckRun,
		"check_run_main_completed.json":      EventCheckRun,
		"check_run_completed.json":           EventCheckRun,
		"check_run_queue_failed.json":        EventCheckRun,
		"check_suite_requested.json":         EventCheckSuite,
		"check_suite_completed.json":         EventCheckSuite,
		"check_suite_queue_completed.json":   EventCheckSuite,
		"issue_comment_created.json":         EventIssueComment,
		"push.json":                          EventPush,
	}
	for name, event := range fixtures {
		raw := readFixture(t, name)
		n, handled, err := Normalize(event, raw, testOperatorLogin)
		if err != nil || !handled {
			t.Fatalf("%s: handled=%v err=%v", name, handled, err)
		}
		encoded, err := json.Marshal(n.Data)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "SECRET_") {
			t.Fatalf("%s: raw payload marker leaked into data: %s", name, encoded)
		}
		for _, marker := range []string{"SECRET_CHECK_MARKER", "SECRET_CHECK_SUMMARY_MARKER", "SECRET_CHECK_TEXT_MARKER"} {
			if strings.Contains(string(encoded), marker) || strings.Contains(n.Subject, marker) {
				t.Fatalf("%s: check output sentinel %s leaked: %s", name, marker, encoded)
			}
		}
		for _, field := range []string{`"body"`, `"title"`, `"message"`, `"summary"`, `"text"`, `"output"`} {
			if strings.Contains(string(encoded), field) {
				t.Fatalf("%s: raw payload field %s in data: %s", name, field, encoded)
			}
		}
		if strings.Contains(n.Subject, "SECRET_") {
			t.Fatalf("%s: raw payload marker in subject: %q", name, n.Subject)
		}
	}
}

// TestCheckRunHeadBranchFromSuite: a real check_run payload has no
// head_branch of its own; GitHub sends it on check_run.check_suite. Every
// check_run event recorded before INFRA-134 had an empty head_branch for
// that reason, so neither the main-CI filter nor the queue mapping matched.
func TestCheckRunHeadBranchFromSuite(t *testing.T) {
	body := `{"action":"completed","check_run":{"name":"nixbot/effects","status":"completed","conclusion":"success","head_sha":"f019cde5","pull_requests":[],"app":{"id":6092523,"name":"Shamrock CI"},"check_suite":{"id":1,"head_branch":"main","head_sha":"f019cde5"},"output":{"title":"SECRET_CHECK_MARKER","text":"SECRET_CHECK_TEXT_MARKER"}},"repository":{"full_name":"ShamrockSystems/infrastructure"},"sender":{"login":"shamrock-ci[bot]"}}`
	n, handled, err := Normalize(EventCheckRun, []byte(body), testOperatorLogin)
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	d := n.Data.(events.CheckData)
	if d.HeadBranch != "main" || n.Branch != "main" || n.Number != 0 || d.QueueBranch != "" {
		t.Fatalf("main check_run: branch %q data %+v", n.Branch, d)
	}
	queue := strings.Replace(body, `"head_branch":"main"`, `"head_branch":"gh-readonly-queue/main/pr-222-c3c020898f8d"`, 1)
	n, _, err = Normalize(EventCheckRun, []byte(queue), testOperatorLogin)
	if err != nil {
		t.Fatal(err)
	}
	d = n.Data.(events.CheckData)
	if d.HeadBranch != "gh-readonly-queue/main/pr-222-c3c020898f8d" || d.QueueBranch != d.HeadBranch || n.Number != 222 {
		t.Fatalf("queue check_run: number %d data %+v", n.Number, d)
	}
	if strings.Contains(fmt.Sprintf("%+v", n.Data), "SECRET_") {
		t.Fatalf("check output leaked: %+v", n.Data)
	}
}

// TestNormalizeStackedPullRequests covers INFRA-142: the stacked action,
// pull_request.stack on lifecycle events and edited base retargets decode
// to normalized stack/base fields only, with GitHub's stack shape as the
// INFRA-141 pilot read it (GET /pulls/222 on stack #223:
// {"base":{"ref":"main","sha":null},"id":...,"number":223,"position":3,"size":3}).
func TestNormalizeStackedPullRequests(t *testing.T) {
	const base = "https://github.com/ShamrockSystems/infrastructure/pull/"
	cases := []struct {
		fixture   string
		wantType  string
		wantTrust model.TrustTier
		wantData  events.PullRequestData
		wantURL   string
	}{
		{
			fixture: "pull_request_stacked.json", wantType: events.TypeGithubPullRequestStacked, wantTrust: model.TrustInternal,
			wantData: events.PullRequestData{
				Number: 222, HeadSHA: "83c19fb0000000000000000000000000000000aa", Actor: "shamrock-agents[bot]", Branch: "agent/infra-202",
				BaseRef: "agent/infra-201", BaseSHA: "a3fd33d0000000000000000000000000000000bb",
				Stack: &model.PRStack{Number: 223, Position: 3, Size: 3, BaseRef: "main"},
			},
			wantURL: base + "222",
		},
		{
			// A retarget after the layer below merged (stack #229 in the
			// pilot): previous base is the merged lower branch.
			fixture: "pull_request_edited_base.json", wantType: events.TypeGithubPullRequestEdited, wantTrust: model.TrustOperator,
			wantData: events.PullRequestData{
				Number: 227, HeadSHA: "7fce2c40000000000000000000000000000000dd", Actor: "GreenCappuccino", Branch: "agent/infra-201",
				BaseRef: "main", BaseSHA: "2cbf7af0000000000000000000000000000000ee",
				PreviousBaseRef: "agent/infra-200", PreviousBaseSHA: "2cbf7af0000000000000000000000000000000cc",
				Stack: &model.PRStack{Number: 229, Position: 2, Size: 3, BaseRef: "main"},
			},
			wantURL: base + "227",
		},
		{
			// The merge queue bot is not one of our apps: trust stays foreign
			// (trust rules are unchanged by stacks).
			fixture: "pull_request_dequeued_stacked.json", wantType: events.TypeGithubPullRequestDequeued, wantTrust: model.TrustForeign,
			wantData: events.PullRequestData{
				Number: 221, HeadSHA: "a3fd33d0000000000000000000000000000000bb", Actor: "github-merge-queue[bot]", Branch: "agent/infra-201",
				Reason: "CI_FAILURE", BaseRef: "agent/infra-200", BaseSHA: "1db33da0000000000000000000000000000000ff",
				Stack: &model.PRStack{Number: 223, Position: 2, Size: 3, BaseRef: "main"},
			},
			wantURL: base + "221",
		},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			n, handled, err := Normalize(EventPullRequest, readFixture(t, tc.fixture), testOperatorLogin)
			if err != nil || !handled {
				t.Fatalf("Normalize: handled=%v err=%v", handled, err)
			}
			if n.Type != tc.wantType || n.TrustTier != tc.wantTrust || n.PRURL != tc.wantURL {
				t.Fatalf("type/trust/url = %q/%q/%q", n.Type, n.TrustTier, n.PRURL)
			}
			if !reflect.DeepEqual(n.Data, tc.wantData) {
				t.Fatalf("data = %#v\nwant  %#v", n.Data, tc.wantData)
			}
			encoded, _ := json.Marshal(n.Data)
			if strings.Contains(string(encoded), "SECRET_") || strings.Contains(string(encoded), `"id"`) {
				t.Fatalf("raw payload leaked: %s", encoded)
			}
		})
	}

	// A malformed or partial stack object is dropped, not stored.
	for name, stack := range map[string]string{
		"no number":         `{"number":0,"position":1,"size":2}`,
		"no position":       `{"number":5,"position":0,"size":2}`,
		"position > size":   `{"number":5,"position":3,"size":2}`,
		"control char base": `{"number":5,"position":1,"size":2,"base":{"ref":"ma\u0001in"}}`,
	} {
		body := `{"action":"stacked","pull_request":{"number":9,"head":{"ref":"agent/x-1","sha":"abc"},"base":{"ref":"main","sha":"zz-not-hex"},"stack":` + stack + `},"repository":{"full_name":"ShamrockSystems/infrastructure"},"sender":{"login":"shamrock-agents[bot]"}}`
		n, handled, err := Normalize(EventPullRequest, []byte(body), testOperatorLogin)
		if err != nil || !handled {
			t.Fatalf("%s: handled=%v err=%v", name, handled, err)
		}
		d := n.Data.(events.PullRequestData)
		if name == "control char base" {
			if d.Stack == nil || d.Stack.BaseRef != "" {
				t.Fatalf("%s: stack = %+v, want kept with the bad ref dropped", name, d.Stack)
			}
		} else if d.Stack != nil {
			t.Fatalf("%s: stack = %+v, want nil", name, d.Stack)
		}
		if d.BaseSHA != "" {
			t.Fatalf("%s: non-hex base sha kept: %q", name, d.BaseSHA)
		}
	}
}

// TestMergeQueueStackLayersMapPerPR replays the INFRA-141 pilot's queue
// branches for stack #223: each layer is its own queue entry built on the
// previous entry's head, so a check on each branch maps to its own PR.
func TestMergeQueueStackLayersMapPerPR(t *testing.T) {
	for branch, want := range map[string]int{
		"gh-readonly-queue/main/pr-220-a7f78af1846c8e0646b452eeb4fa580d578527fe": 220,
		"gh-readonly-queue/main/pr-221-25b8282771b8d2871b25a9a3d2f0b0ef694848ee": 221,
		"gh-readonly-queue/main/pr-222-c3c020898f8d97cd4122fa9f0a644229eac25aad": 222,
	} {
		body := `{"action":"completed","check_run":{"name":"nixbot/nix-build","status":"completed","conclusion":"failure","head_sha":"25b8282","pull_requests":[],"check_suite":{"head_branch":"` + branch + `"},"app":{"id":1}},"repository":{"full_name":"ShamrockSystems/infrastructure"},"sender":{"login":"shamrock-ci[bot]"}}`
		n, handled, err := Normalize(EventCheckRun, []byte(body), testOperatorLogin)
		if err != nil || !handled {
			t.Fatalf("%s: handled=%v err=%v", branch, handled, err)
		}
		if n.Number != want || n.PRURL != BuildPRURL("ShamrockSystems/infrastructure", want) {
			t.Fatalf("%s mapped to #%d %q, want #%d", branch, n.Number, n.PRURL, want)
		}
		if d := n.Data.(events.CheckData); d.QueueBranch != branch {
			t.Fatalf("%s: queue branch = %q", branch, d.QueueBranch)
		}
	}
}

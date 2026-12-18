package github

import (
	"encoding/json"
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

	tests := []struct {
		fixture      string
		event        string
		wantType     string
		wantTrust    model.TrustTier
		wantData     any
		wantMergeSHA string
		wantPRURL    string
		wantBranch   string
		wantNumber   int
		wantMerged   bool
	}{
		{
			fixture: "pull_request_opened.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestOpened, wantTrust: model.TrustOperator,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "abc123headsha456", Actor: "GreenCappuccino", Branch: "agent/infra-55"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_closed_merged.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestClosed, wantTrust: model.TrustOperator,
			wantData:     events.PullRequestData{Number: 135, Merged: true, HeadSHA: "abc123headsha456", MergeSHA: mergedSHA, Actor: "GreenCappuccino", Branch: "agent/infra-55"},
			wantMergeSHA: mergedSHA, wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135, wantMerged: true,
		},
		{
			fixture: "pull_request_closed_unmerged.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestClosed, wantTrust: model.TrustInternal,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "abc123headsha456", Actor: "shamrock-agents[bot]", Branch: "agent/infra-55"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_reopened.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestReopened, wantTrust: model.TrustInternal,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "abc123headsha456", Actor: "org-member", Branch: "agent/infra-55"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_synchronize.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestSynchronize, wantTrust: model.TrustInternal,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "def456newsha", Actor: "org-collaborator", Branch: "agent/infra-55"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_ready_for_review.json", event: EventPullRequest,
			wantType: events.TypeGithubPullRequestReadyForReview, wantTrust: model.TrustForeign,
			wantData:  events.PullRequestData{Number: 135, HeadSHA: "abc123headsha456", Actor: "random-contributor", Branch: "agent/infra-55"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "pull_request_review_submitted.json", event: EventPullRequestReview,
			wantType: events.TypeGithubPullRequestReviewSubmitted, wantTrust: model.TrustInternal,
			wantData:  events.PullRequestReviewData{State: "approved"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "check_run_completed.json", event: EventCheckRun,
			wantType: events.TypeGithubCheckRunCompleted, wantTrust: model.TrustInternal,
			wantData:  events.CheckData{Name: "build", Conclusion: "success", HeadSHA: "abc123headsha456"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
		},
		{
			fixture: "check_suite_completed.json", event: EventCheckSuite,
			wantType: events.TypeGithubCheckSuiteCompleted, wantTrust: model.TrustInternal,
			wantData:  events.CheckData{Name: "Shamrock CI", Conclusion: "failure", HeadSHA: "abc123headsha456"},
			wantPRURL: prURL, wantBranch: "agent/infra-55", wantNumber: 135,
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
				if got, ok := fields["merge_sha"]; !ok || got != tc.wantMergeSHA {
					t.Fatalf("data.merge_sha = %v (present %v), want %q: %s", got, ok, tc.wantMergeSHA, encoded)
				}
			} else if _, ok := fields["merge_sha"]; ok {
				t.Fatalf("normalized data unexpectedly has merge_sha: %s", encoded)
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
		{"pull_request_review_submitted.json", EventPullRequestReview},
		{"check_run_completed.json", EventCheckRun},
		{"check_suite_completed.json", EventCheckSuite},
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
		"unknown event":         {"installation", `{}`},
		"pull_request labeled":  {EventPullRequest, `{"action":"labeled","pull_request":{"number":1},"repository":{"full_name":"ShamrockSystems/infrastructure"}}`},
		"review dismissed":      {EventPullRequestReview, `{"action":"dismissed","review":{"state":"dismissed"}}`},
		"check_run created":     {EventCheckRun, `{"action":"created","check_run":{"name":"build"}}`},
		"check_suite requested": {EventCheckSuite, `{"action":"requested","check_suite":{"app":{"name":"CI"}}}`},
		"issue_comment edited":  {EventIssueComment, `{"action":"edited","comment":{"body":"x"}}`},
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
		"pull_request_review_submitted.json": EventPullRequestReview,
		"check_run_completed.json":           EventCheckRun,
		"check_suite_completed.json":         EventCheckSuite,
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
		for _, field := range []string{`"body"`, `"title"`, `"message"`, `"summary"`} {
			if strings.Contains(string(encoded), field) {
				t.Fatalf("%s: raw payload field %s in data: %s", name, field, encoded)
			}
		}
		if strings.Contains(n.Subject, "SECRET_") {
			t.Fatalf("%s: raw payload marker in subject: %q", name, n.Subject)
		}
	}
}

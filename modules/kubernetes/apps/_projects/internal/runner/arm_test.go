package runner

// Merge-queue auto-merge arming (INFRA-126): the runner only calls
// enablePullRequestAutoMerge via `gh api graphql`, pinned to the reviewed
// head, after re-checking the live PR state, and never merges, enqueues,
// approves or uses admin. A fake gh records every call.

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/model"
)

const (
	testArmPRURL = "https://github.com/ShamrockSystems/infrastructure/pull/126"
	testArmHead  = "1111111111111111111111111111111111111111"
)

type armFixture struct {
	ID                  string
	Number              int
	URL                 string
	State               string
	IsDraft             bool
	IsCrossRepository   bool
	Author              string
	BaseRefName         string
	HeadRefOid          string
	IsMergeQueueEnabled bool
	AutoMergeRequest    any
}

func defaultArmFixture() armFixture {
	return armFixture{
		ID:                  "PR_kwDOtest126",
		Number:              126,
		URL:                 testArmPRURL,
		State:               "OPEN",
		Author:              "shamrock-agents",
		BaseRefName:         "main",
		HeadRefOid:          testArmHead,
		IsMergeQueueEnabled: true,
	}
}

func armReadJSON(t *testing.T, f armFixture) []byte {
	t.Helper()
	pr := map[string]any{
		"id":                  f.ID,
		"number":              f.Number,
		"url":                 f.URL,
		"state":               f.State,
		"isDraft":             f.IsDraft,
		"isCrossRepository":   f.IsCrossRepository,
		"author":              map[string]any{"login": f.Author},
		"baseRefName":         f.BaseRefName,
		"headRefOid":          f.HeadRefOid,
		"isMergeQueueEnabled": f.IsMergeQueueEnabled,
		"autoMergeRequest":    f.AutoMergeRequest,
	}
	raw, err := json.Marshal(map[string]any{
		"data": map[string]any{
			"repository": map[string]any{"pullRequest": pr},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func armMutationJSON(id string) []byte {
	raw, _ := json.Marshal(map[string]any{
		"data": map[string]any{
			"enablePullRequestAutoMerge": map[string]any{
				"pullRequest": map[string]any{"id": id, "number": 126},
			},
		},
	})
	return raw
}

func armTargetProject() model.ArmTargetProject {
	return model.ArmTargetProject{
		Slug:       "infrastructure",
		RepoURL:    "https://github.com/ShamrockSystems/infrastructure.git",
		BaseBranch: "main",
		Targets: []model.ArmTarget{{
			Key:     "INFRA-126",
			PRURL:   testArmPRURL,
			Number:  126,
			HeadSHA: testArmHead,
		}},
	}
}

func TestArmReviewedPRArmsPinnedHeadAndNoOtherMutation(t *testing.T) {
	var ghCalls [][]string
	var armed payloadShort
	var armCalls int

	r := &Runner{
		cfg: config.Config{PRProbeInterval: 10 * 1000 * 1000 * 1000},
		ghFn: func(_ context.Context, args ...string) ([]byte, error) {
			ghCalls = append(ghCalls, append([]string(nil), args...))
			if len(args) >= 3 && args[0] == "api" && args[1] == "graphql" {
				if strings.Contains(strings.Join(args, "\n"), "enablePullRequestAutoMerge") {
					return armMutationJSON("PR_kwDOtest126"), nil
				}
				return armReadJSON(t, defaultArmFixture()), nil
			}
			t.Fatalf("unexpected gh command: %v", args)
			return nil, errors.New("unexpected")
		},
	}
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		switch path {
		case "/v1/runner/prs/arm-targets":
			raw, _ := json.Marshal(map[string]any{"projects": []model.ArmTargetProject{armTargetProject()}})
			if dst != nil {
				return 200, json.Unmarshal(raw, dst)
			}
			return 200, nil
		case "/v1/runner/prs/armed":
			armCalls++
			b, _ := json.Marshal(payload)
			_ = json.Unmarshal(b, &armed)
			raw, _ := json.Marshal(map[string]any{"armed": true, "changed": true, "number": 126})
			if dst != nil {
				return 200, json.Unmarshal(raw, dst)
			}
			return 200, nil
		default:
			t.Fatalf("unexpected API path %s", path)
			return 404, errors.New("unexpected")
		}
	}

	r.armReviewedPRs(context.Background())

	if len(ghCalls) != 2 {
		t.Fatalf("gh called %d times, want read + mutation: %v", len(ghCalls), ghCalls)
	}
	read, mutation := ghCalls[0], ghCalls[1]
	for _, c := range ghCalls {
		if len(c) < 3 || c[0] != "api" || c[1] != "graphql" {
			t.Fatalf("arming used a non-graphql gh command: %v", c)
		}
	}
	if !slices.Contains(read, "query="+armReadQuery) {
		t.Fatalf("read query = %v", read)
	}
	joined := strings.Join(mutation, "\n")
	if !strings.Contains(joined, "query="+armMutationQuery) {
		t.Fatalf("mutation query = %v", mutation)
	}
	for _, want := range []string{
		"enablePullRequestAutoMerge",
		"mergeMethod: MERGE",
		"pullRequestId: $pullRequestId",
		"expectedHeadOid: $expectedHeadOid",
		"pullRequestId=PR_kwDOtest126",
		"expectedHeadOid=" + testArmHead,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("mutation lacks %q:\n%s", want, joined)
		}
	}
	// Nothing that merges, enqueues, approves or uses admin, anywhere.
	all := strings.ToLower(strings.Join(flatten(ghCalls), "\n"))
	for _, forbidden := range []string{
		"pr merge", "pr review", "--admin", "mergepullrequest", "enqueuepullrequest",
		"addpullrequestreview", "approve", "bypass",
	} {
		if strings.Contains(all, forbidden) {
			t.Fatalf("arming invoked forbidden operation %q:\n%s", forbidden, all)
		}
	}
	if armCalls != 1 || armed.Project != "infrastructure" || armed.TicketKey != "INFRA-126" ||
		armed.PRURL != testArmPRURL || armed.HeadSHA != testArmHead {
		t.Fatalf("armed report = %+v (calls=%d)", armed, armCalls)
	}
}

type payloadShort struct {
	Project   string `json:"project"`
	TicketKey string `json:"ticket_key"`
	PRURL     string `json:"pr_url"`
	HeadSHA   string `json:"head_sha"`
}

func flatten(calls [][]string) []string {
	var out []string
	for _, c := range calls {
		out = append(out, c...)
	}
	return out
}

func TestArmSkipsWithoutMutation(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*armFixture)
	}{
		{"merge queue disabled", func(f *armFixture) { f.IsMergeQueueEnabled = false }},
		{"already armed", func(f *armFixture) { f.AutoMergeRequest = map[string]any{"enabledAt": "2026-12-18T00:00:00Z"} }},
		{"head moved", func(f *armFixture) { f.HeadRefOid = "3333333333333333333333333333333333333333" }},
		{"closed", func(f *armFixture) { f.State = "CLOSED" }},
		{"merged", func(f *armFixture) { f.State = "MERGED" }},
		{"draft", func(f *armFixture) { f.IsDraft = true }},
		{"cross repo", func(f *armFixture) { f.IsCrossRepository = true }},
		{"foreign author", func(f *armFixture) { f.Author = "octocat" }},
		{"wrong base", func(f *armFixture) { f.BaseRefName = "release" }},
		{"other PR url", func(f *armFixture) { f.URL = "https://github.com/ShamrockSystems/infrastructure/pull/999" }},
		{"no node id", func(f *armFixture) { f.ID = "" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := defaultArmFixture()
			tc.mut(&f)
			var ghCalls int
			var armCalls int
			r := &Runner{}
			r.ghFn = func(_ context.Context, args ...string) ([]byte, error) {
				ghCalls++
				if strings.Contains(strings.Join(args, "\n"), "enablePullRequestAutoMerge") {
					t.Fatalf("mutation called for skipped target: %v", args)
				}
				return armReadJSON(t, f), nil
			}
			r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
				switch path {
				case "/v1/runner/prs/arm-targets":
					raw, _ := json.Marshal(map[string]any{"projects": []model.ArmTargetProject{armTargetProject()}})
					if dst != nil {
						return 200, json.Unmarshal(raw, dst)
					}
					return 200, nil
				case "/v1/runner/prs/armed":
					armCalls++
					return 200, nil
				default:
					t.Fatalf("unexpected path %s", path)
					return 404, errors.New("unexpected")
				}
			}
			r.armReviewedPRs(context.Background())
			if ghCalls != 1 || armCalls != 0 {
				t.Fatalf("skipped target: gh calls=%d, armed reports=%d; want 1 read, 0 reports", ghCalls, armCalls)
			}
		})
	}
}

func TestBuildPRReportQueueEjectionBackstop(t *testing.T) {
	prs := []ghPR{{
		URL:         testArmPRURL,
		Number:      126,
		HeadRefName: "agent/infra-126",
		HeadRefOid:  testArmHead,
		BaseRefName: "main",
		BaseRefOid:  "base",
		Mergeable:   "MERGEABLE",
	}}
	prs[0].Author.Login = "app/shamrock-agents"
	targets := []model.PRProbeTarget{{
		Key:          "INFRA-126",
		PRURL:        testArmPRURL,
		Status:       model.StatusInReview,
		ArmedHeadSHA: testArmHead,
	}}
	build := func(pr ghPR) model.PRObservation {
		return buildPRReport(context.Background(), "infrastructure", targets, []ghPR{pr}, true,
			func(context.Context, ghPR) ([]string, bool, error) { return nil, true, nil }, nil).PRs[0]
	}
	// Armed head, no autoMergeRequest: ejected (missed dequeue webhook).
	if obs := build(prs[0]); obs.QueueState != "ejected" || obs.AutoMergeRequested {
		t.Fatalf("unarmed old head = %+v, want ejected", obs)
	}
	// Armed head with autoMergeRequest: not ejected.
	armed := prs[0]
	armed.AutoMergeRequest = &ghAutoMergeRequest{EnabledAt: "2026-12-18T00:00:00Z"}
	if obs := build(armed); obs.QueueState != "" || !obs.AutoMergeRequested {
		t.Fatalf("armed head = %+v, want not ejected", obs)
	}
	// A different head is not the armed head: no ejection report.
	other := prs[0]
	other.HeadRefOid = "4444444444444444444444444444444444444444"
	if obs := build(other); obs.QueueState != "" || obs.AutoMergeRequested {
		t.Fatalf("new head = %+v, want no ejection", obs)
	}
	// Never armed: not ejected even without autoMergeRequest.
	targets[0].ArmedHeadSHA = ""
	unarmed := build(prs[0])
	if unarmed.QueueState != "" {
		t.Fatalf("never armed = %+v, want no ejection", unarmed)
	}
}

func TestParsePRListAutoMergeRequest(t *testing.T) {
	raw := []byte(`[{"url":"` + testArmPRURL + `","number":126,"headRefOid":"` + testArmHead + `","autoMergeRequest":null},
{"url":"https://github.com/ShamrockSystems/infrastructure/pull/127","number":127,"autoMergeRequest":{"enabledAt":"2026-12-18T00:00:00Z"}}]`)
	prs, err := parsePRList(raw)
	if err != nil {
		t.Fatal(err)
	}
	if prs[0].AutoMergeRequest != nil || prs[1].AutoMergeRequest == nil {
		t.Fatalf("autoMergeRequest parsed as %+v / %+v", prs[0].AutoMergeRequest, prs[1].AutoMergeRequest)
	}
}

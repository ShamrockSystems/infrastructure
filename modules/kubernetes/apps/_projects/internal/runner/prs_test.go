package runner

// PR mergeability probe parsing (INFRA-73): gh pr list output is decoded from
// a fixture shaped like the real CLI output, targets are matched by canonical
// URL, only CONFLICTING PRs ask merge-tree, and a probe posts one report per
// project.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/model"
)

func readPRListFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "gh-pr-list.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return raw
}

func TestParsePRListFixture(t *testing.T) {
	prs, err := parsePRList(readPRListFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(prs) != 4 {
		t.Fatalf("parsed %d PRs, want 4", len(prs))
	}
	byNumber := map[int]ghPR{}
	for _, pr := range prs {
		byNumber[pr.Number] = pr
	}
	conflict, ok := byNumber[152]
	if !ok {
		t.Fatal("PR 152 missing")
	}
	if conflict.URL != "https://github.com/ShamrockSystems/infrastructure/pull/152" ||
		conflict.HeadRefName != "agent/infra-66" ||
		conflict.HeadRefOid != "1226bffb3c56b4ddcb331987cd8805f14d0db64e" ||
		conflict.BaseRefName != "main" ||
		conflict.BaseRefOid != "e748288642de717c3e9f56de248c2e709d0ec130" ||
		conflict.IsCrossRepository ||
		conflict.Author.Login != "app/shamrock-agents" ||
		conflict.Author.IsBot != true ||
		conflict.IsDraft ||
		conflict.Mergeable != "CONFLICTING" ||
		conflict.MergeStateStatus != "DIRTY" ||
		len(conflict.Labels) != 2 || conflict.Labels[0].Name != "ci:ready" || conflict.Labels[1].Name != "needs-rebase" {
		t.Fatalf("PR 152 decoded as %+v", conflict)
	}
	if draft := byNumber[160]; !draft.IsDraft || draft.Mergeable != "MERGEABLE" || draft.MergeStateStatus != "CLEAN" {
		t.Fatalf("PR 160 decoded as %+v", draft)
	}
	if unknown := byNumber[161]; unknown.Mergeable != "UNKNOWN" {
		t.Fatalf("PR 161 decoded as %+v", unknown)
	}
	if cross := byNumber[162]; !cross.IsCrossRepository || cross.Author.Login != "octocat" || cross.Author.IsBot {
		t.Fatalf("PR 162 decoded as %+v", cross)
	}

	if _, err := parsePRList([]byte("not json")); err == nil ||
		!strings.Contains(err.Error(), "gh pr list") {
		t.Fatalf("bad JSON error = %v", err)
	}
}

func TestBuildPRReport(t *testing.T) {
	prs, err := parsePRList(readPRListFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	targets := []model.PRProbeTarget{
		{Key: "INFRA-152", PRURL: "https://GITHUB.com/ShamrockSystems/infrastructure/pull/152/files", Status: model.StatusInReview, SourceTrust: model.TrustInternal, Labels: []string{}},
		// Same PR again: matched once.
		{Key: "INFRA-152", PRURL: "https://github.com/ShamrockSystems/infrastructure/pull/152", Status: model.StatusInReview, SourceTrust: model.TrustInternal, Labels: []string{}},
		{Key: "INFRA-160", PRURL: "https://github.com/ShamrockSystems/infrastructure/pull/160", Status: model.StatusInReview, SourceTrust: model.TrustInternal, Labels: []string{}},
		{Key: "INFRA-161", PRURL: "https://github.com/ShamrockSystems/infrastructure/pull/161", Status: model.StatusReady, SourceTrust: model.TrustInternal, Labels: []string{"changes-requested"}},
		{Key: "INFRA-162", PRURL: "https://github.com/ShamrockSystems/infrastructure/pull/162", Status: model.StatusInReview, SourceTrust: model.TrustForeign, Labels: []string{"swarm-eligible"}},
		{Key: "INFRA-999", PRURL: "https://github.com/ShamrockSystems/infrastructure/pull/999", Status: model.StatusInReview, SourceTrust: model.TrustInternal, Labels: []string{}},
	}

	var asked []int
	conflicts := func(_ context.Context, pr ghPR) ([]string, bool, error) {
		asked = append(asked, pr.Number)
		switch pr.Number {
		case 152:
			return []string{"model.go", "AGENTS.md"}, false, nil
		case 162:
			if !pr.IsCrossRepository {
				t.Fatalf("cross-repo PR lost its flag")
			}
			return []string{"store.go"}, false, nil
		default:
			t.Fatalf("merge-tree asked for non-conflicting PR %d", pr.Number)
			return nil, false, nil
		}
	}

	rep := buildPRReport(context.Background(), "infrastructure", targets, prs, false, conflicts)
	if rep.Project != "infrastructure" || len(rep.Closed) != 0 {
		t.Fatalf("report header: %+v", rep)
	}
	if !slices.Equal(asked, []int{152, 162}) {
		t.Fatalf("merge-tree asked for %v, want [152 162]", asked)
	}
	if len(rep.PRs) != 4 {
		t.Fatalf("report has %d observations, want 4 (duplicate target skipped, missing not closed): %+v", len(rep.PRs), rep.PRs)
	}
	byNumber := map[int]model.PRObservation{}
	for _, obs := range rep.PRs {
		byNumber[obs.Number] = obs
	}
	conflict := byNumber[152]
	if conflict.TicketKey != "INFRA-152" ||
		conflict.URL != "https://github.com/ShamrockSystems/infrastructure/pull/152" ||
		conflict.HeadRef != "agent/infra-66" ||
		conflict.HeadSHA != "1226bffb3c56b4ddcb331987cd8805f14d0db64e" ||
		conflict.BaseRef != "main" ||
		conflict.BaseSHA != "e748288642de717c3e9f56de248c2e709d0ec130" ||
		conflict.CrossRepo ||
		conflict.Author != "app/shamrock-agents" ||
		conflict.Draft ||
		conflict.Mergeable != model.MergeableConflicting ||
		conflict.MergeStateStatus != "DIRTY" ||
		!slices.Equal(conflict.GitHubLabels, []string{"ci:ready", "needs-rebase"}) ||
		!slices.Equal(conflict.ConflictFiles, []string{"model.go", "AGENTS.md"}) {
		t.Fatalf("PR 152 observation: %+v", conflict)
	}
	if mergeable := byNumber[160]; mergeable.TicketKey != "INFRA-160" || !mergeable.Draft ||
		mergeable.Mergeable != model.MergeableMergeable || mergeable.ConflictFiles != nil {
		t.Fatalf("PR 160 observation: %+v", mergeable)
	}
	if unknown := byNumber[161]; unknown.TicketKey != "INFRA-161" ||
		unknown.Mergeable != model.MergeableUnknown || unknown.ConflictFiles != nil ||
		!slices.Equal(unknown.GitHubLabels, []string{"ci:ready"}) {
		t.Fatalf("PR 161 observation: %+v", unknown)
	}
	if cross := byNumber[162]; cross.TicketKey != "INFRA-162" || !cross.CrossRepo ||
		cross.Author != "octocat" || cross.Mergeable != model.MergeableConflicting ||
		!slices.Equal(cross.ConflictFiles, []string{"store.go"}) {
		t.Fatalf("PR 162 observation: %+v", cross)
	}

	// A complete list reports the target whose PR is no longer open as closed.
	rep = buildPRReport(context.Background(), "infrastructure",
		[]model.PRProbeTarget{targets[5]}, prs, true, conflicts)
	if len(rep.PRs) != 0 || !slices.Equal(rep.Closed, []string{"https://github.com/shamrocksystems/infrastructure/pull/999"}) {
		t.Fatalf("complete report: %+v", rep)
	}
}

func TestBuildPRReportPartialConflictAnswerBecomesUnknown(t *testing.T) {
	prs, err := parsePRList(readPRListFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	target := model.PRProbeTarget{Key: "INFRA-152", PRURL: "https://github.com/ShamrockSystems/infrastructure/pull/152"}
	cases := []struct {
		name  string
		files []string
		clean bool
		err   error
	}{
		{"merge-tree error", nil, false, errors.New("fetch failed")},
		{"merge-tree clean", nil, true, nil},
		{"merge-tree no files", []string{}, false, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep := buildPRReport(context.Background(), "infrastructure", []model.PRProbeTarget{target}, prs, true,
				func(context.Context, ghPR) ([]string, bool, error) {
					return tc.files, tc.clean, tc.err
				})
			if len(rep.PRs) != 1 {
				t.Fatalf("observations: %+v", rep.PRs)
			}
			obs := rep.PRs[0]
			if obs.Mergeable != model.MergeableUnknown || obs.ConflictFiles != nil {
				t.Fatalf("partial answer reported as %+v, want UNKNOWN with no files", obs)
			}
		})
	}
}

func TestProbePRsPostsPerProjectReports(t *testing.T) {
	fixture := readPRListFixture(t)
	var ghCalls [][]string
	var reports []model.PRReport

	r := &Runner{
		cfg: config.Config{PRProbeInterval: 10 * time.Minute},
		ghFn: func(_ context.Context, args ...string) ([]byte, error) {
			ghCalls = append(ghCalls, append([]string(nil), args...))
			if args[1] == "view" {
				return []byte("MERGED\n"), nil
			}
			return fixture, nil
		},
	}
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		switch path {
		case "/v1/runner/prs/targets":
			resp := map[string]any{"projects": []model.PRProbeProject{
				{
					Slug:       "infrastructure",
					RepoURL:    "https://github.com/ShamrockSystems/infrastructure.git",
					BaseBranch: "main",
					Targets: []model.PRProbeTarget{
						{Key: "INFRA-160", PRURL: "https://github.com/ShamrockSystems/infrastructure/pull/160", Status: model.StatusInReview, SourceTrust: model.TrustInternal, Labels: []string{}},
						{Key: "INFRA-161", PRURL: "https://github.com/ShamrockSystems/infrastructure/pull/161", Status: model.StatusInReview, SourceTrust: model.TrustInternal, Labels: []string{}},
						{Key: "INFRA-999", PRURL: "https://github.com/ShamrockSystems/infrastructure/pull/999", Status: model.StatusInReview, SourceTrust: model.TrustInternal, Labels: []string{}},
					},
				},
				{
					Slug:       "empty",
					RepoURL:    "https://github.com/Example/Empty.git",
					BaseBranch: "main",
					Targets:    []model.PRProbeTarget{},
				},
			}}
			raw, _ := json.Marshal(resp)
			return 200, json.Unmarshal(raw, dst)
		case "/v1/runner/prs":
			rep, ok := payload.(model.PRReport)
			if !ok {
				t.Errorf("prs payload type %T", payload)
				return 500, errors.New("bad payload")
			}
			reports = append(reports, rep)
			raw, _ := json.Marshal(map[string]any{"recorded": len(rep.PRs)})
			if dst != nil {
				return 200, json.Unmarshal(raw, dst)
			}
			return 200, nil
		default:
			t.Errorf("unexpected API call %s", path)
			return 404, errors.New("unexpected path")
		}
	}

	r.probePRs(context.Background(), nil)

	wantArgs := []string{
		"pr", "list",
		"--repo", "github.com/ShamrockSystems/infrastructure",
		"--state", "open",
		"--limit", "100",
		"--json", prListFields,
	}
	// One list for the project with targets, then one view of the target
	// that left it (#999); the project without targets makes no call.
	if len(ghCalls) != 2 {
		t.Fatalf("gh called %d times, want 2 (project without targets must not call it): %v", len(ghCalls), ghCalls)
	}
	if !slices.Equal(ghCalls[0], wantArgs) {
		t.Fatalf("gh args = %v, want %v", ghCalls[0], wantArgs)
	}
	if ghCalls[1][1] != "view" || ghCalls[1][2] != "https://github.com/shamrocksystems/infrastructure/pull/999" {
		t.Fatalf("closed PR lookup = %v", ghCalls[1])
	}
	if len(reports) != 2 {
		t.Fatalf("posted %d reports, want 2: %+v", len(reports), reports)
	}
	first := reports[0]
	if first.Project != "infrastructure" || len(first.PRs) != 2 ||
		!slices.Equal(first.Closed, []string{"https://github.com/shamrocksystems/infrastructure/pull/999"}) ||
		len(first.Merged) != 1 || first.Merged[0].TicketKey != "INFRA-999" ||
		first.Merged[0].PRURL != "https://github.com/ShamrockSystems/infrastructure/pull/999" {
		t.Fatalf("first report: %+v", first)
	}
	if first.PRs[0].Number != 160 || first.PRs[0].Mergeable != model.MergeableMergeable ||
		first.PRs[1].Number != 161 || first.PRs[1].Mergeable != model.MergeableUnknown {
		t.Fatalf("first report observations: %+v", first.PRs)
	}
	second := reports[1]
	if second.Project != "empty" || len(second.PRs) != 0 || len(second.Closed) != 0 {
		t.Fatalf("empty project report: %+v", second)
	}
}

func TestGHRepoArg(t *testing.T) {
	for in, want := range map[string]string{
		"https://github.com/ShamrockSystems/infrastructure.git": "github.com/ShamrockSystems/infrastructure",
		"https://github.com/o/r":                                "github.com/o/r",
		" https://github.com/o/r/ ":                             "github.com/o/r",
	} {
		got, err := ghRepoArg(in)
		if err != nil || got != want {
			t.Fatalf("ghRepoArg(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "github.com/o/r", "https://github.com/o", "https://github.com/o/r/extra", "://bad"} {
		if got, err := ghRepoArg(in); err == nil {
			t.Fatalf("ghRepoArg(%q) = %q, want error", in, got)
		}
	}
}

func TestMergedTargets(t *testing.T) {
	targets := []model.PRProbeTarget{
		{Key: "X-1", PRURL: "https://github.com/O/R/pull/1"},
		{Key: "X-2", PRURL: "https://github.com/O/R/pull/2"},
		{Key: "X-3", PRURL: "https://github.com/O/R/pull/3"},
	}
	closed := []string{model.CanonicalPRURL(targets[0].PRURL), model.CanonicalPRURL(targets[1].PRURL)}
	var asked []string
	state := map[string]string{closed[0]: "MERGED", closed[1]: "CLOSED"}
	got := mergedTargets(targets, closed, func(u string) string {
		asked = append(asked, u)
		return state[u]
	})
	if len(got) != 1 || got[0].TicketKey != "X-1" || got[0].PRURL != targets[0].PRURL {
		t.Fatalf("merged = %+v", got)
	}
	if len(asked) != 2 {
		t.Fatalf("asked GitHub about %v, want only the two closed PRs", asked)
	}
	if mergedTargets(targets, nil, nil) != nil {
		t.Fatal("no closed PRs should ask nothing")
	}
}

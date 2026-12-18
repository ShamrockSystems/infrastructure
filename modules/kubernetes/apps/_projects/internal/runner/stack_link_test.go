package runner

// Native GitHub stack linking tests (INFRA-151, sub-ticket 4 of INFRA-143).
// A fake gh records every command: only the read-only GraphQL state query,
// `gh stack link` with PR URLs/numbers (never branches or --open), and the
// REST stacks fallback with X-GitHub-Api-Version: 2026-03-10 may appear.
// Every test also asserts zero forbidden commands (merge/submit/push/sync/
// unstack/gh pr merge/--approve/enablePullRequestAutoMerge).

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

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/workspace"
)

const (
	testStackBaseURL = "https://github.com/ShamrockSystems/infrastructure/pull/201"
	testStackPRURL   = "https://github.com/ShamrockSystems/infrastructure/pull/202"
)

type linkStackEntryFixture struct {
	Position int
	PRNumber int
	State    string
}

type linkStackFixture struct {
	Number         int
	Size           int
	BaseRef        string
	IncludeEntries bool
	Entries        []linkStackEntryFixture
}

type linkPRFixture struct {
	Number    int
	URL       string
	State     string
	Draft     bool
	CrossRepo bool
	Author    string
	BaseRef   string
	HeadRef   string
	Position  int
	Stack     *linkStackFixture
}

func defaultStackLinkFixture() (linkPRFixture, linkPRFixture) {
	base := linkPRFixture{
		Number: 201, URL: testStackBaseURL, State: "OPEN", Author: "app/shamrock-agents",
		BaseRef: "main", HeadRef: "agent/infra-1",
	}
	pr := linkPRFixture{
		Number: 202, URL: testStackPRURL, State: "OPEN", Author: "app/shamrock-agents",
		BaseRef: "agent/infra-1", HeadRef: "agent/infra-2",
	}
	return base, pr
}

func linkPRJSON(f linkPRFixture) map[string]any {
	m := map[string]any{
		"number": f.Number, "url": f.URL, "state": f.State,
		"isDraft": f.Draft, "isCrossRepository": f.CrossRepo,
		"author":      map[string]any{"login": f.Author},
		"baseRefName": f.BaseRef, "headRefName": f.HeadRef,
	}
	if f.Position > 0 {
		m["stackEntry"] = map[string]any{"position": f.Position}
	}
	if f.Stack != nil {
		st := map[string]any{"number": f.Stack.Number, "size": f.Stack.Size, "baseRefName": f.Stack.BaseRef}
		if f.Stack.IncludeEntries {
			nodes := []any{}
			for _, e := range f.Stack.Entries {
				nodes = append(nodes, map[string]any{
					"position":    e.Position,
					"pullRequest": map[string]any{"number": e.PRNumber, "state": e.State},
				})
			}
			st["entries"] = map[string]any{"nodes": nodes}
		}
		m["stack"] = st
	} else {
		m["stack"] = nil
	}
	return m
}

func stackLinkGraphQLJSON(t *testing.T, base, pr linkPRFixture) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"data": map[string]any{
			"repository": map[string]any{
				"base": linkPRJSON(base),
				"pr":   linkPRJSON(pr),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func stackLinkTarget() model.StackLinkTarget {
	return model.StackLinkTarget{
		Key: "INFRA-2", BlockerKey: "INFRA-1",
		PRURL: testStackPRURL, Number: 202,
		BasePRURL: testStackBaseURL, BaseNumber: 201,
		BaseRef: "agent/infra-1", HeadRef: "agent/infra-2",
	}
}

func stackLinkProject(targets ...model.StackLinkTarget) model.StackLinkTargetProject {
	if targets == nil {
		targets = []model.StackLinkTarget{stackLinkTarget()}
	}
	return model.StackLinkTargetProject{
		Slug:       "infrastructure",
		RepoURL:    "https://github.com/ShamrockSystems/infrastructure.git",
		BaseBranch: "main",
		Targets:    targets,
	}
}

type stackLinkHarness struct {
	r        *Runner
	ghCalls  [][]string
	reports  []model.StackLinkReport
	handlers map[string]func(args []string) ([]byte, error)
}

func newStackLinkHarness(t *testing.T, projects []model.StackLinkTargetProject,
	stackLink func(args []string, attempt int) ([]byte, error),
	rest func(args []string, attempt int) ([]byte, error),
	graphql func(args []string) ([]byte, error)) *stackLinkHarness {
	t.Helper()
	h := &stackLinkHarness{r: &Runner{stackRetryDelay: time.Millisecond}}
	linkAttempt, restAttempt := 0, 0
	h.r.ghFn = func(_ context.Context, args ...string) ([]byte, error) {
		h.ghCalls = append(h.ghCalls, append([]string(nil), args...))
		if len(args) >= 2 && args[0] == "api" && args[1] == "graphql" {
			if graphql != nil {
				return graphql(args)
			}
			t.Fatalf("unexpected graphql call: %v", args)
		}
		if len(args) >= 2 && args[0] == "stack" && args[1] == "link" {
			linkAttempt++
			if stackLink != nil {
				return stackLink(args, linkAttempt)
			}
			t.Fatalf("unexpected gh stack link call: %v", args)
		}
		if len(args) >= 1 && args[0] == "api" {
			restAttempt++
			if rest != nil {
				return rest(args, restAttempt)
			}
			t.Fatalf("unexpected REST fallback call: %v", args)
		}
		t.Fatalf("unexpected gh command: %v", args)
		return nil, errors.New("unexpected")
	}
	h.r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		switch path {
		case "/v1/runner/stacks/link-targets":
			raw, _ := json.Marshal(map[string]any{"projects": projects})
			if dst != nil {
				return 200, json.Unmarshal(raw, dst)
			}
			return 200, nil
		case "/v1/runner/stacks/linked":
			b, _ := json.Marshal(payload)
			var rep model.StackLinkReport
			if err := json.Unmarshal(b, &rep); err != nil {
				t.Fatal(err)
			}
			h.reports = append(h.reports, rep)
			if dst != nil {
				raw, _ := json.Marshal(map[string]any{
					"linked": rep.Linked, "changed": true, "status": "pending", "attempts": 1,
				})
				return 200, json.Unmarshal(raw, dst)
			}
			return 200, nil
		default:
			t.Fatalf("unexpected API path %s", path)
			return 404, errors.New("unexpected path")
		}
	}
	return h
}

func assertNoForbiddenStackCommands(t *testing.T, calls [][]string) {
	t.Helper()
	for _, c := range calls {
		if len(c) == 0 {
			t.Fatalf("empty gh call")
		}
		allowed := (len(c) >= 2 && c[0] == "api" && c[1] == "graphql") ||
			(len(c) >= 2 && c[0] == "stack" && c[1] == "link") ||
			(len(c) >= 2 && c[0] == "api")
		if !allowed {
			t.Fatalf("unexpected gh command: %v", c)
		}
		if c[0] == "stack" && (len(c) < 2 || c[1] != "link") {
			t.Fatalf("non-link gh stack subcommand: %v", c)
		}
		joined := strings.ToLower(strings.Join(c, "\n"))
		for _, forbidden := range []string{
			"merge", "submit", "push", "sync", "unstack",
			"--approve", "enablepullrequestautomerge", " --open", "--open",
		} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("forbidden stack command %q in gh call %v", forbidden, c)
			}
		}
		if c[0] == "stack" {
			for _, a := range c[2:] {
				if !strings.HasPrefix(a, "https://github.com/") && a != "7" {
					t.Fatalf("gh stack link passed a non-PR URL/number argument %q: %v", a, c)
				}
			}
		}
	}
}

func TestLinkPendingStacksGhStackLinkAndReport(t *testing.T) {
	base, pr := defaultStackLinkFixture()
	var h *stackLinkHarness
	h = newStackLinkHarness(t, []model.StackLinkTargetProject{stackLinkProject()},
		func(args []string, attempt int) ([]byte, error) {
			return []byte("Linked PRs into stack #42"), nil
		}, nil, func(args []string) ([]byte, error) {
			return stackLinkGraphQLJSON(t, base, pr), nil
		})
	h.r.linkPendingStacks(context.Background())

	if len(h.ghCalls) != 2 {
		t.Fatalf("gh calls = %v, want live read + gh stack link", h.ghCalls)
	}
	wantLink := []string{"stack", "link", model.CanonicalPRURL(testStackBaseURL), model.CanonicalPRURL(testStackPRURL)}
	if !slices.Equal(h.ghCalls[1], wantLink) {
		t.Fatalf("stack link args = %v, want %v", h.ghCalls[1], wantLink)
	}
	if len(h.reports) != 1 {
		t.Fatalf("reports = %+v, want 1", h.reports)
	}
	rep := h.reports[0]
	if !rep.Linked || rep.Method != model.StackLinkMethodGhStack || rep.StackNumber != 42 ||
		rep.TicketKey != "INFRA-2" || rep.BlockerKey != "INFRA-1" ||
		rep.PRURL != model.CanonicalPRURL(testStackPRURL) || rep.BasePRURL != model.CanonicalPRURL(testStackBaseURL) || rep.Error != "" {
		t.Fatalf("report = %+v", rep)
	}
	assertNoForbiddenStackCommands(t, h.ghCalls)
}

func TestLinkPendingStacksAppendsToExistingStack(t *testing.T) {
	base, pr := defaultStackLinkFixture()
	stack := &linkStackFixture{
		Number: 7, Size: 5, BaseRef: "main", IncludeEntries: true,
		Entries: []linkStackEntryFixture{
			{Position: 1, PRNumber: 200, State: "OPEN"},
			{Position: 2, PRNumber: 201, State: "OPEN"},
			// Size 5 includes merged layers; the open-layer count is 2.
			{Position: 3, PRNumber: 199, State: "MERGED"},
			{Position: 4, PRNumber: 198, State: "MERGED"},
			{Position: 5, PRNumber: 197, State: "MERGED"},
		},
	}
	base.Stack, base.Position = stack, 2
	tg := stackLinkTarget()
	tg.StackNumber = 7
	h := newStackLinkHarness(t, []model.StackLinkTargetProject{stackLinkProject(tg)},
		func(args []string, _ int) ([]byte, error) {
			return []byte("Stack #7 updated"), nil
		}, nil, func(args []string) ([]byte, error) {
			return stackLinkGraphQLJSON(t, base, pr), nil
		})
	h.r.linkPendingStacks(context.Background())

	wantLink := []string{"stack", "link", "7", model.CanonicalPRURL(testStackPRURL)}
	if len(h.ghCalls) != 2 || !slices.Equal(h.ghCalls[1], wantLink) {
		t.Fatalf("gh calls = %v, want %v", h.ghCalls, wantLink)
	}
	if len(h.reports) != 1 || !h.reports[0].Linked || h.reports[0].StackNumber != 7 ||
		h.reports[0].Method != model.StackLinkMethodGhStack {
		t.Fatalf("report = %+v", h.reports)
	}
	assertNoForbiddenStackCommands(t, h.ghCalls)
}

func TestLinkPendingStacksRESTFallback(t *testing.T) {
	t.Run("create new stack", func(t *testing.T) {
		base, pr := defaultStackLinkFixture()
		h := newStackLinkHarness(t, []model.StackLinkTargetProject{stackLinkProject()},
			func(args []string, _ int) ([]byte, error) {
				return nil, errors.New("gh stack is available as an official extension. To install it, run: gh extension install github/gh-stack")
			}, func(args []string, _ int) ([]byte, error) {
				return []byte(`{"number":77,"base":{"ref":"main"},"pull_requests":[]}`), nil
			}, func(args []string) ([]byte, error) {
				return stackLinkGraphQLJSON(t, base, pr), nil
			})
		h.r.linkPendingStacks(context.Background())

		wantREST := []string{
			"api", "-X", "POST", "-H", "X-GitHub-Api-Version: 2026-03-10",
			"/repos/ShamrockSystems/infrastructure/stacks",
			"-F", "pull_requests[]=201", "-F", "pull_requests[]=202",
		}
		if len(h.ghCalls) != 3 || !slices.Equal(h.ghCalls[2], wantREST) {
			t.Fatalf("gh calls = %v, want REST %v", h.ghCalls, wantREST)
		}
		if len(h.reports) != 1 || !h.reports[0].Linked || h.reports[0].Method != model.StackLinkMethodREST || h.reports[0].StackNumber != 77 {
			t.Fatalf("report = %+v", h.reports)
		}
		assertNoForbiddenStackCommands(t, h.ghCalls)
	})

	t.Run("append to existing stack", func(t *testing.T) {
		base, pr := defaultStackLinkFixture()
		base.Stack = &linkStackFixture{
			Number: 7, Size: 2, BaseRef: "main", IncludeEntries: true,
			Entries: []linkStackEntryFixture{{Position: 1, PRNumber: 200, State: "OPEN"}, {Position: 2, PRNumber: 201, State: "OPEN"}},
		}
		base.Position = 2
		tg := stackLinkTarget()
		tg.StackNumber = 7
		h := newStackLinkHarness(t, []model.StackLinkTargetProject{stackLinkProject(tg)},
			func(args []string, _ int) ([]byte, error) {
				return nil, errors.New("gh stack link: unknown command \"stack\" for \"gh\"")
			}, func(args []string, _ int) ([]byte, error) {
				return []byte(`{"number":7}`), nil
			}, func(args []string) ([]byte, error) {
				return stackLinkGraphQLJSON(t, base, pr), nil
			})
		h.r.linkPendingStacks(context.Background())

		wantREST := []string{
			"api", "-X", "POST", "-H", "X-GitHub-Api-Version: 2026-03-10",
			"/repos/ShamrockSystems/infrastructure/stacks/7/add",
			"-F", "pull_requests[]=202",
		}
		if len(h.ghCalls) != 3 || !slices.Equal(h.ghCalls[2], wantREST) {
			t.Fatalf("gh calls = %v, want REST %v", h.ghCalls, wantREST)
		}
		if len(h.reports) != 1 || !h.reports[0].Linked || h.reports[0].Method != model.StackLinkMethodREST || h.reports[0].StackNumber != 7 {
			t.Fatalf("report = %+v", h.reports)
		}
		assertNoForbiddenStackCommands(t, h.ghCalls)
	})

	t.Run("non-validation error falls back", func(t *testing.T) {
		base, pr := defaultStackLinkFixture()
		h := newStackLinkHarness(t, []model.StackLinkTargetProject{stackLinkProject()},
			func(args []string, _ int) ([]byte, error) {
				return nil, errors.New("fatal: not a git repository (or any of the parent directories): .git")
			}, func(args []string, _ int) ([]byte, error) {
				return []byte(`{"number":77}`), nil
			}, func(args []string) ([]byte, error) {
				return stackLinkGraphQLJSON(t, base, pr), nil
			})
		h.r.linkPendingStacks(context.Background())
		if len(h.ghCalls) != 3 || h.reports[0].Method != model.StackLinkMethodREST {
			t.Fatalf("gh calls = %v reports=%+v", h.ghCalls, h.reports)
		}
		assertNoForbiddenStackCommands(t, h.ghCalls)
	})
}

func TestLinkPendingStacksRetriesTransient(t *testing.T) {
	base, pr := defaultStackLinkFixture()
	attempts := 0
	h := newStackLinkHarness(t, []model.StackLinkTargetProject{stackLinkProject()},
		func(args []string, attempt int) ([]byte, error) {
			attempts++
			if attempt == 1 {
				return nil, errors.New("gh stack link: Another stack operation is in progress")
			}
			return []byte("Created stack #42"), nil
		}, nil, func(args []string) ([]byte, error) {
			return stackLinkGraphQLJSON(t, base, pr), nil
		})
	h.r.linkPendingStacks(context.Background())

	if attempts != 2 || len(h.ghCalls) != 3 {
		t.Fatalf("attempts=%d calls=%v, want retry then success", attempts, h.ghCalls)
	}
	if len(h.reports) != 1 || !h.reports[0].Linked || h.reports[0].Method != model.StackLinkMethodGhStack || h.reports[0].StackNumber != 42 {
		t.Fatalf("report = %+v", h.reports)
	}
	assertNoForbiddenStackCommands(t, h.ghCalls)
}

func TestLinkPendingStacksFailureReports(t *testing.T) {
	t.Run("transient exhausted", func(t *testing.T) {
		base, pr := defaultStackLinkFixture()
		calls := 0
		h := newStackLinkHarness(t, []model.StackLinkTargetProject{stackLinkProject()},
			func(args []string, attempt int) ([]byte, error) {
				calls++
				return nil, errors.New("gh stack link: Another stack operation is in progress")
			}, nil, func(args []string) ([]byte, error) {
				return stackLinkGraphQLJSON(t, base, pr), nil
			})
		h.r.linkPendingStacks(context.Background())
		if calls != stackLinkMaxTries {
			t.Fatalf("stack link calls = %d, want %d", calls, stackLinkMaxTries)
		}
		if len(h.reports) != 1 || h.reports[0].Linked || h.reports[0].Error == "" ||
			!strings.Contains(h.reports[0].Error, "Another stack operation is in progress") {
			t.Fatalf("report = %+v", h.reports)
		}
		assertNoForbiddenStackCommands(t, h.ghCalls)
	})

	t.Run("validation error no REST", func(t *testing.T) {
		base, pr := defaultStackLinkFixture()
		calls := 0
		h := newStackLinkHarness(t, []model.StackLinkTargetProject{stackLinkProject()},
			func(args []string, attempt int) ([]byte, error) {
				calls++
				return nil, errors.New("gh stack link: HTTP 422: Validation Failed (base ref must match)")
			}, nil, func(args []string) ([]byte, error) {
				return stackLinkGraphQLJSON(t, base, pr), nil
			})
		h.r.linkPendingStacks(context.Background())
		if calls != 1 || len(h.ghCalls) != 2 {
			t.Fatalf("calls=%d gh=%v, want one attempt and no fallback", calls, h.ghCalls)
		}
		if len(h.reports) != 1 || h.reports[0].Linked || !strings.Contains(h.reports[0].Error, "422") {
			t.Fatalf("report = %+v", h.reports)
		}
		assertNoForbiddenStackCommands(t, h.ghCalls)
	})
}

func TestLinkPendingStacksLiveCheckRejectsWithoutMutation(t *testing.T) {
	cases := []struct {
		name   string
		base   linkPRFixture
		pr     linkPRFixture
		target model.StackLinkTarget
		noLink bool
	}{
		{
			name:   "pr closed",
			base:   func() linkPRFixture { b, _ := defaultStackLinkFixture(); return b }(),
			pr:     func() linkPRFixture { _, p := defaultStackLinkFixture(); p.State = "CLOSED"; return p }(),
			target: stackLinkTarget(),
		},
		{
			name:   "pr draft",
			base:   func() linkPRFixture { b, _ := defaultStackLinkFixture(); return b }(),
			pr:     func() linkPRFixture { _, p := defaultStackLinkFixture(); p.Draft = true; return p }(),
			target: stackLinkTarget(),
		},
		{
			name:   "base draft",
			base:   func() linkPRFixture { b, _ := defaultStackLinkFixture(); b.Draft = true; return b }(),
			pr:     func() linkPRFixture { _, p := defaultStackLinkFixture(); return p }(),
			target: stackLinkTarget(),
		},
		{
			name:   "cross repo",
			base:   func() linkPRFixture { b, _ := defaultStackLinkFixture(); return b }(),
			pr:     func() linkPRFixture { _, p := defaultStackLinkFixture(); p.CrossRepo = true; return p }(),
			target: stackLinkTarget(),
		},
		{
			name:   "foreign author",
			base:   func() linkPRFixture { b, _ := defaultStackLinkFixture(); return b }(),
			pr:     func() linkPRFixture { _, p := defaultStackLinkFixture(); p.Author = "octocat"; return p }(),
			target: stackLinkTarget(),
		},
		{
			name:   "wrong base ref",
			base:   func() linkPRFixture { b, _ := defaultStackLinkFixture(); return b }(),
			pr:     func() linkPRFixture { _, p := defaultStackLinkFixture(); p.BaseRef = "agent/infra-9"; return p }(),
			target: stackLinkTarget(),
		},
		{
			name:   "wrong head ref",
			base:   func() linkPRFixture { b, _ := defaultStackLinkFixture(); return b }(),
			pr:     func() linkPRFixture { _, p := defaultStackLinkFixture(); p.HeadRef = "agent/infra-9"; return p }(),
			target: stackLinkTarget(),
		},
		{
			name: "target head mismatch",
			base: func() linkPRFixture { b, _ := defaultStackLinkFixture(); return b }(),
			pr:   func() linkPRFixture { _, p := defaultStackLinkFixture(); return p }(),
			target: func() model.StackLinkTarget {
				tg := stackLinkTarget()
				tg.HeadRef = "agent/infra-9"
				return tg
			}(),
		},
		{
			name: "stacked lower not linked yet",
			base: func() linkPRFixture {
				b, _ := defaultStackLinkFixture()
				b.BaseRef = "agent/infra-0"
				return b
			}(),
			pr:     func() linkPRFixture { _, p := defaultStackLinkFixture(); return p }(),
			target: func() model.StackLinkTarget { return stackLinkTarget() }(),
		},
		{
			name: "blocker not top of stack",
			base: func() linkPRFixture {
				b, _ := defaultStackLinkFixture()
				b.Position = 1
				b.Stack = &linkStackFixture{
					Number: 7, Size: 2, BaseRef: "main", IncludeEntries: true,
					Entries: []linkStackEntryFixture{{Position: 1, PRNumber: 201, State: "OPEN"}, {Position: 2, PRNumber: 200, State: "OPEN"}},
				}
				return b
			}(),
			pr:     func() linkPRFixture { _, p := defaultStackLinkFixture(); return p }(),
			target: func() model.StackLinkTarget { tg := stackLinkTarget(); tg.StackNumber = 7; return tg }(),
		},
		{
			name: "open chain exceeds cap",
			base: func() linkPRFixture {
				b, _ := defaultStackLinkFixture()
				b.Position = 3
				b.Stack = &linkStackFixture{
					Number: 7, Size: 3, BaseRef: "main", IncludeEntries: true,
					Entries: []linkStackEntryFixture{
						{Position: 1, PRNumber: 200, State: "OPEN"},
						{Position: 2, PRNumber: 203, State: "OPEN"},
						{Position: 3, PRNumber: 201, State: "OPEN"},
					},
				}
				return b
			}(),
			pr:     func() linkPRFixture { _, p := defaultStackLinkFixture(); return p }(),
			target: func() model.StackLinkTarget { tg := stackLinkTarget(); tg.StackNumber = 7; return tg }(),
		},
		{
			name: "entries missing and stack size over cap",
			base: func() linkPRFixture {
				b, _ := defaultStackLinkFixture()
				b.Position = 1
				b.Stack = &linkStackFixture{Number: 7, Size: 3, BaseRef: "main"}
				return b
			}(),
			pr:     func() linkPRFixture { _, p := defaultStackLinkFixture(); return p }(),
			target: func() model.StackLinkTarget { tg := stackLinkTarget(); tg.StackNumber = 7; return tg }(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newStackLinkHarness(t, []model.StackLinkTargetProject{stackLinkProject(tc.target)},
				nil, nil, func(args []string) ([]byte, error) {
					return stackLinkGraphQLJSON(t, tc.base, tc.pr), nil
				})
			h.r.linkPendingStacks(context.Background())
			if len(h.ghCalls) != 1 || h.ghCalls[0][0] != "api" || h.ghCalls[0][1] != "graphql" {
				t.Fatalf("rejected target still called GitHub: %v", h.ghCalls)
			}
			if len(h.reports) != 0 {
				t.Fatalf("rejected target reported: %+v", h.reports)
			}
			assertNoForbiddenStackCommands(t, h.ghCalls)
		})
	}
}

func TestLinkPendingStacksAlreadyLinkedReportsWithoutMutation(t *testing.T) {
	base, pr := defaultStackLinkFixture()
	stack := &linkStackFixture{
		Number: 7, Size: 3, BaseRef: "main", IncludeEntries: true,
		Entries: []linkStackEntryFixture{
			{Position: 1, PRNumber: 200, State: "OPEN"},
			{Position: 2, PRNumber: 201, State: "OPEN"},
			{Position: 3, PRNumber: 202, State: "OPEN"},
		},
	}
	base.Stack, base.Position = stack, 2
	pr.Stack, pr.Position = stack, 3
	tg := stackLinkTarget()
	tg.StackNumber = 7
	h := newStackLinkHarness(t, []model.StackLinkTargetProject{stackLinkProject(tg)},
		nil, nil, func(args []string) ([]byte, error) {
			return stackLinkGraphQLJSON(t, base, pr), nil
		})
	h.r.linkPendingStacks(context.Background())
	if len(h.ghCalls) != 1 || len(h.reports) != 1 || !h.reports[0].Linked || h.reports[0].StackNumber != 7 {
		t.Fatalf("already linked: calls=%v reports=%+v", h.ghCalls, h.reports)
	}
	assertNoForbiddenStackCommands(t, h.ghCalls)
}

func TestStackLinkDirPrefersWorktreeThenBareRepo(t *testing.T) {
	root := t.TempDir()
	project := "infrastructure"
	dir := filepath.Join(root, project, "wt", "INFRA-2")
	repo := filepath.Join(root, project, "repo.git")
	m := workspace.NewManager(root)
	r := &Runner{ws: m}
	if got := r.stackLinkDir(project, "INFRA-2"); got != "" {
		t.Fatalf("empty root dir = %q", got)
	}
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := r.stackLinkDir(project, "INFRA-2"); got != repo {
		t.Fatalf("bare repo fallback = %q, want %q", got, repo)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+filepath.Join(repo, "worktrees", "INFRA-2")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := r.stackLinkDir(project, "INFRA-2"); got != dir {
		t.Fatalf("worktree dir = %q, want %q", got, dir)
	}

	// `gh stack link` runs in that directory (gh-stack resolves the repo from
	// the cwd's git remote); the read-only GraphQL query runs in cwd.
	base, pr := defaultStackLinkFixture()
	var linkDir string
	var calls [][]string
	r2 := &Runner{ws: m, stackRetryDelay: time.Millisecond}
	r2.ghDirFn = func(_ context.Context, d string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string(nil), args...))
		if len(args) >= 2 && args[0] == "stack" && args[1] == "link" {
			linkDir = d
			return []byte("stack #42"), nil
		}
		if len(args) >= 2 && args[0] == "api" && args[1] == "graphql" {
			return stackLinkGraphQLJSON(t, base, pr), nil
		}
		t.Fatalf("unexpected gh call: %v (dir %q)", args, d)
		return nil, errors.New("unexpected")
	}
	r2.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		switch path {
		case "/v1/runner/stacks/link-targets":
			raw, _ := json.Marshal(map[string]any{"projects": []model.StackLinkTargetProject{stackLinkProject()}})
			if dst != nil {
				return 200, json.Unmarshal(raw, dst)
			}
		case "/v1/runner/stacks/linked":
			if dst != nil {
				raw, _ := json.Marshal(map[string]any{"linked": true, "changed": true, "status": "linked", "attempts": 0})
				return 200, json.Unmarshal(raw, dst)
			}
		default:
			t.Fatalf("unexpected API path %s", path)
		}
		return 200, nil
	}
	r2.linkPendingStacks(context.Background())
	if linkDir != dir {
		t.Fatalf("gh stack link ran in %q, want worktree %q", linkDir, dir)
	}
	for _, c := range calls {
		if c[0] == "stack" && !slices.Equal(c, []string{"stack", "link", model.CanonicalPRURL(testStackBaseURL), model.CanonicalPRURL(testStackPRURL)}) {
			t.Fatalf("stack link args = %v", c)
		}
	}
	assertNoForbiddenStackCommands(t, calls)
}

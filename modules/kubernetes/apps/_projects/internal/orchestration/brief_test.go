package orchestration

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

// fakeBriefStore implements BriefSource so the brief's filters, ordering and
// list placement are tested without a database.
type fakeBriefStore struct {
	project     model.Project
	tickets     []model.Ticket
	messages    map[string][]model.ChannelMessage
	transitions map[string]time.Time
	reviewerRun map[string]time.Time
	prs         map[string]model.PullRequest
	fixEnds     map[string]time.Time
	workEnds    map[string]time.Time
	blockedBy   map[string][]model.TicketDependency
	runs        []model.AgentRun
}

func (f *fakeBriefStore) GetProjectBySlug(_ context.Context, slug string) (model.Project, error) {
	if f.project.Slug == slug {
		return f.project, nil
	}
	return model.Project{}, store.ErrNotFound
}

func (f *fakeBriefStore) ListTickets(_ context.Context, projectSlug, status, label, query string, includeClosed bool) ([]model.Ticket, error) {
	out := make([]model.Ticket, 0, len(f.tickets))
	for _, tk := range f.tickets {
		if projectSlug != "" && f.project.Slug != projectSlug {
			continue
		}
		if status != "" && string(tk.Status) != status {
			continue
		}
		if !includeClosed && (tk.Status == model.StatusDone || tk.Status == model.StatusWontFix) {
			continue
		}
		// Mirror the store's ListTickets summary enrichment: subtask
		// progress, blocked_by summaries (with stacked metadata) and
		// unresolved blocker keys/flag.
		tk.DependencyBlocked = false
		tk.BlockedBy = nil
		tk.BlockedByKeys = nil
		tk.BlockedByCount = 0
		for _, b := range f.blockedBy[tk.ID] {
			b.Resolved = b.Status.SatisfiesDependency()
			tk.BlockedBy = append(tk.BlockedBy, b)
			if b.Resolved || (b.Stacked && b.StackSatisfied) {
				continue
			}
			tk.DependencyBlocked = true
			tk.BlockedByKeys = append(tk.BlockedByKeys, b.Key)
			tk.BlockedByCount++
		}
		for _, sub := range f.tickets {
			if sub.ParentKey != tk.Key {
				continue
			}
			tk.SubtaskTotal++
			if sub.Status.SatisfiesDependency() {
				tk.SubtaskDone++
			}
		}
		out = append(out, tk)
	}
	return out, nil
}

func (f *fakeBriefStore) ListMessages(_ context.Context, _ model.ChannelOwnerType, ownerID string, limit int) ([]model.ChannelMessage, error) {
	msgs := f.messages[ownerID]
	if limit > 0 && len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	return msgs, nil
}

func (f *fakeBriefStore) LastTransitionTo(_ context.Context, ticketID string, _ model.TicketStatus) (*time.Time, error) {
	if at, ok := f.transitions[ticketID]; ok {
		return &at, nil
	}
	return nil, nil
}

func (f *fakeBriefStore) LastRunAt(_ context.Context, ticketID, role string) (*time.Time, error) {
	if role == "reviewer" {
		if at, ok := f.reviewerRun[ticketID]; ok {
			return &at, nil
		}
	}
	return nil, nil
}

func (f *fakeBriefStore) GetPullRequestForTicket(_ context.Context, ticketID string) (model.PullRequest, error) {
	pr, ok := f.prs[ticketID]
	if !ok {
		return model.PullRequest{}, store.ErrNotFound
	}
	return pr, nil
}

func (f *fakeBriefStore) LastConflictFixEndedAt(_ context.Context, ticketID string) (*time.Time, error) {
	if at, ok := f.fixEnds[ticketID]; ok {
		return &at, nil
	}
	return nil, nil
}

func (f *fakeBriefStore) ListUnresolvedTicketBlockers(_ context.Context, ticketID string) ([]model.TicketDependency, error) {
	var out []model.TicketDependency
	for _, b := range f.blockedBy[ticketID] {
		if b.Status.SatisfiesDependency() || (b.Stacked && b.StackSatisfied) {
			continue
		}
		out = append(out, b)
	}
	return out, nil
}

func (f *fakeBriefStore) ListPullRequestsForProject(_ context.Context, _ string) (map[string]model.PullRequest, error) {
	out := make(map[string]model.PullRequest, len(f.prs))
	for k, v := range f.prs {
		out[k] = v
	}
	return out, nil
}

func (f *fakeBriefStore) LastWorkEndedAt(_ context.Context, ticketID string) (*time.Time, error) {
	if at, ok := f.workEnds[ticketID]; ok {
		return &at, nil
	}
	return nil, nil
}

func (f *fakeBriefStore) ListRuns(_ context.Context, _ string, activeOnly bool, _ int) ([]model.AgentRun, error) {
	if !activeOnly {
		return f.runs, nil
	}
	var out []model.AgentRun
	for _, r := range f.runs {
		if r.Status.IsActive() {
			out = append(out, r)
		}
	}
	return out, nil
}

func newFakeBriefStore() *fakeBriefStore {
	return &fakeBriefStore{
		project:     model.Project{Slug: "infra", BaseBranch: "main"},
		messages:    map[string][]model.ChannelMessage{},
		transitions: map[string]time.Time{},
		reviewerRun: map[string]time.Time{},
		prs:         map[string]model.PullRequest{},
		fixEnds:     map[string]time.Time{},
		workEnds:    map[string]time.Time{},
		blockedBy:   map[string][]model.TicketDependency{},
	}
}

var briefNow = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

type briefConflictFixture struct {
	ticket model.Ticket
	pr     *model.PullRequest
	fixEnd *time.Time
	store  *fakeBriefStore
}

func newBriefConflictFixture() *briefConflictFixture {
	tk := model.Ticket{
		ID: "t-12", ProjectID: "p-1", ProjectSlug: "infra", Key: "INFRA-12", Number: 12,
		Title: "Add a thing", Status: model.StatusInReview, Priority: "medium",
		PRURL:       "https://github.com/ShamrockSystems/infrastructure/pull/155",
		SourceTrust: model.TrustInternal, Labels: []string{model.LabelMergeConflict},
		CreatedAt: briefNow.Add(-24 * time.Hour), UpdatedAt: briefNow.Add(-24 * time.Hour),
	}
	pr := &model.PullRequest{
		PRURL: "https://github.com/shamrocksystems/infrastructure/pull/155", TicketID: tk.ID, TicketKey: tk.Key,
		Number: 155, HeadRef: "agent/infra-12", HeadSHA: "1111111111111111111111111111111111111111",
		BaseRef: "main", BaseSHA: "2222222222222222222222222222222222222222",
		Author: AgentPRAuthor, Mergeable: model.MergeableConflicting,
		ConflictFiles: []string{"AGENTS.md"},
		ConflictSince: ptrTime(briefNow.Add(-2 * time.Hour)), CheckedAt: ptrTime(briefNow.Add(-time.Minute)),
	}
	return &briefConflictFixture{ticket: tk, pr: pr, store: newFakeBriefStore()}
}

func ptrTime(t time.Time) *time.Time { return &t }

func (fx *briefConflictFixture) build(t *testing.T) Brief {
	t.Helper()
	fx.store.tickets = []model.Ticket{fx.ticket}
	fx.store.prs = map[string]model.PullRequest{}
	if fx.pr != nil {
		fx.store.prs[fx.ticket.ID] = *fx.pr
	}
	if fx.fixEnd != nil {
		fx.store.fixEnds[fx.ticket.ID] = *fx.fixEnd
	}
	b, err := BuildBrief(context.Background(), fx.store, fx.store.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func findItem(items []Item, key string) *Item {
	for i := range items {
		if items[i].Key == key {
			return &items[i]
		}
	}
	return nil
}

func TestBuildBriefConflictedFilters(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*briefConflictFixture)
		want   string // conflicted | manual | neither
		why    string
	}{
		{"allowed", func(*briefConflictFixture) {}, "conflicted", "conflict fix 1 of 2: tier 2"},
		{"not in review", func(fx *briefConflictFixture) { fx.ticket.Status = model.StatusReady }, "neither", ""},
		{"mergeable", func(fx *briefConflictFixture) { fx.pr.Mergeable = model.MergeableMergeable }, "neither", ""},
		{"unknown", func(fx *briefConflictFixture) { fx.pr.Mergeable = model.MergeableUnknown }, "neither", ""},
		{"never probed", func(fx *briefConflictFixture) { fx.pr = nil }, "neither", ""},
		{"manual label", func(fx *briefConflictFixture) {
			fx.ticket.Labels = append(fx.ticket.Labels, model.LabelMergeConflictManual)
		}, "manual", "merge-conflict-manual"},
		{"needs-info label", func(fx *briefConflictFixture) {
			fx.ticket.Labels = append(fx.ticket.Labels, LabelNeedsInfo)
		}, "neither", ""},
		{"active run", func(fx *briefConflictFixture) { fx.ticket.ActiveRunCount = 1 }, "neither", ""},
		{"leased", func(fx *briefConflictFixture) {
			fx.ticket.Lease = &model.TicketLease{HolderLabel: "cappy (operator)"}
		}, "neither", ""},
		{"still settling", func(fx *briefConflictFixture) {
			fx.pr.ConflictSince = ptrTime(briefNow.Add(-10 * time.Minute))
		}, "neither", ""},
		{"settled at the boundary", func(fx *briefConflictFixture) {
			fx.pr.ConflictSince = ptrTime(briefNow.Add(-30 * time.Minute))
		}, "conflicted", "conflict fix 1 of 2"},
		{"missing conflict_since", func(fx *briefConflictFixture) { fx.pr.ConflictSince = nil }, "neither", ""},
		{"probe before last fix ended", func(fx *briefConflictFixture) {
			fx.pr.Attempts = 1
			fx.pr.LastAttemptHead, fx.pr.LastAttemptBase = fx.pr.HeadSHA, "oldbase"
			fx.fixEnd = ptrTime(briefNow.Add(-5 * time.Minute))
			fx.pr.CheckedAt = ptrTime(briefNow.Add(-10 * time.Minute))
		}, "neither", ""},
		{"probe at last fix end", func(fx *briefConflictFixture) {
			fx.pr.Attempts = 1
			fx.pr.LastAttemptHead, fx.pr.LastAttemptBase = fx.pr.HeadSHA, "oldbase"
			fx.fixEnd = ptrTime(briefNow.Add(-5 * time.Minute))
			fx.pr.CheckedAt = ptrTime(briefNow.Add(-5 * time.Minute))
		}, "neither", ""},
		{"probe after last fix ended", func(fx *briefConflictFixture) {
			fx.pr.Attempts = 1
			fx.pr.LastAttemptHead, fx.pr.LastAttemptBase = fx.pr.HeadSHA, "oldbase"
			fx.fixEnd = ptrTime(briefNow.Add(-5 * time.Minute))
			fx.pr.CheckedAt = ptrTime(briefNow.Add(-time.Minute))
		}, "conflicted", "conflict fix 2 of 2"},
		{"attempts limit", func(fx *briefConflictFixture) { fx.pr.Attempts = 2 }, "manual", "the limit"},
		{"same head and base attempted", func(fx *briefConflictFixture) {
			fx.pr.Attempts = 1
			fx.pr.LastAttemptHead, fx.pr.LastAttemptBase = fx.pr.HeadSHA, fx.pr.BaseSHA
			fx.pr.LastAttemptRunID = "abcdef0123456789"
		}, "neither", ""},
		{"different base retry", func(fx *briefConflictFixture) {
			fx.pr.Attempts = 1
			fx.pr.LastAttemptHead, fx.pr.LastAttemptBase = fx.pr.HeadSHA, "oldbase"
		}, "conflicted", "conflict fix 2 of 2: a retry"},
		{"foreign without swarm-eligible", func(fx *briefConflictFixture) {
			fx.ticket.SourceTrust = model.TrustForeign
		}, "manual", "swarm-eligible"},
		{"foreign with swarm-eligible", func(fx *briefConflictFixture) {
			fx.ticket.SourceTrust = model.TrustForeign
			fx.ticket.Labels = append(fx.ticket.Labels, LabelSwarmEligible)
		}, "conflicted", "conflict fix 1 of 2"},
		{"other branch", func(fx *briefConflictFixture) { fx.pr.HeadRef = "fix-things" }, "manual", `not "agent/infra-12"`},
		{"cross repo", func(fx *briefConflictFixture) { fx.pr.CrossRepo = true }, "manual", "another repository"},
		{"stacked PR", func(fx *briefConflictFixture) { fx.pr.BaseRef = "agent/infra-11" }, "manual", "not the project's base branch"},
		{"human author", func(fx *briefConflictFixture) { fx.pr.Author = "cappy" }, "manual", `opened by "cappy"`},
		{"manual reason", func(fx *briefConflictFixture) { fx.pr.ManualReason = "fix run failed" }, "manual", "set aside for a human"},
		{"empty file list", func(fx *briefConflictFixture) { fx.pr.ConflictFiles = nil }, "neither", ""},
		{"off-limits file", func(fx *briefConflictFixture) {
			fx.pr.ConflictFiles = []string{"AGENTS.md", "secrets/common.yaml"}
		}, "manual", "off-limits files"},
		{"too many files", func(fx *briefConflictFixture) {
			fx.pr.ConflictFiles = []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}
		}, "manual", "9 files, more than 8"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newBriefConflictFixture()
			tc.mutate(fx)
			b := fx.build(t)
			inConf := findItem(b.Conflicted, fx.ticket.Key) != nil
			inMan := findItem(b.ConflictsManual, fx.ticket.Key) != nil
			switch tc.want {
			case "conflicted":
				if !inConf || inMan {
					t.Fatalf("want conflicted, got conflicted=%v manual=%v", inConf, inMan)
				}
				it := findItem(b.Conflicted, fx.ticket.Key)
				if !strings.Contains(it.Conflict.Why, tc.why) || !strings.Contains(it.Why, tc.why) {
					t.Fatalf("why = %q / %q, want %q", it.Conflict.Why, it.Why, tc.why)
				}
			case "manual":
				if inConf || !inMan {
					t.Fatalf("want conflicts_manual, got conflicted=%v manual=%v", inConf, inMan)
				}
				it := findItem(b.ConflictsManual, fx.ticket.Key)
				if !strings.Contains(it.Conflict.Why, tc.why) || !strings.Contains(it.Why, tc.why) {
					t.Fatalf("why = %q / %q, want %q", it.Conflict.Why, it.Why, tc.why)
				}
			default:
				if inConf || inMan {
					t.Fatalf("want neither, got conflicted=%v manual=%v", inConf, inMan)
				}
			}
		})
	}
}

func TestBuildBriefConflictBlockAndJSON(t *testing.T) {
	fx := newBriefConflictFixture()
	fx.ticket.Labels = append(fx.ticket.Labels, LabelReviewApproved)
	fx.pr.Attempts = 1
	fx.pr.LastAttemptHead, fx.pr.LastAttemptBase = fx.pr.HeadSHA, "oldbase"
	fx.pr.ConflictFiles = []string{"AGENTS.md", "flake.lock"}
	b := fx.build(t)
	it := findItem(b.Conflicted, fx.ticket.Key)
	if it == nil {
		t.Fatal("ticket missing from conflicted")
	}
	c := it.Conflict
	if c == nil || c.IsFlag() {
		t.Fatalf("conflict block missing or a flag: %+v", c)
	}
	if c.PRNumber != 155 || c.HeadSHA != fx.pr.HeadSHA || c.BaseSHA != fx.pr.BaseSHA ||
		len(c.Files) != 2 || c.Files[0] != "AGENTS.md" || c.Files[1] != "flake.lock" ||
		c.HoursConflicted != 2 || c.Attempts != 1 || !strings.Contains(c.Why, "conflict fix 2 of 2") {
		t.Fatalf("conflict block: %+v", c)
	}
	raw, err := json.Marshal(it)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	block, ok := got["conflict"].(map[string]any)
	if !ok {
		t.Fatalf("conflict is not a block: %s", raw)
	}
	for _, key := range []string{"pr_number", "head_sha", "base_sha", "files", "hours_conflicted", "attempts", "why"} {
		if _, ok := block[key]; !ok {
			t.Errorf("conflict block lacks %q: %s", key, raw)
		}
	}
}

func TestPlaceConflictWaitingForProbe(t *testing.T) {
	fx := newBriefConflictFixture()
	fx.pr.Attempts = 1
	fx.pr.LastAttemptHead, fx.pr.LastAttemptBase = fx.pr.HeadSHA, "oldbase"
	lastEnd := briefNow.Add(-5 * time.Minute)
	fx.pr.CheckedAt = ptrTime(briefNow.Add(-10 * time.Minute))
	_, where := placeConflict(fx.ticket, "main", fx.pr, &lastEnd, briefNow, DefaultConflictSettleAfter)
	if where != conflictWait {
		t.Fatalf("placement = %v, want conflictWait", where)
	}
	block, _ := placeConflict(fx.ticket, "main", fx.pr, &lastEnd, briefNow, DefaultConflictSettleAfter)
	if !strings.Contains(block.Why, "resolution pushed; waiting for the next probe") {
		t.Fatalf("why = %q", block.Why)
	}
}

func TestBuildBriefConflictOrdering(t *testing.T) {
	for _, manual := range []bool{false, true} {
		name := "conflicted"
		if manual {
			name = "conflicts_manual"
		}
		t.Run(name, func(t *testing.T) {
			fs := newFakeBriefStore()
			type spec struct {
				key      string
				priority string
				approved bool
				ageHours int
			}
			specs := []spec{
				{"Z-1", "low", true, 10},
				{"Z-2", "high", false, 1},
				{"Z-3", "medium", true, 2},
				{"Z-4", "urgent", false, 5},
				{"Z-5", "high", true, 6},
				{"Z-6", "high", false, 9},
				{"Z-7", "urgent", true, 8},
			}
			files := []string{"AGENTS.md"}
			if manual {
				files = []string{"secrets/x"}
			}
			for _, sp := range specs {
				labels := []string{model.LabelMergeConflict}
				if sp.approved {
					labels = append(labels, LabelReviewApproved)
				}
				if manual {
					labels = append(labels, model.LabelMergeConflictManual)
				}
				tk := model.Ticket{
					ID: "id-" + sp.key, ProjectID: "p-1", ProjectSlug: "infra", Key: sp.key,
					Title: sp.key, Status: model.StatusInReview, Priority: sp.priority, Labels: labels,
					PRURL: "https://github.com/Example/Repo/pull/9", SourceTrust: model.TrustInternal,
					CreatedAt: briefNow.Add(-time.Duration(sp.ageHours) * time.Hour), UpdatedAt: briefNow.Add(-24 * time.Hour),
				}
				fs.tickets = append(fs.tickets, tk)
				fs.prs[tk.ID] = model.PullRequest{
					PRURL: tk.PRURL, TicketID: tk.ID, Number: 9,
					HeadRef: "agent/" + strings.ToLower(sp.key), HeadSHA: "head", BaseRef: "main", BaseSHA: "base",
					Author: AgentPRAuthor, Mergeable: model.MergeableConflicting, ConflictFiles: files,
					ConflictSince: ptrTime(briefNow.Add(-2 * time.Hour)), CheckedAt: ptrTime(briefNow.Add(-time.Minute)),
				}
			}
			b, err := BuildBrief(context.Background(), fs, fs.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
			if err != nil {
				t.Fatal(err)
			}
			items := b.Conflicted
			if manual {
				items = b.ConflictsManual
			}
			want := []string{"Z-7", "Z-5", "Z-3", "Z-1", "Z-4", "Z-6", "Z-2"}
			if len(items) != len(want) {
				t.Fatalf("got %d items, want %d: %+v", len(items), len(want), items)
			}
			for i, key := range want {
				if items[i].Key != key {
					t.Fatalf("order[%d] = %s, want %s (all: %v)", i, items[i].Key, key, keysOfItems(items))
				}
			}
		})
	}
}

func TestBuildBriefQueueFailedList(t *testing.T) {
	fs := newFakeBriefStore()
	old := briefNow.Add(-2 * time.Hour)
	prURL := "https://github.com/Example/Repo/pull/7"
	mk := func(id, key string, status model.TicketStatus, labels ...string) model.Ticket {
		tk := model.Ticket{
			ID: id, ProjectID: "p-1", ProjectSlug: "infra", Key: key, Title: key, Status: status,
			Priority: "medium", Labels: labels, PRURL: prURL, SourceTrust: model.TrustInternal,
			CreatedAt: old, UpdatedAt: old,
		}
		fs.tickets = append(fs.tickets, tk)
		fs.transitions[tk.ID] = old
		return tk
	}
	prFor := func(tk model.Ticket, mergeable model.Mergeable, files ...string) {
		fs.prs[tk.ID] = model.PullRequest{
			PRURL: prURL, TicketID: tk.ID, Number: 7,
			HeadRef: "agent/" + strings.ToLower(tk.Key), HeadSHA: "head", BaseRef: "main", BaseSHA: "base",
			Author: AgentPRAuthor, Mergeable: mergeable, ConflictFiles: files,
			ConflictSince: ptrTime(old), CheckedAt: ptrTime(old),
		}
	}
	queued := mk("qf", "QUEUE-1", model.StatusInReview, LabelQueueFailed, LabelReviewApproved)
	prFor(queued, model.MergeableMergeable)
	fs.messages[queued.ID] = []model.ChannelMessage{{
		AuthorDisplay: "herdr-runner [watchdog]", TrustTier: model.TrustInternal,
		Content: "**PR #7 removed from merge queue:** CI_FAILURE; failing checks: nixbot/nix-build",
	}}
	queuedConflict := mk("qfc", "QUEUE-2", model.StatusInReview, LabelQueueFailed, LabelReviewApproved)
	prFor(queuedConflict, model.MergeableConflicting, "AGENTS.md")
	readyLabeled := mk("qfr", "QUEUE-3", model.StatusReady, LabelQueueFailed)
	_ = readyLabeled
	unlabeled := mk("plain", "QUEUE-4", model.StatusInReview)
	prFor(unlabeled, model.MergeableMergeable)

	b, err := BuildBrief(context.Background(), fs, fs.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	it := findItem(b.QueueFailed, queued.Key)
	if it == nil {
		t.Fatalf("queue-failed ticket missing from queue_failed: %+v", b.QueueFailed)
	}
	if !strings.Contains(it.Why, "removed from the merge queue") {
		t.Fatalf("queue_failed why = %q", it.Why)
	}
	if !strings.Contains(it.LastMessage, "CI_FAILURE") || !strings.Contains(it.LastMessage, "nixbot/nix-build") {
		t.Fatalf("queue_failed last message = %q", it.LastMessage)
	}
	if findItem(b.StaleReviews, queued.Key) != nil {
		t.Fatalf("queue-failed ticket also listed in stale_reviews")
	}
	if findItem(b.QueueFailed, queuedConflict.Key) != nil || findItem(b.Conflicted, queuedConflict.Key) == nil {
		t.Fatalf("conflicting queue-failed ticket should use the conflict path: queue_failed=%+v conflicted=%+v", b.QueueFailed, b.Conflicted)
	}
	for _, key := range []string{readyLabeled.Key, unlabeled.Key} {
		if findItem(b.QueueFailed, key) != nil {
			t.Fatalf("ticket %s wrongly listed in queue_failed", key)
		}
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["queue_failed"]; !ok {
		t.Fatalf("brief JSON lacks queue_failed: %s", raw)
	}
}

// TestBuildBriefNearMergeAndPRSummary covers INFRA-131: the brief exposes the
// stored PR summary (number, head/base SHA, draft, mergeable, GitHub labels)
// on items and lists review-approved in-review tickets under near_merge so
// the orchestrator can mark ci:ready and decide targeted refreshes without
// per-PR GitHub calls.
func TestBuildBriefNearMergeAndPRSummary(t *testing.T) {
	fs := newFakeBriefStore()
	old := briefNow.Add(-2 * time.Hour)
	prURL := func(n string) string { return "https://github.com/Example/Repo/pull/" + n }
	mk := func(id, key, number string, labels ...string) model.Ticket {
		tk := model.Ticket{
			ID: id, ProjectID: "p-1", ProjectSlug: "infra", Key: key, Title: key,
			Status: model.StatusInReview, Priority: "medium", Labels: labels, PRURL: prURL(number),
			SourceTrust: model.TrustInternal, CreatedAt: old, UpdatedAt: old,
		}
		fs.tickets = append(fs.tickets, tk)
		fs.transitions[tk.ID] = old
		return tk
	}
	prFor := func(tk model.Ticket, number int, mergeable model.Mergeable, draft bool, labels ...string) {
		if labels == nil {
			labels = []string{}
		}
		fs.prs[tk.ID] = model.PullRequest{
			PRURL: tk.PRURL, TicketID: tk.ID, Number: number,
			HeadRef: "agent/" + strings.ToLower(tk.Key),
			HeadSHA: "head-" + fmt.Sprint(number), BaseRef: "main", BaseSHA: "base-" + fmt.Sprint(number),
			Author: AgentPRAuthor, Draft: draft, Mergeable: mergeable, GitHubLabels: labels,
			CheckedAt: ptrTime(briefNow.Add(-time.Minute)),
		}
	}

	marked := mk("nm-marked", "NM-1", "71", LabelReviewApproved)
	prFor(marked, 71, model.MergeableMergeable, false, "ci:ready", "other")
	missing := mk("nm-missing", "NM-2", "72", LabelReviewApproved)
	prFor(missing, 72, model.MergeableMergeable, false, "needs-rebase")
	draft := mk("nm-draft", "NM-3", "73", LabelReviewApproved)
	prFor(draft, 73, model.MergeableMergeable, true)
	unprobed := mk("nm-unprobed", "NM-4", "74", LabelReviewApproved)
	stale := mk("nm-stale", "NM-5", "75")
	prFor(stale, 75, model.MergeableMergeable, false, "ci:ready")

	b, err := BuildBrief(context.Background(), fs, fs.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key  string
		why  string
		want bool
	}{
		{marked.Key, "PR labelled ci:ready", true},
		{missing.Key, "PR missing ci:ready", true},
		{draft.Key, "PR is a draft", true},
		{unprobed.Key, "PR not probed yet", false},
	} {
		it := findItem(b.NearMerge, tc.key)
		if it == nil {
			t.Fatalf("%s missing from near_merge: %+v", tc.key, b.NearMerge)
		}
		if !strings.Contains(it.Why, tc.why) {
			t.Fatalf("%s why = %q, want %q", tc.key, it.Why, tc.why)
		}
		if (it.PR != nil) != tc.want {
			t.Fatalf("%s pr = %+v, want populated=%v", tc.key, it.PR, tc.want)
		}
	}
	it := findItem(b.NearMerge, marked.Key)
	if it.PR.Number != 71 || it.PR.HeadSHA != "head-71" || it.PR.BaseSHA != "base-71" ||
		it.PR.Draft || it.PR.Mergeable != model.MergeableMergeable ||
		!slices.Equal(it.PR.GitHubLabels, []string{"ci:ready", "other"}) ||
		!it.PR.HasGitHubLabel("ci:ready") {
		t.Fatalf("near-merge PR summary = %+v", it.PR)
	}
	// Non-approved in-review items carry the stored PR summary too.
	staleItem := findItem(b.StaleReviews, stale.Key)
	if staleItem == nil || staleItem.PR == nil || staleItem.PR.Number != 75 ||
		!slices.Equal(staleItem.PR.GitHubLabels, []string{"ci:ready"}) {
		t.Fatalf("stale_reviews PR summary = %+v", staleItem)
	}
	// The fields survive JSON for the orchestrator's MCP response.
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		NearMerge []struct {
			PR struct {
				Number       int      `json:"number"`
				HeadSHA      string   `json:"head_sha"`
				BaseSHA      string   `json:"base_sha"`
				Mergeable    string   `json:"mergeable"`
				GitHubLabels []string `json:"github_labels"`
			} `json:"pr"`
		} `json:"near_merge"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.NearMerge) == 0 || got.NearMerge[0].PR.Number != 71 || got.NearMerge[0].PR.HeadSHA != "head-71" ||
		got.NearMerge[0].PR.BaseSHA != "base-71" || got.NearMerge[0].PR.Mergeable != "MERGEABLE" ||
		len(got.NearMerge[0].PR.GitHubLabels) != 2 || got.NearMerge[0].PR.GitHubLabels[0] != "ci:ready" {
		t.Fatalf("brief JSON near_merge: %s", raw)
	}
}

func keysOfItems(items []Item) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.Key
	}
	return out
}

func TestBuildBriefStaleReviewsAndChangesRequested(t *testing.T) {
	fs := newFakeBriefStore()
	old := briefNow.Add(-2 * time.Hour)
	prURL := "https://github.com/Example/Repo/pull/5"
	mk := func(id, key string, status model.TicketStatus, labels ...string) model.Ticket {
		tk := model.Ticket{
			ID: id, ProjectID: "p-1", ProjectSlug: "infra", Key: key, Title: key, Status: status,
			Priority: "medium", Labels: labels, PRURL: prURL, SourceTrust: model.TrustInternal,
			CreatedAt: old, UpdatedAt: old,
		}
		fs.tickets = append(fs.tickets, tk)
		fs.transitions[tk.ID] = old
		return tk
	}
	prFor := func(tk model.Ticket, mergeable model.Mergeable, files ...string) {
		fs.prs[tk.ID] = model.PullRequest{
			PRURL: prURL, TicketID: tk.ID, Number: 5,
			HeadRef: "agent/" + strings.ToLower(tk.Key), HeadSHA: "head", BaseRef: "main", BaseSHA: "base",
			Author: AgentPRAuthor, Mergeable: mergeable, ConflictFiles: files,
			ConflictSince: ptrTime(old), CheckedAt: ptrTime(old),
		}
	}

	staleConflict := mk("sc", "STC-1", model.StatusInReview)
	prFor(staleConflict, model.MergeableConflicting, "AGENTS.md")
	staleClean := mk("scl", "STC-2", model.StatusInReview)
	_ = staleClean
	staleManual := mk("sm", "STC-3", model.StatusInReview)
	prFor(staleManual, model.MergeableConflicting, "secrets/x")
	staleWaiting := mk("sw", "STC-4", model.StatusInReview)
	prFor(staleWaiting, model.MergeableConflicting, "AGENTS.md")
	// Fresh conflict: not settled yet, and must still stay out of stale_reviews.
	freshSince := briefNow.Add(-5 * time.Minute)
	fs.prs[staleWaiting.ID] = model.PullRequest{
		PRURL: prURL, TicketID: staleWaiting.ID, Number: 5,
		HeadRef: "agent/stc-4", HeadSHA: "head", BaseRef: "main", BaseSHA: "base",
		Author: AgentPRAuthor, Mergeable: model.MergeableConflicting, ConflictFiles: []string{"AGENTS.md"},
		ConflictSince: &freshSince, CheckedAt: &freshSince,
	}

	changesConflict := mk("cc", "STC-5", model.StatusReady, LabelChangesRequested)
	prFor(changesConflict, model.MergeableConflicting, "AGENTS.md")
	changesClean := mk("ccl", "STC-6", model.StatusReady, LabelChangesRequested)

	b, err := BuildBrief(context.Background(), fs, fs.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{staleConflict.Key, staleManual.Key, staleWaiting.Key} {
		if findItem(b.StaleReviews, key) != nil {
			t.Errorf("conflicting ticket %s listed in stale_reviews", key)
		}
	}
	if findItem(b.Conflicted, staleConflict.Key) == nil {
		t.Errorf("settled conflicting ticket missing from conflicted: %+v", b.Conflicted)
	}
	if findItem(b.ConflictsManual, staleManual.Key) == nil {
		t.Errorf("manual conflict missing from conflicts_manual: %+v", b.ConflictsManual)
	}
	if findItem(b.Conflicted, staleWaiting.Key) != nil || findItem(b.ConflictsManual, staleWaiting.Key) != nil {
		t.Errorf("unsettled conflict should wait, not be listed")
	}
	if findItem(b.StaleReviews, staleClean.Key) == nil {
		t.Errorf("clean in-review ticket missing from stale_reviews: %+v", b.StaleReviews)
	}

	cc := findItem(b.ChangesRequested, changesConflict.Key)
	if cc == nil {
		t.Fatalf("changes-requested ticket missing: %+v", b.ChangesRequested)
	}
	if cc.Conflict == nil || !cc.Conflict.IsFlag() {
		t.Fatalf("conflict flag missing on changes_requested item: %+v", cc.Conflict)
	}
	raw, err := json.Marshal(cc)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["conflict"] != true {
		t.Fatalf("changes_requested conflict = %v, want true (%s)", got["conflict"], raw)
	}
	ccl := findItem(b.ChangesRequested, changesClean.Key)
	if ccl == nil {
		t.Fatalf("clean changes-requested ticket missing: %+v", b.ChangesRequested)
	}
	if ccl.Conflict != nil {
		t.Fatalf("non-conflicting changes_requested item has conflict block: %+v", ccl.Conflict)
	}
}

func TestBuildBriefStaleReviewsDeltaNoWait(t *testing.T) {
	fs := newFakeBriefStore()
	old := briefNow.Add(-2 * time.Hour)
	prURL := "https://github.com/Example/Repo/pull/9"
	mk := func(id, key string, labels ...string) model.Ticket {
		tk := model.Ticket{
			ID: id, ProjectID: "p-1", ProjectSlug: "infra", Key: key, Title: key,
			Status: model.StatusInReview, Priority: "medium", Labels: labels, PRURL: prURL,
			SourceTrust: model.TrustInternal, CreatedAt: old, UpdatedAt: old,
		}
		fs.tickets = append(fs.tickets, tk)
		fs.transitions[tk.ID] = briefNow.Add(-time.Minute) // well inside the 24h wait
		return tk
	}
	// A review ran two hours ago; work during the last minutes must list it at
	// once, even though it just (re-)entered in_review.
	deltaConflict := mk("dc", "DLT-1")
	fs.reviewerRun[deltaConflict.ID] = old
	fs.workEnds[deltaConflict.ID] = briefNow.Add(-5 * time.Minute)
	// Even a stale review-approved label does not hide work done afterwards.
	deltaApproved := mk("da", "DLT-2", LabelReviewApproved)
	fs.reviewerRun[deltaApproved.ID] = old
	fs.workEnds[deltaApproved.ID] = briefNow.Add(-5 * time.Minute)
	// A newer review resets it: no delta, and the 24h wait applies.
	reviewedAfter := mk("ra", "DLT-3")
	fs.reviewerRun[reviewedAfter.ID] = briefNow.Add(-10 * time.Minute)
	fs.workEnds[reviewedAfter.ID] = briefNow.Add(-20 * time.Minute)
	// Never reviewed: work alone does not skip the first-review wait.
	neverReviewed := mk("nr", "DLT-4")
	fs.workEnds[neverReviewed.ID] = briefNow.Add(-5 * time.Minute)

	b, err := BuildBrief(context.Background(), fs, fs.project.Slug, 24*time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{deltaConflict.Key, deltaApproved.Key} {
		it := findItem(b.StaleReviews, key)
		if it == nil {
			t.Fatalf("delta ticket %s missing from stale_reviews: %+v", key, b.StaleReviews)
		}
		if !strings.Contains(it.Why, "rebased since its last review") {
			t.Fatalf("delta ticket %s why = %q", key, it.Why)
		}
	}
	for _, key := range []string{reviewedAfter.Key, neverReviewed.Key} {
		if findItem(b.StaleReviews, key) != nil {
			t.Fatalf("ticket %s wrongly listed in stale_reviews", key)
		}
	}
	// A reviewed ticket whose last work is older than the review is not stale.
	// (it would be under the normal 24h path only after the wait).
}

func TestBuildBriefDependencyBlockedRouting(t *testing.T) {
	fs := newFakeBriefStore()
	old := briefNow.Add(-2 * time.Hour)
	prURL := "https://github.com/Example/Repo/pull/42"
	labels := func(ls ...string) []string {
		if len(ls) == 0 {
			return nil
		}
		return ls
	}
	add := func(id, key, title string, status model.TicketStatus, priority string, source model.TrustTier, runCount int, ls []string) model.Ticket {
		if priority == "" {
			priority = "medium"
		}
		if source == "" {
			source = model.TrustInternal
		}
		tk := model.Ticket{
			ID: id, ProjectID: "p-1", ProjectSlug: "infra", Key: key, Number: 1, Title: title,
			Status: status, Priority: priority, Labels: ls, PRURL: prURL, SourceTrust: source,
			ActiveRunCount: runCount, CreatedAt: old, UpdatedAt: old,
		}
		fs.tickets = append(fs.tickets, tk)
		fs.transitions[id] = old
		return tk
	}

	// Blocker tickets: the in-flight one has an active run and is shown with
	// in_flight true; done/wontfix are resolved and must be ignored.
	add("blk-flight", "INFRA-20", "In-flight blocker", model.StatusInProgress, "", "", 1, nil)
	add("blk-ready", "INFRA-21", "Ready blocker", model.StatusReady, "", "", 0, nil)
	// Keep the ready blocker out of the ready list; its own state isn't the
	// point of this test.
	fs.tickets[len(fs.tickets)-1].ActiveRunCount = 1
	add("blk-done", "INFRA-22", "Done blocker", model.StatusDone, "", "", 0, nil)
	add("blk-wontfix", "INFRA-23", "Abandoned blocker", model.StatusWontFix, "", "", 0, nil)

	inflightDep := model.TicketDependency{Key: "INFRA-20", Title: "In-flight blocker", Status: model.StatusInProgress, InFlight: true}
	readyDep := model.TicketDependency{Key: "INFRA-21", Title: "Ready blocker", Status: model.StatusReady}
	doneDep := model.TicketDependency{Key: "INFRA-22", Title: "Done blocker", Status: model.StatusDone, Resolved: true}
	wontfixDep := model.TicketDependency{Key: "INFRA-23", Title: "Abandoned blocker", Status: model.StatusWontFix, Resolved: true}

	// Open tickets routed to dependency_blocked instead of their normal list.
	readyBlocked := add("ready-blocked", "INFRA-30", "Ready but blocked", model.StatusReady, "urgent", "", 0, nil)
	fs.blockedBy[readyBlocked.ID] = []model.TicketDependency{doneDep, wontfixDep, inflightDep, readyDep}

	changesBlocked := add("changes-blocked", "INFRA-31", "Changes but blocked", model.StatusReady, "", "", 0, labels(LabelChangesRequested))
	fs.blockedBy[changesBlocked.ID] = []model.TicketDependency{readyDep}

	conflictBlocked := add("conflict-blocked", "INFRA-32", "Conflicting but blocked", model.StatusInReview, "", "", 0, labels(model.LabelMergeConflict))
	fs.prs[conflictBlocked.ID] = model.PullRequest{
		PRURL: prURL, TicketID: conflictBlocked.ID, Number: 42,
		HeadRef: "agent/infra-32", HeadSHA: "head", BaseRef: "main", BaseSHA: "base",
		Author: AgentPRAuthor, Mergeable: model.MergeableConflicting, ConflictFiles: []string{"AGENTS.md"},
		ConflictSince: ptrTime(old), CheckedAt: ptrTime(old),
	}
	fs.blockedBy[conflictBlocked.ID] = []model.TicketDependency{readyDep}

	staleBlocked := add("stale-blocked", "INFRA-33", "Stale but blocked", model.StatusInReview, "", "", 0, nil)
	fs.blockedBy[staleBlocked.ID] = []model.TicketDependency{readyDep}

	queueBlocked := add("queue-blocked", "INFRA-34", "Queue failed but blocked", model.StatusInReview, "", "", 0, labels(LabelQueueFailed))
	fs.blockedBy[queueBlocked.ID] = []model.TicketDependency{readyDep}

	triageBlocked := add("triage-blocked", "INFRA-35", "Triage but blocked", model.StatusTriage, "", "", 0, nil)
	fs.blockedBy[triageBlocked.ID] = []model.TicketDependency{readyDep}

	// Needs-info precedence beats dependency routing.
	answeredBlocked := add("answered-blocked", "INFRA-36", "Answered but blocked", model.StatusReady, "", "", 0, labels(LabelNeedsInfo))
	fs.messages[answeredBlocked.ID] = []model.ChannelMessage{{
		AuthorDisplay: "greencap", TrustTier: model.TrustOperator, Content: "go ahead",
	}}
	fs.blockedBy[answeredBlocked.ID] = []model.TicketDependency{readyDep}

	awaitingBlocked := add("awaiting-blocked", "INFRA-37", "Awaiting but blocked", model.StatusReady, "", "", 0, labels(LabelNeedsInfo))
	fs.blockedBy[awaitingBlocked.ID] = []model.TicketDependency{readyDep}

	// Foreign skip precedence beats dependency routing; swarm-eligible foreign
	// tickets still respect it.
	foreignSkipped := add("foreign-skipped", "INFRA-38", "Foreign blocked", model.StatusReady, "", model.TrustForeign, 0, nil)
	fs.blockedBy[foreignSkipped.ID] = []model.TicketDependency{readyDep}
	foreignSwarm := add("foreign-swarm", "INFRA-39", "Foreign swarm blocked", model.StatusReady, "", model.TrustForeign, 0, labels(LabelSwarmEligible))
	fs.blockedBy[foreignSwarm.ID] = []model.TicketDependency{readyDep}

	// Resolved blockers do not route a ticket out of ready.
	resolvedOnly := add("resolved-only", "INFRA-40", "Resolved deps only", model.StatusReady, "", "", 0, nil)
	fs.blockedBy[resolvedOnly.ID] = []model.TicketDependency{doneDep, wontfixDep}

	// Parent progress and child parent key.
	parent := add("parent", "INFRA-50", "Parent ticket", model.StatusReady, "", "", 0, nil)
	_ = parent
	add("child-done", "INFRA-51", "Done child", model.StatusDone, "", "", 0, nil)
	fs.tickets[len(fs.tickets)-1].ParentKey = "INFRA-50"
	add("child-open", "INFRA-52", "Open child", model.StatusReady, "", "", 0, nil)
	fs.tickets[len(fs.tickets)-1].ParentKey = "INFRA-50"

	b, err := BuildBrief(context.Background(), fs, fs.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}

	blockedKeys := keysOfItems(b.DependencyBlocked)
	for _, key := range []string{"INFRA-30", "INFRA-31", "INFRA-32", "INFRA-33", "INFRA-34", "INFRA-35", "INFRA-39"} {
		if findItem(b.DependencyBlocked, key) == nil {
			t.Errorf("%s missing from dependency_blocked: %v", key, blockedKeys)
		}
	}
	for _, list := range []struct {
		name  string
		items []Item
	}{
		{"triage", b.Triage}, {"conflicted", b.Conflicted}, {"conflicts_manual", b.ConflictsManual},
		{"queue_failed", b.QueueFailed}, {"stale_reviews", b.StaleReviews},
		{"changes_requested", b.ChangesRequested}, {"ready", b.Ready},
	} {
		for _, key := range []string{"INFRA-30", "INFRA-31", "INFRA-32", "INFRA-33", "INFRA-34", "INFRA-35", "INFRA-39"} {
			if findItem(list.items, key) != nil {
				t.Errorf("blocked %s wrongly listed in %s", key, list.name)
			}
		}
	}
	if len(b.DependencyBlocked) != 7 {
		t.Errorf("dependency_blocked has %d items, want 7: %v", len(b.DependencyBlocked), blockedKeys)
	}

	// blocked_by lists only unfinished blockers; done/wontfix are resolved and
	// omitted, while the in-flight blocker remains with in_flight true.
	it := findItem(b.DependencyBlocked, "INFRA-30")
	if it == nil {
		t.Fatal("INFRA-30 missing")
	}
	if len(it.BlockedBy) != 2 {
		t.Fatalf("blocked_by = %+v, want in-flight and ready blockers only", it.BlockedBy)
	}
	if it.BlockedBy[0].Key != "INFRA-20" || it.BlockedBy[0].Title != "In-flight blocker" ||
		it.BlockedBy[0].Status != model.StatusInProgress || !it.BlockedBy[0].InFlight {
		t.Fatalf("in-flight blocker = %+v", it.BlockedBy[0])
	}
	if it.BlockedBy[1].Key != "INFRA-21" || it.BlockedBy[1].InFlight {
		t.Fatalf("non-in-flight blocker = %+v", it.BlockedBy[1])
	}
	if !strings.Contains(it.Why, "INFRA-20") || !strings.Contains(it.Why, "INFRA-21") {
		t.Fatalf("why = %q", it.Why)
	}
	if strings.Contains(it.Why, "INFRA-22") || strings.Contains(it.Why, "INFRA-23") {
		t.Fatalf("why names a resolved blocker: %q", it.Why)
	}

	// Needs-info precedence: answered and awaiting both win over blocked.
	if findItem(b.Answered, "INFRA-36") == nil || findItem(b.DependencyBlocked, "INFRA-36") != nil {
		t.Fatalf("answered ticket routing: answered=%v dependency_blocked=%v", keysOfItems(b.Answered), blockedKeys)
	}
	if findItem(b.AwaitingOperator, "INFRA-37") == nil || findItem(b.DependencyBlocked, "INFRA-37") != nil {
		t.Fatalf("awaiting ticket routing: awaiting=%v dependency_blocked=%v", keysOfItems(b.AwaitingOperator), blockedKeys)
	}
	// Foreign skip precedence, and swarm-eligible foreign tickets still route.
	if findItem(b.Skipped, "INFRA-38") == nil || findItem(b.DependencyBlocked, "INFRA-38") != nil {
		t.Fatalf("foreign skip routing: skipped=%v dependency_blocked=%v", keysOfItems(b.Skipped), blockedKeys)
	}

	// Resolved-only dependencies leave the ticket ready with no blocked_by.
	r := findItem(b.Ready, "INFRA-40")
	if r == nil {
		t.Fatalf("resolved-only ticket missing from ready: %v", keysOfItems(b.Ready))
	}
	if len(r.BlockedBy) != 0 {
		t.Fatalf("resolved-only item has blocked_by: %+v", r.BlockedBy)
	}

	// Parent key and subtask progress survive into the brief item.
	pi := findItem(b.Ready, "INFRA-50")
	if pi == nil {
		t.Fatal("parent missing from ready")
	}
	if pi.ParentKey != "" || pi.SubtaskTotal != 2 || pi.SubtaskDone != 1 {
		t.Fatalf("parent progress = parent=%q total=%d done=%d", pi.ParentKey, pi.SubtaskTotal, pi.SubtaskDone)
	}
	ci := findItem(b.Ready, "INFRA-52")
	if ci == nil || ci.ParentKey != "INFRA-50" {
		t.Fatalf("child item = %+v", ci)
	}

	// JSON exposes dependency_blocked and the blocker entry fields.
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["dependency_blocked"]; !ok {
		t.Fatalf("brief JSON lacks dependency_blocked: %s", raw)
	}
	rawItem, err := json.Marshal(it)
	if err != nil {
		t.Fatal(err)
	}
	var item map[string]any
	if err := json.Unmarshal(rawItem, &item); err != nil {
		t.Fatal(err)
	}
	blockers, ok := item["blocked_by"].([]any)
	if !ok || len(blockers) != 2 {
		t.Fatalf("blocked_by JSON = %s", rawItem)
	}
	first := blockers[0].(map[string]any)
	for _, k := range []string{"key", "title", "status", "in_flight"} {
		if _, ok := first[k]; !ok {
			t.Errorf("blocker JSON lacks %q: %s", k, rawItem)
		}
	}
	if _, ok := first["resolved"]; ok {
		t.Errorf("blocker JSON has unwanted resolved field: %s", rawItem)
	}
	if rawItemParent, err := json.Marshal(pi); err != nil {
		t.Fatal(err)
	} else {
		var parentMap map[string]any
		if err := json.Unmarshal(rawItemParent, &parentMap); err != nil {
			t.Fatal(err)
		}
		if parentMap["subtask_total"] != float64(2) || parentMap["subtask_done"] != float64(1) {
			t.Fatalf("parent JSON progress = %s", rawItemParent)
		}
	}
	rawChild, err := json.Marshal(ci)
	if err != nil {
		t.Fatal(err)
	}
	var childMap map[string]any
	if err := json.Unmarshal(rawChild, &childMap); err != nil {
		t.Fatal(err)
	}
	if childMap["parent_key"] != "INFRA-50" {
		t.Fatalf("child JSON parent_key = %s", rawChild)
	}
}

// TestBuildBriefInFlightActivityProjection covers INFRA-30: in_flight entries
// carry activity_line, children_active and activity_at from the INFRA-23 list
// projection, and a run with no stored snapshot reports an empty line and 0
// children instead of omitting the fields or erroring.
func TestBuildBriefInFlightActivityProjection(t *testing.T) {
	fs := newFakeBriefStore()
	started := briefNow.Add(-12 * time.Minute)
	actAt := briefNow.Add(-30 * time.Second)
	fs.runs = []model.AgentRun{
		{
			ID: "run-live", TicketKey: "INFRA-7", AssumedRole: "worker", Backend: "qwen4:high",
			Status: model.RunWorking, CreatedAt: started, StartedAt: &started,
			ActivityLine: "go test ./...", ChildrenActive: 2, ActivityAt: &actAt,
		},
		{
			ID: "run-old", TicketKey: "INFRA-8", AssumedRole: "reviewer", Backend: "qwen4:high",
			Status: model.RunWorking, CreatedAt: started, StartedAt: &started,
		},
	}
	b, err := BuildBrief(context.Background(), fs, fs.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.InFlight) != 2 {
		t.Fatalf("in_flight = %+v", b.InFlight)
	}
	byID := map[string]RunItem{}
	for _, r := range b.InFlight {
		byID[r.RunID] = r
	}
	live := byID["run-live"]
	if live.ActivityLine != "go test ./..." || live.ChildrenActive != 2 || live.ActivityAt == nil || !live.ActivityAt.Equal(actAt) {
		t.Fatalf("live in_flight activity = %+v", live)
	}
	if live.Minutes != 12 {
		t.Fatalf("live minutes = %d, want 12", live.Minutes)
	}
	old := byID["run-old"]
	if old.ActivityLine != "" || old.ChildrenActive != 0 || old.ActivityAt != nil {
		t.Fatalf("old in_flight activity = %+v", old)
	}

	// JSON keeps activity_line and children_active present on every entry,
	// empty and 0 without activity, and omits activity_at when never stored.
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		InFlight []map[string]any `json:"in_flight"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	for _, entry := range parsed.InFlight {
		for _, k := range []string{"activity_line", "children_active"} {
			if _, ok := entry[k]; !ok {
				t.Fatalf("in_flight entry lacks %q: %s", k, raw)
			}
		}
		switch entry["run_id"] {
		case "run-live":
			if entry["activity_line"] != "go test ./..." || entry["children_active"] != float64(2) {
				t.Fatalf("live JSON activity = %v", entry)
			}
			if _, ok := entry["activity_at"]; !ok {
				t.Fatalf("live in_flight entry lacks activity_at: %s", raw)
			}
		case "run-old":
			if entry["activity_line"] != "" || entry["children_active"] != float64(0) {
				t.Fatalf("old JSON activity = %v", entry)
			}
			if _, ok := entry["activity_at"]; ok {
				t.Fatalf("old in_flight entry has activity_at: %v", entry)
			}
		}
	}
}

// TestBuildBriefStackedDependencies covers INFRA-152: an eligible
// dependency_blocked item carries stack_eligible, a satisfied stacked
// dependent flows into its normal list with compact stacked_on metadata, and
// an invalidated stacked edge stays blocked with its stacked blocker fields.
func TestBuildBriefStackedDependencies(t *testing.T) {
	fs := newFakeBriefStore()
	fs.project.RepoURL = "https://github.com/ShamrockSystems/infrastructure"
	old := briefNow.Add(-2 * time.Hour)
	prURL := func(n string) string { return "https://github.com/ShamrockSystems/infrastructure/pull/" + n }
	addTicket := func(tk model.Ticket) model.Ticket {
		fs.tickets = append(fs.tickets, tk)
		fs.transitions[tk.ID] = old
		return tk
	}
	blk := addTicket(model.Ticket{
		ID: "blk11", ProjectID: "p-1", ProjectSlug: "infra", Key: "INFRA-11", Title: "Lower",
		Status: model.StatusInReview, Priority: "medium", PRURL: prURL("111"),
		SourceTrust: model.TrustInternal, CreatedAt: old, UpdatedAt: old,
	})
	fs.prs[blk.ID] = model.PullRequest{
		PRURL: blk.PRURL, TicketID: blk.ID, TicketKey: blk.Key, Number: 111,
		HeadRef: "agent/infra-11", HeadSHA: "head-111", BaseRef: "main", BaseSHA: "base",
		Author: AgentPRAuthor, Mergeable: model.MergeableMergeable, CheckedAt: ptrTime(old),
	}
	elig := addTicket(model.Ticket{
		ID: "dep30", ProjectID: "p-1", ProjectSlug: "infra", Key: "INFRA-30", Title: "Eligible blocked",
		Status: model.StatusReady, Priority: "high", SourceTrust: model.TrustInternal,
		CreatedAt: old, UpdatedAt: old,
	})
	fs.blockedBy[elig.ID] = []model.TicketDependency{{Key: blk.Key, Title: blk.Title, Status: blk.Status}}
	// A separate blocker carries the satisfied stacked dependent so INFRA-11
	// stays free of an incoming stacked edge (no forks).
	blkSat := addTicket(model.Ticket{
		ID: "blk14", ProjectID: "p-1", ProjectSlug: "infra", Key: "INFRA-14", Title: "Lower for satisfied",
		Status: model.StatusInReview, Priority: "medium", PRURL: prURL("141"),
		SourceTrust: model.TrustInternal, CreatedAt: old, UpdatedAt: old,
	})
	fs.prs[blkSat.ID] = model.PullRequest{
		PRURL: blkSat.PRURL, TicketID: blkSat.ID, TicketKey: blkSat.Key, Number: 141,
		HeadRef: "agent/infra-14", HeadSHA: "head-141", BaseRef: "main", BaseSHA: "base",
		Author: AgentPRAuthor, Mergeable: model.MergeableMergeable, CheckedAt: ptrTime(old),
	}
	sat := addTicket(model.Ticket{
		ID: "dep31", ProjectID: "p-1", ProjectSlug: "infra", Key: "INFRA-31", Title: "Satisfied stacked",
		Status: model.StatusReady, Priority: "high", SourceTrust: model.TrustInternal,
		CreatedAt: old, UpdatedAt: old,
	})
	fs.blockedBy[sat.ID] = []model.TicketDependency{{
		Key: blkSat.Key, Title: blkSat.Title, Status: blkSat.Status,
		Stacked: true, StackSatisfied: true, StackBaseRef: "agent/infra-14",
		StackBasePRURL: model.CanonicalPRURL(blkSat.PRURL), StackLinkStatus: "linked",
	}}

	// Invalidated stacked edge: the blocker asked for changes, so the edge
	// still blocks and carries the stored stack base metadata.
	badBlk := addTicket(model.Ticket{
		ID: "blk12", ProjectID: "p-1", ProjectSlug: "infra", Key: "INFRA-12", Title: "Changes requested blocker",
		Status: model.StatusInReview, Priority: "medium", PRURL: prURL("121"),
		Labels: []string{LabelChangesRequested}, SourceTrust: model.TrustInternal,
		CreatedAt: old, UpdatedAt: old,
	})
	fs.prs[badBlk.ID] = model.PullRequest{
		PRURL: badBlk.PRURL, TicketID: badBlk.ID, TicketKey: badBlk.Key, Number: 121,
		HeadRef: "agent/infra-12", HeadSHA: "head-121", BaseRef: "main", BaseSHA: "base",
		Author: AgentPRAuthor, Mergeable: model.MergeableMergeable, CheckedAt: ptrTime(old),
	}
	inv := addTicket(model.Ticket{
		ID: "dep33", ProjectID: "p-1", ProjectSlug: "infra", Key: "INFRA-33", Title: "Invalidated stacked",
		Status: model.StatusReady, Priority: "medium", SourceTrust: model.TrustInternal,
		CreatedAt: old, UpdatedAt: old,
	})
	fs.blockedBy[inv.ID] = []model.TicketDependency{{
		Key: badBlk.Key, Title: badBlk.Title, Status: badBlk.Status,
		Stacked: true, StackSatisfied: false, StackBaseRef: "agent/infra-12",
		StackBasePRURL: model.CanonicalPRURL(badBlk.PRURL), StackLinkStatus: "pending",
	}}

	// Satisfied stacked dependent already in review, in a native stack whose
	// lower layer moved (needs_stack_rebase).
	blk2 := addTicket(model.Ticket{
		ID: "blk13", ProjectID: "p-1", ProjectSlug: "infra", Key: "INFRA-13", Title: "Stacked lower",
		Status: model.StatusInReview, Priority: "medium", PRURL: prURL("131"),
		SourceTrust: model.TrustInternal, CreatedAt: old, UpdatedAt: old,
	})
	fs.prs[blk2.ID] = model.PullRequest{
		PRURL: blk2.PRURL, TicketID: blk2.ID, TicketKey: blk2.Key, Number: 131,
		HeadRef: "agent/infra-13", HeadSHA: "moved-head", BaseRef: "main", BaseSHA: "base",
		Author: AgentPRAuthor, Mergeable: model.MergeableMergeable, CheckedAt: ptrTime(old),
		Stack: &model.PRStack{Number: 7, Position: 1, Size: 2, BaseRef: "main"},
	}
	sat2 := addTicket(model.Ticket{
		ID: "dep32", ProjectID: "p-1", ProjectSlug: "infra", Key: "INFRA-32", Title: "Drifted stacked review",
		Status: model.StatusInReview, Priority: "medium", PRURL: prURL("132"),
		SourceTrust: model.TrustInternal, CreatedAt: old, UpdatedAt: old,
	})
	fs.prs[sat2.ID] = model.PullRequest{
		PRURL: sat2.PRURL, TicketID: sat2.ID, TicketKey: sat2.Key, Number: 132,
		HeadRef: "agent/infra-32", HeadSHA: "upper-head", BaseRef: "agent/infra-13", BaseSHA: "old-head",
		Author: AgentPRAuthor, Mergeable: model.MergeableMergeable, CheckedAt: ptrTime(old),
		Stack: &model.PRStack{Number: 7, Position: 2, Size: 2, BaseRef: "main"},
	}
	fs.blockedBy[sat2.ID] = []model.TicketDependency{{
		Key: blk2.Key, Title: blk2.Title, Status: blk2.Status,
		Stacked: true, StackSatisfied: true, StackBaseRef: "agent/infra-13",
		StackBasePRURL: model.CanonicalPRURL(blk2.PRURL), StackLinkStatus: "linked",
	}}

	b, err := BuildBrief(context.Background(), fs, fs.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
	if err != nil {
		t.Fatal(err)
	}

	// Eligible blocked item: stack_eligible, no stacked_on, compact blocker.
	it := findItem(b.DependencyBlocked, elig.Key)
	if it == nil || !it.StackEligible || it.StackedOn != nil {
		t.Fatalf("eligible item = %+v (dependency_blocked=%v)", it, keysOfItems(b.DependencyBlocked))
	}
	if len(it.BlockedBy) != 1 || it.BlockedBy[0].Key != blk.Key || it.BlockedBy[0].Stacked ||
		it.BlockedBy[0].StackSatisfied || it.BlockedBy[0].StackBaseRef != "" || it.BlockedBy[0].StackBasePRNumber != 0 {
		t.Fatalf("eligible blocker = %+v", it.BlockedBy)
	}
	raw, err := json.Marshal(it)
	if err != nil {
		t.Fatal(err)
	}
	var item map[string]any
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatal(err)
	}
	if item["stack_eligible"] != true {
		t.Fatalf("stack_eligible JSON = %s", raw)
	}
	if _, ok := item["stacked_on"]; ok {
		t.Fatalf("eligible item has stacked_on: %s", raw)
	}
	blockers := item["blocked_by"].([]any)
	first := blockers[0].(map[string]any)
	for _, k := range []string{"stacked", "stack_satisfied", "stack_base_ref", "stack_base_pr_number"} {
		if _, ok := first[k]; ok {
			t.Fatalf("non-stacked blocker has %q: %s", k, raw)
		}
	}

	// Satisfied stacked dependent flows into ready with stacked_on.
	so := findItem(b.Ready, sat.Key)
	if so == nil || so.StackedOn == nil {
		t.Fatalf("satisfied stacked dependent missing from ready or stacked_on: ready=%v blocked=%v",
			keysOfItems(b.Ready), keysOfItems(b.DependencyBlocked))
	}
	if findItem(b.DependencyBlocked, sat.Key) != nil {
		t.Fatalf("satisfied stacked dependent still in dependency_blocked")
	}
	if so.StackedOn.Key != blkSat.Key || so.StackedOn.PRNumber != 141 ||
		so.StackedOn.BaseRef != "agent/infra-14" || so.StackedOn.LinkStatus != "linked" ||
		so.StackedOn.NeedsStackRebase {
		t.Fatalf("stacked_on = %+v", so.StackedOn)
	}
	rawSO, err := json.Marshal(so)
	if err != nil {
		t.Fatal(err)
	}
	var soMap map[string]any
	if err := json.Unmarshal(rawSO, &soMap); err != nil {
		t.Fatal(err)
	}
	stOn, ok := soMap["stacked_on"].(map[string]any)
	if !ok {
		t.Fatalf("stacked_on JSON = %s", rawSO)
	}
	if stOn["key"] != blkSat.Key || stOn["pr_number"] != float64(141) ||
		stOn["base_ref"] != "agent/infra-14" || stOn["link_status"] != "linked" {
		t.Fatalf("stacked_on JSON fields = %v (%s)", stOn, rawSO)
	}
	if _, ok := stOn["needs_stack_rebase"]; ok {
		t.Fatalf("clean stacked_on has needs_stack_rebase: %s", rawSO)
	}

	// Invalidated stacked edge stays in dependency_blocked with stacked
	// blocker metadata and is not stack_eligible.
	invIt := findItem(b.DependencyBlocked, inv.Key)
	if invIt == nil || invIt.StackEligible || len(invIt.BlockedBy) != 1 {
		t.Fatalf("invalidated stacked item = %+v (dependency_blocked=%v)", invIt, keysOfItems(b.DependencyBlocked))
	}
	ib := invIt.BlockedBy[0]
	if !ib.Stacked || ib.StackSatisfied || ib.StackBaseRef != "agent/infra-12" || ib.StackBasePRNumber != 121 {
		t.Fatalf("invalidated blocker = %+v", ib)
	}
	rawInv, err := json.Marshal(invIt)
	if err != nil {
		t.Fatal(err)
	}
	var invMap map[string]any
	if err := json.Unmarshal(rawInv, &invMap); err != nil {
		t.Fatal(err)
	}
	invBlockers := invMap["blocked_by"].([]any)
	invFirst := invBlockers[0].(map[string]any)
	if invFirst["stacked"] != true || invFirst["stack_base_ref"] != "agent/infra-12" || invFirst["stack_base_pr_number"] != float64(121) {
		t.Fatalf("invalidated blocker JSON = %s", rawInv)
	}
	if _, ok := invFirst["stack_satisfied"]; ok {
		t.Fatalf("invalidated blocker JSON has stack_satisfied: %s", rawInv)
	}

	// Drifted stacked dependent flows into stale_reviews and surfaces
	// needs_stack_rebase in stacked_on.
	drift := findItem(b.StaleReviews, sat2.Key)
	if drift == nil || drift.StackedOn == nil {
		t.Fatalf("drifted stacked dependent missing from stale_reviews: %v", keysOfItems(b.StaleReviews))
	}
	if !drift.StackedOn.NeedsStackRebase {
		t.Fatalf("stacked_on needs_stack_rebase = false: %+v", drift.StackedOn)
	}
	rawDrift, err := json.Marshal(drift)
	if err != nil {
		t.Fatal(err)
	}
	var driftMap map[string]any
	if err := json.Unmarshal(rawDrift, &driftMap); err != nil {
		t.Fatal(err)
	}
	if driftMap["stacked_on"].(map[string]any)["needs_stack_rebase"] != true {
		t.Fatalf("drifted stacked_on JSON = %s", rawDrift)
	}
	if !drift.PR.Stack.NeedsStackRebase {
		t.Fatalf("drifted PR stack summary = %+v", drift.PR.Stack)
	}
}

// TestBuildBriefStackEligibleRules checks the stored-state eligibility rules
// the brief applies before annotating stack_eligible.
func TestBuildBriefStackEligibleRules(t *testing.T) {
	type fixture struct {
		fs        *fakeBriefStore
		blocker   model.Ticket
		dependent model.Ticket
		old       time.Time
	}
	newFixture := func() *fixture {
		fs := newFakeBriefStore()
		fs.project.RepoURL = "https://github.com/ShamrockSystems/infrastructure"
		old := briefNow.Add(-2 * time.Hour)
		blocker := model.Ticket{
			ID: "blk", ProjectID: "p-1", ProjectSlug: "infra", Key: "INFRA-11", Title: "Blocker",
			Status: model.StatusInReview, Priority: "medium",
			PRURL:       "https://github.com/ShamrockSystems/infrastructure/pull/111",
			SourceTrust: model.TrustInternal, CreatedAt: old, UpdatedAt: old,
		}
		dep := model.Ticket{
			ID: "dep", ProjectID: "p-1", ProjectSlug: "infra", Key: "INFRA-30", Title: "Dependent",
			Status: model.StatusReady, Priority: "high", SourceTrust: model.TrustInternal,
			CreatedAt: old, UpdatedAt: old,
		}
		fs.tickets = []model.Ticket{blocker, dep}
		fs.transitions[blocker.ID] = old
		fs.transitions[dep.ID] = old
		fs.prs[blocker.ID] = model.PullRequest{
			PRURL: blocker.PRURL, TicketID: blocker.ID, TicketKey: blocker.Key, Number: 111,
			HeadRef: "agent/infra-11", HeadSHA: "head", BaseRef: "main", BaseSHA: "base",
			Author: AgentPRAuthor, Mergeable: model.MergeableMergeable, CheckedAt: ptrTime(old),
		}
		fs.blockedBy[dep.ID] = []model.TicketDependency{{Key: blocker.Key, Title: blocker.Title, Status: blocker.Status}}
		return &fixture{fs: fs, blocker: blocker, dependent: dep, old: old}
	}
	cases := []struct {
		name    string
		mutate  func(*fixture)
		want    bool
		missing bool // skipped before dependency_blocked (foreign without swarm-eligible)
	}{
		{"eligible", func(*fixture) {}, true, false},
		{"no repo url", func(fx *fixture) { fx.fs.project.RepoURL = "" }, false, false},
		{"blocker not in review", func(fx *fixture) {
			fx.fs.tickets[0].Status = model.StatusReady
			fx.fs.blockedBy[fx.dependent.ID][0].Status = model.StatusReady
		}, false, false},
		{"blocker changes requested", func(fx *fixture) {
			fx.fs.tickets[0].Labels = []string{LabelChangesRequested}
		}, false, false},
		{"draft PR", func(fx *fixture) {
			pr := fx.fs.prs[fx.blocker.ID]
			pr.Draft = true
			fx.fs.prs[fx.blocker.ID] = pr
		}, false, false},
		{"conflicting PR", func(fx *fixture) {
			pr := fx.fs.prs[fx.blocker.ID]
			pr.Mergeable = model.MergeableConflicting
			fx.fs.prs[fx.blocker.ID] = pr
		}, false, false},
		{"human author", func(fx *fixture) {
			pr := fx.fs.prs[fx.blocker.ID]
			pr.Author = "cappy"
			fx.fs.prs[fx.blocker.ID] = pr
		}, false, false},
		{"wrong head ref", func(fx *fixture) {
			pr := fx.fs.prs[fx.blocker.ID]
			pr.HeadRef = "agent/infra-99"
			fx.fs.prs[fx.blocker.ID] = pr
		}, false, false},
		{"cross repo", func(fx *fixture) {
			pr := fx.fs.prs[fx.blocker.ID]
			pr.CrossRepo = true
			fx.fs.prs[fx.blocker.ID] = pr
		}, false, false},
		{"unprobed blocker PR", func(fx *fixture) { delete(fx.fs.prs, fx.blocker.ID) }, false, false},
		{"fork: another dependent already stacked on blocker", func(fx *fixture) {
			other := model.Ticket{
				ID: "other", ProjectID: "p-1", ProjectSlug: "infra", Key: "INFRA-40", Title: "Other",
				Status: model.StatusReady, Priority: "medium", SourceTrust: model.TrustInternal,
				CreatedAt: fx.old, UpdatedAt: fx.old,
			}
			fx.fs.tickets = append(fx.fs.tickets, other)
			fx.fs.blockedBy[other.ID] = []model.TicketDependency{{
				Key: fx.blocker.Key, Title: fx.blocker.Title, Status: fx.blocker.Status,
				Stacked: true, StackSatisfied: true, StackBaseRef: "agent/infra-11",
				StackBasePRURL: model.CanonicalPRURL(fx.blocker.PRURL), StackLinkStatus: "linked",
			}}
		}, false, false},
		{"foreign blocker without swarm-eligible", func(fx *fixture) {
			fx.fs.tickets[0].SourceTrust = model.TrustForeign
		}, false, false},
		{"foreign blocker with swarm-eligible", func(fx *fixture) {
			fx.fs.tickets[0].SourceTrust = model.TrustForeign
			fx.fs.tickets[0].Labels = []string{LabelSwarmEligible}
		}, true, false},
		{"foreign dependent without swarm-eligible", func(fx *fixture) {
			fx.fs.tickets[1].SourceTrust = model.TrustForeign
		}, false, true},
		{"foreign dependent with swarm-eligible", func(fx *fixture) {
			fx.fs.tickets[1].SourceTrust = model.TrustForeign
			fx.fs.tickets[1].Labels = []string{LabelSwarmEligible}
		}, true, false},
		{"dependent already has PR on main", func(fx *fixture) {
			depURL := "https://github.com/ShamrockSystems/infrastructure/pull/430"
			fx.fs.tickets[1].PRURL = depURL
			fx.fs.prs[fx.dependent.ID] = model.PullRequest{
				PRURL: depURL, TicketID: fx.dependent.ID, Number: 430,
				HeadRef: "agent/infra-30", HeadSHA: "head", BaseRef: "main", BaseSHA: "base",
				Author: AgentPRAuthor, Mergeable: model.MergeableMergeable, CheckedAt: ptrTime(fx.old),
			}
		}, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newFixture()
			tc.mutate(fx)
			b, err := BuildBrief(context.Background(), fx.fs, fx.fs.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
			if err != nil {
				t.Fatal(err)
			}
			it := findItem(b.DependencyBlocked, fx.dependent.Key)
			if tc.missing {
				if it != nil || findItem(b.Skipped, fx.dependent.Key) == nil {
					t.Fatalf("dependent should be skipped before dependency routing: blocked=%v skipped=%v",
						keysOfItems(b.DependencyBlocked), keysOfItems(b.Skipped))
				}
				return
			}
			if it == nil {
				t.Fatalf("dependent missing from dependency_blocked: %v", keysOfItems(b.DependencyBlocked))
			}
			if it.StackEligible != tc.want {
				t.Fatalf("stack_eligible = %v, want %v (item %+v)", it.StackEligible, tc.want, it)
			}
		})
	}

	// Chain cap: blocker stacked on one lower layer + a new dependent is 3
	// open layers (allowed); an existing chain of 3 + a new dependent is 4
	// (refused).
	chainFixture := func(layers int) *fakeBriefStore {
		fs := newFakeBriefStore()
		fs.project.RepoURL = "https://github.com/ShamrockSystems/infrastructure"
		old := briefNow.Add(-2 * time.Hour)
		prURL := func(n string) string { return "https://github.com/ShamrockSystems/infrastructure/pull/" + n }
		// layers counts existing open layers below the new dependent:
		// L1 <- L2 <- ... <- blocker.
		tickets := make([]model.Ticket, 0, layers+1)
		for i := 1; i <= layers; i++ {
			key := fmt.Sprintf("INFRA-%d", 20+i)
			head := "agent/" + strings.ToLower(key)
			base := "main"
			if i > 1 {
				base = "agent/" + fmt.Sprintf("infra-%d", 20+i-1)
			}
			tk := model.Ticket{
				ID: fmt.Sprintf("l%d", i), ProjectID: "p-1", ProjectSlug: "infra", Key: key, Title: key,
				Status: model.StatusInReview, Priority: "medium", PRURL: prURL(fmt.Sprintf("%d", 200+i)),
				SourceTrust: model.TrustInternal, CreatedAt: old, UpdatedAt: old,
			}
			tickets = append(tickets, tk)
			fs.prs[tk.ID] = model.PullRequest{
				PRURL: tk.PRURL, TicketID: tk.ID, TicketKey: tk.Key, Number: 200 + i,
				HeadRef: head, HeadSHA: "head", BaseRef: base, BaseSHA: "base",
				Author: AgentPRAuthor, Mergeable: model.MergeableMergeable, CheckedAt: ptrTime(old),
			}
			fs.transitions[tk.ID] = old
			if i > 1 {
				prev := tickets[i-2]
				fs.blockedBy[tk.ID] = []model.TicketDependency{{
					Key: prev.Key, Title: prev.Title, Status: prev.Status,
					Stacked: true, StackSatisfied: true, StackBaseRef: "agent/" + strings.ToLower(prev.Key),
					StackBasePRURL: model.CanonicalPRURL(prev.PRURL), StackLinkStatus: "linked",
				}}
			}
		}
		top := tickets[len(tickets)-1]
		dep := model.Ticket{
			ID: "newdep", ProjectID: "p-1", ProjectSlug: "infra", Key: "INFRA-50", Title: "New dependent",
			Status: model.StatusReady, Priority: "high", SourceTrust: model.TrustInternal,
			CreatedAt: old, UpdatedAt: old,
		}
		fs.tickets = append(tickets, dep)
		fs.transitions[dep.ID] = old
		fs.blockedBy[dep.ID] = []model.TicketDependency{{Key: top.Key, Title: top.Title, Status: top.Status}}
		return fs
	}
	for _, tc := range []struct {
		layers int
		want   bool
	}{{2, true}, {3, false}} {
		fs := chainFixture(tc.layers)
		b, err := BuildBrief(context.Background(), fs, fs.project.Slug, time.Hour, DefaultConflictSettleAfter, briefNow)
		if err != nil {
			t.Fatal(err)
		}
		it := findItem(b.DependencyBlocked, "INFRA-50")
		if it == nil {
			t.Fatalf("layers=%d: dependent missing from dependency_blocked", tc.layers)
		}
		if it.StackEligible != tc.want {
			t.Fatalf("layers=%d: stack_eligible = %v, want %v", tc.layers, it.StackEligible, tc.want)
		}
	}
}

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
		// progress, blocked_by summaries and
		// unresolved blocker keys/flag.
		tk.DependencyBlocked = false
		tk.BlockedBy = nil
		tk.BlockedByKeys = nil
		tk.BlockedByCount = 0
		for _, b := range f.blockedBy[tk.ID] {
			b.Resolved = b.Status.SatisfiesDependency()
			tk.BlockedBy = append(tk.BlockedBy, b)
			if b.Resolved {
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
		if b.Status.SatisfiesDependency() {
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
		{"other base", func(fx *briefConflictFixture) { fx.pr.BaseRef = "agent/infra-11" }, "manual", "not the project's base branch"},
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

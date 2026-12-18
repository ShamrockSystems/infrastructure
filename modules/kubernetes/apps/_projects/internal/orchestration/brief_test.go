package orchestration

import (
	"context"
	"encoding/json"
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

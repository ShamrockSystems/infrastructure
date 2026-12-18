package api

// Native GitHub stacked-PR awareness (INFRA-142) against a real PostgreSQL
// when PROJECTS_TEST_DATABASE_URL is set: probe-recorded stack membership,
// group flags, guardrail refusals, webhook refresh, per-layer queue
// attribution and merged closes, and the probe ejection backstop for a
// multi-PR stack. Replays the INFRA-141 pilot's mechanics on mapped tickets
// (the pilot's throwaway PRs had none).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/orchestration"
	"shamrock.systems/projects/internal/store"
)

type stackLayer struct {
	t      model.Ticket
	number int
	url    string
	branch string
	head   string
}

func stackPRPayload(t *testing.T, action string, l stackLayer, base, baseSHA string, stack map[string]any, extra map[string]any) []byte {
	t.Helper()
	pr := map[string]any{
		"number": l.number, "html_url": l.url, "state": "open", "title": "SECRET_TITLE_MARKER",
		"merged": false, "author_association": "NONE",
		"user": map[string]any{"login": "shamrock-agents[bot]", "type": "Bot"},
		"head": map[string]any{"ref": l.branch, "sha": l.head},
		"base": map[string]any{"ref": base, "sha": baseSHA},
	}
	if stack != nil {
		pr["stack"] = stack
	}
	body := map[string]any{
		"action": action, "number": l.number, "pull_request": pr,
		"repository": map[string]any{"full_name": "Example/Stacks"},
		"sender":     map[string]any{"login": "github-merge-queue[bot]", "type": "Bot"},
	}
	for k, v := range extra {
		if k == "merged" {
			pr["merged"] = v
			pr["merge_commit_sha"] = "abcdef0123456789"
			pr["merged_at"] = "2026-12-18T05:18:40Z"
			continue
		}
		body[k] = v
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestStackedPullRequestsAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownGitHubWebhookTestDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	lc := lifecycle.New(st, nil)
	proj, err := st.CreateProject(ctx, "stacks", "STK", "Stack test", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repoURL := "https://github.com/Example/Stacks.git"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repoURL}); err != nil {
		t.Fatal(err)
	}

	// Three in-review tickets whose PRs form stack #223 (pilot numbers).
	mk := func(number int, head string) stackLayer {
		t.Helper()
		tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
			ProjectID: proj.ID, Title: fmt.Sprintf("layer %d", number), Status: model.StatusReady, SourceTrust: model.TrustInternal,
		})
		if err != nil {
			t.Fatal(err)
		}
		u := fmt.Sprintf("https://github.com/Example/Stacks/pull/%d", number)
		if tk, err = st.TransitionTicket(ctx, tk.ID, model.StatusReady, model.StatusInReview, u, nil, "system"); err != nil {
			t.Fatal(err)
		}
		return stackLayer{t: tk, number: number, url: u, branch: "agent/" + strings.ToLower(tk.Key), head: head}
	}
	const (
		mainSHA = "a7f78af1846c8e0646b452eeb4fa580d578527fe"
		headA   = "1db33da000000000000000000000000000000001"
		headB   = "a3fd33d000000000000000000000000000000002"
		headC   = "83c19fb000000000000000000000000000000003"
	)
	a, b, c := mk(220, headA), mk(221, headB), mk(222, headC)
	layers := []stackLayer{a, b, c}
	stackOf := func(pos int) *model.PRStack {
		return &model.PRStack{Number: 223, Position: pos, Size: 3, BaseRef: "main", BaseSHA: mainSHA}
	}
	obs := func(l stackLayer, pos int, base, baseSHA string) model.PRObservation {
		return model.PRObservation{
			TicketKey: l.t.Key, URL: l.url, Number: l.number, HeadRef: l.branch, HeadSHA: l.head,
			BaseRef: base, BaseSHA: baseSHA, Author: "app/shamrock-agents", Mergeable: model.MergeableMergeable,
			GitHubLabels: []string{}, StackKnown: true, Stack: stackOf(pos),
		}
	}
	report := func(o ...model.PRObservation) store.PRReportResult {
		t.Helper()
		res, err := st.RecordPullRequests(ctx, model.PRReport{Project: proj.Slug, PRs: o})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	oA, oB, oC := obs(a, 1, "main", mainSHA), obs(b, 2, a.branch, headA), obs(c, 3, b.branch, headB)
	report(oA, oB, oC)

	// Stored membership and a clean group.
	groups, err := st.ListStackGroups(ctx, proj.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].Number != 223 || groups[0].Size != 3 || len(groups[0].Members) != 3 ||
		groups[0].BaseRef != "main" || groups[0].BaseSHA != mainSHA || groups[0].NeedsStackRebase || groups[0].StackConflict {
		t.Fatalf("groups = %+v", groups)
	}
	for i, m := range groups[0].Members {
		if m.Position != i+1 || m.TicketKey != layers[i].t.Key || m.Number != layers[i].number {
			t.Fatalf("member %d = %+v", i, m)
		}
	}

	// Guardrails: every layer is refused, the bottom (base main) included.
	rowA, err := st.GetPullRequest(ctx, a.url)
	if err != nil || !rowA.IsStacked() || rowA.Stack.Position != 1 {
		t.Fatalf("bottom row = %+v err=%v", rowA, err)
	}
	tA := a.t
	tA.Labels = []string{"review-approved"}
	if err := store.CheckArmTarget(tA, "main", &rowA, headA); err == nil || !strings.Contains(err.Error(), "stack #223") {
		t.Fatalf("CheckArmTarget(bottom layer) = %v, want stacked refusal", err)
	}
	conflicting := rowA
	conflicting.Mergeable = model.MergeableConflicting
	conflicting.ConflictFiles = []string{"a.nix"}
	if _, err := orchestration.CheckConflictFix(a.t, "main", &conflicting); err == nil || !strings.Contains(err.Error(), "stack #223") {
		t.Fatalf("CheckConflictFix(bottom layer) = %v, want stacked refusal", err)
	}

	// A push to the lower branch without a stack rebase: needs_stack_rebase
	// on the layer above; a conflicting middle layer flags itself and the top.
	oA2 := oA
	oA2.HeadSHA = "faa9d5d000000000000000000000000000000009"
	oB2 := oB
	oB2.Mergeable = model.MergeableConflicting
	oB2.ConflictFiles = []string{"x.nix"}
	report(oA2, oB2, oC)
	groups, _ = st.ListStackGroups(ctx, proj.Slug)
	g := groups[0]
	if !g.NeedsStackRebase || !g.Members[1].NeedsStackRebase || g.Members[2].NeedsStackRebase {
		t.Fatalf("needs_stack_rebase = %+v", g)
	}
	if !g.StackConflict || g.Members[0].StackConflict || !g.Members[1].StackConflict || !g.Members[2].StackConflict {
		t.Fatalf("stack_conflict = %+v", g)
	}
	// The brief shows the group and per-item flags, and routes the
	// conflicting stacked layer to conflicts_manual, never conflicted.
	brief, err := orchestration.BuildBrief(ctx, st, proj.Slug, time.Hour, time.Nanosecond, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(brief.Stacks) != 1 || brief.Stacks[0].Number != 223 {
		t.Fatalf("brief stacks = %+v", brief.Stacks)
	}
	if len(brief.Conflicted) != 0 || len(brief.ConflictsManual) != 1 || brief.ConflictsManual[0].Key != b.t.Key ||
		brief.ConflictsManual[0].PR == nil || brief.ConflictsManual[0].PR.Stack == nil ||
		!brief.ConflictsManual[0].PR.Stack.StackConflict || !brief.ConflictsManual[0].PR.Stack.NeedsStackRebase {
		t.Fatalf("brief conflicts = %+v / manual %+v", brief.Conflicted, brief.ConflictsManual)
	}
	report(oA, oB, oC) // back to clean

	// A report without a stack read keeps the stored membership; a known
	// standalone answer clears it.
	unknown := oC
	unknown.StackKnown, unknown.Stack = false, nil
	report(unknown)
	if row, _ := st.GetPullRequest(ctx, c.url); !row.IsStacked() {
		t.Fatalf("unknown stack read cleared membership: %+v", row)
	}

	// Webhooks: one UI server for queue checks, dequeues, retargets, closes.
	const secret = "db-test-stack-webhook-secret"
	ui := &UIServer{store: st, githubQueue: lc, githubMerger: lc}
	ui.ConfigureGitHubWebhook([]byte(secret), "GreenCappuccino")
	post := func(event, delivery string, body []byte) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", event)
		req.Header.Set("X-GitHub-Delivery", delivery)
		req.Header.Set("X-Hub-Signature-256", signWebhook(body, secret))
		rec := httptest.NewRecorder()
		ui.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s %s = %d %s", event, delivery, rec.Code, rec.Body.String())
		}
	}
	ticket := func(l stackLayer) model.Ticket {
		t.Helper()
		got, err := st.GetTicketByKey(ctx, l.t.Key)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	lastMessage := func(l stackLayer) string {
		t.Helper()
		msgs, err := st.ListMessages(ctx, model.OwnerTicket, l.t.ID, 50)
		if err != nil || len(msgs) == 0 {
			t.Fatalf("messages of %s: %v %v", l.t.Key, msgs, err)
		}
		return msgs[len(msgs)-1].Content
	}
	webhookStack := func(pos int) map[string]any {
		return map[string]any{"id": 5416474, "number": 223, "position": pos, "size": 3, "base": map[string]any{"ref": "main", "sha": nil}}
	}

	// The middle layer's own queue branch fails (pilot branch naming).
	checkBody := []byte(`{"action":"completed","check_run":{"name":"nixbot/nix-build","status":"completed","conclusion":"failure","head_sha":"25b8282","pull_requests":[],` +
		`"check_suite":{"head_branch":"gh-readonly-queue/main/pr-221-25b8282771b8d2871b25a9a3d2f0b0ef694848ee"},"app":{"id":1}},` +
		`"repository":{"full_name":"Example/Stacks"},"sender":{"login":"shamrock-ci[bot]"}}`)
	post("check_run", "stk-check-221", checkBody)
	var checkTicket string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(ticket_id,'') FROM events WHERE dedupe_key = 'stk-check-221'`).Scan(&checkTicket); err != nil || checkTicket != b.t.ID {
		t.Fatalf("queue check ticket = %q (%v), want %s", checkTicket, err, b.t.Key)
	}
	// GitHub dequeues the failing layer and every layer above it, one
	// delivery each; the bottom stays queued and is not labelled.
	post("pull_request", "stk-deq-221", stackPRPayload(t, "dequeued", b, a.branch, headA, webhookStack(2), map[string]any{"reason": "CI_FAILURE"}))
	post("pull_request", "stk-deq-222", stackPRPayload(t, "dequeued", c, b.branch, headB, webhookStack(3), map[string]any{"reason": "DEQUEUED_WITH_STACK"}))
	if !slices.Contains(ticket(b).Labels, model.LabelQueueFailed) || !slices.Contains(ticket(c).Labels, model.LabelQueueFailed) {
		t.Fatalf("dequeued layers not labelled: %v / %v", ticket(b).Labels, ticket(c).Labels)
	}
	if slices.Contains(ticket(a).Labels, model.LabelQueueFailed) {
		t.Fatalf("still-queued bottom layer labelled: %v", ticket(a).Labels)
	}
	if msg := lastMessage(b); !strings.Contains(msg, "PR #221 removed from merge queue:** CI_FAILURE") ||
		!strings.Contains(msg, "Failing queue checks: nixbot/nix-build") ||
		!strings.Contains(msg, "Stack #223: this PR is layer 2 of 3") {
		t.Fatalf("middle layer note:\n%s", msg)
	}
	if msg := lastMessage(c); !strings.Contains(msg, "PR #222 removed from merge queue:** DEQUEUED_WITH_STACK") ||
		!strings.Contains(msg, "Failing queue checks: none recorded") ||
		!strings.Contains(msg, "Failing queue checks on other layers: #221 "+b.t.Key+": nixbot/nix-build") {
		t.Fatalf("top layer note does not blame the failing layer:\n%s", msg)
	}
	// Re-enqueue clears both (each layer's own enqueued delivery).
	post("pull_request", "stk-enq-221", stackPRPayload(t, "enqueued", b, a.branch, headA, webhookStack(2), nil))
	post("pull_request", "stk-enq-222", stackPRPayload(t, "enqueued", c, b.branch, headB, webhookStack(3), nil))

	// A stacked/edited webhook refreshes the stored row between probes:
	// a retarget of the middle layer to main (as after a partial merge).
	edited := stackPRPayload(t, "edited", b, "main", mainSHA, webhookStack(2), map[string]any{
		"changes": map[string]any{"base": map[string]any{"ref": map[string]any{"from": a.branch}, "sha": map[string]any{"from": headA}}},
	})
	post("pull_request", "stk-edited-221", edited)
	if row, _ := st.GetPullRequest(ctx, b.url); row.BaseRef != "main" || row.BaseSHA != mainSHA || !row.IsStacked() || row.Stack.Position != 2 {
		t.Fatalf("retargeted row = %+v / %+v", row, row.Stack)
	}
	report(oA, oB, oC) // the probe puts it back as GitHub reports it

	// A top-layer merge lands the whole downstack: one merged close per
	// layer (pilot: closed x3), top first here, closes every ticket.
	for i, l := range []stackLayer{c, a, b} {
		base, baseSHA := "main", mainSHA
		if l.number == 222 {
			base, baseSHA = b.branch, headB
		} else if l.number == 221 {
			base, baseSHA = a.branch, headA
		}
		pos := map[int]int{220: 1, 221: 2, 222: 3}[l.number]
		post("pull_request", fmt.Sprintf("stk-closed-%d", i), stackPRPayload(t, "closed", l, base, baseSHA, webhookStack(pos), map[string]any{"merged": true}))
	}
	for _, l := range layers {
		if got := ticket(l); got.Status != model.StatusDone || slices.Contains(got.Labels, model.LabelQueueFailed) {
			t.Fatalf("%s after the stack merged = %s %v, want done", l.t.Key, got.Status, got.Labels)
		}
	}

	// Probe ejection backstop for a stack (missed webhooks): the armed top
	// of stack #234 is ejected; the bottom is no longer queued and is
	// labelled with a reason naming the armed layer, the still-queued
	// middle is left alone.
	const (
		hG = "aaaaaaa000000000000000000000000000000001"
		hH = "bbbbbbb000000000000000000000000000000002"
		hI = "ccccccc000000000000000000000000000000003"
	)
	g1, h1, i1 := mk(231, hG), mk(232, hH), mk(233, hI)
	st2 := func(pos int) *model.PRStack {
		return &model.PRStack{Number: 234, Position: pos, Size: 3, BaseRef: "main", BaseSHA: mainSHA}
	}
	mkObs := func(l stackLayer, pos int, base, baseSHA string) model.PRObservation {
		o := obs(l, pos, base, baseSHA)
		o.Stack = st2(pos)
		o.InMergeQueue = true
		return o
	}
	oG, oH, oI := mkObs(g1, 1, "main", mainSHA), mkObs(h1, 2, g1.branch, hG), mkObs(i1, 3, h1.branch, hH)
	armedI := oI
	armedI.AutoMergeRequested = true
	report(oG, oH, armedI)
	if row, _ := st.GetPullRequest(ctx, i1.url); row.ArmedHeadSHA != hI {
		t.Fatalf("armed head not recorded: %+v", row)
	}
	ejI := oI
	ejI.QueueState = "ejected"
	ejI.InMergeQueue = false
	outG := oG
	outG.InMergeQueue = false
	internal := NewInternalServer(st, fakeWorkloadVerifier{}, nil, nil, lc, nil)
	var res store.PRReportResult
	body, _ := json.Marshal(model.PRReport{Project: proj.Slug, PRs: []model.PRObservation{outG, oH, ejI}})
	req := httptest.NewRequest(http.MethodPost, "/v1/runner/prs", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer fake")
	rec := httptest.NewRecorder()
	internal.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ejection report = %d %s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	keys := []string{}
	for _, ej := range res.QueueEjections {
		keys = append(keys, ej.TicketKey)
	}
	if !slices.Equal(keys, []string{i1.t.Key, g1.t.Key}) {
		t.Fatalf("ejections = %+v, want top then bottom", res.QueueEjections)
	}
	for _, l := range []stackLayer{g1, i1} {
		if !slices.Contains(ticket(l).Labels, model.LabelQueueFailed) {
			t.Fatalf("%s not labelled: %v", l.t.Key, ticket(l).Labels)
		}
	}
	if slices.Contains(ticket(h1).Labels, model.LabelQueueFailed) {
		t.Fatalf("still-queued middle layer labelled: %v", ticket(h1).Labels)
	}
	if msg := lastMessage(g1); !strings.Contains(msg, store.StackEjectedReason(234, 233)) {
		t.Fatalf("bottom layer backstop note:\n%s", msg)
	}
	// Repeating the report adds nothing.
	res = store.PRReportResult{}
	got2, err := st.RecordPullRequests(ctx, model.PRReport{Project: proj.Slug, PRs: []model.PRObservation{outG, oH, ejI}})
	if err != nil || len(got2.QueueEjections) != 0 {
		t.Fatalf("repeat ejection report = %+v err=%v", got2.QueueEjections, err)
	}
}

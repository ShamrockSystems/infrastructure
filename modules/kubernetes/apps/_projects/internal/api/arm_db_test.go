package api

// Auto-merge arming end to end through the runner endpoints, against a real
// PostgreSQL when PROJECTS_TEST_DATABASE_URL is set (INFRA-126): arm targets
// are gated and checked, the arm report records the head and posts one thread
// line, the probe ejection backstop labels and messages once, and an ejected
// head is not returned for arming again.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

func TestArmAutoMergeAgainstPostgres(t *testing.T) {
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

	proj, err := st.CreateProject(ctx, "arm", "ARM", "Arm test", "", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	repo := "https://github.com/Example/Repo.git"
	if _, err := st.UpdateProject(ctx, proj.Slug, store.UpdateProjectParams{RepoURL: &repo}); err != nil {
		t.Fatal(err)
	}

	const (
		prURL    = "https://github.com/example/repo/pull/126"
		head1    = "1111111111111111111111111111111111111111"
		head2    = "2222222222222222222222222222222222222222"
		prNumber = 126
	)
	tk, err := st.CreateTicket(ctx, store.CreateTicketParams{
		ProjectID: proj.ID, Title: "reviewed PR", Status: model.StatusInReview,
		SourceTrust: model.TrustInternal,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateTicket(ctx, tk.ID, store.UpdateTicketParams{PRURL: strptr(prURL)}, nil, "test"); err != nil {
		t.Fatal(err)
	}

	// Probe records the open PR before the review finishes.
	obs := model.PRObservation{
		TicketKey: tk.Key, URL: prURL, Number: prNumber,
		HeadRef: "agent/" + strings.ToLower(tk.Key), HeadSHA: head1,
		BaseRef: "main", BaseSHA: "base1", Author: "app/shamrock-agents",
		Mergeable: model.MergeableMergeable,
	}
	if _, err := st.RecordPullRequests(ctx, model.PRReport{Project: proj.Slug, PRs: []model.PRObservation{obs}}); err != nil {
		t.Fatal(err)
	}

	// A reviewer run queued without a recorded head; finishing with approve
	// stores the reviewed head from the PR row and labels review-approved.
	rev, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: proj.ID, TicketID: &tk.ID, AssumedRole: "reviewer",
		Backend: "pi:claude-bridge/claude-opus-5-5:high", Prompt: "review",
	})
	if err != nil {
		t.Fatal(err)
	}
	rev, err = st.GetRun(ctx, rev.ID)
	if err != nil {
		t.Fatal(err)
	}
	verdictActor := lifecycle.Actor{Role: "reviewer", Display: "herdr", Trust: model.TrustInternal}
	if _, _, err := lc.Finish(ctx, rev, verdictActor, model.OutcomeDone, "approved", "", model.VerdictApprove); err != nil {
		t.Fatal(err)
	}
	rev, err = st.GetRun(ctx, rev.ID)
	if err != nil || rev.ReviewHeadSHA != head1 {
		t.Fatalf("reviewed head not stored: %+v err=%v", rev.ReviewHeadSHA, err)
	}
	tk, err = st.GetTicketByKey(ctx, tk.Key)
	if err != nil || !slices.Contains(tk.Labels, "review-approved") || tk.Status != model.StatusInReview {
		t.Fatalf("approved ticket = %+v err=%v", tk, err)
	}

	internal := NewInternalServer(st, fakeWorkloadVerifier{}, nil, nil, lc, nil)
	srv := internal.Handler()
	post := func(path string, body any, dst any) int {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer fake")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if dst != nil && rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
				t.Fatalf("%s: %v: %s", path, err, rec.Body.String())
			}
		}
		return rec.Code
	}
	type armTargetsResp struct {
		Projects []model.ArmTargetProject `json:"projects"`
	}
	getTargets := func() []model.ArmTargetProject {
		t.Helper()
		var out armTargetsResp
		if code := post("/v1/runner/prs/arm-targets", map[string]any{}, &out); code != http.StatusOK {
			t.Fatalf("arm-targets = %d", code)
		}
		return out.Projects
	}
	labels := func() []string {
		t.Helper()
		got, err := st.GetTicketByKey(ctx, tk.Key)
		if err != nil {
			t.Fatal(err)
		}
		return got.Labels
	}
	messages := func() []model.ChannelMessage {
		t.Helper()
		msgs, err := st.ListMessages(ctx, model.OwnerTicket, tk.ID, 100)
		if err != nil {
			t.Fatal(err)
		}
		return msgs
	}
	countMessages := func(substr string) int {
		n := 0
		for _, m := range messages() {
			if strings.Contains(m.Content, substr) {
				n++
			}
		}
		return n
	}

	// Dormant by default: the server returns no arm targets.
	if got := getTargets(); len(got) != 0 {
		t.Fatalf("arm targets while dormant = %+v, want none", got)
	}

	internal.ConfigureAutoMergeArming(true)
	targets := getTargets()
	if len(targets) != 1 || targets[0].Slug != proj.Slug || len(targets[0].Targets) != 1 {
		t.Fatalf("arm targets = %+v", targets)
	}
	tg := targets[0].Targets[0]
	if tg.Key != tk.Key || tg.PRURL != model.CanonicalPRURL(prURL) || tg.Number != prNumber || tg.HeadSHA != head1 {
		t.Fatalf("arm target = %+v", tg)
	}

	// A wrong head is refused and records nothing.
	if code := post("/v1/runner/prs/armed", map[string]any{
		"project": proj.Slug, "ticket_key": tk.Key, "pr_url": prURL, "head_sha": head2,
	}, nil); code == http.StatusOK {
		t.Fatalf("arming an unreviewed head succeeded")
	}

	// Record the arm: armed head stored, event emitted, one thread line.
	var armed struct {
		Armed   bool `json:"armed"`
		Changed bool `json:"changed"`
		Number  int  `json:"number"`
	}
	armBody := map[string]any{
		"project": proj.Slug, "ticket_key": tk.Key, "pr_url": prURL, "head_sha": head1,
	}
	if code := post("/v1/runner/prs/armed", armBody, &armed); code != http.StatusOK || !armed.Armed || !armed.Changed || armed.Number != prNumber {
		t.Fatalf("record arm = %d %+v", code, armed)
	}
	prRow, err := st.GetPullRequest(ctx, prURL)
	if err != nil || prRow.ArmedHeadSHA != head1 || prRow.QueueState != "" || prRow.ArmedAt == nil {
		t.Fatalf("armed PR row = %+v err=%v", prRow, err)
	}
	var eventCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM events
		WHERE type = 'github.pull_request.auto_merge_enabled' AND ticket_id = $1
		  AND data->>'head_sha' = $2 AND data->>'number' = '126'
	`, tk.ID, head1).Scan(&eventCount); err != nil {
		t.Fatal(err)
	}
	if eventCount != 1 {
		t.Fatalf("arm event count = %d, want 1", eventCount)
	}
	wantArmLine := "armed #126 at " + head1 + "; your approval queues it"
	if n := countMessages(wantArmLine); n != 1 {
		t.Fatalf("armed thread message count = %d, want 1; messages=%+v", n, messages())
	}
	// Repeating the report is idempotent: changed=false, no second message.
	var again struct {
		Changed bool `json:"changed"`
	}
	if code := post("/v1/runner/prs/armed", armBody, &again); code != http.StatusOK || again.Changed {
		t.Fatalf("repeat arm = %d %+v", code, again)
	}
	if n := countMessages(wantArmLine); n != 1 {
		t.Fatalf("repeat arm posted a second message: %d", n)
	}

	// The probe target now carries the last armed head.
	var probeTargets struct {
		Projects []model.PRProbeProject `json:"projects"`
	}
	if code := post("/v1/runner/prs/targets", map[string]any{}, &probeTargets); code != http.StatusOK {
		t.Fatalf("targets = %d", code)
	}
	foundArmed := false
	for _, p := range probeTargets.Projects {
		for _, x := range p.Targets {
			if x.Key == tk.Key {
				foundArmed = x.ArmedHeadSHA == head1
			}
		}
	}
	if !foundArmed {
		t.Fatalf("probe targets lack armed head: %+v", probeTargets)
	}

	// Probe ejection backstop: armed head, no autoMergeRequest.
	ejObs := obs
	ejObs.QueueState = "ejected"
	var reportRes store.PRReportResult
	if code := post("/v1/runner/prs", model.PRReport{Project: proj.Slug, PRs: []model.PRObservation{ejObs}}, &reportRes); code != http.StatusOK {
		t.Fatalf("ejection report = %d", code)
	}
	if len(reportRes.QueueEjections) != 1 || reportRes.QueueEjections[0].TicketKey != tk.Key {
		t.Fatalf("queue ejections = %+v", reportRes.QueueEjections)
	}
	prRow, _ = st.GetPullRequest(ctx, prURL)
	if prRow.QueueState != "ejected" {
		t.Fatalf("queue_state = %q, want ejected", prRow.QueueState)
	}
	if !slices.Contains(labels(), "queue-failed") {
		t.Fatalf("queue-failed label not added: %v", labels())
	}
	wantQueueLine := "**PR #126 removed from merge queue:** unknown (missed webhook)"
	if n := countMessages(wantQueueLine); n != 1 {
		t.Fatalf("ejection message count = %d, want 1", n)
	}
	// The ejected head is not offered for arming again.
	if got := getTargets(); len(got) != 0 {
		t.Fatalf("ejected head returned as arm target: %+v", got)
	}
	// Repeating the same probe report posts no second message.
	reportRes = store.PRReportResult{}
	if code := post("/v1/runner/prs", model.PRReport{Project: proj.Slug, PRs: []model.PRObservation{ejObs}}, &reportRes); code != http.StatusOK {
		t.Fatalf("repeat ejection report = %d", code)
	}
	if len(reportRes.QueueEjections) != 0 {
		t.Fatalf("repeat ejection = %+v", reportRes.QueueEjections)
	}
	if n := countMessages(wantQueueLine); n != 1 {
		t.Fatalf("repeat ejection posted another message: %d", n)
	}

	// A new head clears queue-failed and the ejected state (the review is
	// stale until a new approve, so it still is not an arm target).
	newHead := obs
	newHead.HeadSHA = head2
	reportRes = store.PRReportResult{}
	if code := post("/v1/runner/prs", model.PRReport{Project: proj.Slug, PRs: []model.PRObservation{newHead}}, &reportRes); code != http.StatusOK {
		t.Fatalf("new head report = %d", code)
	}
	if slices.Contains(labels(), "queue-failed") {
		t.Fatalf("new head kept queue-failed: %v", labels())
	}
	prRow, _ = st.GetPullRequest(ctx, prURL)
	if prRow.QueueState != "" || prRow.HeadSHA != head2 {
		t.Fatalf("new head row = %+v", prRow)
	}
	if got := getTargets(); len(got) != 0 {
		t.Fatalf("new head without a new approve was offered: %+v", got)
	}
}

func strptr(s string) *string { return &s }

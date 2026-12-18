package orchestration

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/subscriptions"
)

func TestResidentPromptWaitSection(t *testing.T) {
	p := RenderResidentOrchestratorPrompt(DefaultOrchestratorPrompt, "infrastructure", 6, 2, "- [seq 4] ticket.created on INFRA-9: status=triage")
	if strings.Contains(p, "{{") {
		t.Fatal("unfilled placeholder in resident prompt")
	}
	for _, want := range []string{
		"## 0. Agenda",
		"- [seq 4] ticket.created on INFRA-9: status=triage",
		"## 3. Finish",
		"## 4. Wait",
		"do NOT call finish_run",
		"wait_for_event",
		"orchestration filter",
		"ticket.created, ticket.updated, run.finished, run.abandoned, message.posted, github.pull_request_review.submitted, github.pull_request.closed, ci.main.changed, capacity.changed",
		"event.data.status == 'triage'",
		"orchestration events",
		"12h or 20 wakes",
		"parked: true",
		"END YOUR TURN",
		"vcc_recall",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("resident prompt lacks %q:\n%s", want, p)
		}
	}
	iFinish := strings.Index(p, "## 3. Finish")
	iWait := strings.Index(p, "## 4. Wait")
	if iFinish < 0 || iWait < 0 || iWait < iFinish {
		t.Fatalf("4. Wait must follow 3. Finish: finish=%d wait=%d", iFinish, iWait)
	}
	// The ordinary prompt is unchanged (no Wait section) and still golden.
	if strings.Contains(RenderOrchestratorPrompt(DefaultOrchestratorPrompt, "infrastructure", 6, 2), "## 4. Wait") {
		t.Fatal("ordinary orchestrator prompt gained the resident Wait section")
	}
	// A custom prompt gets the resident Wait section appended once.
	custom := RenderResidentOrchestratorPrompt("Custom {{project}} prompt.", "infrastructure", 6, 2)
	if !strings.Contains(custom, "Custom infrastructure prompt.") || !strings.Contains(custom, "## 4. Wait") {
		t.Fatalf("custom resident prompt = %q", custom)
	}
	if twice := RenderResidentOrchestratorPrompt(custom, "infrastructure", 6, 2); strings.Count(twice, "## 4. Wait") != 1 {
		t.Fatalf("resident Wait section duplicated:\n%s", twice)
	}
}

func TestOrchestrationFilterCoversTriggersAndWhereMatches(t *testing.T) {
	proj := "infrastructure"
	filter := OrchestrationFilter(proj)
	if err := filter.Validate(); err != nil {
		t.Fatalf("orchestration filter invalid: %v", err)
	}
	if filter.Project != proj {
		t.Fatalf("orchestration filter project = %q", filter.Project)
	}
	covered := map[string]bool{}
	for _, typ := range filter.Types {
		covered[typ] = true
	}
	for _, spec := range TriggerSpecs(proj) {
		for _, typ := range spec.Filter.Types {
			if !covered[typ] {
				t.Fatalf("orchestration filter lacks trigger type %q (%s)", typ, spec.Note)
			}
		}
	}
	prog, err := subscriptions.CompileWhere(OrchestrationWhere)
	if err != nil {
		t.Fatalf("OrchestrationWhere does not compile: %v", err)
	}
	sub := subscriptions.Subscription{ProjectID: "p1", Filter: filter}
	cases := []struct {
		name string
		ev   events.Event
		want bool
	}{
		{"triage ticket", events.Event{ProjectID: "p1", Type: events.TypeTicketCreated, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: json.RawMessage(`{"status":"triage"}`)}, true},
		{"ready ticket", events.Event{ProjectID: "p1", Type: events.TypeTicketCreated, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: json.RawMessage(`{"status":"ready"}`)}, false},
		{"child run finished", events.Event{ProjectID: "p1", Type: events.TypeRunFinished, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: events.RunFinishedData{Outcome: model.OutcomePROpened}}, true},
		{"run abandoned", events.Event{ProjectID: "p1", Type: events.TypeRunAbandoned, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: events.RunAbandonedData{Status: model.RunLost}}, true},
		{"operator board message", events.Event{ProjectID: "p1", Type: events.TypeMessagePosted, Source: events.SourceProjects, TrustTier: model.TrustOperator, Data: events.MessagePostedData{Owner: "project", Source: "discord", Trust: model.TrustOperator}}, true},
		{"operator ticket message", events.Event{ProjectID: "p1", Type: events.TypeMessagePosted, Source: events.SourceProjects, TrustTier: model.TrustOperator, Data: events.MessagePostedData{Owner: "ticket", Source: "discord", Trust: model.TrustOperator}}, true},
		{"foreign board message", events.Event{ProjectID: "p1", Type: events.TypeMessagePosted, Source: events.SourceProjects, TrustTier: model.TrustForeign, Data: events.MessagePostedData{Owner: "project", Source: "discord", Trust: model.TrustForeign}}, false},
		{"review verdict", events.Event{ProjectID: "p1", Type: events.TypeGithubPullRequestReviewSubmitted, Source: events.SourceGitHub, TrustTier: model.TrustInternal, Data: events.PullRequestReviewData{State: "approved"}}, true},
		{"operator review verdict", events.Event{ProjectID: "p1", Type: events.TypeGithubPullRequestReviewSubmitted, Source: events.SourceGitHub, TrustTier: model.TrustOperator, Data: events.PullRequestReviewData{State: "approved"}}, true},
		{"foreign review verdict", events.Event{ProjectID: "p1", Type: events.TypeGithubPullRequestReviewSubmitted, Source: events.SourceGitHub, TrustTier: model.TrustForeign, Data: events.PullRequestReviewData{State: "approved"}}, false},
		{"pr closed", events.Event{ProjectID: "p1", Type: events.TypeGithubPullRequestClosed, Source: events.SourceGitHub, TrustTier: model.TrustInternal, Data: events.PullRequestData{Merged: true}}, true},
		{"main push is not a trigger", events.Event{ProjectID: "p1", Type: events.TypeGithubPush, Source: events.SourceGitHub, TrustTier: model.TrustInternal, Data: events.PushData{Ref: "refs/heads/main", After: "abc"}}, false},
		{"ci failing", events.Event{ProjectID: "p1", Type: events.TypeCIMainChanged, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: events.CIMainChangedData{From: "running", To: "failing", State: "failing"}}, true},
		{"ci green after red", events.Event{ProjectID: "p1", Type: events.TypeCIMainChanged, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: events.CIMainChangedData{From: "failing", To: "green", State: "green"}}, true},
		{"ci green after green", events.Event{ProjectID: "p1", Type: events.TypeCIMainChanged, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: events.CIMainChangedData{From: "green", To: "green", State: "green"}}, false},
		{"ci running ignored", events.Event{ProjectID: "p1", Type: events.TypeCIMainChanged, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: events.CIMainChangedData{From: "green", To: "running", State: "running"}}, false},
		{"ticket updated review-approved", events.Event{ProjectID: "p1", Type: events.TypeTicketUpdated, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: events.TicketUpdatedData{Fields: []string{"labels"}, LabelsAdded: []string{"review-approved"}}}, true},
		{"ticket updated changes-requested", events.Event{ProjectID: "p1", Type: events.TypeTicketUpdated, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: events.TicketUpdatedData{Fields: []string{"labels"}, LabelsAdded: []string{"changes-requested"}}}, true},
		{"ticket updated other label", events.Event{ProjectID: "p1", Type: events.TypeTicketUpdated, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: events.TicketUpdatedData{Fields: []string{"labels"}, LabelsAdded: []string{"needs-info"}}}, false},
		{"ticket updated no labels", events.Event{ProjectID: "p1", Type: events.TypeTicketUpdated, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: events.TicketUpdatedData{Fields: []string{"priority"}}}, false},
		{"capacity changed", events.Event{ProjectID: "p1", Type: events.TypeCapacityChanged, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: events.CapacityChangedData{TiersAvailable: []int{1}}}, true},
		{"pr mergeability", events.Event{ProjectID: "p1", Type: events.TypeGithubPullRequestMergeability, Source: events.SourceGitHub, TrustTier: model.TrustInternal, Data: events.PullRequestMergeabilityData{Number: 7, Mergeable: "CONFLICTING", FilesCount: 2, Reconciled: true}}, true},
		{"unrelated event", events.Event{ProjectID: "p1", Type: events.TypeRunWoken, Source: events.SourceProjects, TrustTier: model.TrustInternal, Data: events.RunWokenData{}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !sub.MatchesPrefilter(tc.ev) {
				if tc.want {
					t.Fatalf("prefilter rejected matching event")
				}
				return
			}
			ok, err := prog.Eval(tc.ev)
			if err != nil {
				t.Fatalf("where eval: %v", err)
			}
			if ok != tc.want {
				t.Fatalf("where = %v, want %v", ok, tc.want)
			}
		})
	}
}

func TestResidentRotationLimits(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	startedFresh := now.Add(-time.Minute)
	startedOld := now.Add(-ResidentMaxLifetime)
	cases := []struct {
		name string
		run  model.AgentRun
		due  bool
		why  string
	}{
		{"fresh", model.AgentRun{CreatedAt: now, StartedAt: &startedFresh}, false, ""},
		{"12h", model.AgentRun{CreatedAt: now.Add(-13 * time.Hour), StartedAt: &startedOld}, true, "after 12h"},
		{"20 wakes", model.AgentRun{CreatedAt: now.Add(-time.Hour), StartedAt: ptrTime(now.Add(-time.Hour)), WakeCount: ResidentMaxWakes}, true, "after 20 wakes"},
		{"19 wakes", model.AgentRun{CreatedAt: now.Add(-time.Hour), StartedAt: ptrTime(now.Add(-time.Hour)), WakeCount: ResidentMaxWakes - 1}, false, ""},
	}
	for _, tc := range cases {
		due, why := ResidentRotationReason(tc.run, now)
		if due != tc.due || why != tc.why {
			t.Errorf("%s: (%v, %q), want (%v, %q)", tc.name, due, why, tc.due, tc.why)
		}
	}
}

func TestResidentWakeTextCarriesAgenda(t *testing.T) {
	entries := []store.AgendaEntry{
		{Seq: 21, Type: events.TypeRunFinished, Subject: "INFRA-7", Data: json.RawMessage(`{"outcome":"pr_opened"}`)},
		{Seq: 22, Type: events.TypeMessagePosted, Subject: "INFRA-7", Data: json.RawMessage(`{"owner":"project","source":"discord","trust":"operator","message_id":"m1"}`)},
	}
	text := ResidentWakeText(entries, 3, 2*time.Hour, false)
	for _, want := range []string{
		"Resident orchestrator wake 3 of 20",
		"session age 2h0m",
		"[seq 21] run.finished on INFRA-7",
		"outcome=pr_opened",
		"[seq 22] message.posted on INFRA-7",
		"owner=project",
		"call wait_for_event again",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("resident wake text lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "m1") {
		t.Fatalf("resident wake text leaked message id:\n%s", text)
	}
	timeout := ResidentWakeText(nil, 1, time.Hour, true)
	if !strings.Contains(timeout, "wait timed out") || !strings.Contains(timeout, DefaultAgendaText) {
		t.Fatalf("timeout wake text = %q", timeout)
	}
}

func TestBuildResidentRun(t *testing.T) {
	proj := model.Project{ID: "p1", Slug: "infrastructure"}
	run := BuildResidentRun(proj, nil, nil, 42, "test:orch", "picked", 6, 2)
	if !run.Resident || run.AssumedRole != "orchestrator" || run.ResidentSeq != 42 || run.WakeCount != 0 {
		t.Fatalf("resident run fields = %+v", run)
	}
	if run.Backend != "test:orch" || run.ModelNote != "picked" || run.Agenda != DefaultAgendaText {
		t.Fatalf("resident run build = %+v", run)
	}
	if !strings.Contains(run.Prompt, "## 4. Wait") || !strings.Contains(run.Prompt, "wait_for_event") {
		t.Fatalf("resident run prompt lacks Wait section:\n%s", run.Prompt)
	}
	old := &model.AgentRun{Backend: "old:backend", ModelNote: "old note"}
	replacement := BuildResidentRun(proj, old, nil, 43, "", "", 6, 2)
	if replacement.Backend != "old:backend" || replacement.ModelNote != "old note" || replacement.ResidentSeq != 43 {
		t.Fatalf("replacement run = %+v", replacement)
	}
}

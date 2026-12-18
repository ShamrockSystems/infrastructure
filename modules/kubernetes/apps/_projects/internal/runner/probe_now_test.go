package runner

// Probe now (INFRA-77): the heartbeat's pr_probe flag, the probe after a
// worker run ends, the schedule that serves both, and the project filter.

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"shamrock.systems/projects/internal/config"
	"shamrock.systems/projects/internal/model"
)

func keys(m map[string]bool) []string {
	return slices.Sorted(maps.Keys(m))
}

func TestProbeSchedule(t *testing.T) {
	t0 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	s := &probeSchedule{interval: 10 * time.Minute, followUp: 30 * time.Second, nextFull: t0}

	// Start: the full round.
	if ok, only := s.next(t0, nil); !ok || only != nil {
		t.Fatalf("start: ok=%v only=%v, want a full probe", ok, only)
	}
	if w := s.wait(t0); w != 10*time.Minute {
		t.Fatalf("wait after full = %v, want 10m", w)
	}
	// Nothing due a minute later (a spurious wake).
	if ok, _ := s.next(t0.Add(time.Minute), nil); ok {
		t.Fatal("probed with nothing due")
	}

	// A push to main two minutes in: probe that project now, and again
	// after the follow-up delay.
	at := t0.Add(2 * time.Minute)
	ok, only := s.next(at, map[string]bool{"infrastructure": true})
	if !ok || !slices.Equal(keys(only), []string{"infrastructure"}) {
		t.Fatalf("request: ok=%v only=%v", ok, only)
	}
	if w := s.wait(at); w != 30*time.Second {
		t.Fatalf("wait after request = %v, want the 30s follow-up", w)
	}
	if ok, _ := s.next(at.Add(10*time.Second), nil); ok {
		t.Fatal("follow-up ran early")
	}
	// A second request before the follow-up runs now and moves the
	// follow-up, which then covers both projects.
	at2 := at.Add(20 * time.Second)
	if ok, only := s.next(at2, map[string]bool{"other": true}); !ok || !slices.Equal(keys(only), []string{"other"}) {
		t.Fatalf("second request: ok=%v only=%v", ok, only)
	}
	ok, only = s.next(at2.Add(30*time.Second), nil)
	if !ok || !slices.Equal(keys(only), []string{"infrastructure", "other"}) {
		t.Fatalf("follow-up: ok=%v only=%v", ok, only)
	}
	if w := s.wait(at2.Add(30 * time.Second)); w != t0.Add(10*time.Minute).Sub(at2.Add(30*time.Second)) {
		t.Fatalf("wait after follow-up = %v, want the regular round", w)
	}

	// A request when the full round is due: the full round covers it, and
	// the follow-up is still scheduled.
	full := t0.Add(10 * time.Minute)
	if ok, only := s.next(full, map[string]bool{"infrastructure": true}); !ok || only != nil {
		t.Fatalf("request at full round: ok=%v only=%v, want full", ok, only)
	}
	if w := s.wait(full); w != 30*time.Second {
		t.Fatalf("wait after full+request = %v, want 30s", w)
	}
}

// heartbeatRunner fakes the heartbeat endpoint: it records each payload and
// answers with runs and pr_probe from the queue.
type heartbeatReply struct {
	Runs    []model.AgentRun      `json:"runs"`
	PRProbe *model.PRProbeRequest `json:"pr_probe,omitempty"`
}

func newHeartbeatRunner(t *testing.T, probes bool, replies *[]heartbeatReply, sent *[]map[string]any) *Runner {
	t.Helper()
	r := &Runner{
		cfg:       config.Config{PRProbes: probes},
		now:       time.Now,
		active:    map[string]*activeRun{},
		probeKick: make(chan struct{}, 1),
	}
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		if path != "/v1/runner/heartbeat" {
			t.Errorf("unexpected API call %s", path)
			return 404, errors.New("unexpected path")
		}
		*sent = append(*sent, payload.(map[string]any))
		if len(*replies) == 0 {
			t.Fatal("no heartbeat reply queued")
		}
		reply := (*replies)[0]
		*replies = (*replies)[1:]
		raw, _ := json.Marshal(reply)
		return 200, json.Unmarshal(raw, dst)
	}
	return r
}

func kicked(r *Runner) bool {
	select {
	case <-r.probeKick:
		return true
	default:
		return false
	}
}

func TestHeartbeatProbeNowFlag(t *testing.T) {
	ctx := context.Background()
	var sent []map[string]any
	replies := []heartbeatReply{
		// First heartbeat: the runner has no cursor; pushes before it are
		// covered by the probe loop's start-up round.
		{PRProbe: &model.PRProbeRequest{Seq: 10, Projects: []string{"infrastructure"}}},
		// A push to main since seq 10.
		{PRProbe: &model.PRProbeRequest{Seq: 14, Projects: []string{"infrastructure"}}},
		// Nothing new.
		{PRProbe: &model.PRProbeRequest{Seq: 14, Projects: []string{}}},
	}
	r := newHeartbeatRunner(t, true, &replies, &sent)

	if err := r.heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	if got := sent[0]["pr_probe_after_seq"]; got != int64(-1) {
		t.Fatalf("first heartbeat pr_probe_after_seq = %v, want -1", got)
	}
	if kicked(r) || len(r.takeProbeRequests()) != 0 {
		t.Fatal("unprimed heartbeat requested a probe")
	}

	if err := r.heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	if got := sent[1]["pr_probe_after_seq"]; got != int64(10) {
		t.Fatalf("second heartbeat pr_probe_after_seq = %v, want 10", got)
	}
	if !kicked(r) {
		t.Fatal("push to base did not wake the probe loop")
	}
	if got := keys(r.takeProbeRequests()); !slices.Equal(got, []string{"infrastructure"}) {
		t.Fatalf("requested = %v", got)
	}

	if err := r.heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	if got := sent[2]["pr_probe_after_seq"]; got != int64(14) {
		t.Fatalf("third heartbeat pr_probe_after_seq = %v, want 14", got)
	}
	if kicked(r) || len(r.takeProbeRequests()) != 0 {
		t.Fatal("no push, yet a probe was requested")
	}

	// With probes off the runner never asks.
	var offSent []map[string]any
	offReplies := []heartbeatReply{{}}
	off := newHeartbeatRunner(t, false, &offReplies, &offSent)
	if err := off.heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := offSent[0]["pr_probe_after_seq"]; ok {
		t.Fatal("probes off, but the heartbeat asked for pr_probe")
	}
}

func TestProbeAfterFixRunEnds(t *testing.T) {
	ctx := context.Background()
	fix := model.AgentRun{ID: "fix", ProjectSlug: "infrastructure", TicketKey: "INFRA-152", AssumedRole: "worker",
		Purpose: model.PurposeConflictFix, Status: model.RunWorking}
	orch := model.AgentRun{ID: "orch", ProjectSlug: "infrastructure", AssumedRole: "orchestrator", Status: model.RunWorking}
	review := model.AgentRun{ID: "rev", ProjectSlug: "other", TicketKey: "OTH-1", AssumedRole: "reviewer", Status: model.RunWorking}

	ended := func(run model.AgentRun) model.AgentRun {
		run.Status = model.RunFinished
		run.Outcome = model.OutcomePROpened
		return run
	}
	var sent []map[string]any
	replies := []heartbeatReply{
		{Runs: []model.AgentRun{fix, orch, review}},
		{Runs: []model.AgentRun{ended(orch), ended(review)}},
		{Runs: []model.AgentRun{ended(fix)}},
	}
	r := newHeartbeatRunner(t, false, &replies, &sent)
	for _, run := range []model.AgentRun{fix, orch, review} {
		r.active[run.ID] = &activeRun{run: run, launched: true}
	}

	if err := r.heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	if kicked(r) {
		t.Fatal("probe requested while runs are still active")
	}
	// Orchestrator and reviewer runs push nothing to the PR.
	if err := r.heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	if kicked(r) || len(r.takeProbeRequests()) != 0 {
		t.Fatal("non-worker run end requested a probe")
	}
	// The conflict fix ends: probe its project at once.
	if err := r.heartbeat(ctx); err != nil {
		t.Fatal(err)
	}
	if !kicked(r) {
		t.Fatal("fix run end did not wake the probe loop")
	}
	if got := keys(r.takeProbeRequests()); !slices.Equal(got, []string{"infrastructure"}) {
		t.Fatalf("requested = %v", got)
	}
	// A run the watchdog closes as unreported counts too.
	r.probeAfterRun(model.AgentRun{ProjectSlug: "other", TicketKey: "OTH-2", AssumedRole: "worker"})
	if got := keys(r.takeProbeRequests()); !slices.Equal(got, []string{"other"}) {
		t.Fatalf("requested after abandon = %v", got)
	}
}

func TestProbePRsOnlyRequestedProjects(t *testing.T) {
	var ghCalls int
	var reported []string
	r := &Runner{
		cfg: config.Config{PRProbeInterval: 10 * time.Minute},
		ghFn: func(_ context.Context, args ...string) ([]byte, error) {
			if args[0] == "pr" { // the PR list; the stack read is a second call
				ghCalls++
			}
			return []byte("[]"), nil
		},
	}
	r.apiPostFn = func(_ context.Context, path string, payload any, dst any) (int, error) {
		var resp any
		switch path {
		case "/v1/runner/prs/targets":
			resp = map[string]any{"projects": []model.PRProbeProject{
				{Slug: "infrastructure", RepoURL: "https://github.com/ShamrockSystems/infrastructure.git", BaseBranch: "main",
					Targets: []model.PRProbeTarget{{Key: "INFRA-1", PRURL: "https://github.com/ShamrockSystems/infrastructure/pull/1"}}},
				{Slug: "other", RepoURL: "https://github.com/Example/Other.git", BaseBranch: "main",
					Targets: []model.PRProbeTarget{{Key: "OTH-1", PRURL: "https://github.com/Example/Other/pull/1"}}},
			}}
		case "/v1/runner/prs/arm-targets":
			resp = map[string]any{"projects": []model.ArmTargetProject{}}
		case "/v1/runner/stacks/link-targets":
			resp = map[string]any{"projects": []model.StackLinkTargetProject{}}
		case "/v1/runner/prs":
			reported = append(reported, payload.(model.PRReport).Project)
			resp = map[string]any{"recorded": 0}
		default:
			t.Errorf("unexpected API call %s", path)
			return 404, errors.New("unexpected path")
		}
		raw, _ := json.Marshal(resp)
		if dst == nil {
			return 200, nil
		}
		return 200, json.Unmarshal(raw, dst)
	}

	r.probePRs(context.Background(), map[string]bool{"other": true})
	if ghCalls != 1 || !slices.Equal(reported, []string{"other"}) {
		t.Fatalf("requested probe: gh calls=%d reported=%v, want only other", ghCalls, reported)
	}
	reported, ghCalls = nil, 0
	r.probePRs(context.Background(), nil)
	if ghCalls != 2 || !slices.Equal(reported, []string{"infrastructure", "other"}) {
		t.Fatalf("full probe: gh calls=%d reported=%v", ghCalls, reported)
	}
}

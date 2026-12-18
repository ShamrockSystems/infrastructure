package store

// Arm-target guardrails (INFRA-126): pure checks shared by the arm-targets
// list and the arm report, without a database. The same rules as
// orchestration/conflicts.go's no-stacks/agent-author checks.

import (
	"strings"
	"testing"

	"shamrock.systems/projects/internal/model"
)

func TestCheckArmTarget(t *testing.T) {
	const (
		prURL  = "https://github.com/ShamrockSystems/infrastructure/pull/126"
		head   = "1111111111111111111111111111111111111111"
		base   = "main"
		review = "2222222222222222222222222222222222222222"
	)
	validTicket := func() model.Ticket {
		return model.Ticket{
			Key:    "INFRA-126",
			Status: model.StatusInReview,
			PRURL:  prURL + "/files",
			Labels: []string{labelReviewApproved},
		}
	}
	validPR := func() model.PullRequest {
		return model.PullRequest{
			PRURL:      prURL,
			TicketID:   "t1",
			Number:     126,
			HeadRef:    "agent/infra-126",
			HeadSHA:    head,
			BaseRef:    base,
			Author:     "app/shamrock-agents",
			Mergeable:  model.MergeableMergeable,
			QueueState: "",
		}
	}
	if err := CheckArmTarget(validTicket(), base, ptr(validPR()), head); err != nil {
		t.Fatalf("valid target refused: %v", err)
	}
	// Empty/omitted base branch means main, like conflicts.go.
	if err := CheckArmTarget(validTicket(), "", ptr(validPR()), head); err != nil {
		t.Fatalf("default base refused: %v", err)
	}

	cases := []struct {
		name string
		mut  func(*model.Ticket, *model.PullRequest, *string)
		want string
	}{
		{"not in review", func(tk *model.Ticket, _ *model.PullRequest, _ *string) { tk.Status = model.StatusReady }, "not in_review"},
		{"no PR", func(tk *model.Ticket, _ *model.PullRequest, _ *string) { tk.PRURL = "" }, "no pull request"},
		{"no review-approved", func(tk *model.Ticket, _ *model.PullRequest, _ *string) { tk.Labels = []string{"changes-requested"} }, "review-approved"},
		{"merge conflict label", func(tk *model.Ticket, _ *model.PullRequest, _ *string) {
			tk.Labels = append(tk.Labels, model.LabelMergeConflict)
		}, "merge-conflict"},
		{"manual label", func(tk *model.Ticket, _ *model.PullRequest, _ *string) {
			tk.Labels = append(tk.Labels, model.LabelMergeConflictManual)
		}, "merge-conflict-manual"},
		{"queue failed label", func(tk *model.Ticket, _ *model.PullRequest, _ *string) {
			tk.Labels = append(tk.Labels, model.LabelQueueFailed)
		}, "queue-failed"},
		{"no probed PR", func(_ *model.Ticket, _ *model.PullRequest, _ *string) {}, "not been probed"},
		{"another PR", func(_ *model.Ticket, pr *model.PullRequest, _ *string) { pr.PRURL = "https://github.com/o/r/pull/9" }, "recorded PR"},
		{"draft", func(_ *model.Ticket, pr *model.PullRequest, _ *string) { pr.Draft = true }, "draft"},
		{"cross repo", func(_ *model.Ticket, pr *model.PullRequest, _ *string) { pr.CrossRepo = true }, "another repository"},
		{"foreign author", func(_ *model.Ticket, pr *model.PullRequest, _ *string) { pr.Author = "octocat" }, "not app/shamrock-agents"},
		{"wrong base", func(_ *model.Ticket, pr *model.PullRequest, _ *string) { pr.BaseRef = "release" }, "base branch"},
		{"native stack bottom layer", func(_ *model.Ticket, pr *model.PullRequest, _ *string) {
			pr.Stack = &model.PRStack{Number: 223, Position: 1, Size: 3, BaseRef: "main"}
		}, "layer 1 of stack #223"},
		{"ejected head", func(_ *model.Ticket, pr *model.PullRequest, _ *string) { pr.QueueState = queueStateEjected }, "ejected"},
		{"missing reviewed head", func(_ *model.Ticket, _ *model.PullRequest, r *string) { *r = "" }, "no recorded reviewed head"},
		{"head moved", func(_ *model.Ticket, _ *model.PullRequest, r *string) {
			*r = "3333333333333333333333333333333333333333"
		}, "not the reviewed head"},
		{"missing PR head", func(_ *model.Ticket, pr *model.PullRequest, _ *string) { pr.HeadSHA = "" }, "no number or head"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tk, pr, reviewed := validTicket(), validPR(), head
			tc.mut(&tk, &pr, &reviewed)
			var got *model.PullRequest
			if tc.name != "no probed PR" {
				got = &pr
			}
			if err := CheckArmTarget(tk, base, got, reviewed); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("CheckArmTarget = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestCheckArmTargetAuthorCaseAndAppPrefix(t *testing.T) {
	tk := model.Ticket{Key: "X-1", Status: model.StatusInReview, PRURL: "https://github.com/o/r/pull/1", Labels: []string{labelReviewApproved}}
	pr := model.PullRequest{PRURL: "https://github.com/o/r/pull/1", Number: 1, HeadSHA: "h", BaseRef: "main", Author: "APP/Shamrock-Agents"}
	if err := CheckArmTarget(tk, "main", &pr, "h"); err != nil {
		t.Fatalf("case-insensitive app author refused: %v", err)
	}
}

func ptr(pr model.PullRequest) *model.PullRequest { return &pr }

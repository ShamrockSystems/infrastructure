package orchestration

// Delta review context for dispatch_review (INFRA-70-D): when the ticket's
// last work run (a pr_opened worker or a conflict-fix run) is newer than its
// last review, the next review is a delta re-review with the previous
// review's summary and the reviewed head, so ReviewPrompt can ask for the
// git range-diff against the new head.

import (
	"context"
	"errors"
	"time"

	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

// ReviewHistory is the slice of the store DeltaReviewFor reads.
type ReviewHistory interface {
	LastRunAt(ctx context.Context, ticketID, role string) (*time.Time, error)
	LastWorkEndedAt(ctx context.Context, ticketID string) (*time.Time, error)
	LastReviewerRun(ctx context.Context, ticketID string) (model.AgentRun, error)
}

// DeltaReviewFor returns the delta context when ticket t needs a delta
// re-review: a pr_opened worker or conflict-fix run ended after its last
// reviewer run. It returns nil, false when there is no delta (never reviewed,
// or reviewed since the last work). pr may be nil when the ticket's PR has
// not been probed.
func DeltaReviewFor(ctx context.Context, st ReviewHistory, t model.Ticket, pr *model.PullRequest) (*DeltaReview, bool, error) {
	if t.ID == "" {
		return nil, false, nil
	}
	lastReview, err := st.LastRunAt(ctx, t.ID, "reviewer")
	if err != nil {
		return nil, false, err
	}
	if lastReview == nil {
		return nil, false, nil
	}
	lastWork, err := st.LastWorkEndedAt(ctx, t.ID)
	if err != nil {
		return nil, false, err
	}
	if lastWork == nil || !lastWork.After(*lastReview) {
		return nil, false, nil
	}
	d := &DeltaReview{}
	review, err := st.LastReviewerRun(ctx, t.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, false, err
	}
	if err == nil {
		d.PreviousReview = review.OutcomeSummary
		d.ReviewedHead = review.ReviewHeadSHA
	}
	if pr != nil {
		d.NewHead = pr.HeadSHA
		if d.ReviewedHead == "" && pr.LastAttemptHead != "" && pr.LastAttemptHead != pr.HeadSHA {
			d.ReviewedHead = pr.LastAttemptHead
		}
	}
	return d, true, nil
}

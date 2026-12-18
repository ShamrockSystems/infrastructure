package model

// Clarifications (INFRA-61): a run asks the operator a question with optional
// options, posts it to the ticket thread, and parks on a wait for the answer.
// The record keeps the structured questions/options and the operator's
// answers so the web UI and Discord can present an interactive answering
// flow instead of relying on free text. It is only the operator's answer;
// answering a clarification never approves, merges, enqueues or arms
// anything.

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// MaxClarificationQuestions is the MCP tool's and Discord modal's limit.
	MaxClarificationQuestions = 5
	// MaxClarificationOptions bounds a question's presented choices.
	MaxClarificationOptions = 10

	ClarificationOpen      = "open"
	ClarificationAnswered  = "answered"
	ClarificationCancelled = "cancelled"
	ClarificationExpired   = "expired"
)

// ClarificationQuestion is one numbered question and the choices the
// operator may pick instead of typing an answer.
type ClarificationQuestion struct {
	ID       string   `json:"id"`
	Question string   `json:"question"`
	Options  []string `json:"options,omitempty"`
}

// ClarificationAnswer is the operator's answer to one question. QuestionID
// matches ClarificationQuestion.ID; Question is copied for display and
// wake-text rendering.
type ClarificationAnswer struct {
	QuestionID string `json:"question_id"`
	Question   string `json:"question,omitempty"`
	Answer     string `json:"answer"`
}

// Clarification is a row of clarifications joined with its ticket key and
// project slug.
type Clarification struct {
	ID                string                  `json:"id"`
	ProjectID         string                  `json:"project_id,omitempty"`
	ProjectSlug       string                  `json:"project_slug,omitempty"`
	TicketID          string                  `json:"ticket_id"`
	TicketKey         string                  `json:"ticket_key,omitempty"`
	RunID             string                  `json:"run_id,omitempty"`
	SubscriptionID    string                  `json:"subscription_id,omitempty"`
	MessageID         string                  `json:"message_id,omitempty"`
	Status            string                  `json:"status"`
	Questions         []ClarificationQuestion `json:"questions"`
	Answers           []ClarificationAnswer   `json:"answers,omitempty"`
	AnswerMD          string                  `json:"answer_md,omitempty"`
	AnswerMessageID   string                  `json:"answer_message_id,omitempty"`
	AnswerSource      string                  `json:"answer_source,omitempty"`
	CreatedBy         string                  `json:"created_by,omitempty"`
	CreatedAt         time.Time               `json:"created_at"`
	AnsweredAt        *time.Time              `json:"answered_at,omitempty"`
	AnsweredBy        string                  `json:"answered_by,omitempty"`
	AnsweredByDisplay string                  `json:"answered_by_display,omitempty"`
}

// NormalizeClarificationQuestions validates and trims questions, assigns
// stable ids (q1, q2, ...) when missing, and dedupes options.
func NormalizeClarificationQuestions(in []ClarificationQuestion) ([]ClarificationQuestion, error) {
	if len(in) == 0 || len(in) > MaxClarificationQuestions {
		return nil, fmt.Errorf("give 1 to %d questions", MaxClarificationQuestions)
	}
	out := make([]ClarificationQuestion, 0, len(in))
	seenIDs := map[string]bool{}
	for i, q := range in {
		q.Question = strings.TrimSpace(q.Question)
		if q.Question == "" {
			return nil, fmt.Errorf("question %d is empty", i+1)
		}
		q.ID = strings.TrimSpace(q.ID)
		if q.ID == "" {
			q.ID = fmt.Sprintf("q%d", i+1)
		}
		if seenIDs[q.ID] {
			return nil, fmt.Errorf("duplicate question id %q", q.ID)
		}
		seenIDs[q.ID] = true
		opts := make([]string, 0, len(q.Options))
		seenOpts := map[string]bool{}
		for _, raw := range q.Options {
			opt := strings.TrimSpace(raw)
			if opt == "" {
				continue
			}
			key := strings.ToLower(opt)
			if seenOpts[key] {
				continue
			}
			seenOpts[key] = true
			opts = append(opts, opt)
		}
		if len(opts) > MaxClarificationOptions {
			return nil, fmt.Errorf("question %d has %d options; at most %d are supported", i+1, len(opts), MaxClarificationOptions)
		}
		q.Options = opts
		out = append(out, q)
	}
	return out, nil
}

// NormalizeClarificationAnswers matches answers to questions by question_id
// (or position when every question_id is empty), requires every question to
// be answered, canonicalises a typed option to the presented option text,
// and returns answers in question order.
func NormalizeClarificationAnswers(qs []ClarificationQuestion, in []ClarificationAnswer) ([]ClarificationAnswer, error) {
	if len(qs) == 0 {
		return nil, errors.New("clarification has no questions")
	}
	positional := true
	for _, a := range in {
		if strings.TrimSpace(a.QuestionID) != "" {
			positional = false
			break
		}
	}
	byID := make(map[string]ClarificationAnswer, len(in))
	for i, a := range in {
		id := strings.TrimSpace(a.QuestionID)
		if id == "" && positional && i < len(qs) {
			id = qs[i].ID
		}
		if id == "" {
			return nil, fmt.Errorf("answer %d has no question_id", i+1)
		}
		if _, dup := byID[id]; dup {
			return nil, fmt.Errorf("question %q was answered twice", id)
		}
		byID[id] = a
	}
	out := make([]ClarificationAnswer, 0, len(qs))
	for _, q := range qs {
		a, ok := byID[q.ID]
		if !ok {
			return nil, fmt.Errorf("question %q is unanswered", q.ID)
		}
		treated := strings.TrimSpace(a.Answer)
		if treated == "" {
			return nil, fmt.Errorf("question %q is unanswered", q.ID)
		}
		for _, opt := range q.Options {
			if strings.EqualFold(treated, opt) {
				treated = opt
				break
			}
		}
		out = append(out, ClarificationAnswer{
			QuestionID: q.ID,
			Question:   q.Question,
			Answer:     treated,
		})
	}
	for id := range byID {
		found := false
		for _, q := range qs {
			if q.ID == id {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("unknown question %q", id)
		}
	}
	return out, nil
}

// RenderClarificationQuestionLines formats the numbered questions and their
// options for the ticket thread message and Discord modal fallbacks.
func RenderClarificationQuestionLines(qs []ClarificationQuestion) string {
	var b strings.Builder
	for i, q := range qs {
		fmt.Fprintf(&b, "%d. %s\n", i+1, q.Question)
		if len(q.Options) > 0 {
			b.WriteString("   Options:\n")
			for _, opt := range q.Options {
				fmt.Fprintf(&b, "   - %s\n", opt)
			}
		}
	}
	return b.String()
}

// RenderClarificationMessage is the ticket-thread message posted by
// request_clarification. parked says whether a run is waiting on the answer.
func RenderClarificationMessage(ticketKey string, qs []ClarificationQuestion, parked bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Questions about %s** before any work starts:\n", ticketKey)
	b.WriteString(RenderClarificationQuestionLines(qs))
	if parked {
		b.WriteString("Answer with the Answer button here or in the Projects web UI; the waiting run wakes with your answer.\n")
	} else {
		b.WriteString("Reply in this thread; the next orchestrator pass folds the answers into the ticket.\n")
	}
	return b.String()
}

// FormatClarificationAnswer builds the operator-visible answer message (and
// answer_md stored on the clarification) from normalised answers.
func FormatClarificationAnswer(ticketKey string, answers []ClarificationAnswer) string {
	var b strings.Builder
	fmt.Fprintf(&b, "**Answers about %s**\n", ticketKey)
	for i, a := range answers {
		answer := strings.ReplaceAll(strings.TrimSpace(a.Answer), "\n", "\n   ")
		if strings.TrimSpace(a.Question) != "" {
			fmt.Fprintf(&b, "%d. %s\n   **Answer:** %s\n", i+1, strings.TrimSpace(a.Question), answer)
		} else {
			fmt.Fprintf(&b, "%d. %s\n", i+1, answer)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

package model

import (
	"strings"
	"testing"
)

func TestNormalizeClarificationQuestions(t *testing.T) {
	got, err := NormalizeClarificationQuestions([]ClarificationQuestion{
		{Question: " Which approach? ", Options: []string{" API", "worker", "api", ""}},
		{ID: "custom", Question: "Anything else?", Options: []string{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "q1" || got[0].Question != "Which approach?" || got[1].ID != "custom" {
		t.Fatalf("normalized questions = %+v", got)
	}
	if len(got[0].Options) != 2 || got[0].Options[0] != "API" || got[0].Options[1] != "worker" {
		t.Fatalf("normalized options = %#v", got[0].Options)
	}
	if len(got[1].Options) != 0 {
		t.Fatalf("empty options = %#v", got[1].Options)
	}
	if _, err := NormalizeClarificationQuestions(nil); err == nil {
		t.Fatal("accepted zero questions")
	}
	if _, err := NormalizeClarificationQuestions([]ClarificationQuestion{{Question: "ok"}, {Question: ""}}); err == nil {
		t.Fatal("accepted an empty question")
	}
	tooMany := make([]string, MaxClarificationOptions+1)
	for i := range tooMany {
		tooMany[i] = string(rune('a' + i))
	}
	if _, err := NormalizeClarificationQuestions([]ClarificationQuestion{{Question: "q", Options: tooMany}}); err == nil {
		t.Fatal("accepted too many options")
	}
}

func TestNormalizeClarificationAnswers(t *testing.T) {
	qs := []ClarificationQuestion{
		{ID: "q1", Question: "Which host?", Options: []string{"greennet", "hellebore0"}},
		{ID: "q2", Question: "Why?"},
	}
	// Positional answers when question_id is empty, and an option matched
	// case-insensitively canonicalises to the presented choice.
	got, err := NormalizeClarificationAnswers(qs, []ClarificationAnswer{
		{Answer: "GreenNet"},
		{Answer: " because it routes home "},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].QuestionID != "q1" || got[0].Question != "Which host?" || got[0].Answer != "greennet" || got[1].Answer != "because it routes home" {
		t.Fatalf("positional answers = %+v", got)
	}
	got, err = NormalizeClarificationAnswers(qs, []ClarificationAnswer{
		{QuestionID: "q2", Answer: "custom reason"},
		{QuestionID: "q1", Answer: "hellebore0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Answer != "hellebore0" || got[1].Answer != "custom reason" {
		t.Fatalf("id answers out of order = %+v", got)
	}
	if _, err := NormalizeClarificationAnswers(qs, []ClarificationAnswer{{QuestionID: "q1", Answer: "x"}}); err == nil || !strings.Contains(err.Error(), "unanswered") {
		t.Fatalf("missing answer error = %v", err)
	}
	if _, err := NormalizeClarificationAnswers(qs, []ClarificationAnswer{
		{QuestionID: "q1", Answer: "x"}, {QuestionID: "q2", Answer: " "},
	}); err == nil {
		t.Fatal("accepted an empty answer")
	}
	if _, err := NormalizeClarificationAnswers(qs, []ClarificationAnswer{
		{QuestionID: "q1", Answer: "x"}, {QuestionID: "q2", Answer: "y"}, {QuestionID: "q3", Answer: "z"},
	}); err == nil || !strings.Contains(err.Error(), "unknown question") {
		t.Fatalf("unknown question error = %v", err)
	}
	if _, err := NormalizeClarificationAnswers(qs, []ClarificationAnswer{
		{QuestionID: "q1", Answer: "x"}, {QuestionID: "q1", Answer: "y"}, {QuestionID: "q2", Answer: "z"},
	}); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("duplicate answer error = %v", err)
	}
}

func TestRenderClarification(t *testing.T) {
	qs := []ClarificationQuestion{
		{ID: "q1", Question: "Which host?", Options: []string{"greennet", "hellebore0"}},
		{ID: "q2", Question: "Why?"},
	}
	msg := RenderClarificationMessage("INFRA-61", qs, true)
	for _, want := range []string{
		"Questions about INFRA-61",
		"1. Which host?",
		"- greennet",
		"- hellebore0",
		"2. Why?",
		"Answer button",
		"Projects web UI",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("question message lacks %q:\n%s", want, msg)
		}
	}
	unparked := RenderClarificationMessage("INFRA-61", qs, false)
	if !strings.Contains(unparked, "next orchestrator pass") {
		t.Fatalf("unparked message = %s", unparked)
	}
	answer := FormatClarificationAnswer("INFRA-61", []ClarificationAnswer{
		{QuestionID: "q1", Question: "Which host?", Answer: "greennet"},
		{QuestionID: "q2", Question: "Why?", Answer: "line one\nline two"},
	})
	for _, want := range []string{
		"**Answers about INFRA-61**",
		"1. Which host?",
		"**Answer:** greennet",
		"2. Why?",
		"**Answer:** line one\n   line two",
	} {
		if !strings.Contains(answer, want) {
			t.Fatalf("answer message lacks %q:\n%s", want, answer)
		}
	}
}

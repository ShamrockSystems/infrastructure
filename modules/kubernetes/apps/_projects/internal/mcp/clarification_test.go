package mcp

import (
	"strings"
	"testing"
)

func TestParseClarificationQuestions(t *testing.T) {
	qs, err := parseClarificationQuestions([]any{
		"plain string question",
		map[string]any{"question": "with options", "options": []any{"one", "two"}},
		map[string]any{"text": "text alias", "options": []string{"only"}},
		map[string]any{"question": "string option", "options": "single"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(qs) != 4 {
		t.Fatalf("questions = %+v", qs)
	}
	if qs[0].Question != "plain string question" || len(qs[0].Options) != 0 || qs[0].ID != "q1" {
		t.Fatalf("plain question = %+v", qs[0])
	}
	if qs[1].Question != "with options" || len(qs[1].Options) != 2 || qs[1].Options[0] != "one" || qs[1].Options[1] != "two" {
		t.Fatalf("options question = %+v", qs[1])
	}
	if qs[2].Question != "text alias" || len(qs[2].Options) != 1 || qs[2].Options[0] != "only" {
		t.Fatalf("text alias question = %+v", qs[2])
	}
	if qs[3].Question != "string option" || len(qs[3].Options) != 1 || qs[3].Options[0] != "single" {
		t.Fatalf("string option question = %+v", qs[3])
	}
}

func TestParseClarificationQuestionsErrors(t *testing.T) {
	cases := []struct {
		name string
		in   []any
		want string
	}{
		{"empty", nil, "1 to 5"},
		{"too many", []any{"1", "2", "3", "4", "5", "6"}, "1 to 5"},
		{"non-string option", []any{map[string]any{"question": "q", "options": []any{3}}}, "options must be strings"},
		{"bad option type", []any{map[string]any{"question": "q", "options": map[string]any{}}}, "options must be"},
		{"empty object", []any{map[string]any{"options": []any{"x"}}}, "non-empty"},
		{"wrong item", []any{42}, "string or an object"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseClarificationQuestions(tc.in); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

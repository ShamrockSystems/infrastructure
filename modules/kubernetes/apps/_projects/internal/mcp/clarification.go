package mcp

// request_clarification's question input (INFRA-61). Each entry may be a
// plain string (the original shape) or an object carrying a question and
// optional options for the operator to pick from. The tool schema admits
// both through []any, and this parser turns them into the stored
// model.ClarificationQuestion shape.

import (
	"fmt"
	"strings"

	"shamrock.systems/projects/internal/model"
)

func parseClarificationQuestions(raw []any) ([]model.ClarificationQuestion, error) {
	qs := make([]model.ClarificationQuestion, 0, len(raw))
	for i, item := range raw {
		switch v := item.(type) {
		case string:
			qs = append(qs, model.ClarificationQuestion{Question: v})
		case map[string]any:
			text, _ := v["question"].(string)
			if strings.TrimSpace(text) == "" {
				text, _ = v["text"].(string)
			}
			if strings.TrimSpace(text) == "" {
				return nil, fmt.Errorf("question %d needs a non-empty \"question\" string", i+1)
			}
			var options []string
			if ov, ok := v["options"]; ok && ov != nil {
				switch opts := ov.(type) {
				case []any:
					for _, o := range opts {
						s, ok := o.(string)
						if !ok {
							return nil, fmt.Errorf("question %d options must be strings", i+1)
						}
						options = append(options, s)
					}
				case []string:
					options = append(options, opts...)
				case string:
					options = append(options, opts)
				default:
					return nil, fmt.Errorf("question %d options must be an array of strings", i+1)
				}
			}
			qs = append(qs, model.ClarificationQuestion{Question: text, Options: options})
		default:
			return nil, fmt.Errorf("question %d must be a string or an object with question and options", i+1)
		}
	}
	return model.NormalizeClarificationQuestions(qs)
}

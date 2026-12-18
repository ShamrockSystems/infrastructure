package model

import (
	"reflect"
	"strings"
	"testing"
)

func TestNormalizeEventRules(t *testing.T) {
	got, err := NormalizeEventRules([]string{" review_on_in_review ", "", "review_on_in_review"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{EventRuleReviewOnInReview}; !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeEventRules = %#v, want %#v", got, want)
	}
	empty, err := NormalizeEventRules(nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("NormalizeEventRules(nil) = %#v, %v; want non-nil empty", empty, err)
	}
	if _, err := NormalizeEventRules([]string{"no_such_rule"}); err == nil || !strings.Contains(err.Error(), "no_such_rule") {
		t.Fatalf("unknown rule error = %v", err)
	}
}

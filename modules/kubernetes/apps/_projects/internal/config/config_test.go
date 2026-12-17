package config

import (
	"testing"
	"time"
)

func TestEventRetentionFromEnv(t *testing.T) {
	cases := []struct {
		env  string
		want time.Duration
	}{
		{"", 30 * 24 * time.Hour},
		{"12h", 12 * time.Hour},
		{"7d", 7 * 24 * time.Hour},
		{"14", 14 * 24 * time.Hour},
		{"nonsense", 30 * 24 * time.Hour},
		{"-1d", 30 * 24 * time.Hour},
	}
	for _, tc := range cases {
		t.Setenv("PROJECTS_EVENT_RETENTION", tc.env)
		if got := EventRetentionFromEnv(); got != tc.want {
			t.Errorf("EventRetentionFromEnv(%q) = %v, want %v", tc.env, got, tc.want)
		}
	}
}

package usage

import (
	"os"
	"testing"
)

// Probes the real subscriptions when PROJECTS_LIVE_USAGE=1 (on herdr).
func TestLiveProbes(t *testing.T) {
	if os.Getenv("PROJECTS_LIVE_USAGE") == "" {
		t.Skip("PROJECTS_LIVE_USAGE not set")
	}
	for _, u := range NewProber(os.Getenv("HOME")).All(t.Context()) {
		t.Logf("%s: err=%q", u.Provider, u.Error)
		for _, w := range u.Windows {
			t.Logf("  %-8s %5.1f%% used, resets %v, limited=%v", w.Name, w.UsedPct, w.ResetsAt, w.Limited)
		}
	}
}

func TestParseAgy(t *testing.T) {
	raw := `{"conversation_id":"","status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.5650254487991333,"reset_time":"2026-12-22T21:09:07Z"},{"id":"gemini-5h","window":"5h","remaining_fraction":1,"reset_time":"2026-12-17T00:18:49Z"}]}]}}}`
	ws, err := ParseAgy([]byte(raw))
	if err != nil || len(ws) != 2 || ws[0].Name != "5h" || ws[0].UsedPct != 0 || ws[1].UsedPct < 43 || ws[1].UsedPct > 44 {
		t.Fatalf("ParseAgy = %+v, %v", ws, err)
	}
}

func TestParseClaude(t *testing.T) {
	locked := "limit"
	ws := ParseClaude(&claudeWindow{Utilization: 8, UtilizationPrecise: 7.3, ResetsAt: "2026-12-17T00:09:59.962052+00:00"}, &claudeWindow{Utilization: 48, LockedReason: &locked})
	if len(ws) != 2 || ws[0].UsedPct != 7.3 || ws[0].ResetsAt == nil || !ws[1].Limited {
		t.Fatalf("ParseClaude = %+v", ws)
	}
}

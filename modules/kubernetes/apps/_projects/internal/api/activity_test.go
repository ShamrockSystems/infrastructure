package api

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/model"
)

// prepareActivity is the server's ingest rule: redact free text, clamp the
// schema's size caps, and make children/recent non-null arrays.
func TestPrepareActivity(t *testing.T) {
	at := time.Date(2026, 12, 17, 1, 20, 0, 0, time.UTC)
	var recent []model.ActivityRecent
	for i := 0; i < 25; i++ {
		recent = append(recent, model.ActivityRecent{
			At: at, Kind: model.RecentTool, Tool: "bash", Summary: fmt.Sprintf("n%d", i), OK: true,
		})
	}
	a := model.RunActivity{
		V:          1,
		ObservedAt: at,
		State:      model.ActivityWorking,
		StatusMsg:  "token=ghp_abcdefghijklmnopqrstuvwxyz0123 " + strings.Repeat("s", 250),
		Current:    model.ActivityCurrent{Kind: model.CurrentTool, Tool: "bash", Summary: "https://user:sup3rs3cret@db.example.com/x"},
		Children:   nil,
		Recent:     recent,
		LastText:   "sk-abcdefghijklmnopqrstuvwx " + strings.Repeat("l", 450),
	}
	prepareActivity(&a)
	if len([]rune(a.StatusMsg)) > 200 || len([]rune(a.LastText)) > 400 {
		t.Fatalf("caps not applied: status=%d last=%d", len([]rune(a.StatusMsg)), len([]rune(a.LastText)))
	}
	if len(a.Recent) != 20 || a.Recent[0].Summary != "n5" || a.Recent[19].Summary != "n24" {
		t.Fatalf("recent ring buffer: len=%d first=%q last=%q", len(a.Recent), a.Recent[0].Summary, a.Recent[len(a.Recent)-1].Summary)
	}
	if a.Children == nil || a.Recent == nil {
		t.Fatal("children/recent must be arrays, not null")
	}
	flat := a.StatusMsg + a.Current.Summary + a.LastText
	for _, leak := range []string{"ghp_abcdefghijklmnopqrstuvwxyz0123", "sup3rs3cret", "sk-abcdefghijklmnopqrstuvwx"} {
		if strings.Contains(flat, leak) {
			t.Fatalf("ingest redaction leaked %q:\n%s", leak, flat)
		}
	}
}

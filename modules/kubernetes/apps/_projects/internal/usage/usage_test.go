package usage

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/catalog"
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

func TestParseCommandCode(t *testing.T) {
	// Seconds, milliseconds and ISO reset times; used/cap as percentages.
	raw := `{"credits":{"monthlyCredits":12.5},"windowLimits":{"fiveHour":{"used":30,"cap":120,"resetAt":1797465600},"weekly":{"used":3,"cap":4,"resetAt":1797984000000}}}`
	ws, err := ParseCommandCode([]byte(raw))
	if err != nil || len(ws) != 2 || ws[0].Name != "5h" || ws[0].UsedPct != 25 || ws[1].Name != "weekly" || ws[1].UsedPct != 75 || ws[0].Limited {
		t.Fatalf("ParseCommandCode = %+v, %v", ws, err)
	}
	if ws[0].ResetsAt == nil || !ws[0].ResetsAt.Equal(time.Unix(1797465600, 0)) {
		t.Fatalf("seconds reset = %v", ws[0].ResetsAt)
	}
	if ws[1].ResetsAt == nil || !ws[1].ResetsAt.Equal(time.UnixMilli(1797984000000)) {
		t.Fatalf("milliseconds reset = %v", ws[1].ResetsAt)
	}
	for in, want := range map[string]*time.Time{
		`"2026-12-18T05:00:00Z"`:      ptr(time.Date(2026, 12, 18, 5, 0, 0, 0, time.UTC)),
		`"2026-12-18T05:00:00.5Z"`:    ptr(time.Date(2026, 12, 18, 5, 0, 0, 5e8, time.UTC)),
		`"1797465600"`:                ptr(time.Unix(1797465600, 0).UTC()),
		`"1797465600000"`:             ptr(time.Unix(1797465600, 0).UTC()),
		`null`:                        nil,
		`""`:                          nil,
		`"soon"`:                      nil,
		`0`:                           nil,
		`-5`:                          nil,
		`{"at":1}`:                    nil,
		`"2026-12-18 05:00:00 +0000"`: nil,
	} {
		got := parseResetAt(json.RawMessage(in))
		if (got == nil) != (want == nil) || got != nil && !got.Equal(*want) {
			t.Errorf("parseResetAt(%s) = %v, want %v", in, got, want)
		}
	}
	if ws := mustCC(t, `{"windowLimits":{"fiveHour":{"used":0,"cap":0},"weekly":{"used":50,"cap":40}}}`); len(ws) != 1 || ws[0].Name != "weekly" || ws[0].UsedPct != 125 || !ws[0].Limited || ws[0].ResetsAt != nil {
		t.Fatalf("cap<=0 skipped, over cap limited: %+v", ws)
	}
	// Missing or malformed is an error (quota unknown), never zero use.
	for _, bad := range []string{
		``, `not json`, `[]`, `{}`, `{"credits":{"monthlyCredits":5}}`,
		`{"windowLimits":null}`, `{"windowLimits":{}}`,
		`{"windowLimits":{"fiveHour":{"used":0,"cap":0},"weekly":{"used":1,"cap":-1}}}`,
		`{"windowLimits":{"fiveHour":{"cap":100},"weekly":{"used":1}}}`,
		`{"windowLimits":{"fiveHour":{"used":"10","cap":100}}}`,
	} {
		if ws, err := ParseCommandCode([]byte(bad)); err == nil || ws != nil {
			t.Errorf("ParseCommandCode(%q) = %+v, %v; want error", bad, ws, err)
		}
	}
}

func TestParseCommandCodeUsageMonthly(t *testing.T) {
	const model = "deepseek/deepseek-v4.1-flash"
	const periodEnd = "2027-01-17T23:02:55.000Z"
	wantReset := time.Date(2027, 1, 17, 23, 2, 55, 0, time.UTC)
	credits := `{"credits":{"monthlyCredits":60,"purchasedCredits":15,"freeCredits":5},"windowLimits":{"fiveHour":{"used":1,"cap":4,"resetAt":1797465600},"weekly":{"used":2,"cap":10,"resetAt":1797984000000}}}`
	summary := `{"totalMonthlyCredits":10,"totalPurchasedCredits":3,"totalFreeCredits":2,"totalCredits":15,"periodBasis":"billing-period"}`
	subscription := `{"data":{"planId":"individual-goat","currentPeriodStart":"2026-12-17T23:02:55.000Z","currentPeriodEnd":"` + periodEnd + `"}}`

	ws, err := ParseCommandCodeUsage([]byte(credits), []byte(summary), []byte(subscription), model)
	if err != nil {
		t.Fatalf("ParseCommandCodeUsage: %v", err)
	}
	if len(ws) != 3 || ws[0].Name != "5h" || ws[0].UsedPct != 25 || ws[1].Name != "weekly" || ws[1].UsedPct != 20 {
		t.Fatalf("5h/weekly changed: %+v", ws)
	}
	m := ws[2]
	// Mapped pools: remaining 60+15+5=80, spent 10+3+2=15, cap=95, used=15.789%.
	if m.Name != "monthly" || !almostEqual(m.UsedPct, 100*15.0/95.0) || m.Limited || m.ResetsAt == nil || !m.ResetsAt.Equal(wantReset) {
		t.Fatalf("monthly window = %+v", m)
	}

	// MOAT/purchased and free credits count without a monthly plan grant, so a
	// model metered against them still reports a real used percentage.
	ws, err = ParseCommandCodeUsage(
		[]byte(`{"credits":{"monthlyCredits":0,"purchasedCredits":20,"freeCredits":5}}`),
		[]byte(`{"totalMonthlyCredits":0,"totalPurchasedCredits":5,"totalFreeCredits":5}`),
		[]byte(subscription),
		model,
	)
	if err != nil || len(ws) != 1 || ws[0].Name != "monthly" || !almostEqual(ws[0].UsedPct, 100*10.0/35.0) || ws[0].Limited {
		t.Fatalf("MOAT/free monthly = %+v, %v", ws, err)
	}

	// Absent or zero cap is skipped; malformed/missing summary or subscription
	// leaves 5h/weekly untouched.
	for _, tc := range []struct {
		name, credits, summary, sub string
		wantWindows                 int
	}{
		{"zero cap", `{"credits":{"monthlyCredits":0,"purchasedCredits":0,"freeCredits":0},"windowLimits":{"fiveHour":{"used":1,"cap":4}}}`, `{"totalMonthlyCredits":0,"totalPurchasedCredits":0,"totalFreeCredits":0}`, subscription, 1},
		{"no credits fields", `{"windowLimits":{"fiveHour":{"used":1,"cap":4}}}`, `{"totalMonthlyCredits":5}`, subscription, 1},
		{"nil summary", credits, ``, subscription, 2},
		{"malformed summary", credits, `not json`, subscription, 2},
		{"malformed subscription", credits, summary, `not json`, 3},
	} {
		ws, err := ParseCommandCodeUsage([]byte(tc.credits), []byte(tc.summary), []byte(tc.sub), model)
		if err != nil || len(ws) != tc.wantWindows {
			t.Errorf("%s: ws=%+v err=%v, want %d windows", tc.name, ws, err, tc.wantWindows)
			continue
		}
		if tc.name == "malformed subscription" && (ws[2].Name != "monthly" || ws[2].ResetsAt != nil) {
			t.Errorf("%s: monthly reset should be nil: %+v", tc.name, ws[2])
		}
	}

	// Exhausted monthly plan: zero remaining with spend gives cap=spend and 100%.
	ws, err = ParseCommandCodeUsage(
		[]byte(`{"windowLimits":{"fiveHour":{"used":0,"cap":4}},"credits":{"monthlyCredits":0,"purchasedCredits":0,"freeCredits":0}}`),
		[]byte(`{"totalMonthlyCredits":70,"totalPurchasedCredits":0,"totalFreeCredits":0}`),
		[]byte(subscription),
		model,
	)
	if err != nil || len(ws) != 2 || ws[1].Name != "monthly" || ws[1].UsedPct != 100 || !ws[1].Limited || ws[1].ResetsAt == nil || !ws[1].ResetsAt.Equal(wantReset) {
		t.Fatalf("exhausted monthly = %+v, %v", ws, err)
	}

	// Free models draw no credits; the mapping still tracks the account's monthly plan.
	if got := commandCodeCreditPoolsFor("deepseek/deepseek-v4.1-flash:free"); got != commandCodePoolMonthly {
		t.Fatalf("free model pools = %v", got)
	}
	if got := commandCodeCreditPoolsFor("commandcode/deepseek/deepseek-v4.1-flash:max"); got != commandCodePoolMonthly|commandCodePoolPurchased|commandCodePoolFree {
		t.Fatalf("deepseek model pools = %v", got)
	}
}

func almostEqual(a, b float64) bool {
	d := a - b
	return d > -1e-9 && d < 1e-9
}

func mustCC(t *testing.T, raw string) []catalog.Window {
	t.Helper()
	ws, err := ParseCommandCode([]byte(raw))
	if err != nil {
		t.Fatalf("ParseCommandCode(%s): %v", raw, err)
	}
	return ws
}

func ptr[T any](v T) *T { return &v }

func TestCommandCodeKey(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	missing := filepath.Join(dir, "missing.json")
	for _, c := range []struct{ body, want string }{
		{`{"commandcode":{"type":"oauth","access":"cc-oauth","refresh":"cc-oauth","expires":1}}`, "cc-oauth"},
		{`{"commandcode":{"type":"api","key":"cc-api","access":"no"}}`, "cc-api"},
		{`{"commandcode":{"key":"cc-untyped"}}`, "cc-untyped"},
		{`{"command-code":"cc-cli"}`, "cc-cli"},
		{`{"apiKey":" cc-legacy "}`, "cc-legacy"},
		{`{"commandcode":"$COMMAND_CODE_API_KEY"}`, ""},
		{`{"opencode-go":{"type":"api","key":"go-key"}}`, ""},
		{`{"commandcode":{"type":"oauth","access":""}}`, ""},
		{`not json`, ""},
	} {
		if got := commandCodeKey(write("auth.json", c.body), missing); got != c.want {
			t.Errorf("commandCodeKey(%s) = %q, want %q", c.body, got, c.want)
		}
	}
	// pi's auth.json first; ~/.commandcode/auth.json is the fallback.
	pi := write("pi.json", `{"opencode-go":{"type":"api","key":"go-key"}}`)
	cc := write("cc.json", `{"commandcode":{"type":"api","key":"cc-fallback"}}`)
	if got := commandCodeKey(pi, cc); got != "cc-fallback" {
		t.Errorf("fallback = %q", got)
	}
	if got := commandCodeKey(write("pi2.json", `{"commandcode":{"type":"oauth","access":"cc-pi"}}`), cc); got != "cc-pi" {
		t.Errorf("pi first = %q", got)
	}
}

// The probe: whoami's org id goes to credits, GETs only, the key as a
// bearer token; auth failure and a missing login are errors that quote
// neither key nor body.
func TestCommandCodeProbe(t *testing.T) {
	const key = "cc-secret-key-123"
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, `{"error":"invalid_token"}`, http.StatusUnauthorized)
			return
		}
		if status != http.StatusOK {
			http.Error(w, `{"error":"upgrade_required","token":"`+key+`"}`, status)
			return
		}
		switch r.URL.Path {
		case "/alpha/whoami":
			io.WriteString(w, `{"org":{"id":"org_1","login":"shamrock"},"user":{"userName":"me"}}`)
		case "/alpha/billing/credits":
			if r.URL.Query().Get("orgId") != "org_1" {
				http.Error(w, "no org", http.StatusBadRequest)
				return
			}
			io.WriteString(w, `{"credits":{"monthlyCredits":1},"windowLimits":{"fiveHour":{"used":1,"cap":4,"resetAt":"2026-12-18T05:00:00Z"},"weekly":{"used":2,"cap":10,"resetAt":1797465600}}}`)
		case "/alpha/billing/subscriptions":
			if r.URL.Query().Get("orgId") != "org_1" {
				http.Error(w, "no org", http.StatusBadRequest)
				return
			}
			io.WriteString(w, `{"success":true,"data":{"planId":"individual-goat","status":"active","currentPeriodStart":"2026-12-17T23:02:55.000Z","currentPeriodEnd":"2027-01-17T23:02:55.000Z"}}`)
		case "/alpha/usage/summary":
			if r.URL.Query().Get("orgId") != "org_1" || r.URL.Query().Get("since") != "2026-12-17T23:02:55.000Z" {
				http.Error(w, "bad query", http.StatusBadRequest)
				return
			}
			io.WriteString(w, `{"totalMonthlyCredits":3,"totalPurchasedCredits":0,"totalFreeCredits":0}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	p := NewProber(dir)
	p.CommandCodeURL = srv.URL
	p.HTTP = srv.Client()

	u := p.report("commandcode", p.CommandCode)
	if u.Error == "" || u.Windows != nil || !strings.Contains(u.Error, "no Command Code key") {
		t.Fatalf("no login: %+v", u)
	}
	os.MkdirAll(filepath.Join(dir, ".pi/agent"), 0o700)
	os.WriteFile(p.PiAuth, []byte(`{"commandcode":{"type":"oauth","access":"`+key+`"}}`), 0o600)
	ws, err := p.CommandCode()
	if err != nil || len(ws) != 3 || ws[0].UsedPct != 25 || ws[1].UsedPct != 20 || ws[0].ResetsAt == nil || ws[1].ResetsAt == nil {
		t.Fatalf("probe = %+v, %v", ws, err)
	}
	if ws[2].Name != "monthly" || ws[2].UsedPct != 75 || ws[2].Limited || ws[2].ResetsAt == nil || !ws[2].ResetsAt.Equal(time.Date(2027, 1, 17, 23, 2, 55, 0, time.UTC)) {
		t.Fatalf("monthly probe = %+v", ws[2])
	}
	status = http.StatusForbidden
	if _, err := p.CommandCode(); err == nil || err.Error() != "commandcode whoami: HTTP 403" {
		t.Fatalf("403: %v", err)
	}
	status = http.StatusOK
	os.WriteFile(p.PiAuth, []byte(`{"commandcode":{"type":"oauth","access":"revoked"}}`), 0o600)
	if _, err := p.CommandCode(); err == nil || strings.Contains(err.Error(), "revoked") || strings.Contains(err.Error(), "invalid_token") {
		t.Fatalf("401: %v", err)
	}
}

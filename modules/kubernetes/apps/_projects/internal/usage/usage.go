// Package usage probes how much of each subscription the agents have left,
// on herdr, where the logins live. Only percentages and reset times leave
// herdr (the runner posts them to the server); no credential does.
//
// The sources, each checked live on 2026-12-16:
//
//   - claude: GET https://api.anthropic.com/api/oauth/usage with Claude
//     Code's OAuth token (~/.claude/.credentials.json); what Claude Code's
//     /usage shows. Undocumented. The token is only read: refreshing it here
//     would race Claude Code's own refresh and could log it out, so an
//     expired token reports an error until Claude Code next refreshes it.
//   - antigravity: `agy --print /usage --output-format json`, which spends no
//     quota (the antigravity bridge for pi reads it the same way).
//   - opencode-go: GET https://opencode.ai/zen/go/v1/usage with the Go key
//     from pi's auth.json; the rolling (5 h), weekly and monthly windows the
//     OpenCode console shows.
//   - commandcode: GET https://api.commandcode.ai/alpha/whoami for the org
//     id, then /alpha/billing/credits?orgId=..., /alpha/billing/subscriptions
//     and /alpha/usage/summary, with the Command Code key from pi's auth.json
//     (where pi-commandcode-provider's /login stores it) or
//     ~/.commandcode/auth.json; the credits response's windowLimits
//     {fiveHour,weekly} {used,cap,resetAt} are what the provider's
//     /commandcode-quota shows. Undocumented alpha endpoints, read the same
//     way that extension (0.8.10) reads them. The key is only read, never
//     refreshed or written. The API carries no monthly cap or
//     monthlyCreditsGranted (CommandCodeAI/command-code#675), so the monthly
//     window is derived from the mapped credit balances in credits (monthly
//     plan plus any MOAT/purchased/free pools that fund the mapped model) plus
//     /alpha/usage/summary billing-period spend, resetting at the
//     subscription's currentPeriodEnd. Verified 2026-12-18 against Studio's
//     monthly meter: monthlyCredits + totalMonthlyCredits = 70.0000000000,
//     matching Studio's individual-goat tier totalCredits ($70). Absent or
//     zero cap is skipped; subscription/summary failures skip only the
//     monthly window and leave the 5h/weekly result unchanged. The model ->
//     credit-pool mapping lives in commandCodeCreditPoolsByModel, so switching
//     models later is a mapping update, not a parser change.
package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"shamrock.systems/projects/internal/catalog"
)

type Prober struct {
	ClaudeCredentials string // ~/.claude/.credentials.json
	PiAuth            string // ~/.pi/agent/auth.json
	AgyBinary         string // "agy"
	HTTP              *http.Client
	ClaudeURL         string
	OpencodeGoURL     string
	CommandCodeAuth   string // ~/.commandcode/auth.json, after PiAuth
	CommandCodeURL    string // API base, no trailing slash
	CommandCodeModel  string // model id for the credit-pool mapping
}

func NewProber(home string) *Prober {
	return &Prober{
		ClaudeCredentials: home + "/.claude/.credentials.json",
		PiAuth:            home + "/.pi/agent/auth.json",
		AgyBinary:         "agy",
		HTTP:              &http.Client{Timeout: 20 * time.Second},
		ClaudeURL:         "https://api.anthropic.com/api/oauth/usage",
		OpencodeGoURL:     "https://opencode.ai/zen/go/v1/usage",
		CommandCodeAuth:   home + "/.commandcode/auth.json",
		CommandCodeURL:    "https://api.commandcode.ai",
		CommandCodeModel:  commandCodeModel,
	}
}

// All probes every provider; a failed probe reports its error.
func (p *Prober) All(ctx context.Context) []catalog.ProviderUsage {
	return []catalog.ProviderUsage{
		p.report("claude", p.Claude),
		p.report("antigravity", p.Antigravity),
		p.report("opencode-go", p.OpencodeGo),
		p.report("commandcode", p.CommandCode),
	}
}

func (p *Prober) report(name string, probe func() ([]catalog.Window, error)) catalog.ProviderUsage {
	ws, err := probe()
	u := catalog.ProviderUsage{Provider: name, Windows: ws, FetchedAt: time.Now().UTC()}
	if err != nil {
		u.Error = err.Error()
		u.Windows = nil
	}
	return u
}

func (p *Prober) getJSON(url, token string, extra map[string]string, dst any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "shamrock-projects-runner")
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.Unmarshal(body, dst)
}

// Claude reads the Claude subscription's 5-hour and weekly windows.
func (p *Prober) Claude() ([]catalog.Window, error) {
	raw, err := os.ReadFile(p.ClaudeCredentials)
	if err != nil {
		return nil, errors.New("no Claude Code login on herdr")
	}
	var creds struct {
		OAuth struct {
			AccessToken string `json:"accessToken"`
			ExpiresAt   int64  `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal(raw, &creds); err != nil || creds.OAuth.AccessToken == "" {
		return nil, errors.New("unreadable Claude Code credentials")
	}
	if creds.OAuth.ExpiresAt > 0 && time.UnixMilli(creds.OAuth.ExpiresAt).Before(time.Now()) {
		return nil, errors.New("Claude Code's token has expired; it refreshes on Claude Code's next use")
	}
	var out struct {
		FiveHour *claudeWindow `json:"five_hour"`
		SevenDay *claudeWindow `json:"seven_day"`
	}
	if err := p.getJSON(p.ClaudeURL, creds.OAuth.AccessToken, map[string]string{"anthropic-beta": "oauth-2025-04-20"}, &out); err != nil {
		return nil, fmt.Errorf("claude usage: %w", err)
	}
	return ParseClaude(out.FiveHour, out.SevenDay), nil
}

type claudeWindow struct {
	Utilization        float64 `json:"utilization"`
	UtilizationPrecise float64 `json:"utilization_precise"`
	ResetsAt           string  `json:"resets_at"`
	LockedReason       *string `json:"locked_reason"`
}

func ParseClaude(five, week *claudeWindow) []catalog.Window {
	var ws []catalog.Window
	for _, x := range []struct {
		name string
		w    *claudeWindow
	}{{"5h", five}, {"weekly", week}} {
		if x.w == nil {
			continue
		}
		used := x.w.UtilizationPrecise
		if used == 0 {
			used = x.w.Utilization
		}
		ws = append(ws, catalog.Window{Name: x.name, UsedPct: used, ResetsAt: parseTime(x.w.ResetsAt), Limited: x.w.LockedReason != nil && *x.w.LockedReason != ""})
	}
	return ws
}

// Antigravity reads Gemini's 5-hour and weekly windows from agy.
func (p *Prober) Antigravity() ([]catalog.Window, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.AgyBinary, "--print", "/usage", "--output-format", "json", "--print-timeout", "30s")
	cmd.Dir = os.TempDir() // not a workspace agy should trust or index
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("agy /usage: %w", err)
	}
	return ParseAgy(out.Bytes())
}

func ParseAgy(raw []byte) ([]catalog.Window, error) {
	var res struct {
		Status  string `json:"status"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						Window    string  `json:"window"`
						Remaining float64 `json:"remaining_fraction"`
						ResetTime string  `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, errors.New("agy /usage: not JSON")
	}
	if res.Command.Name != "usage" || len(res.Command.Data.Groups) == 0 {
		return nil, fmt.Errorf("agy /usage: no quota groups (status %s)", res.Status)
	}
	// Only Gemini models are in use; with several groups, the tightest wins.
	byWindow := map[string]catalog.Window{}
	for _, g := range res.Command.Data.Groups {
		for _, b := range g.Buckets {
			name := b.Window
			if name == "5h" || name == "weekly" {
				w := catalog.Window{Name: name, UsedPct: 100 * (1 - b.Remaining), ResetsAt: parseTime(b.ResetTime)}
				if cur, ok := byWindow[name]; !ok || w.UsedPct > cur.UsedPct {
					byWindow[name] = w
				}
			}
		}
	}
	var ws []catalog.Window
	for _, n := range []string{"5h", "weekly"} {
		if w, ok := byWindow[n]; ok {
			ws = append(ws, w)
		}
	}
	return ws, nil
}

// OpencodeGo reads the Go plan's rolling, weekly and monthly windows.
func (p *Prober) OpencodeGo() ([]catalog.Window, error) {
	raw, err := os.ReadFile(p.PiAuth)
	if err != nil {
		return nil, errors.New("no pi auth.json on herdr")
	}
	var auth map[string]struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(raw, &auth); err != nil || auth["opencode-go"].Key == "" {
		return nil, errors.New("no opencode-go key in pi's auth.json")
	}
	var out struct {
		Usage map[string]struct {
			Status   string  `json:"status"`
			Percent  float64 `json:"percent"`
			ResetsAt string  `json:"resetsAt"`
		} `json:"usage"`
	}
	if err := p.getJSON(p.OpencodeGoURL, auth["opencode-go"].Key, nil, &out); err != nil {
		return nil, fmt.Errorf("opencode-go usage: %w", err)
	}
	var ws []catalog.Window
	for _, x := range []struct{ src, name string }{{"rolling", "5h"}, {"weekly", "weekly"}, {"monthly", "monthly"}} {
		if u, ok := out.Usage[x.src]; ok {
			ws = append(ws, catalog.Window{Name: x.name, UsedPct: u.Percent, ResetsAt: parseTime(u.ResetsAt), Limited: strings.EqualFold(u.Status, "rate-limited")})
		}
	}
	if len(ws) == 0 {
		return nil, errors.New("opencode-go usage: no windows")
	}
	return ws, nil
}

// CommandCode reads the Command Code subscription's 5-hour, weekly and
// monthly windows. Errors name the step, never the key or the response body.
func (p *Prober) CommandCode() ([]catalog.Window, error) {
	key := commandCodeKey(p.PiAuth, p.CommandCodeAuth)
	if key == "" {
		return nil, errors.New("no Command Code key in pi's auth.json or ~/.commandcode/auth.json")
	}
	var who struct {
		Org *struct {
			ID string `json:"id"`
		} `json:"org"`
	}
	if err := p.getJSON(p.CommandCodeURL+"/alpha/whoami", key, nil, &who); err != nil {
		return nil, fmt.Errorf("commandcode whoami: %w", quietErr(err))
	}
	// Like the provider, an account without an org asks without orgId.
	orgID := ""
	if who.Org != nil {
		orgID = who.Org.ID
	}
	withOrg := func(path string, extra url.Values) string {
		q := url.Values{}
		if orgID != "" {
			q.Set("orgId", orgID)
		}
		for k, vs := range extra {
			for _, v := range vs {
				q.Set(k, v)
			}
		}
		u := p.CommandCodeURL + path
		if enc := q.Encode(); enc != "" {
			u += "?" + enc
		}
		return u
	}
	var raw json.RawMessage
	if err := p.getJSON(withOrg("/alpha/billing/credits", nil), key, nil, &raw); err != nil {
		return nil, fmt.Errorf("commandcode credits: %w", quietErr(err))
	}
	// Monthly enrichment is best-effort: these alpha endpoints are
	// undocumented, so a subscription/summary failure must leave the 5h/weekly
	// windows working.
	var subRaw json.RawMessage
	if err := p.getJSON(withOrg("/alpha/billing/subscriptions", nil), key, nil, &subRaw); err != nil {
		subRaw = nil
	}
	extra := url.Values{}
	if start := parseSubscriptionPeriodStart(subRaw); start != "" {
		extra.Set("since", start)
	}
	var sumRaw json.RawMessage
	if err := p.getJSON(withOrg("/alpha/usage/summary", extra), key, nil, &sumRaw); err != nil {
		sumRaw = nil
	}
	return ParseCommandCodeUsage(raw, sumRaw, subRaw, p.CommandCodeModel)
}

// quietErr keeps a probe error to its kind: a decode error can quote a
// fragment of the body and a transport error the URL with the org id, and
// the error is posted to the server and shown on the Capacity page.
func quietErr(err error) error {
	var se *json.SyntaxError
	var te *json.UnmarshalTypeError
	if errors.As(err, &se) || errors.As(err, &te) {
		return errors.New("malformed response")
	}
	if ue, ok := err.(*url.Error); ok {
		return ue.Err
	}
	return err
}

// commandCodeKey finds the Command Code key the way pi-commandcode-provider
// does, minus the environment: pi stores {"commandcode": {"type": "oauth",
// "access": ...}} (or "api"/"key"); the Command Code CLI and older setups
// store "apiKey", a "commandcode"/"command-code" string, or the same object
// under "command-code". Literal env-var placeholders are not keys.
func commandCodeKey(paths ...string) string {
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var auth map[string]json.RawMessage
		if json.Unmarshal(raw, &auth) != nil {
			continue
		}
		if k := usableCommandCodeKey(jsonString(auth["apiKey"])); k != "" {
			return k
		}
		for _, field := range []string{"commandcode", "command-code"} {
			if k := usableCommandCodeKey(jsonString(auth[field])); k != "" {
				return k
			}
			var cred struct {
				Type   string `json:"type"`
				Access string `json:"access"`
				Key    string `json:"key"`
			}
			if json.Unmarshal(auth[field], &cred) != nil {
				continue
			}
			k := cred.Access
			switch cred.Type {
			case "oauth":
			case "api":
				k = cred.Key
			default:
				if k == "" {
					k = cred.Key
				}
			}
			if k = usableCommandCodeKey(k); k != "" {
				return k
			}
		}
	}
	return ""
}

func jsonString(raw json.RawMessage) string {
	var s string
	if len(raw) == 0 || json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return s
}

func usableCommandCodeKey(k string) string {
	k = strings.TrimSpace(k)
	switch k {
	case "$COMMAND_CODE_API_KEY", "COMMAND_CODE_API_KEY", "$COMMANDCODE_API_KEY", "COMMANDCODE_API_KEY":
		return ""
	}
	return k
}

// commandCodeCreditPools selects which credit ledgers count toward the
// monthly window for a model.
type commandCodeCreditPools uint8

const (
	commandCodePoolMonthly   commandCodeCreditPools = 1 << iota
	commandCodePoolPurchased                        // MOAT membership and top-up credits (roll over)
	commandCodePoolFree
)

const commandCodeModel = "deepseek/deepseek-v4.1-flash"

// commandCodeCreditPoolsByModel maps each Command Code model the runners use
// to the credit pools that fund it. The monthly window sums the mapped pools'
// remaining balances plus billing-period spend, so a model metered against
// MOAT/purchased or free credits (not only the plan's monthly grant) still
// reports a correct percentage. Current mapping (2026-12-18):
//   - deepseek/deepseek-v4.1-flash on GOAT draws the monthly plan pool first,
//     then purchased (MOAT/top-up) and free credits for overflow, so all three
//     pools count;
//   - free/unlimited models (*:free) cost $0 and never draw credits, while the
//     account's monthly plan window still applies unchanged.
//
// Switching to a model that only draws a subset (for example a premium or
// MOAT-only model paid from purchased credits) only needs an entry here.
var commandCodeCreditPoolsByModel = map[string]commandCodeCreditPools{
	"deepseek/deepseek-v4.1-flash": commandCodePoolMonthly | commandCodePoolPurchased | commandCodePoolFree,
	"*:free":                       commandCodePoolMonthly,
}

func commandCodeCreditPoolsFor(model string) commandCodeCreditPools {
	m := strings.ToLower(strings.TrimSpace(model))
	m = strings.TrimPrefix(m, "commandcode/")
	for _, suffix := range []string{":low", ":medium", ":high", ":max", ":xhigh"} {
		m = strings.TrimSuffix(m, suffix)
	}
	if m == "" {
		m = commandCodeModel
	}
	if strings.HasSuffix(m, ":free") {
		return commandCodeCreditPoolsByModel["*:free"]
	}
	if p, ok := commandCodeCreditPoolsByModel[m]; ok {
		return p
	}
	return commandCodeCreditPoolsByModel[commandCodeModel]
}

type commandCodeLimit struct {
	Used    *float64        `json:"used"`
	Cap     *float64        `json:"cap"`
	ResetAt json.RawMessage `json:"resetAt"`
}

type commandCodeCredits struct {
	MonthlyCredits   *float64 `json:"monthlyCredits"`
	PurchasedCredits *float64 `json:"purchasedCredits"`
	FreeCredits      *float64 `json:"freeCredits"`
}

// ParseCommandCode turns /alpha/billing/credits into its 5h and weekly
// windows. A window whose cap is missing or not positive is skipped (the
// provider reports 0/0 for a plan without that limit); a response with neither
// window is an error, so the quota reads as unknown rather than as unused.
func ParseCommandCode(raw []byte) ([]catalog.Window, error) {
	return parseCommandCode(raw, nil, nil, 0, false)
}

// ParseCommandCodeUsage is ParseCommandCode plus the derived monthly window
// from /alpha/usage/summary and /alpha/billing/subscriptions. A malformed or
// missing summary/subscription skips only the monthly window; the 5h/weekly
// parsing and errors stay the same as ParseCommandCode. model selects the
// credit-pool mapping in commandCodeCreditPoolsByModel.
func ParseCommandCodeUsage(credits, summary, subscription []byte, model string) ([]catalog.Window, error) {
	return parseCommandCode(credits, summary, subscription, commandCodeCreditPoolsFor(model), true)
}

func parseCommandCode(raw, summaryRaw, subscriptionRaw []byte, pools commandCodeCreditPools, withMonthly bool) ([]catalog.Window, error) {
	var res struct {
		Credits      *commandCodeCredits `json:"credits"`
		WindowLimits *struct {
			FiveHour *commandCodeLimit `json:"fiveHour"`
			Weekly   *commandCodeLimit `json:"weekly"`
		} `json:"windowLimits"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, errors.New("commandcode credits: malformed response")
	}
	if res.WindowLimits == nil && !withMonthly {
		return nil, errors.New("commandcode credits: no windowLimits")
	}
	var ws []catalog.Window
	if res.WindowLimits != nil {
		for _, x := range []struct {
			name string
			l    *commandCodeLimit
		}{{"5h", res.WindowLimits.FiveHour}, {"weekly", res.WindowLimits.Weekly}} {
			if x.l == nil || x.l.Used == nil || x.l.Cap == nil || *x.l.Cap <= 0 || *x.l.Used < 0 {
				continue
			}
			used := 100 * *x.l.Used / *x.l.Cap
			ws = append(ws, catalog.Window{Name: x.name, UsedPct: used, ResetsAt: parseResetAt(x.l.ResetAt), Limited: used >= 100})
		}
	}
	if withMonthly {
		if w := parseCommandCodeMonthly(res.Credits, summaryRaw, subscriptionRaw, pools); w != nil {
			ws = append(ws, *w)
		}
	}
	if len(ws) == 0 {
		if res.WindowLimits == nil {
			return nil, errors.New("commandcode credits: no windowLimits")
		}
		return nil, errors.New("commandcode credits: no usable windows")
	}
	return ws, nil
}

// parseCommandCodeMonthly derives the monthly window from the mapped credit
// balances plus billing-period spend: remaining + spent = cap, so a plan at
// zero remaining with spend still reports 100% used instead of being skipped.
// The window resets at the subscription's currentPeriodEnd.
func parseCommandCodeMonthly(credits *commandCodeCredits, summaryRaw, subscriptionRaw []byte, pools commandCodeCreditPools) *catalog.Window {
	if credits == nil || pools == 0 || len(summaryRaw) == 0 {
		return nil
	}
	var sum struct {
		TotalMonthlyCredits   *float64 `json:"totalMonthlyCredits"`
		TotalPurchasedCredits *float64 `json:"totalPurchasedCredits"`
		TotalFreeCredits      *float64 `json:"totalFreeCredits"`
	}
	if err := json.Unmarshal(summaryRaw, &sum); err != nil {
		return nil
	}
	var remaining, spent float64
	have := false
	add := func(rem, used *float64) {
		if rem == nil && used == nil {
			return
		}
		have = true
		if rem != nil && *rem > 0 {
			remaining += *rem
		}
		if used != nil && *used > 0 {
			spent += *used
		}
	}
	if pools&commandCodePoolMonthly != 0 {
		add(credits.MonthlyCredits, sum.TotalMonthlyCredits)
	}
	if pools&commandCodePoolPurchased != 0 {
		add(credits.PurchasedCredits, sum.TotalPurchasedCredits)
	}
	if pools&commandCodePoolFree != 0 {
		add(credits.FreeCredits, sum.TotalFreeCredits)
	}
	capacity := remaining + spent
	if !have || capacity <= 0 {
		return nil
	}
	used := 100 * spent / capacity
	return &catalog.Window{
		Name:     "monthly",
		UsedPct:  used,
		ResetsAt: parseSubscriptionPeriodEnd(subscriptionRaw),
		Limited:  used >= 100,
	}
}

func parseSubscriptionPeriodStart(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	var sub struct {
		Data *struct {
			CurrentPeriodStart json.RawMessage `json:"currentPeriodStart"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &sub) != nil || sub.Data == nil {
		return ""
	}
	var s string
	if json.Unmarshal(sub.Data.CurrentPeriodStart, &s) == nil && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	var n float64
	if json.Unmarshal(sub.Data.CurrentPeriodStart, &n) == nil && n > 0 {
		if n >= 1e12 {
			return time.UnixMilli(int64(n)).UTC().Format(time.RFC3339Nano)
		}
		return time.Unix(int64(n), 0).UTC().Format(time.RFC3339Nano)
	}
	return ""
}

func parseSubscriptionPeriodEnd(raw []byte) *time.Time {
	if len(raw) == 0 {
		return nil
	}
	var sub struct {
		Data *struct {
			CurrentPeriodEnd json.RawMessage `json:"currentPeriodEnd"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &sub) != nil || sub.Data == nil {
		return nil
	}
	return parseResetAt(sub.Data.CurrentPeriodEnd)
}

// parseResetAt reads an epoch (seconds or milliseconds, as a number or a
// digit string) or an ISO 8601 time; anything else is no reset time.
func parseResetAt(raw json.RawMessage) *time.Time {
	var n float64
	if json.Unmarshal(raw, &n) != nil {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil
		}
		s = strings.TrimSpace(s)
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || strings.ContainsAny(s, "eE+-") {
			return parseTime(s)
		}
		n = f
	}
	if n <= 0 || math.IsInf(n, 0) || math.IsNaN(n) {
		return nil
	}
	var t time.Time
	if n >= 1e12 { // milliseconds; seconds pass 1e12 only in year 33658
		t = time.UnixMilli(int64(n)).UTC()
	} else {
		t = time.Unix(int64(n), 0).UTC()
	}
	return &t
}

func parseTime(s string) *time.Time {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			t = t.UTC()
			return &t
		}
	}
	return nil
}

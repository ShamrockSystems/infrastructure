// Discord: one message per request, posted when an agent or CI effect asks
// (with the approval link) and edited in place as its state changes, so the
// channel reads as the list of grants and where each one stands.
//
// The webhook URL is a secret (anyone holding it can post), so it is read
// from a file (a Secret volume, optional): the service runs without it, and
// picks it up, or a new one, without a restart. Never posted: credentials.
// The requester's reason/summary is posted, with mentions disabled so it
// can't ping.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

type notice struct {
	r    request // a copy, taken under the lock
	what string  // a line on what just happened, or ""
}

type discord struct {
	file     string
	public   string
	repoURL  string
	client   *http.Client
	queue    chan notice
	messages map[string]string // request id -> message id; the worker's own
}

func newDiscord(file, public, repoURL string) *discord {
	if file == "" {
		return nil
	}
	d := &discord{
		file:     file,
		public:   public,
		repoURL:  strings.TrimRight(repoURL, "/"),
		client:   &http.Client{Timeout: 15 * time.Second},
		queue:    make(chan notice, 256),
		messages: map[string]string{},
	}
	go d.worker()
	return d
}

// notify never blocks the caller; a full queue drops the notice.
func (d *discord) notify(r *request, what string) {
	if d == nil {
		return
	}
	c := *r
	c.cred = ""
	c.Details = ""
	select {
	case d.queue <- notice{r: c, what: what}:
	default:
		slog.Warn("discord: queue full, notice dropped", "id", r.ID)
	}
}

// The webhook URL, re-read every time; "" when there is none.
func (d *discord) url() string {
	b, err := os.ReadFile(d.file)
	if err != nil {
		return ""
	}
	u := strings.TrimSpace(string(b))
	for _, p := range webhookPrefixes {
		if strings.HasPrefix(u, p) {
			return u
		}
	}
	slog.Warn("discord: the webhook file holds no Discord webhook URL")
	return ""
}

// Only Discord's own webhook URLs: the file can't send these posts elsewhere.
var webhookPrefixes = []string{"https://discord.com/api/webhooks/", "https://discordapp.com/api/webhooks/"}

var colours = map[string]int{
	"pending":    0xd4a72c,
	"signing":    0xd4a72c,
	"approved":   0x1a7f37,
	"delivered":  0x1a7f37,
	"denied":     0xcf222e,
	"expired":    0x6e7781,
	"superseded": 0x6e7781,
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}

func (d *discord) commitContext(r *request) string {
	if r.Commit == "" {
		return ""
	}
	short := r.Commit
	if len(short) > 7 {
		short = short[:7]
	}
	var parts []string
	if d.repoURL != "" {
		parts = append(parts, fmt.Sprintf("[`%s`](%s/commit/%s)", short, d.repoURL, r.Commit))
		if r.PRNumber > 0 {
			parts = append(parts, fmt.Sprintf("[PR #%d](%s/pull/%d)", r.PRNumber, d.repoURL, r.PRNumber))
		}
	} else {
		parts = append(parts, "`"+short+"`")
		if r.PRNumber > 0 {
			parts = append(parts, fmt.Sprintf("PR #%d", r.PRNumber))
		}
	}
	return strings.Join(parts, " · ")
}

func (d *discord) payload(n notice) map[string]any {
	r := n.r

	link := d.public + "/r/" + r.ID
	status := r.Status
	isApproval := r.Kind == "tofu-apply" || r.Kind == "switch-deploy"
	switch r.Status {
	case "pending":
		status = fmt.Sprintf("pending, until <t:%d:t>", r.Created.Add(pendingFor).Unix())
	case "approved":
		if isApproval {
			status = fmt.Sprintf("approved by %s, waiting for %s", r.Decider, r.Requester)
		} else {
			status = fmt.Sprintf("approved by %s for %s, waiting for %s to collect it", r.Decider, r.Granted, r.Requester)
		}
	case "delivered":
		if isApproval {
			status = fmt.Sprintf("approved by %s, token delivered (valid until <t:%d:t>)", r.Decider, r.Until.Unix())
		} else {
			status = fmt.Sprintf("approved by %s for %s, in use until <t:%d:t>", r.Decider, r.Granted, r.Until.Unix())
		}
	case "denied":
		status = "denied by " + r.Decider
	case "superseded":
		status = "superseded by a newer run"
	}
	var fields []map[string]any
	if isApproval {
		fields = []map[string]any{
			{"name": "Asked by", "value": r.Requester, "inline": true},
			{"name": "Status", "value": clip(status, 1000)},
		}
	} else {
		fields = []map[string]any{
			{"name": "Asked by", "value": r.Requester, "inline": true},
			{"name": "For", "value": r.TTL.String(), "inline": true},
			{"name": "Status", "value": clip(status, 1000)},
		}
	}
	if n.what != "" {
		fields = append(fields, map[string]any{"name": "Latest", "value": clip(n.what, 1000)})
	}
	bodyText := r.Reason
	if isApproval {
		bodyText = r.Summary
	}
	desc := describe(&r)
	if ctx := d.commitContext(&r); ctx != "" {
		desc += "\n" + ctx
	}
	desc += "\n\n" + bodyText
	return map[string]any{
		"allowed_mentions": map[string]any{"parse": []string{}},
		"embeds": []map[string]any{{
			"title":       clip(fmt.Sprintf("%s %s", r.Kind, r.Target), 250),
			"url":         link,
			"description": clip(desc, 3500),
			"color":       colours[r.Status],
			"fields":      fields,
			"footer":      map[string]any{"text": r.ID},
			"timestamp":   r.Created.UTC().Format(time.RFC3339),
		}},
	}
}

func (d *discord) worker() {
	for n := range d.queue {
		d.deliver(n)
		// Nothing changes a request after these: forget its message.
		switch n.r.Status {
		case "delivered", "denied", "expired", "superseded":
			delete(d.messages, n.r.ID)
		}
	}
}

func (d *discord) deliver(n notice) {
	u := d.url()
	if u == "" {
		return
	}
	body := d.payload(n)
	if id, ok := d.messages[n.r.ID]; ok {
		code, _, err := d.send(http.MethodPatch, u+"/messages/"+id, body)
		if err == nil {
			return
		}
		slog.Warn("discord: edit failed, posting anew", "id", n.r.ID, "code", code, "err", err)
	}
	_, resp, err := d.send(http.MethodPost, u+"?wait=true", body)
	if err != nil {
		slog.Warn("discord: post failed", "id", n.r.ID, "err", err)
		return
	}
	var m struct{ ID string }
	if json.Unmarshal(resp, &m) == nil && m.ID != "" {
		d.messages[n.r.ID] = m.ID
	}
}

// send makes one request, retrying once after Discord's rate limit.
func (d *discord) send(method, url string, body any) (int, []byte, error) {
	b, _ := json.Marshal(body)
	for attempt := 0; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		req, _ := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		resp, err := d.client.Do(req)
		if err != nil {
			cancel()
			// The URL holds the token: say nothing of it.
			return 0, nil, fmt.Errorf("request failed")
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		cancel()
		if resp.StatusCode == http.StatusTooManyRequests && attempt == 0 {
			var rl struct {
				RetryAfter float64 `json:"retry_after"`
			}
			_ = json.Unmarshal(data, &rl)
			time.Sleep(time.Duration(min(rl.RetryAfter, 30)*float64(time.Second)) + 100*time.Millisecond)
			continue
		}
		if resp.StatusCode/100 != 2 {
			return resp.StatusCode, data, fmt.Errorf("discord answered %d", resp.StatusCode)
		}
		return resp.StatusCode, data, nil
	}
}

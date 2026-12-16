package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// A request's life posts one message and edits it in place; mentions are
// off, the credential never appears, and a missing file sends nothing.
func TestDiscordLifecycle(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		bodies = append(bodies, string(b))
		n := len(calls)
		mu.Unlock()
		if n == 2 {
			// A rate limit once: retried.
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"retry_after":0.05}`)
			return
		}
		io.WriteString(w, `{"id":"m1"}`)
	}))
	defer srv.Close()
	webhookPrefixes = []string{srv.URL + "/api/webhooks/"}

	dir := t.TempDir()
	file := filepath.Join(dir, "url")
	d := newDiscord(file, "https://grants.example", "https://github.com/ShamrockSystems/infrastructure")
	r := &request{ID: "abc", Requester: "herdr", Kind: "ssh", Target: "greennet", TTL: time.Hour,
		Reason: "fix @everyone", Created: time.Now(), Status: "pending"}

	d.notify(r, "") // no file yet: nothing sent
	time.Sleep(100 * time.Millisecond)
	os.WriteFile(file, []byte(srv.URL+"/api/webhooks/1/tok\n"), 0o600)
	d.notify(r, "")
	r.Status, r.Decider, r.Granted, r.cred = "approved", "cappy", 30*time.Minute, "SECRET-CRED"
	d.notify(r, "")
	r.Status = "delivered"
	d.notify(r, "")
	// Its message is forgotten once finished: anything later posts anew.
	d.notify(r, "")
	time.Sleep(500 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	want := []string{
		"POST /api/webhooks/1/tok?wait=true",
		"PATCH /api/webhooks/1/tok/messages/m1?",
		"PATCH /api/webhooks/1/tok/messages/m1?",
		"PATCH /api/webhooks/1/tok/messages/m1?",
		"POST /api/webhooks/1/tok?wait=true",
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s", strings.Join(calls, "\n"))
	}
	for _, b := range bodies {
		if strings.Contains(b, "SECRET-CRED") {
			t.Fatal("credential posted")
		}
		var p struct {
			AllowedMentions struct{ Parse []string } `json:"allowed_mentions"`
		}
		json.Unmarshal([]byte(b), &p)
		if p.AllowedMentions.Parse == nil || len(p.AllowedMentions.Parse) != 0 {
			t.Fatalf("mentions not disabled: %s", b)
		}
	}
	if !strings.Contains(bodies[0], "https://grants.example/r/abc") || !strings.Contains(bodies[3], "in use until") {
		t.Fatalf("bodies: %s / %s", bodies[0], bodies[3])
	}
}

func TestDiscordRefusesOtherURLs(t *testing.T) {
	webhookPrefixes = []string{"https://discord.com/api/webhooks/"}
	file := filepath.Join(t.TempDir(), "url")
	os.WriteFile(file, []byte("https://evil.example/api/webhooks/1/x"), 0o600)
	d := &discord{file: file}
	if d.url() != "" {
		t.Fatal("accepted a non-Discord URL")
	}
}

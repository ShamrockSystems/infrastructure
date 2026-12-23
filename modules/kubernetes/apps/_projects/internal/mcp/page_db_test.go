package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/discord"
	"shamrock.systems/projects/internal/lifecycle"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
	"shamrock.systems/projects/internal/testdb"
)

type pageRecorder struct {
	st    *store.Store
	posts []discord.PostTarget
	texts []string
	pings []bool
}

func (r *pageRecorder) Enabled() bool { return true }
func (r *pageRecorder) EnsureBoardChannel(context.Context, model.Project) (model.ChannelBinding, error) {
	return model.ChannelBinding{}, nil
}
func (r *pageRecorder) EnsureTicketThread(context.Context, model.Ticket) (model.ChannelBinding, error) {
	return model.ChannelBinding{}, nil
}
func (r *pageRecorder) Post(ctx context.Context, target discord.PostTarget, actorID *string, role, _, display string, trust model.TrustTier, content string, ping bool, _ *discord.MessageEmbed) (model.ChannelMessage, error) {
	r.posts, r.texts, r.pings = append(r.posts, target), append(r.texts, content), append(r.pings, ping)
	return r.st.AppendMessage(ctx, model.ChannelMessage{
		OwnerType: target.OwnerType, OwnerID: target.OwnerID, Source: "mcp", ActorPrincipalID: actorID,
		AssumedRole: role, AuthorDisplay: display, TrustTier: trust, Content: content,
	})
}

// page_operator posts the page to the ticket's thread without a ping and
// pings from the board channel; it has no cooldown, but an identical page
// on the same ticket is not sent twice.
func TestPageOperatorAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	pool := testdb.New(t)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/test", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	var workerID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE subject = 'workload:herdr'`).Scan(&workerID); err != nil {
		t.Fatal(err)
	}
	principal, err := st.GetPrincipalByID(ctx, workerID)
	if err != nil {
		t.Fatal(err)
	}
	role, err := st.GetVirtualRole(ctx, "worker")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, "paging", "PAGE", "Paging", "", &workerID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	tk, err := st.CreateTicket(ctx, store.CreateTicketParams{ProjectID: proj.ID, Title: "t", Status: model.StatusReady, SourceTrust: model.TrustInternal})
	if err != nil {
		t.Fatal(err)
	}
	rec := &pageRecorder{st: st}
	srv := NewServer(st, rec, lifecycle.New(st, rec), nil, "https://project.example")
	caller := auth.Caller{Principal: principal, Role: role, ProjectScope: []string{proj.Slug}}
	page := func(summary string) string {
		t.Helper()
		args, _ := json.Marshal(map[string]any{"ticket_key": tk.Key, "kind": "grant", "summary": summary})
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"page_operator","arguments":%s}}`, args)
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		srv.HTTPHandler().ServeHTTP(w, req.WithContext(auth.WithCaller(req.Context(), caller)))
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"isError":true`) {
			t.Fatalf("page_operator: %d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}

	page("approve the k8s grant")
	if len(rec.posts) != 2 ||
		rec.posts[0].OwnerType != model.OwnerTicket || rec.pings[0] ||
		rec.posts[1].OwnerType != model.OwnerProject || !rec.pings[1] ||
		!strings.Contains(rec.texts[1], tk.Key) || !strings.Contains(rec.texts[1], "approve the k8s grant") {
		t.Fatalf("posts: %v %q %v", rec.posts, rec.texts, rec.pings)
	}
	// No cooldown: a different page right away goes out.
	page("main is red")
	if len(rec.posts) != 4 || !rec.pings[3] {
		t.Fatalf("second page: %q %v", rec.texts, rec.pings)
	}
	// The same page again is not re-sent.
	if out := page("main is red"); !strings.Contains(out, `paged`) || len(rec.posts) != 4 {
		t.Fatalf("duplicate page: posts=%d out=%s", len(rec.posts), out)
	}
}

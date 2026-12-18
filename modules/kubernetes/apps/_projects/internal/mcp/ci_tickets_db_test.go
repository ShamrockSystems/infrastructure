package mcp

// ci-main ticket enforcement (INFRA-71-C) end to end against PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set: label+fingerprint line requirement on
// create_ticket, open duplicate / recent-wontfix coverage refusals naming the
// covering ticket, done recurrence, wontfix 7-day expiry, the rolling 24h cap
// boundary, the one-per-orchestrator-pass cap, update_ticket not bypassing the
// rules, and the shared FingerprintCoverage helper used by INFRA-136.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"shamrock.systems/projects/internal/auth"
	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

func TestCITicketsToolsAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownConflictFixTestDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	var opID string
	if err := pool.QueryRow(ctx, `SELECT id FROM principals WHERE subject = 'op'`).Scan(&opID); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(st, nil, nil, nil, "https://project.example")

	allTrans := make([]model.TransitionRule, 0, len(model.AllStatuses)*len(model.AllStatuses))
	for _, from := range model.AllStatuses {
		for _, to := range model.AllStatuses {
			allTrans = append(allTrans, model.TransitionRule{From: from, To: to})
		}
	}
	role := model.VirtualRole{
		Name: "orchestrator",
		Capabilities: []string{
			model.CapTicketCreate, model.CapTicketEdit, model.CapTicketTransition,
			model.CapTicketCloseDone, model.CapRunDispatch,
		},
		AllowedCreateStatuses: model.AllStatuses,
		AllowedTransitions:    allTrans,
	}
	mkCaller := func(slug string) auth.Caller {
		return auth.Caller{
			Principal:    model.Principal{ID: opID, DisplayName: "herdr VM", TrustTier: model.TrustInternal},
			Role:         role,
			ProjectScope: []string{slug},
		}
	}
	mkProject := func(tag, label string) model.Project {
		t.Helper()
		slug := fmt.Sprintf("ci%s%d", tag, time.Now().UnixNano()%1_000_000)
		p, err := st.CreateProject(ctx, slug, strings.ToUpper(tag+slug[len(slug)-4:]), label, "", nil, "", "")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	fp := func(name string) string {
		return "ci:ShamrockSystems/infrastructure:main:eval:" + name
	}
	body := func(fps ...string) string {
		var b strings.Builder
		b.WriteString("## Goal\nMain CI is red.\n\n## Notes\n")
		for _, f := range fps {
			b.WriteString("CI-Fingerprint: " + f + "\n")
		}
		return b.String()
	}
	mustCreate := func(c auth.Caller, args map[string]any) model.Ticket {
		t.Helper()
		text, isErr := callTool(t, srv, c, "create_ticket", args)
		if isErr {
			t.Fatalf("create_ticket refused: %s", text)
		}
		var tk model.Ticket
		decodeLinkTool[model.Ticket](t, "create_ticket", text, false)
		if err := json.Unmarshal([]byte(text), &tk); err != nil {
			t.Fatal(err)
		}
		return tk
	}
	refused := func(c auth.Caller, name string, args any, wants ...string) {
		t.Helper()
		text, isErr := callTool(t, srv, c, name, args)
		if !isErr {
			t.Fatalf("%s unexpectedly succeeded: %s", name, text)
		}
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Fatalf("%s refusal %q does not contain %q", name, text, want)
			}
		}
	}
	mustUpdate := func(c auth.Caller, args map[string]any) model.Ticket {
		t.Helper()
		text, isErr := callTool(t, srv, c, "update_ticket", args)
		if isErr {
			t.Fatalf("update_ticket refused: %s", text)
		}
		var tk model.Ticket
		if err := json.Unmarshal([]byte(text), &tk); err != nil {
			t.Fatal(err)
		}
		return tk
	}
	mustTransition := func(c auth.Caller, key string, to model.TicketStatus) model.Ticket {
		t.Helper()
		text, isErr := callTool(t, srv, c, "transition_ticket", map[string]any{"key": key, "to_status": string(to)})
		if isErr {
			t.Fatalf("transition_ticket %s -> %s refused: %s", key, to, text)
		}
		var tk model.Ticket
		if err := json.Unmarshal([]byte(text), &tk); err != nil {
			t.Fatal(err)
		}
		return tk
	}

	// ── Project 1: validation, dedupe, done recurrence, wontfix expiry, update bypass ──
	p1 := mkProject("a", "CI rules")
	c1 := mkCaller(p1.Slug)

	// Label ci-main requires at least one valid CI-Fingerprint line in the body.
	refused(c1, "create_ticket", map[string]any{"project": p1.Slug, "title": "no line", "labels": []string{"ci-main"}}, "ci-main", "CI-Fingerprint")
	refused(c1, "create_ticket", map[string]any{"project": p1.Slug, "title": "malformed", "labels": []string{"ci-main"}, "body_md": "CI-Fingerprint: ci:owner/repo:main:nope:x\n"}, "malformed", "kind")
	// The same ticket without the reserved label needs no fingerprint (it is not ci-main).
	normal := mustCreate(c1, map[string]any{"project": p1.Slug, "title": "normal ticket " + p1.Slug})

	f1, f2 := fp("item-1"), fp("item-2")
	t1 := mustCreate(c1, map[string]any{"project": p1.Slug, "title": "main red", "labels": []string{"ci-main"}, "body_md": body(f1)})
	if !containsStr(t1.Labels, model.LabelCIMain) {
		t.Fatalf("created ticket labels = %v", t1.Labels)
	}

	// Shared coverage helper: open ticket covers its fingerprint.
	cov, err := st.FingerprintCoverage(ctx, p1.Slug, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	c, ok := cov[f1]
	if !ok || c.TicketKey != t1.Key || c.Status != model.StatusTriage {
		t.Fatalf("coverage for %s = %+v (present=%v), want open %s", f1, c, ok, t1.Key)
	}
	if one, err := st.CoveringTicketForFingerprint(ctx, p1.Slug, f1, time.Now().UTC()); err != nil || one == nil || one.TicketKey != t1.Key {
		t.Fatalf("CoveringTicketForFingerprint = %+v, err=%v", one, err)
	}

	// An open ticket carrying the same fingerprint refuses, naming the covering ticket.
	refused(c1, "create_ticket", map[string]any{"project": p1.Slug, "title": "dup", "labels": []string{"ci-main"}, "body_md": body(f1)}, "already covered", t1.Key)
	// Several fingerprints in one ticket: one covered one refuses and names the covering ticket.
	refused(c1, "create_ticket", map[string]any{"project": p1.Slug, "title": "mixed", "labels": []string{"ci-main"}, "body_md": body(f2, f1)}, "already covered", t1.Key)

	// update_ticket cannot bypass dedupe or the reserved label/fingerprint rules.
	refused(c1, "update_ticket", map[string]any{"key": normal.Key, "labels": []string{"ci-main"}, "set_labels": true, "body_md": body(f1)}, "already covered", t1.Key)
	refused(c1, "update_ticket", map[string]any{"key": t1.Key, "labels": []any{}, "set_labels": true}, "reserved", "cannot remove")
	refused(c1, "update_ticket", map[string]any{"key": t1.Key, "body_md": "no fingerprint here\n"}, "ci-main", "CI-Fingerprint")
	refused(c1, "update_ticket", map[string]any{"key": t1.Key, "body_md": body(f2)}, "cannot remove CI fingerprint", f1)
	// Adding an uncovered fingerprint to an existing ci-main ticket is allowed.
	mustUpdate(c1, map[string]any{"key": t1.Key, "body_md": body(f1, f2)})

	// done does not cover a recurrence; a new ticket may reference the old key.
	mustTransition(c1, t1.Key, model.StatusDone)
	cov, err = st.FingerprintCoverage(ctx, p1.Slug, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cov[f1]; ok {
		t.Fatalf("done ticket %s still covers %s", t1.Key, f1)
	}
	t2 := mustCreate(c1, map[string]any{"project": p1.Slug, "title": "recurrence", "labels": []string{"ci-main"}, "body_md": body(f1) + "\nSee " + t1.Key + "\n"})
	if t2.Key == t1.Key {
		t.Fatal("recurrence was not a new ticket")
	}

	// wontfix covers for 7 days, then expires; errors name the covering ticket.
	fw := fp("effect")
	tw := mustCreate(c1, map[string]any{"project": p1.Slug, "title": "wontfix item", "labels": []string{"ci-main"}, "body_md": body(fw)})
	mustTransition(c1, tw.Key, model.StatusWontFix)
	refused(c1, "create_ticket", map[string]any{"project": p1.Slug, "title": "dup wontfix", "labels": []string{"ci-main"}, "body_md": body(fw)}, "wontfix ticket", tw.Key)
	cov, err = st.FingerprintCoverage(ctx, p1.Slug, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := cov[fw]; !ok || c.TicketKey != tw.Key || c.Status != model.StatusWontFix || c.CoversUntil == nil {
		t.Fatalf("wontfix coverage = %+v (present=%v)", c, ok)
	}
	// 6d23h after closing still covers.
	if _, err := pool.Exec(ctx, `UPDATE tickets SET closed_at = now() - interval '6 days' - interval '23 hours' WHERE id = $1`, tw.ID); err != nil {
		t.Fatal(err)
	}
	refused(c1, "create_ticket", map[string]any{"project": p1.Slug, "title": "still covered", "labels": []string{"ci-main"}, "body_md": body(fw)}, "wontfix ticket", tw.Key)
	// Past 7 days the coverage expires and a new ticket is allowed.
	if _, err := pool.Exec(ctx, `UPDATE tickets SET closed_at = now() - interval '7 days' - interval '1 second' WHERE id = $1`, tw.ID); err != nil {
		t.Fatal(err)
	}
	cov, err = st.FingerprintCoverage(ctx, p1.Slug, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := cov[fw]; ok {
		t.Fatalf("expired wontfix ticket %s still covers %s: %+v", tw.Key, fw, c)
	}
	// Move this project's earlier tickets outside the rolling 24h creation
	// cap so the expiry and relabel cases are not masked by the cap.
	if _, err := pool.Exec(ctx, `UPDATE tickets SET created_at = now() - interval '25 hours' WHERE project_id = $1 AND labels @> '["ci-main"]'::jsonb`, p1.ID); err != nil {
		t.Fatal(err)
	}
	// A valid relabel from update_ticket is allowed when fingerprint, coverage
	// and caps pass.
	relabelled := mustUpdate(c1, map[string]any{"key": normal.Key, "labels": []string{"ci-main"}, "set_labels": true, "body_md": body(fp("relabel"))})
	if !containsStr(relabelled.Labels, model.LabelCIMain) {
		t.Fatalf("relabelled ticket labels = %v", relabelled.Labels)
	}
	mustCreate(c1, map[string]any{"project": p1.Slug, "title": "after expiry", "labels": []string{"ci-main"}, "body_md": body(fw)})

	// ── Project 2: rolling 24h cap boundary and update_ticket cannot bypass the cap ──
	p2 := mkProject("b", "CI caps")
	c2 := mkCaller(p2.Slug)
	// Non-orchestrator run caller (SessionRef empty) isolates the 24h cap from the per-pass cap.
	capCaller := c2
	var capTickets []model.Ticket
	for i := 0; i < 3; i++ {
		capTickets = append(capTickets, mustCreate(capCaller, map[string]any{
			"project": p2.Slug, "title": fmt.Sprintf("cap %d", i),
			"labels": []string{"ci-main"}, "body_md": body(fp(fmt.Sprintf("cap-%d", i))),
		}))
	}
	refused(capCaller, "create_ticket", map[string]any{"project": p2.Slug, "title": "fourth", "labels": []string{"ci-main"}, "body_md": body(fp("cap-4"))}, "cap 3", "24h")
	// Boundary: 24h minus 2s is still inside the rolling window (still full).
	if _, err := pool.Exec(ctx, `UPDATE tickets SET created_at = now() - interval '24 hours' + interval '2 seconds' WHERE id = $1`, capTickets[0].ID); err != nil {
		t.Fatal(err)
	}
	refused(capCaller, "create_ticket", map[string]any{"project": p2.Slug, "title": "fourth still", "labels": []string{"ci-main"}, "body_md": body(fp("cap-4"))}, "cap 3")
	// Boundary: 24h plus 2s is outside the window, so a new ticket fits again.
	if _, err := pool.Exec(ctx, `UPDATE tickets SET created_at = now() - interval '24 hours' - interval '2 seconds' WHERE id = $1`, capTickets[0].ID); err != nil {
		t.Fatal(err)
	}
	mustCreate(capCaller, map[string]any{"project": p2.Slug, "title": "fourth after boundary", "labels": []string{"ci-main"}, "body_md": body(fp("cap-4"))})
	// Now three recent tickets remain; a fifth is refused.
	refused(capCaller, "create_ticket", map[string]any{"project": p2.Slug, "title": "fifth", "labels": []string{"ci-main"}, "body_md": body(fp("cap-5"))}, "cap 3", "24h")

	// update_ticket cannot relabel an ordinary ticket as ci-main to bypass the cap...
	plain := mustCreate(capCaller, map[string]any{"project": p2.Slug, "title": "plain"})
	refused(capCaller, "update_ticket", map[string]any{"key": plain.Key, "labels": []string{"ci-main"}, "set_labels": true, "body_md": body(fp("cap-via-update"))}, "cap 3", "24h")
	// ...nor add a fingerprint already carried by another open ticket.
	refused(capCaller, "update_ticket", map[string]any{"key": capTickets[1].Key, "body_md": body(fp("cap-1"), fp("cap-2"))}, "already covered", capTickets[2].Key)
	// Adding a new uncovered fingerprint to an existing ci-main ticket is fine even at the cap.
	mustUpdate(capCaller, map[string]any{"key": capTickets[1].Key, "body_md": body(fp("cap-1"), fp("cap-extra"))})

	// ── Project 3: at most 1 new ci-main ticket per orchestrator pass ──
	p3 := mkProject("c", "CI pass cap")
	c3 := mkCaller(p3.Slug)
	run, err := st.CreateRun(ctx, model.AgentRun{
		ProjectID: p3.ID, AssumedRole: "orchestrator", Backend: "qwen9b:test", Prompt: "pass",
		RequestedByPrincipalID: &opID,
	})
	if err != nil {
		t.Fatal(err)
	}
	c3.SessionRef = model.RunSessionRef(run.ID)
	mustCreate(c3, map[string]any{"project": p3.Slug, "title": "pass one", "labels": []string{"ci-main"}, "body_md": body(fp("pass-1"))})
	refused(c3, "create_ticket", map[string]any{"project": p3.Slug, "title": "pass two", "labels": []string{"ci-main"}, "body_md": body(fp("pass-2"))}, "per pass", "1")
}

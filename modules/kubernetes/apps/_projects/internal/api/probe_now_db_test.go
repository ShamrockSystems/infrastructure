package api

// The heartbeat's "probe now" flag (INFRA-77) against a real PostgreSQL when
// PROJECTS_TEST_DATABASE_URL is set: a github.push to a project's base
// branch after the runner's cursor names the project; pushes to other
// branches, archived projects and projects without a repository do not.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"

	"shamrock.systems/projects/internal/db"
	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
	"shamrock.systems/projects/internal/store"
)

func TestHeartbeatProbeNowAgainstPostgres(t *testing.T) {
	url := os.Getenv("PROJECTS_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("PROJECTS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool := ownSpecialRolesTestDatabase(t, ctx, url)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := db.SeedDefaults(ctx, pool, db.SeedConfig{Issuer: "https://id.example/realms/x", OperatorSub: "op"}); err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)

	mkProject := func(slug, prefix, repo, base string) model.Project {
		t.Helper()
		p, err := st.CreateProject(ctx, slug, prefix, slug, "", nil, "", "")
		if err != nil {
			t.Fatal(err)
		}
		params := store.UpdateProjectParams{}
		if repo != "" {
			params.RepoURL = &repo
		}
		if base != "" {
			params.BaseBranch = &base
		}
		if p, err = st.UpdateProject(ctx, slug, params); err != nil {
			t.Fatal(err)
		}
		return p
	}
	main := mkProject("pn-main", "PNM", "https://github.com/Example/Main.git", "")
	dev := mkProject("pn-dev", "PND", "https://github.com/Example/Dev.git", "develop")
	norepo := mkProject("pn-norepo", "PNN", "", "")

	push := func(p model.Project, ref string) int64 {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		ev, err := events.Emit(ctx, tx, events.Event{
			Type: events.TypeGithubPush, Source: events.SourceGitHub, ProjectID: p.ID,
			Subject: "Example/Repo", TrustTier: model.TrustInternal,
			Data: events.PushData{Ref: ref, After: "abc"},
		})
		if err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		return ev.Seq
	}

	srv := NewInternalServer(st, fakeWorkloadVerifier{}, nil, nil, nil, nil).Handler()
	heartbeat := func(body map[string]any) (resp struct {
		Runs    []model.AgentRun      `json:"runs"`
		PRProbe *model.PRProbeRequest `json:"pr_probe"`
	}) {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/v1/runner/heartbeat", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer fake")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("heartbeat = %d: %s", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// An old runner that doesn't ask gets no flag.
	if r := heartbeat(map[string]any{"run_ids": []string{}}); r.PRProbe != nil {
		t.Fatalf("pr_probe without pr_probe_after_seq: %+v", r.PRProbe)
	}

	before := push(main, "refs/heads/main")
	// Unprimed (-1): only the cursor.
	r := heartbeat(map[string]any{"run_ids": []string{}, "pr_probe_after_seq": -1})
	if r.PRProbe == nil || r.PRProbe.Seq != before || len(r.PRProbe.Projects) != 0 {
		t.Fatalf("unprimed: %+v, want seq %d and no projects", r.PRProbe, before)
	}

	push(main, "refs/heads/agent/pnm-1") // a topic branch: no probe
	push(dev, "refs/heads/main")         // not dev's base
	push(norepo, "refs/heads/main")      // no repository to probe
	last := push(dev, "refs/heads/develop")
	push(main, "refs/heads/main")
	last = push(main, "refs/heads/main")

	r = heartbeat(map[string]any{"run_ids": []string{}, "pr_probe_after_seq": before})
	if r.PRProbe == nil || r.PRProbe.Seq != last || !slices.Equal(r.PRProbe.Projects, []string{"pn-dev", "pn-main"}) {
		t.Fatalf("after pushes: %+v, want seq %d and pn-dev, pn-main", r.PRProbe, last)
	}
	r = heartbeat(map[string]any{"run_ids": []string{}, "pr_probe_after_seq": last})
	if r.PRProbe == nil || r.PRProbe.Seq != last || len(r.PRProbe.Projects) != 0 {
		t.Fatalf("no new pushes: %+v", r.PRProbe)
	}

	// An archived project is never probed.
	if _, err := pool.Exec(ctx, `UPDATE projects SET archived_at = now() WHERE id = $1`, dev.ID); err != nil {
		t.Fatal(err)
	}
	seq := push(dev, "refs/heads/develop")
	r = heartbeat(map[string]any{"run_ids": []string{}, "pr_probe_after_seq": last})
	if r.PRProbe == nil || r.PRProbe.Seq != seq || len(r.PRProbe.Projects) != 0 {
		t.Fatalf("archived project push: %+v", r.PRProbe)
	}
}

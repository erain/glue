// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/erain/glue"
	"github.com/erain/glue/jobs"
)

type noopAppHost struct{}

func (noopAppHost) Session(context.Context, string, ...glue.SessionOption) (*glue.Session, error) {
	return nil, io.EOF
}

func TestDaemonJobAppStaticKVAndSecurity(t *testing.T) {
	ws := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(ws, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("secret_outside.txt", "TOP_SECRET")

	mgr, err := jobs.New(jobs.Options{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	job, err := mgr.Create(t.Context(), jobs.Spec{Objective: "build app", Repo: jobs.RepoSpec{Path: ws}})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{Host: noopAppHost{}, Token: "tok-1", StateDir: t.TempDir(), Jobs: mgr})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	req := func(method, path, body string) (int, string, http.Header) {
		t.Helper()
		r, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer tok-1")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}

	// 1. No app yet -> available: false
	st, body, _ := req(http.MethodGet, "/v1/jobs/"+job.ID+"/app-info", "")
	var info AppInfo
	if st != http.StatusOK || json.Unmarshal([]byte(body), &info) != nil || info.Available {
		t.Fatalf("empty app-info: st=%d body=%s", st, body)
	}

	// 2. Static app with <title> and nested asset + symlink escape attempt
	mustWrite(".glue/app/index.html", "<!doctype html><title>Kyoto Planner</title><h1>Hello Kyoto</h1>")
	mustWrite(".glue/app/assets/app.js", "console.log('ok');")
	_ = os.Symlink(filepath.Join(ws, "secret_outside.txt"), filepath.Join(ws, ".glue/app/escape.txt"))

	st, body, _ = req(http.MethodGet, "/v1/jobs/"+job.ID+"/app-info", "")
	_ = json.Unmarshal([]byte(body), &info)
	if st != http.StatusOK || !info.Available || info.Mode != "static" || info.Title != "Kyoto Planner" {
		t.Fatalf("static app-info = %+v (st=%d)", info, st)
	}
	if st, body, _ = req(http.MethodGet, "/v1/jobs/"+job.ID+"/app/", ""); st != http.StatusOK || !strings.Contains(body, "Hello Kyoto") {
		t.Fatalf("GET /app/ st=%d body=%q", st, body)
	}
	if st, body, _ = req(http.MethodGet, "/v1/jobs/"+job.ID+"/app/assets/app.js", ""); st != http.StatusOK || !strings.Contains(body, "console.log") {
		t.Fatalf("GET /app/assets/app.js st=%d body=%q", st, body)
	}
	// Path traversal and symlink escape must fail cleanly without leaking TOP_SECRET.
	for _, bad := range []string{"/v1/jobs/" + job.ID + "/app/..%2f..%2fsecret_outside.txt", "/v1/jobs/" + job.ID + "/app/escape.txt", "/v1/jobs/" + job.ID + "/app/data.json"} {
		st, body, _ = req(http.MethodGet, bad, "")
		if st == http.StatusOK || strings.Contains(body, "TOP_SECRET") {
			t.Fatalf("escape path %s unexpectedly succeeded: st=%d body=%q", bad, st, body)
		}
	}

	// 3. Persistent KV store CRUD + concurrent writes
	if st, body, _ = req(http.MethodGet, "/v1/jobs/"+job.ID+"/app/kv", ""); st != http.StatusOK || strings.TrimSpace(body) != "{}" {
		t.Fatalf("initial kv st=%d body=%q", st, body)
	}
	if st, _, _ = req(http.MethodPut, "/v1/jobs/"+job.ID+"/app/kv/votes", `{"ramen":3}`); st != http.StatusOK {
		t.Fatalf("PUT kv/votes st=%d", st)
	}
	if st, body, _ = req(http.MethodPost, "/v1/jobs/"+job.ID+"/app/kv", `{"note":"day 1"}`); st != http.StatusOK || !strings.Contains(body, `"ramen":3`) || !strings.Contains(body, `"note":"day 1"`) {
		t.Fatalf("POST kv merge st=%d body=%s", st, body)
	}
	if st, body, _ = req(http.MethodGet, "/v1/jobs/"+job.ID+"/app/kv/votes", ""); st != http.StatusOK || !strings.Contains(body, `"ramen":3`) {
		t.Fatalf("GET kv/votes st=%d body=%s", st, body)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			_, _, _ = req(http.MethodPut, "/v1/jobs/"+job.ID+"/app/kv/counter", `1`)
			_ = n
		}(i)
	}
	wg.Wait()
	if st, _, _ = req(http.MethodDelete, "/v1/jobs/"+job.ID+"/app/kv/note", ""); st != http.StatusOK {
		t.Fatalf("DELETE kv/note st=%d", st)
	}
	if st, _, _ = req(http.MethodGet, "/v1/jobs/"+job.ID+"/app/kv/note", ""); st != http.StatusNotFound {
		t.Fatalf("deleted kv/note should be 404, got %d", st)
	}

	// 4. Dynamic port app.json detection (and port 8080 guard)
	mustWrite(".glue/app/app.json", `{"title":"Dev Server","port":3000,"entry":"/dashboard"}`)
	st, body, _ = req(http.MethodGet, "/v1/jobs/"+job.ID+"/app-info", "")
	info = AppInfo{}
	_ = json.Unmarshal([]byte(body), &info)
	if st != http.StatusOK || !info.Available || info.Mode != "port" || info.Port != 3000 || info.Title != "Dev Server" || info.Entry != "/dashboard" {
		t.Fatalf("port app-info = %+v", info)
	}
	mustWrite(".glue/app/app.json", `{"title":"Bad Loopback","port":8080}`)
	st, body, _ = req(http.MethodGet, "/v1/jobs/"+job.ID+"/app-info", "")
	info = AppInfo{}
	_ = json.Unmarshal([]byte(body), &info)
	if st != http.StatusOK || info.Mode != "static" || info.Port != 0 {
		t.Fatalf("reserved port 8080 should fall back to static, got %+v", info)
	}
}

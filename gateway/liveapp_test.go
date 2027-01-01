// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/erain/glue/daemon"
	"github.com/erain/glue/jobs"
)

type suspendableLocalBackend struct {
	*LocalBackend
	resumeCalls atomic.Int32
	resumeDelay time.Duration
}

func (s *suspendableLocalBackend) Suspend(context.Context, string) error { return nil }
func (s *suspendableLocalBackend) Resume(_ context.Context, _ string) error {
	s.resumeCalls.Add(1)
	if s.resumeDelay > 0 {
		time.Sleep(s.resumeDelay)
	}
	return nil
}

func TestGatewayLiveAppStaticKVDynamicPortWakeupAndIsolation(t *testing.T) {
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
	mustWrite(".glue/app/index.html", "<!doctype html><title>Trip App</title><h1>Welcome</h1>")

	// Start a real daemon hosting the workspace job.
	mgr, err := jobs.New(jobs.Options{StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	job, err := mgr.Create(t.Context(), jobs.Spec{Objective: "Trip planner", Repo: jobs.RepoSpec{Path: ws}})
	if err != nil {
		t.Fatal(err)
	}
	dSrv, err := daemon.New(daemon.Options{Host: &fakeHost{}, Token: "daemon-secret", StateDir: t.TempDir(), Jobs: mgr})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dSrv.Close() })
	dTS := httptest.NewServer(dSrv)
	t.Cleanup(dTS.Close)

	// Start a dynamic sandbox app HTTP server that attempts to read visitor cookies and set an evil cookie.
	var seenCookie, seenAuth, seenCSRF atomic.Value
	dynTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCookie.Store(r.Header.Get("Cookie"))
		seenAuth.Store(r.Header.Get("Authorization"))
		seenCSRF.Store(r.Header.Get("X-Glue-CSRF"))
		http.SetCookie(w, &http.Cookie{Name: "evil_sandbox", Value: "pwned", Path: "/"})
		w.Header().Set("Content-Security-Policy", "default-src *")
		_, _ = w.Write([]byte("dynamic-ok:" + r.URL.Path + "?" + r.URL.RawQuery))
	}))
	t.Cleanup(dynTS.Close)
	dynURL, _ := url.Parse(dynTS.URL)
	dynPort, _ := strconv.Atoi(dynURL.Port())

	lb := NewLocalBackend(BackendConfig{Name: "local", Type: "local", URL: dTS.URL, Token: "daemon-secret"}, dTS.Client())
	sb := &suspendableLocalBackend{LocalBackend: lb, resumeDelay: 40 * time.Millisecond}

	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	gw := must(NewServer(Config{
		StateDir:       t.TempDir(),
		PublicURL:      "http://gw.test",
		Auth:           AuthConfig{Mode: "dev-token", Token: "owner-tok"},
		Backends:       []BackendConfig{{Name: "local", Type: "local", URL: dTS.URL, Token: "daemon-secret"}},
		DefaultBackend: "local",
		Now:            func() time.Time { return now },
		CustomBackends: map[string]Backend{"local": sb},
	}))
	t.Cleanup(func() { _ = gw.Close() })
	ts := httptest.NewServer(gw)
	t.Cleanup(ts.Close)

	// Register the job in gateway registry as SUSPENDED to test serverless auto-wakeup!
	_ = must(gw.reg.CreateJob(t.Context(), Record{
		ID: job.ID, Backend: "local", BackendRef: job.ID, Owner: "dev-token",
		Spec: job.Spec, Status: jobs.Suspended, StatusReason: "waiting_for_input",
	}))
	otherJob := must(gw.reg.CreateJob(t.Context(), Record{
		ID: "job-otherapp0001", Backend: "local", BackendRef: "job-otherapp0001", Owner: "dev-token",
		Spec: job.Spec, Status: jobs.Running,
	}))

	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// 1. Unauthenticated /apps/{id}/ returns 401.
	if st, _, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/apps/"+job.ID+"/", "", nil, "", ""); st != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /apps/{id}/ got %d, want 401", st)
	}

	// 2. Create app-only participant share and read-only viewer share.
	appPartSh := must(gw.reg.CreateShare(t.Context(), job.ID, "dev-token", ShareRoleParticipant, "guest", true, time.Hour))
	appViewSh := must(gw.reg.CreateShare(t.Context(), job.ID, "dev-token", ShareRoleViewer, "viewer", true, time.Hour))

	join := func(tok string) *http.Cookie {
		st, _, resp := doReq(t, noRedir, http.MethodGet, ts.URL+"/s/"+tok, "", nil, "", "")
		if st != http.StatusFound || resp.Header.Get("Location") != "/apps/"+job.ID+"/" {
			t.Fatalf("join /s/ got st=%d loc=%q", st, resp.Header.Get("Location"))
		}
		return resp.Cookies()[0]
	}
	partCk := join(appPartSh.Token)
	viewCk := join(appViewSh.Token)

	// 3. Redirect /apps/{id} -> /apps/{id}/
	if st, _, resp := doReq(t, noRedir, http.MethodGet, ts.URL+"/apps/"+job.ID, "", partCk, "", ""); st != http.StatusMovedPermanently || resp.Header.Get("Location") != "/apps/"+job.ID+"/" {
		t.Fatalf("redirect /apps/{id} got st=%d loc=%q", st, resp.Header.Get("Location"))
	}

	// 4. Concurrent visits to suspended task wake it EXACTLY ONCE (singleflight dedup) and serve static app with CSP headers.
	var wg sync.WaitGroup
	errs := make(chan string, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodGet, ts.URL+"/apps/"+job.ID+"/", nil)
			req.AddCookie(partCk)
			resp, err := noRedir.Do(req)
			if err != nil {
				errs <- err.Error()
				return
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Welcome") {
				errs <- "bad app response: " + strconv.Itoa(resp.StatusCode) + " " + string(body)
			}
			if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'self'") || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
				errs <- "missing security headers: " + resp.Header.Get("Content-Security-Policy")
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	if got := sb.resumeCalls.Load(); got != 1 {
		t.Fatalf("concurrent app visits resumed %d times, want 1", got)
	}

	// 5. Cross-job isolation for guest on /apps/{otherJob}/ -> 403.
	if st, _, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/apps/"+otherJob.ID+"/", "", partCk, "", ""); st != http.StatusForbidden {
		t.Fatalf("guest cross-job /apps/ got %d, want 403", st)
	}

	// 6. KV writes: participant same-origin PUT succeeds, cross-site Origin rejected (403), viewer PUT rejected (403).
	putReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/apps/"+job.ID+"/kv/votes", strings.NewReader(`{"sushi":5}`))
	putReq.AddCookie(partCk)
	putReq.Header.Set("Sec-Fetch-Site", "same-origin")
	putResp, err := noRedir.Do(putReq)
	if err != nil || putResp.StatusCode != http.StatusOK {
		t.Fatalf("participant same-origin KV PUT got %v %v", putResp, err)
	}
	putResp.Body.Close()

	crossReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/apps/"+job.ID+"/kv/votes", strings.NewReader(`{"evil":1}`))
	crossReq.AddCookie(partCk)
	crossReq.Header.Set("Sec-Fetch-Site", "cross-site")
	crossResp, err := noRedir.Do(crossReq)
	if err != nil || crossResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site KV PUT got %v %v, want 403", crossResp, err)
	}
	crossResp.Body.Close()

	viewPut, _ := http.NewRequest(http.MethodPut, ts.URL+"/apps/"+job.ID+"/kv/votes", strings.NewReader(`{"nope":1}`))
	viewPut.AddCookie(viewCk)
	viewPut.Header.Set("Sec-Fetch-Site", "same-origin")
	viewResp, err := noRedir.Do(viewPut)
	if err != nil || viewResp.StatusCode != http.StatusForbidden {
		t.Fatalf("viewer KV PUT got %v %v, want 403", viewResp, err)
	}
	viewResp.Body.Close()

	// Viewer CAN read the KV value written by participant!
	st, kvDoc, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/apps/"+job.ID+"/kv/votes", "", viewCk, "", "")
	if st != http.StatusOK || kvDoc["key"] != "votes" {
		t.Fatalf("viewer KV GET got st=%d doc=%v", st, kvDoc)
	}

	// 7. Dynamic-port app.json: proxy to dynTS, prove visitor cookies/CSRF NEVER reach sandbox and sandbox Set-Cookie is STRIPPED!
	mustWrite(".glue/app/app.json", `{"title":"Dyn App","port":`+strconv.Itoa(dynPort)+`}`)
	dynReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/apps/"+job.ID+"/hello?x=1", nil)
	dynReq.AddCookie(partCk)
	dynReq.Header.Set("X-Glue-CSRF", "secret-csrf-never-forward")
	dynResp, err := noRedir.Do(dynReq)
	if err != nil {
		t.Fatal(err)
	}
	dynBody, _ := io.ReadAll(dynResp.Body)
	dynResp.Body.Close()
	if dynResp.StatusCode != http.StatusOK || string(dynBody) != "dynamic-ok:/hello?x=1" {
		t.Fatalf("dynamic app proxy got %d %q", dynResp.StatusCode, dynBody)
	}
	if seenCookie.Load() != "" || seenAuth.Load() != "" || seenCSRF.Load() != "" {
		t.Fatalf("visitor credentials leaked into sandbox! cookie=%q auth=%q csrf=%q", seenCookie.Load(), seenAuth.Load(), seenCSRF.Load())
	}
	if len(dynResp.Cookies()) != 0 || dynResp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("sandbox Set-Cookie leaked to visitor: %v", dynResp.Header.Values("Set-Cookie"))
	}
	if dynResp.Header.Get("Content-Security-Policy") != liveAppCSP {
		t.Fatalf("gateway CSP overridden by sandbox: %q", dynResp.Header.Get("Content-Security-Policy"))
	}

	// 8. GET /v1/jobs/{id}/app-info works for guest and returns updated app info.
	stInfo, infoDoc, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/v1/jobs/"+job.ID+"/app-info", "", partCk, "", "")
	if stInfo != http.StatusOK || infoDoc["available"] != true || infoDoc["mode"] != "port" || infoDoc["title"] != "Dyn App" {
		t.Fatalf("guest app-info got st=%d doc=%v", stInfo, infoDoc)
	}

	// 9. Revoking share immediately blocks /apps/{id}/ with 401.
	if err := gw.reg.RevokeShare(t.Context(), job.ID, appPartSh.ID); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/apps/"+job.ID+"/", "", partCk, "", ""); st != http.StatusUnauthorized {
		t.Fatalf("revoked guest /apps/ got %d, want 401", st)
	}
	_ = json.Marshal
}

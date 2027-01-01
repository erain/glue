// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/erain/glue/internal/eventlog"
	"github.com/erain/glue/jobs"
)

type shareFakeBackend struct {
	mu   sync.Mutex
	jobs map[string]jobs.Job
}

func (f *shareFakeBackend) Create(_ context.Context, id string, spec jobs.Spec) (jobs.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j := jobs.Job{ID: id, Spec: spec, Status: jobs.Running, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	f.jobs[id] = j
	return j, nil
}
func (f *shareFakeBackend) Start(_ context.Context, id string) (jobs.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.jobs[id], nil
}
func (f *shareFakeBackend) Cancel(_ context.Context, _ string) error { return nil }
func (f *shareFakeBackend) Status(_ context.Context, _ string) (jobs.Status, error) {
	return jobs.Running, nil
}
func (f *shareFakeBackend) Result(_ context.Context, id string) (jobs.Result, error) {
	return jobs.Result{JobID: id, Status: jobs.Achieved, Summary: "ok"}, nil
}
func (f *shareFakeBackend) Stream(ctx context.Context, _ string, _ int64, _ func(eventlog.Envelope) error) error {
	<-ctx.Done()
	return ctx.Err()
}
func (f *shareFakeBackend) Patch(_ context.Context, _ string) ([]byte, error) {
	return []byte("diff --git a/a.txt b/a.txt\n"), nil
}
func (f *shareFakeBackend) Do(_ context.Context, _ string, path string, _ []byte) (int, []byte, error) {
	if strings.HasSuffix(path, "/goal") {
		return http.StatusOK, []byte(`{"job":{"status":"running","spec":{"objective":"promoted"}}}`), nil
	}
	return http.StatusOK, []byte(`{"ok":true}`), nil
}

func newShareTestServer(t *testing.T, authCfg AuthConfig, nowFn func() time.Time) (*Server, *httptest.Server, string, string) {
	t.Helper()
	fb := &shareFakeBackend{jobs: map[string]jobs.Job{}}
	cfg := Config{
		StateDir:       t.TempDir(),
		PublicURL:      "http://gw.test",
		Auth:           authCfg,
		Backends:       []BackendConfig{{Name: "fake", Type: "local", URL: "http://127.0.0.1:1", Token: "t"}},
		DefaultBackend: "fake",
		Now:            nowFn,
		CustomBackends: map[string]Backend{"fake": fb},
	}
	srv := must(NewServer(cfg))
	t.Cleanup(func() { _ = srv.Close() })
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	owner := "dev-token"
	if authCfg.Mode == "cloudflare-access" {
		owner = "alice@example.com"
	}
	ctx := context.Background()
	spec := jobs.Spec{Objective: "build app", Repo: jobs.RepoSpec{Path: "/tmp/repo"}}
	jobA := must(srv.reg.CreateJob(ctx, Record{ID: "job-share000000a", Backend: "fake", BackendRef: "job-share000000a", Owner: owner, Spec: spec, Status: jobs.Running}))
	jobB := must(srv.reg.CreateJob(ctx, Record{ID: "job-share000000b", Backend: "fake", BackendRef: "job-share000000b", Owner: owner, Spec: spec, Status: jobs.Running}))
	_, _ = srv.reg.AppendEvent(ctx, jobA.ID, eventlog.Envelope{Type: "job_created", Payload: spec})
	_ = srv.reg.SaveResult(ctx, jobA.ID, jobs.Result{JobID: jobA.ID, Status: jobs.Achieved, Summary: "done", PRURL: "https://github.com/erain/glue-sandbox/pull/1"})
	return srv, ts, jobA.ID, jobB.ID
}

func doReq(t *testing.T, cli *http.Client, method, url, bearer string, ck *http.Cookie, csrf, body string) (int, map[string]any, *http.Response) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if ck != nil {
		req.AddCookie(ck)
	}
	if csrf != "" {
		req.Header.Set("X-Glue-CSRF", csrf)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var doc map[string]any
	_ = json.Unmarshal(raw, &doc)
	return resp.StatusCode, doc, resp
}

func TestSharesRoleMatrixRevocationTTLAndIsolation(t *testing.T) {
	var logBuf bytes.Buffer
	origLogOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origLogOut) })

	var mu sync.Mutex
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }

	srv, ts, jobA, jobB := newShareTestServer(t, AuthConfig{Mode: "dev-token", Token: "owner-tok"}, nowFn)
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	createShare := func(role, label, ttl string, appOnly bool) Share {
		payload, _ := json.Marshal(map[string]any{"role": role, "label": label, "ttl": ttl, "app_only": appOnly})
		st, doc, _ := doReq(t, noRedir, http.MethodPost, ts.URL+"/v1/jobs/"+jobA+"/shares", "owner-tok", nil, "", string(payload))
		if st != http.StatusCreated {
			t.Fatalf("create share %s: status=%d doc=%v", role, st, doc)
		}
		raw, _ := json.Marshal(doc)
		var sh Share
		_ = json.Unmarshal(raw, &sh)
		return sh
	}

	// Verify invalid inputs rejected.
	if st, _, _ := doReq(t, noRedir, http.MethodPost, ts.URL+"/v1/jobs/"+jobA+"/shares", "owner-tok", nil, "", `{"role":"admin"}`); st != http.StatusBadRequest {
		t.Fatalf("invalid role status=%d, want 400", st)
	}
	if st, _, _ := doReq(t, noRedir, http.MethodPost, ts.URL+"/v1/jobs/"+jobA+"/shares", "owner-tok", nil, "", `{"role":"viewer","ttl":"-5m"}`); st != http.StatusBadRequest {
		t.Fatalf("negative ttl status=%d, want 400", st)
	}

	viewerSh := createShare("viewer", "Read only", "2h", false)
	partSh := createShare("participant", "Collaborator", "2h", false)
	editorSh := createShare("editor", "Co-pilot", "2h", false)
	appViewerSh := createShare("viewer", "App view", "2h", true)
	appPartSh := createShare("participant", "App tweak", "2h", true)

	// Confirm raw token is NOT persisted in SQLite and NOT returned by ListShares.
	var storedHash string
	if err := srv.reg.store.DB.QueryRow("SELECT token_hash FROM shares WHERE id=?", viewerSh.ID).Scan(&storedHash); err != nil || storedHash == viewerSh.Token || len(storedHash) != 64 {
		t.Fatalf("unexpected token_hash: %q err=%v", storedHash, err)
	}
	if st, listDoc, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/v1/jobs/"+jobA+"/shares", "owner-tok", nil, "", ""); st != http.StatusOK {
		t.Fatalf("list shares: %d %v", st, listDoc)
	} else if raw, _ := json.Marshal(listDoc); strings.Contains(string(raw), "share_") {
		t.Fatalf("list shares leaked raw share token: %s", raw)
	}

	joinGuest := func(sh Share, wantLoc string) (*http.Cookie, string) {
		st, _, resp := doReq(t, noRedir, http.MethodGet, ts.URL+"/s/"+sh.Token, "", nil, "", "")
		if st != http.StatusFound || resp.Header.Get("Location") != wantLoc {
			t.Fatalf("join %s: status=%d loc=%q want=%q", sh.Role, st, resp.Header.Get("Location"), wantLoc)
		}
		var ck *http.Cookie
		for _, c := range resp.Cookies() {
			if c.Name == "glue_session" {
				ck = c
			}
		}
		if ck == nil || !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode {
			t.Fatalf("bad guest cookie: %+v", ck)
		}
		stMe, me, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/v1/me", "", ck, "", "")
		if stMe != http.StatusOK || me["role"] != sh.Role || me["scoped_job_id"] != jobA || me["app_only"] != sh.AppOnly {
			t.Fatalf("/v1/me mismatch for %s: st=%d doc=%v", sh.Role, stMe, me)
		}
		return ck, me["csrf_token"].(string)
	}

	vCk, vCSRF := joinGuest(viewerSh, "/#/jobs/"+jobA)
	pCk, pCSRF := joinGuest(partSh, "/#/jobs/"+jobA)
	eCk, eCSRF := joinGuest(editorSh, "/#/jobs/"+jobA)
	avCk, avCSRF := joinGuest(appViewerSh, "/apps/"+jobA+"/")
	apCk, apCSRF := joinGuest(appPartSh, "/apps/"+jobA+"/")

	// Verify access logs redacted raw share tokens.
	if strings.Contains(logBuf.String(), viewerSh.Token) || !strings.Contains(logBuf.String(), "/s/[REDACTED]") {
		t.Fatalf("access log leaked or failed to redact share token: %s", logBuf.String())
	}

	// Verify CSRF enforcement on guest cookie mutations.
	if st, _, _ := doReq(t, noRedir, http.MethodPost, ts.URL+"/v1/jobs/"+jobA+"/messages", "", pCk, "", `{"text":"hi"}`); st != http.StatusForbidden {
		t.Fatalf("guest POST without CSRF got %d, want 403", st)
	}

	type checkCase struct {
		name   string
		method string
		path   string
		body   string
		ck     *http.Cookie
		csrf   string
		want   int
	}
	cases := []checkCase{
		// Viewer capabilities & boundaries.
		{"viewer list jobs scoped", http.MethodGet, "/v1/jobs", "", vCk, "", http.StatusOK},
		{"viewer get jobA", http.MethodGet, "/v1/jobs/" + jobA, "", vCk, "", http.StatusOK},
		{"viewer get events", http.MethodGet, "/v1/jobs/" + jobA + "/events?cached=1", "", vCk, "", http.StatusOK},
		{"viewer get permissions", http.MethodGet, "/v1/jobs/" + jobA + "/permissions", "", vCk, "", http.StatusOK},
		{"viewer get patch", http.MethodGet, "/v1/jobs/" + jobA + "/patch", "", vCk, "", http.StatusOK},
		{"viewer get result", http.MethodGet, "/v1/jobs/" + jobA + "/result", "", vCk, "", http.StatusOK},
		{"viewer cross-job forbidden", http.MethodGet, "/v1/jobs/" + jobB, "", vCk, "", http.StatusForbidden},
		{"viewer post messages forbidden", http.MethodPost, "/v1/jobs/" + jobA + "/messages", `{"text":"x"}`, vCk, vCSRF, http.StatusForbidden},
		{"viewer post answers forbidden", http.MethodPost, "/v1/jobs/" + jobA + "/answers", `{"answer":"x"}`, vCk, vCSRF, http.StatusForbidden},
		{"viewer post goal forbidden", http.MethodPost, "/v1/jobs/" + jobA + "/goal", `{}`, vCk, vCSRF, http.StatusForbidden},
		{"viewer delete forbidden", http.MethodDelete, "/v1/jobs/" + jobA, "", vCk, vCSRF, http.StatusForbidden},
		{"viewer tokens forbidden", http.MethodGet, "/v1/tokens", "", vCk, "", http.StatusForbidden},
		{"viewer create job forbidden", http.MethodPost, "/v1/jobs", `{}`, vCk, vCSRF, http.StatusForbidden},
		{"viewer shares forbidden", http.MethodGet, "/v1/jobs/" + jobA + "/shares", "", vCk, "", http.StatusForbidden},

		// Participant capabilities & boundaries.
		{"participant post messages ok", http.MethodPost, "/v1/jobs/" + jobA + "/messages", `{"text":"tweak color"}`, pCk, pCSRF, http.StatusOK},
		{"participant post answers ok", http.MethodPost, "/v1/jobs/" + jobA + "/answers", `{"answer":"yes"}`, pCk, pCSRF, http.StatusOK},
		{"participant perm decision forbidden", http.MethodPost, "/v1/jobs/" + jobA + "/permissions/p1/decision", `{"allow":true}`, pCk, pCSRF, http.StatusForbidden},
		{"participant goal forbidden", http.MethodPost, "/v1/jobs/" + jobA + "/goal", `{}`, pCk, pCSRF, http.StatusForbidden},
		{"participant continue forbidden", http.MethodPost, "/v1/jobs/" + jobA + "/continue", `{}`, pCk, pCSRF, http.StatusForbidden},
		{"participant pr forbidden", http.MethodPost, "/v1/jobs/" + jobA + "/pr", `{}`, pCk, pCSRF, http.StatusForbidden},
		{"participant delete forbidden", http.MethodDelete, "/v1/jobs/" + jobA, "", pCk, pCSRF, http.StatusForbidden},
		{"participant shares forbidden", http.MethodPost, "/v1/jobs/" + jobA + "/shares", `{"role":"viewer"}`, pCk, pCSRF, http.StatusForbidden},
		{"participant cross-job forbidden", http.MethodPost, "/v1/jobs/" + jobB + "/messages", `{"text":"x"}`, pCk, pCSRF, http.StatusForbidden},

		// Editor capabilities & boundaries.
		{"editor perm decision ok", http.MethodPost, "/v1/jobs/" + jobA + "/permissions/p1/decision", `{"allow":true}`, eCk, eCSRF, http.StatusOK},
		{"editor goal ok", http.MethodPost, "/v1/jobs/" + jobA + "/goal", `{}`, eCk, eCSRF, http.StatusOK},
		{"editor continue ok", http.MethodPost, "/v1/jobs/" + jobA + "/continue", `{}`, eCk, eCSRF, http.StatusOK},
		{"editor pr ok", http.MethodPost, "/v1/jobs/" + jobA + "/pr", `{}`, eCk, eCSRF, http.StatusOK},
		{"editor cancel ok", http.MethodDelete, "/v1/jobs/" + jobA, "", eCk, eCSRF, http.StatusAccepted},
		{"editor purge forbidden", http.MethodDelete, "/v1/jobs/" + jobA + "?purge=true", "", eCk, eCSRF, http.StatusForbidden},
		{"editor shares forbidden", http.MethodPost, "/v1/jobs/" + jobA + "/shares", `{"role":"viewer"}`, eCk, eCSRF, http.StatusForbidden},
		{"editor cross-job forbidden", http.MethodGet, "/v1/jobs/" + jobB, "", eCk, "", http.StatusForbidden},

		// App-only boundaries.
		{"app-only viewer list jobs forbidden", http.MethodGet, "/v1/jobs", "", avCk, "", http.StatusForbidden},
		{"app-only viewer get job ok", http.MethodGet, "/v1/jobs/" + jobA, "", avCk, "", http.StatusOK},
		{"app-only viewer get patch forbidden", http.MethodGet, "/v1/jobs/" + jobA + "/patch", "", avCk, "", http.StatusForbidden},
		{"app-only viewer post messages forbidden", http.MethodPost, "/v1/jobs/" + jobA + "/messages", `{"text":"x"}`, avCk, avCSRF, http.StatusForbidden},
		{"app-only participant list jobs forbidden", http.MethodGet, "/v1/jobs", "", apCk, "", http.StatusForbidden},
		{"app-only participant post messages ok", http.MethodPost, "/v1/jobs/" + jobA + "/messages", `{"text":"tweak"}`, apCk, apCSRF, http.StatusOK},
		{"app-only participant get patch forbidden", http.MethodGet, "/v1/jobs/" + jobA + "/patch", "", apCk, "", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, doc, _ := doReq(t, noRedir, tc.method, ts.URL+tc.path, "", tc.ck, tc.csrf, tc.body)
			if st != tc.want {
				t.Fatalf("%s %s: status=%d, want %d (doc=%v)", tc.method, tc.path, st, tc.want, doc)
			}
		})
	}

	// Verify GET /v1/jobs for non-app-only guest returns strictly 1 job (jobA, never jobB).
	if st, listDoc, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/v1/jobs", "", vCk, "", ""); st != http.StatusOK {
		t.Fatalf("guest list jobs: %d", st)
	} else if arr := listDoc["jobs"].([]any); len(arr) != 1 || arr[0].(map[string]any)["id"] != jobA {
		t.Fatalf("guest list jobs leaked other jobs: %v", arr)
	}

	// Verify Bearer share_<token> works for CLI/API guest access.
	if st, _, _ := doReq(t, noRedir, http.MethodPost, ts.URL+"/v1/jobs/"+jobA+"/messages", partSh.Token, nil, "", `{"text":"via bearer"}`); st != http.StatusOK {
		t.Fatalf("bearer participant message got %d, want 200", st)
	}
	if st, _, _ := doReq(t, noRedir, http.MethodPost, ts.URL+"/v1/jobs/"+jobA+"/messages", viewerSh.Token, nil, "", `{"text":"denied"}`); st != http.StatusForbidden {
		t.Fatalf("bearer viewer message got %d, want 403", st)
	}

	// Instant revocation: revoking partSh immediately invalidates cookie session, bearer token, and /s/<token>.
	if st, _, _ := doReq(t, noRedir, http.MethodDelete, ts.URL+"/v1/jobs/"+jobA+"/shares/"+partSh.ID, "owner-tok", nil, "", ""); st != http.StatusOK {
		t.Fatalf("revoke share got %d, want 200", st)
	}
	if st, _, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/v1/jobs/"+jobA, "", pCk, "", ""); st != http.StatusUnauthorized {
		t.Fatalf("revoked guest cookie got %d, want 401", st)
	}
	if st, _, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/v1/jobs/"+jobA, partSh.Token, nil, "", ""); st != http.StatusUnauthorized {
		t.Fatalf("revoked share bearer got %d, want 401", st)
	}
	if st, _, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/s/"+partSh.Token, "", nil, "", ""); st != http.StatusNotFound {
		t.Fatalf("revoked /s/<token> got %d, want 404", st)
	}

	// TTL expiration: advance clock past 2h -> existing viewer session gets 401 and /s/<token> gets 404.
	mu.Lock()
	now = now.Add(3 * time.Hour)
	mu.Unlock()
	if st, _, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/v1/jobs/"+jobA, "", vCk, "", ""); st != http.StatusUnauthorized {
		t.Fatalf("expired guest cookie got %d, want 401", st)
	}
	if st, _, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/s/"+viewerSh.Token, "", nil, "", ""); st != http.StatusNotFound {
		t.Fatalf("expired /s/<token> got %d, want 404", st)
	}
}

func TestGuestSessionWorksUnderCloudflareAccessMode(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	srv, ts, jobA, _ := newShareTestServer(t, AuthConfig{
		Mode:          "cloudflare-access",
		TeamDomain:    "myteam.cloudflareaccess.com",
		AUD:           "aud-cf-1",
		AllowedEmails: []string{"alice@example.com"},
	}, func() time.Time { return now })

	sh := must(srv.reg.CreateShare(t.Context(), jobA, "alice@example.com", ShareRoleParticipant, "guest", false, time.Hour))
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// Guest has NO Cloudflare Access JWT header, visits /s/<token>, and accesses jobA cleanly.
	st, _, resp := doReq(t, noRedir, http.MethodGet, ts.URL+"/s/"+sh.Token, "", nil, "", "")
	if st != http.StatusFound {
		t.Fatalf("guest join under cf-access mode got %d", st)
	}
	ck := resp.Cookies()[0]
	stMe, me, _ := doReq(t, noRedir, http.MethodGet, ts.URL+"/v1/me", "", ck, "", "")
	if stMe != http.StatusOK || me["role"] != ShareRoleParticipant {
		t.Fatalf("guest /v1/me under cf-access got %d %v", stMe, me)
	}
	if stMsg, _, _ := doReq(t, noRedir, http.MethodPost, ts.URL+"/v1/jobs/"+jobA+"/messages", "", ck, me["csrf_token"].(string), `{"text":"hello"}`); stMsg != http.StatusOK {
		t.Fatalf("guest message under cf-access got %d, want 200", stMsg)
	}
}

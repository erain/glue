// Copyright (c) 2026 Yu YI. Licensed under the MIT License.

package axbackend

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/erain/glue/internal/eventlog"
	"github.com/erain/glue/jobs"
)

func TestParseCredentialSecretsEnv(t *testing.T) {
	got := ParseCredentialSecretsEnv("gemini=ax-system/glue-ax-credentials/GEMINI_API_KEY, openrouter=my-secret/OPENROUTER_API_KEY, bad=onlyone, =missing")
	check(t, len(got) == 2, "len = %d (%+v)", len(got), got)
	check(t, got["gemini"].URI("ax-system") == "ate-secret://k8s.io/default/ax-system/glue-ax-credentials/GEMINI_API_KEY", "gemini uri = %q", got["gemini"].URI("ax-system"))
	check(t, got["openrouter"].URI("custom-ns") == "ate-secret://k8s.io/default/custom-ns/my-secret/OPENROUTER_API_KEY", "openrouter uri = %q", got["openrouter"].URI("custom-ns"))
}

func TestGatewayCredentialInjectionPlaceholderAndRules(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "AIzaRealSecretShouldNeverEnterSandbox")
	t.Setenv("OPENROUTER_API_KEY", "sk-or-real-secret-never-enter")
	t.Setenv("GLUE_GITHUB_TOKEN", "ghp_realGitHubTokenNeverEnter")

	var pushed []jobs.Credentials
	var mu sync.Mutex
	cp, _, opts, _ := newFakeBackendEnv(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/credentials" {
			var c jobs.Credentials
			_ = json.NewDecoder(r.Body).Decode(&c)
			mu.Lock()
			pushed = append(pushed, c)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		jobID := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/jobs/"), "/")[0]
		_, _ = fmt.Fprintf(w, `{"id":%q,"status":"running","credentials":"present"}`, jobID)
	})
	opts.Credentials = jobs.Credentials{
		GitHubToken:  "ghp_optsRealTokenNeverEnter",
		ProviderKeys: map[string]string{"gemini": "AIzaOptsReal", "GEMINI_API_KEY": "AIzaOptsRealEnv"},
	}
	opts.CredentialSecrets = map[string]CredentialSecretRef{
		"gemini":     {Namespace: "ax-system", Secret: "glue-ax-credentials", Key: "GEMINI_API_KEY"},
		"openrouter": {Secret: "glue-ax-credentials", Key: "OPENROUTER_API_KEY"},
		"github":     {Namespace: "ax-system", Secret: "glue-ax-credentials", Key: "GITHUB_TOKEN"},
		"github_git": {Namespace: "ax-system", Secret: "glue-ax-credentials", Key: "GITHUB_GIT_BASIC"},
	}
	b := must(NewBackend(t.Context(), opts))(t)
	t.Cleanup(func() { _ = b.Close() })

	id := "job-zerosecret01"
	must(b.Submit(t.Context(), id, jobs.Spec{Objective: "Zero secret", Repo: jobs.RepoSpec{URL: "https://github.com/erain/glue-sandbox"}}))(t)

	cp.mu.Lock()
	gw := cp.gateways[GatewayName(id)]
	cp.mu.Unlock()
	check(t, gw != nil, "missing gateway")

	httpsByHost := map[string]struct{ header, prefix, uri string }{}
	var passthrough []string
	for _, r := range gw.GetSpec().GetEgress() {
		if h := r.GetHttps(); h != nil {
			check(t, len(h.GetHostnames()) == 1 && len(h.GetEffects().GetReplaceHeaders()) == 1, "unexpected https rule: %+v", h)
			rh := h.GetEffects().GetReplaceHeaders()[0]
			httpsByHost[h.GetHostnames()[0]] = struct{ header, prefix, uri string }{rh.GetHeader(), rh.GetPrefix(), rh.GetCredentialUri()}
		}
		if tp := r.GetTlsPassthrough(); tp != nil {
			passthrough = append(passthrough, tp.GetHostnames()...)
		}
	}
	check(t, httpsByHost["generativelanguage.googleapis.com"] == struct{ header, prefix, uri string }{"x-goog-api-key", "", "ate-secret://k8s.io/default/ax-system/glue-ax-credentials/GEMINI_API_KEY"}, "gemini rule = %+v", httpsByHost)
	check(t, httpsByHost["openrouter.ai"] == struct{ header, prefix, uri string }{"Authorization", "Bearer ", "ate-secret://k8s.io/default/ax-system/glue-ax-credentials/OPENROUTER_API_KEY"}, "openrouter rule = %+v", httpsByHost)
	check(t, httpsByHost["api.github.com"] == struct{ header, prefix, uri string }{"Authorization", "Bearer ", "ate-secret://k8s.io/default/ax-system/glue-ax-credentials/GITHUB_TOKEN"}, "github api rule = %+v", httpsByHost)
	check(t, httpsByHost["github.com"] == struct{ header, prefix, uri string }{"Authorization", "Basic ", "ate-secret://k8s.io/default/ax-system/glue-ax-credentials/GITHUB_GIT_BASIC"}, "github git rule = %+v", httpsByHost)

	for _, intercepted := range []string{"generativelanguage.googleapis.com", "openrouter.ai", "api.github.com", "github.com"} {
		check(t, !slices.Contains(passthrough, intercepted), "intercepted host %s must not remain in tls_passthrough: %v", intercepted, passthrough)
	}
	check(t, slices.Contains(passthrough, "proxy.golang.org"), "non-intercepted hosts should stay in tls_passthrough: %v", passthrough)

	mu.Lock()
	defer mu.Unlock()
	check(t, len(pushed) == 1, "pushed count = %d", len(pushed))
	raw, _ := json.Marshal(pushed[0])
	s := string(raw)
	check(t, !strings.Contains(s, "AIza") && !strings.Contains(s, "sk-or-") && !strings.Contains(s, "ghp_"), "real secret leaked into sandbox credentials: %s", s)
	check(t, pushed[0].ProviderKeys["gemini"] == GatewayCredentialPlaceholder && pushed[0].ProviderKeys["openrouter"] == GatewayCredentialPlaceholder && pushed[0].GitHubToken == GatewayCredentialPlaceholder, "expected placeholders, got %+v", pushed[0])
	_, leakedEnvKey := pushed[0].ProviderKeys["gemini_api_key"]
	check(t, !leakedEnvKey, "env-named real key leaked: %+v", pushed[0].ProviderKeys)
}

func TestGatewayCredentialFallbackWhenUnconfigured(t *testing.T) {
	t.Setenv("GLUE_AX_CREDENTIAL_SECRETS", "")
	t.Setenv("GEMINI_API_KEY", "AIzaFallbackKey")
	cp, _, _, b := newFakeBackendEnv(t, credsHandler)
	id := "job-fallback0001"
	must(b.Create(t.Context(), id, jobs.Spec{Objective: "Fallback", Repo: jobs.RepoSpec{URL: "https://github.com/erain/glue-sandbox"}}))(t)
	cp.mu.Lock()
	rules := cp.gateways[GatewayName(id)].GetSpec().GetEgress()
	cp.mu.Unlock()
	check(t, len(rules) == 1 && rules[0].GetTlsPassthrough() != nil && rules[0].GetHttps() == nil, "expected single tls_passthrough rule, got %+v", rules)
	check(t, b.credentials().ProviderKeys["gemini"] == "AIzaFallbackKey", "expected fallback env key")
}

func TestGatewayCredentialValidationAndGitOnlyFailClosed(t *testing.T) {
	t.Setenv("GLUE_GITHUB_TOKEN", "ghp_realGitOnlyNeverEnter")
	_, _, opts, _ := newFakeBackendEnv(t, credsHandler)

	badOpts := opts
	badOpts.CredentialSecrets = map[string]CredentialSecretRef{
		"gemnii": {Secret: "glue-ax-credentials", Key: "GEMINI_API_KEY"},
	}
	_, err := NewBackend(t.Context(), badOpts)
	check(t, err != nil && strings.Contains(err.Error(), "gemnii") && strings.Contains(err.Error(), "gemini"), "expected unknown credential error, got %v", err)

	gitOnlyOpts := opts
	gitOnlyOpts.CredentialSecrets = map[string]CredentialSecretRef{
		"github_git": {Namespace: "ax-system", Secret: "glue-ax-credentials", Key: "GITHUB_GIT_BASIC"},
	}
	b := must(NewBackend(t.Context(), gitOnlyOpts))(t)
	t.Cleanup(func() { _ = b.Close() })
	check(t, b.credentials().GitHubToken == GatewayCredentialPlaceholder, "github_git-only config must fail closed to placeholder, got %q", b.credentials().GitHubToken)
}

func TestAXWorkspaceBindingOption(t *testing.T) {
	cp, _, opts, _ := newFakeBackendEnv(t, credsHandler)
	opts.Workspace = "prewarmed-go-ws"
	b := must(NewBackend(t.Context(), opts))(t)
	t.Cleanup(func() { _ = b.Close() })
	id := "job-wsbind000001"
	must(b.Create(t.Context(), id, jobs.Spec{Objective: "Bind workspace", Repo: jobs.RepoSpec{URL: "https://github.com/erain/glue-sandbox"}}))(t)
	cp.mu.Lock()
	wsRef := cp.tasks[TaskName(id)].GetSpec().GetWorkspace()
	cp.mu.Unlock()
	check(t, wsRef != nil && wsRef.GetName() == "prewarmed-go-ws" && wsRef.GetPath() == "/workspace", "workspace binding = %+v", wsRef)
}

func TestLiveAXZeroSecretGatewayCredentials(t *testing.T) {
	requireLiveAX(t)
	apiKey := strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	if apiKey == "" {
		if home, err := os.UserHomeDir(); err == nil {
			if raw, err := os.ReadFile(filepath.Join(home, ".env")); err == nil {
				for line := range strings.SplitSeq(string(raw), "\n") {
					if k, v, ok := strings.Cut(strings.TrimSpace(strings.TrimPrefix(line, "export ")), "="); ok && strings.TrimSpace(k) == "GEMINI_API_KEY" {
						apiKey = strings.Trim(strings.TrimSpace(v), `"'`)
					}
				}
			}
		}
	}
	if apiKey == "" {
		t.Skip("GEMINI_API_KEY required for live zero-secret gateway injection test")
	}
	ghTok := strings.TrimSpace(os.Getenv("GLUE_GITHUB_TOKEN"))
	if ghTok == "" {
		ghTok = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	}
	if ghTok == "" {
		if out, err := exec.CommandContext(t.Context(), "gh", "auth", "token").Output(); err == nil {
			ghTok = strings.TrimSpace(string(out))
		}
	}
	if ghTok == "" {
		t.Skip("GitHub token required to clone private erain/glue-sandbox")
	}

	kc, kctx, err := ResolveKubeTarget("", "")
	mustOK(t, err)
	secretName := fmt.Sprintf("glue-e2e-cred-%d", time.Now().Unix())
	manifest, _ := json.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      secretName,
			"namespace": DefaultAXNamespace,
			"labels":    map[string]string{"ax.io/credential": "true"},
		},
		"stringData": map[string]string{
			"GEMINI_API_KEY":   apiKey,
			"GITHUB_TOKEN":     ghTok,
			"GITHUB_GIT_BASIC": base64.StdEncoding.EncodeToString([]byte("x-access-token:" + ghTok)),
		},
	})
	cmd := exec.CommandContext(t.Context(), "kubectl", "--kubeconfig", kc, "--context", kctx, "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(string(manifest))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create credential secret: %v (%s)", err, out)
	}
	t.Cleanup(func() {
		_ = exec.Command("kubectl", "--kubeconfig", kc, "--context", kctx, "-n", DefaultAXNamespace, "delete", "secret", secretName, "--ignore-not-found").Run()
	})

	t.Setenv("GLUE_CONFIG_DIR", t.TempDir())
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GLUE_GITHUB_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Cleanup(func() { _ = StopTunnels("") })

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	b := must(NewBackend(ctx, Options{
		Connect: ConnectOptions{KubeConfig: kc, KubeContext: kctx},
		CredentialSecrets: map[string]CredentialSecretRef{
			"gemini":     {Namespace: DefaultAXNamespace, Secret: secretName, Key: "GEMINI_API_KEY"},
			"github":     {Namespace: DefaultAXNamespace, Secret: secretName, Key: "GITHUB_TOKEN"},
			"github_git": {Namespace: DefaultAXNamespace, Secret: secretName, Key: "GITHUB_GIT_BASIC"},
		},
	}))(t)
	t.Cleanup(func() { _ = b.Close() })
	creds := b.credentials()
	check(t, creds.ProviderKeys["gemini"] == GatewayCredentialPlaceholder && creds.GitHubToken == GatewayCredentialPlaceholder, "expected placeholders in backend credentials: %+v", creds)

	job := must(b.Submit(ctx, "", jobs.Spec{
		Objective: "Create gateway_injected.txt containing the exact single line 'gateway-injected-ok'.",
		Repo:      jobs.RepoSpec{URL: "https://github.com/erain/glue-sandbox.git", BaseRef: "main"},
		Provider:  "gemini",
		Model:     "gemini-3-flash-preview",
		Thinking:  "minimal",
		Delivery:  "none",
		Verify:    [][]string{{"grep", "-qx", "gateway-injected-ok", "gateway_injected.txt"}},
		Budgets:   jobs.Budgets{MaxIterations: 2},
	}))(t)
	t.Cleanup(func() {
		cCtx, cCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cCancel()
		_ = b.DeleteTask(cCtx, job.ID)
	})

	var lastSeq int64
	var done bool
	for !done && ctx.Err() == nil {
		err := b.Stream(ctx, job.ID, lastSeq, func(ev eventlog.Envelope) error {
			if ev.Seq > lastSeq {
				lastSeq = ev.Seq
			}
			if ev.Type == "job_done" {
				done = true
			}
			return nil
		})
		if done {
			break
		}
		if err != nil {
			time.Sleep(200 * time.Millisecond)
		}
	}
	res := must(b.Result(ctx, job.ID))(t)
	check(t, res.Status == jobs.Achieved && len(res.Verify) == 1 && res.Verify[0].ExitCode == 0, "zero-secret job result = %+v", res)
	t.Logf("zero-secret live AX job %s achieved with placeholder-only sandbox credentials (head=%s)", job.ID, res.HeadSHA)
}

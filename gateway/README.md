# `glue-gateway`

`gateway/` is an optional HTTP portal (`github.com/erain/glue/gateway`) for Glue coding jobs. Laptop and CLI users run jobs directly on AX via `glue --remote "<objective>"` and `glue job ...` without deploying a gateway; deploy `glue-gateway` when you want the mobile/desktop browser UI (`webui`), Cloudflare Access or GitHub OAuth sign-in, personal API tokens, idle AX task suspension, or public HTTPS access behind a [Cloudflare Tunnel](../deploy/cloudflared/README.md).

Deploy in-cluster with one command via `glue remote setup` (`glue-gateway` namespace, 0 AX worker slots while idle; [ADR-0021](../docs/adr/0021-opt-in-cluster-gateway-cloudflare-access.md)) or run out-of-cluster on a host/VM, delegating `type: ax` backends to `internal/axbackend`.

## Building and Running

```sh
cd gateway
go build -o /tmp/glue-gateway ./cmd/glue-gateway
/tmp/glue-gateway --quick [--tunnel]                # zero-YAML mode (~/.config/glue/gateway/token 0600, #token magic link + QR)
/tmp/glue-gateway --config /path/to/gateway.yaml    # full YAML configuration
```

`glue-gateway` listens on the configured TCP address and shuts down cleanly on `SIGINT` or `SIGTERM`.

## YAML Configuration Reference

Every configuration field is validated strictly (`KnownFields(true)` rejects unknown or legacy keys):

```yaml
# TCP address for the gateway HTTP server (optional; defaults to "127.0.0.1:8800").
listen: 127.0.0.1:8800

# External base URL used when constructing public links (optional; trailing "/" trimmed).
public_url: http://127.0.0.1:8800

# Trust X-Forwarded-Proto: https from Cloudflare Tunnel / reverse proxy to set HSTS and Secure cookies (optional; or GLUE_TRUST_FORWARDED_PROTO=1).
trust_forwarded_proto: false

# Maximum HTTP request body size in bytes (optional; defaults to 1048576 / 1 MiB).
max_body_bytes: 1048576

# Directory storing the SQLite registry database (events.sqlite) (required).
state_dir: /var/lib/glue-gateway

# Client authentication configuration (required).
auth:
  # Authentication mode: "cloudflare-access" (Zero Trust Cf-Access-Jwt-Assertion), "github" (OAuth App + allowlist), or "dev-token" (local dev only; refused on https:// public_url unless --insecure-dev is passed).
  mode: cloudflare-access
  # Cloudflare Access team domain, Application Audience tag, and optional exact/@domain allowlist (required/used when mode: cloudflare-access; or GLUE_CF_ACCESS_TEAM_DOMAIN / GLUE_CF_ACCESS_AUD / GLUE_ALLOWED_EMAILS; optional certs_url defaults to https://<team_domain>/cdn-cgi/access/certs).
  team_domain: myteam.cloudflareaccess.com
  aud: replace-with-cloudflare-access-aud
  allowed_emails: [you@example.com]
  # GitHub OAuth App credentials (required when mode: github; or set GLUE_GITHUB_CLIENT_ID / GLUE_GITHUB_CLIENT_SECRET).
  client_id: replace-with-github-oauth-client-id
  client_secret: replace-with-github-oauth-client-secret
  # Case-insensitive allowlist of GitHub usernames permitted to sign in (required when mode: github; or comma-separated GLUE_ALLOWED_LOGINS).
  allowed_logins:
    - your-github-login
  # Server-side browser session TTLs (optional; default to 168h absolute and 24h idle).
  session_absolute_ttl: 168h
  session_idle_ttl: 24h
  # Per-IP authentication rate limit per minute (optional; defaults to 30).
  rate_limit_per_min: 30
  # Shared bearer / login token for mode: dev-token (or read from GLUE_GATEWAY_TOKEN).
  # token: replace-with-gateway-token

# One or more execution backends (required; unique names).
backends:
  - # Logical backend identifier used in job specs and ?backend=<name> (required).
    name: ax
    # Backend implementation type ("ax" or "local").
    type: ax
    # AX atespace where Workspaces and Tasks are created (defaults to "default").
    atespace: default
    # Digest-pinned AX task image reference (defaults to GLUE_AX_IMAGE / GLUE_TASK_IMAGE / ~/.cache/glue/ax-dev/images.env, then the published ghcr.io/erain/glue-task image).
    image: localhost:5001/glue-task@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
    # Per-task resource limits (defaults to cpu: "2", memory: "4Gi", or GLUE_AX_CPU / GLUE_AX_MEMORY).
    resources:
      cpu: "2"
      memory: "4Gi"
    # Optional TLS passthrough port-443 egress allowlist (defaults to GitHub, Go module proxy, Gemini, and OpenRouter hosts).
    egress_hosts:
      - github.com
      - api.github.com
      - codeload.github.com
      - proxy.golang.org
      - sum.golang.org
      - storage.googleapis.com
      - generativelanguage.googleapis.com
      - openrouter.ai
    # Optional zero-secret AX Gateway credential injection (references K8s Secrets in ax-system labeled ax.io/credential=true; or GLUE_AX_CREDENTIAL_SECRETS).
    # credential_secrets:
    #   gemini: {namespace: ax-system, secret: glue-ax-credentials, key: GEMINI_API_KEY}
    # Optional AX server gRPC endpoint (defaults to "" so internal/axbackend auto-tunnels via kubectl).
    # ax_server: 127.0.0.1:8080
    # Optional kubeconfig path and context for AX target discovery (fall back to GLUE_AX_KUBECONFIG / GLUE_AX_CONTEXT / KUBECONFIG / ~/.kube/config).
    # kube_config: /etc/glue-gateway/kubeconfig
    # kube_context: kind-glue-ax

  - name: local
    type: local
    # Base HTTP URL of an upstream glue serve instance (required for type: local).
    url: http://127.0.0.1:8787
    # Bearer token for authenticating upstream requests to glue serve (required for type: local).
    token: replace-with-local-daemon-token

# Default backend when a job submission omits backend (optional; defaults to backends[0].name).
default_backend: ax

# Idle duration in waiting_for_input (with no live SSE viewer) before AX SuspendTask (optional; defaults to 2m).
suspend_after: 2m

# Maximum wait for AX ResumeTask + Running/WorkspaceReady on demand (optional; defaults to 1m).
resume_timeout: 1m

# Whether to call AX SuspendTask after caching Result when a job finishes (optional; defaults to true).
suspend_on_finish: true

# Duration to retain terminal AX Tasks/Workspaces before deleting them (optional; defaults to 168h / GLUE_RETAIN_TASKS).
retain_tasks: 168h
```

Runtime credentials pushed in memory to AX tasks (`github_token` and `provider_keys`) are read from `credentials` in `gateway.yaml` or picked up automatically from `GLUE_GITHUB_TOKEN` / `GITHUB_TOKEN` / `gh auth token` and `GEMINI_API_KEY`, `OPENROUTER_API_KEY`, `DEEPSEEK_API_KEY`, `NVIDIA_API_KEY`, and `OPENAI_API_KEY`.

## AX Backend (`internal/axbackend`)

For `type: ax` backends, `glue-gateway` delegates to `internal/axbackend.Backend` — the exact same AX lifecycle and transport engine used by `glue --remote`:

1. **Client auto-tunneling & shared task HMAC:** `axbackend.Connect` discovers the target Kubernetes context (`kube_config` / `kube_context` or ambient environment), manages local port-forwards and short-lived router TLS / control credentials automatically in `TunnelDir()`, and shares the cluster's `ax-system/glue-ax-task-hmac` Secret so jobs submitted via `glue-gateway` and direct `glue job --ax` interoperate seamlessly.
2. **Ordered provisioning & reconciliation:** `Create` updates the AX `Workspace` (`glue-<job-id>-ws`, `dir: "."`, `depth: 1`, `.glue/token`) and creates the AX `Task` (`glue-<job-id>`). Ambiguous transport failures record `submit_unknown` and reconcile via `GetTask` before retrying so duplicate tasks are never created. `Start` configures task egress before calling `ResumeTask`, waits for `Running` + `WorkspaceReady=True`, pushes credentials in memory (`POST /v1/credentials`), and starts the job.
3. **Zero-wakeup read-only views:** Status reads (`GET /v1/jobs`, `GET /v1/jobs/{id}`, `GET /v1/jobs/{id}/permissions`, cached `/events`, cached `/result`, and `GET /v1/jobs/{id}/patch`, which serves live or cached unified diffs and returns `409 Conflict` when suspended without a cached patch) never wake a `Suspended` task.
4. **Idle & terminal suspend and on-demand resume:** When a job stays in `waiting_for_input` (including interactive `awaiting_turn` workspaces) longer than `suspend_after` (default `2m`) with no live SSE viewer attached, the watcher calls `SuspendTask`, marks the job `suspended` (`status_reason: "waiting_for_input"`), and appends `task_suspended`. When a job finishes (`job_done`) and `suspend_on_finish` is enabled (default `true`), the watcher caches `Result` in SQLite and calls `SuspendTask` (`status_reason: "finished"`). State-changing actions (`approve`/`deny`, `messages` (with `?interrupt=true` forwarded), `answers`, `continue`, `goal` escalation via `POST /v1/jobs/{id}/goal`, `cancel`) or live SSE stream attachments resume the task within `resume_timeout`, append `task_resumed`, reconnect using the last upstream sequence number, and remap re-issued permission IDs (`original_permission_id` + `permission_id`).
5. **Result persistence, task retention, purge, and orphan reconciliation:** On terminal status, the gateway persists `result_json` in SQLite before any task deletion. After `retain_tasks` (default `168h`), `deleteJobTask` deletes the AX task resources and marks `task_deleted: true` while keeping the SQLite record, events, and result. `DELETE /v1/jobs/{id}?purge=true` (`glue job delete --server ... <id>`) deletes the backend task and purges all SQLite rows for that job. Startup and `GET /v1/diagnostics` report any orphan `glue-*` tasks without deleting them.

## SQLite Registry and Event Cache

`OpenRegistry(state_dir)` opens `<state_dir>/events.sqlite` (WAL mode) with five tables:

- `jobs(id, backend, backend_ref, owner, spec_json, status, created_at, updated_at, last_seq, result_json)`: tracks each gateway-allocated job ID, owning backend, owning user login (`owner`), job specification, derived lifecycle status, highest mirrored sequence number, and cached completion `jobs.Result`.
- `events(run_id, seq, payload_json, PRIMARY KEY(run_id, seq))`: stores an immutable copy of every `eventlog.Envelope` streamed from the backend.
- `sessions(id, login, github_id, csrf_token, role, scoped_job_id, share_id, app_only, created_at, last_seen_at, expires_at)`: stores server-side browser sessions (both owner sessions and scoped share-link guest sessions) with random 256-bit IDs, `HttpOnly; Secure; SameSite=Lax` cookies, 7-day absolute TTL, 24-hour idle TTL, and `X-Glue-CSRF` double-submit enforcement.
- `api_tokens(id, name, owner, token_hash, prefix, created_at, last_used_at)`: stores SHA-256-hashed personal API tokens for CLI `Authorization: Bearer <token>` authentication.
- `shares(id, job_id, role, label, token_hash, app_only, created_by, created_at, expires_at, revoked_at)`: stores SHA-256-hashed scoped zero-account share links with optional TTL expiration and instant revocation.

## Scoped Zero-Account Share Links

Owners can invite collaborators into a single workspace without requiring a GitHub or Cloudflare Access account:

- `POST /v1/jobs/{id}/shares`: owner-only; creates a share link (`{"role":"viewer|participant|editor","label":"...","app_only":false,"ttl":"24h"}`) and returns a one-time `/s/<token>` URL. Raw tokens are never stored in SQLite and are redacted in access logs (`/s/[REDACTED]`).
- `GET /v1/jobs/{id}/shares`: owner-only; lists active and revoked share metadata (never returns raw tokens).
- `DELETE /v1/jobs/{id}/shares/{share_id}`: owner-only; revokes the share and immediately deletes all active guest sessions minted from it (`401` on next request).
- `GET /s/{token}`: public guest entry; validates the share token, mints a scoped `HttpOnly; SameSite=Lax` `glue_session` cookie (bound to `(job_id, role, share_id, app_only)`), and redirects to `/#/jobs/{id}` (or `/apps/{id}/` when `app_only: true`). Guests may also authenticate API calls with `Authorization: Bearer share_<token>`.

| Role | Allowed on scoped job | Forbidden (`403`) |
| :--- | :--- | :--- |
| `viewer` | `GET` job, events, permissions, patch, result; scoped `GET /v1/jobs` | All mutations (`messages`, `answers`, `permissions/decision`, `goal`, `continue`, `pr`, `DELETE`), shares, tokens, other jobs |
| `participant` | `viewer` + `POST /messages`, `POST /answers` | `permissions/decision`, `goal`, `continue`, `pr`, `DELETE`, shares, tokens, other jobs |
| `editor` | `participant` + `permissions/decision`, `start`, `continue`, `goal`, `pr`, `DELETE` (cancel) | `DELETE ?purge=true`, shares management, tokens, creating jobs, other jobs |
| `app_only: true` | `GET /v1/jobs/{id}` (plus `POST /messages`, `POST /answers`, `GET /events` for `participant`/`editor`) and `/apps/{id}/` | `GET /v1/jobs`, `patch`, `result`, `permissions`, `pr`, `goal`, `continue`, `DELETE`, shares, other jobs |

## Live Sandbox Apps (`/apps/{id}/`)

Any job workspace can host an interactive web micro-app under `.glue/app/`:

- **Static + KV mode (zero server process):** Place `index.html` (plus any CSS/JS assets) in `<workspace>/.glue/app/`. `glue serve` serves static files strictly confined via `os.OpenRoot` (blocking `..` and symlink escapes) and provides a durable JSON KV store at relative `./kv` and `./kv/{key}` persisted atomically in `.glue/app/data.json` (surviving AX `SuspendTask`/`ResumeTask`).
- **Dynamic port mode:** Place `.glue/app/app.json` (`{"title": "...", "port": 3000, "entry": "/"}`) to proxy `/apps/{id}/*` directly to `<task>:3000` over `atenet-router` (port `8080` is reserved and rejected).
- **Serverless auto-wakeup & security isolation:** Visiting `/apps/{id}/` deduplicates concurrent wakeups (`wakeIfSuspended`), resumes suspended or finished AX tasks automatically, resets idle timers, strips visitor `Cookie`/`Authorization`/`Cf-Access-Jwt-Assertion`/`X-Glue-CSRF` headers before forwarding into the sandbox, strips `Set-Cookie` from sandbox responses, enforces `Content-Security-Policy` (`frame-ancestors 'self'; base-uri 'self'; form-action 'self'`) + `X-Content-Type-Options: nosniff`, and restricts `viewer` share guests to read-only `GET`/`HEAD`.

## Cloudflare Access (Recommended), GitHub OAuth, and Personal API Tokens

0. **Cloudflare Access (`auth.mode: cloudflare-access`, zero OAuth App setup):** Protect `<public_url>` with a Cloudflare Zero Trust Self-hosted Application and set `team_domain` + `aud` (plus optional `allowed_emails`). `glue-gateway` verifies `Cf-Access-Jwt-Assertion` (`RS256`/`ES256`) against cached JWKS keys and mints the `HttpOnly` `glue_session` cookie + `csrf_token` automatically on `GET /v1/session` with zero second login prompt.

1. In GitHub **Settings -> Developer settings -> OAuth Apps -> New OAuth App**, set **Homepage URL** to `<public_url>` and **Authorization callback URL** to `<public_url>/auth/github/callback`.
2. Configure `auth.mode: github`, `client_id`, `client_secret` (or `GLUE_GITHUB_CLIENT_ID` / `GLUE_GITHUB_CLIENT_SECRET`), and `allowed_logins` in `gateway.yaml`.
3. Open `<public_url>` in a browser, click **Sign in with GitHub**, navigate to **Tokens** (`#/tokens`), and create a personal API token (shown once).
4. Store the token for the CLI with `glue job login --server <public_url> --token <glue_pat_...>`.

## Public Exposure and Hardening (`deploy/cloudflared`)

When exposed publicly on a host or VM behind a named Cloudflare Tunnel (see [`deploy/cloudflared`](../deploy/cloudflared/README.md) and [`docs/runbooks/public-gateway.md`](../docs/runbooks/public-gateway.md)):

- **HSTS & trusted `X-Forwarded-Proto`:** Responses include `Strict-Transport-Security: max-age=31536000; includeSubDomains` and session cookies carry `Secure` whenever `public_url` starts with `https://`, TLS is terminated directly, or `trust_forwarded_proto: true` with `X-Forwarded-Proto: https`.
- **Request limits & HTTP timeouts:** Request bodies are capped at `max_body_bytes` (default `1 MiB`, rejecting larger payloads with `413 Request Entity Too Large`), and `NewHTTPServer` configures `ReadHeaderTimeout: 10s`, `ReadTimeout: 30s`, and `IdleTimeout: 120s`.
- **Redacted structured access logs & `/healthz`:** Every request logs `method`, `path` (without query parameters), `status`, `duration_ms`, and `remote_ip`, never logging bearer tokens, `Cf-Access-Jwt-Assertion` / `CF_Authorization`, cookies, or OAuth secrets. `GET /healthz` returns `{"ok":true}` with no version or internal details.

## Using with `glue job` and the Browser UI

```sh
export GLUE_SERVER=http://127.0.0.1:8800
export GLUE_TOKEN=replace-with-gateway-token

glue job submit --server "$GLUE_SERVER" --repo https://github.com/org/repo --objective "Add unit tests"
glue job attach --server "$GLUE_SERVER" <job-id>
glue job approve --server "$GLUE_SERVER" <job-id> <perm-id>
glue job result --server "$GLUE_SERVER" <job-id>
```

Open `http://127.0.0.1:8800` in a browser to launch new interactive workspaces, autonomous goals, and GitHub issue runs (`#/new`, backed by `GET /v1/models` and server-side `POST /v1/jobs` `issue` resolution), and to view, steer, and approve jobs through the embedded `webui`.

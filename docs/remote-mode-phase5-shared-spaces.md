# Remote Mode Phase 5: Glue Shared Spaces on AX `main`

Tracker: [#675](https://github.com/erain/glue/issues/675) · Decision Record: [ADR-0022](adr/0022-shared-spaces-zero-secret-gateway-and-live-apps.md) · Date: 2027-01-01.

## 1. Motivation & Product Positioning

Phase 1–4 ([#402](https://github.com/erain/glue/issues/402), [#526](https://github.com/erain/glue/issues/526), [#623](https://github.com/erain/glue/issues/623)) made Glue an AX-first, remote-first coding agent for a single developer across CLI, TUI, phone push, and an optional Cloudflare Access browser portal (`glue-gateway`).

Shared-space systems such as Pi Roam demonstrate a compelling second workflow: turning an agent workspace into a **collaborative room** where the owner can invite a teammate or client via one URL (no account creation required) and where the agent builds **live interactive micro-apps** (dashboards, trip planners, triage tools, calculators) backed by workspace files and durable key-value state.

Phase 5 delivers those capabilities on **Glue + AX `main` (`v0.5`-track, Agent Substrate `v1.1.0`)** while keeping Glue's architectural strengths:

- **Day-1 OS/network isolation:** every space runs in its own gVisor sandbox (`Actor`) with default-deny egress via an AX `Gateway`.
- **Zero-secret sandboxes:** model and Git credentials stay outside the sandbox and are injected on egress by AX `Gateway` `https.effects.replace_headers`.
- **Serverless scale-to-zero:** idle spaces suspend to `0` AX worker slots and automatically wake (`~0.2s` warm restore) when a user opens the space or visits a Live App URL.
- **No monolithic rewrite:** Glue keeps its lightweight Go CLI/TUI/daemon, optional `glue-gateway`, and direct-to-AX execution path ([ADR-0020](adr/0020-ax-first-direct-execution.md)).

## 2. Platform Baseline (`google/ax` `main` + Substrate `v1.1.0`)

Phase 5 upgrades Glue directly from `v0.3.x` to `google/ax` `main` (`d85f9e5`, heading toward `v0.5.0`) and `go.ate.dev/substrate v1.1.0` ([#659](https://github.com/erain/glue/issues/659), [#660](https://github.com/erain/glue/issues/660)):

| Surface | Previous (`v0.3.x`) | Phase 5 (`AX main` / `v0.5`-track) |
| :--- | :--- | :--- |
| `TaskState` enum | `WORKING` / `COMPLETED` / `FAILED` | Direct `ActorState` parity: `RESUMING`, `RUNNING`, `SUSPENDING`, `SUSPENDED`, `CRASHED`, `DELETING`, `REVERTING` |
| Resource mutability | `CreateGateway` + `UpdateGateway` | Create-only (`CreateGateway` treats `AlreadyExists` as idempotent reuse; CLI uses `ax create`) |
| Task container image | Built on top of `ax-task-runner` | Pure runnerless `python:3.12-slim-bookworm` + Go/Node/git; AX mounts `/opt/ax/ax-runner` via `AX_RUNNER_VOLUME_IMAGE` |
| Task logs | Daemon stream only | Adds `AX.StreamTaskLogs` for container stdout/stderr without waking suspended sandboxes |
| Reference K8s cluster | Disposable `kind` | Standing 3-node Kubernetes `v1.38` (`y8s`) + `kind` compatibility |

## 3. Security Architecture & Threat Model

### 3.1 Zero-Secret Sandboxes (`Gateway` `replaceHeaders`)

In Phase 1–4, API keys were sent in-memory over the daemon bootstrap RPC (`glue-daemon` never wrote them to disk, yet a prompt-injected shell command inside the sandbox could inspect process memory or hijack provider requests).

In Phase 5 (`#664`, `#665`), `internal/axbackend` supports **gateway credential injection**:

1. `glue remote setup` stores provider keys in a Kubernetes `Secret` labeled `ax.io/credential: "true"` in `ax-system` (permitted by `ate-system/k8s-credential-provider-namespace-policy`).
2. `axbackend` attaches `ateapipb.HttpsRule` entries with `Effects.ReplaceHeaders` pointing to `ate-secret://k8s.io/default/ax-system/<secret>/<key>`:
   - `generativelanguage.googleapis.com` → `x-goog-api-key`
   - `openrouter.ai`, `api.openai.com`, `api.deepseek.com` → `Authorization` (`prefix: "Bearer "`)
   - `api.github.com`, `github.com` → `Authorization` (`prefix: "Bearer "`)
3. Inside the sandbox, `glue-daemon` receives only the sentinel value `"ax-gateway-placeholder"`. Even full root inside the gVisor container never sees a real secret, and any exfiltration attempt to a non-allowlisted domain fails against default-deny egress.
4. Direct CLI runs without cluster Secrets keep the existing in-memory fallback (`--credential-mode=memory`).

### 3.2 Scoped Zero-Account Share Links & Role Matrix

Owners share any remote space via `glue job share <id>` or the WebUI Share drawer (`#666`, `#667`). Each share link generates a 256-bit random token whose SHA-256 hash is persisted in `gateway` SQLite (`shares` table) with an optional TTL (`expires_at`), `revoked_at`, and role:

| Capability | `owner` | `editor` | `participant` | `viewer` | `app_only` (modifier) |
| :--- | :---: | :---: | :---: | :---: | :---: |
| `GET /apps/{id}/*` (Live App) | Yes | Yes | Yes | Yes | Yes (default landing) |
| `GET /v1/jobs/{id}`, `stream`, `diff`, `result` | Yes | Yes | Yes | Yes | Denied (`403`) unless app route |
| `POST /v1/jobs/{id}/message` (steer/chat) | Yes | Yes | Yes | `403` | Optional for `participant`/`editor` |
| `POST /v1/jobs/{id}/permissions/{pid}` | Yes | Yes | `403` | `403` | `403` |
| `POST /v1/jobs/{id}/cancel` | Yes | Yes | `403` | `403` | `403` |
| `POST/GET/DELETE /v1/jobs/{id}/shares` | Yes | `403` | `403` | `403` | `403` |
| `GET /v1/jobs` (list other jobs) | Yes | `403` | `403` | `403` | `403` |
| `POST /v1/jobs` (create new job) | Yes | `403` | `403` | `403` | `403` |

Flow: `GET /s/{token}` validates the active, non-expired, non-revoked token, sets an `HttpOnly; SameSite=Lax; Path=/` guest session cookie scoped strictly to that `(job_id, share_id)`, and redirects to `/#job=<id>` (or `/apps/<id>/` when `app_only=true`). Revoking a share immediately rejects existing guest cookies on the next HTTP or SSE request (`401`).

### 3.3 Live Sandbox App Isolation (`/apps/{id}/`)

Agent-generated web apps are untrusted code running inside the sandbox. Serving them on the gateway origin requires strict isolation (`#668`, `#669`):

- **Inbound header scrubbing:** `gateway` strips `Cookie`, `Authorization`, and `Cf-Access-*` headers before proxying to the sandbox over `atenet-router`.
- **Response hardening:** `gateway` strips upstream `Set-Cookie` headers and injects `Content-Security-Policy` (restricting `frame-ancestors 'self'`, disabling top-level navigation hijack) and `X-Content-Type-Options: nosniff`.
- **Iframe sandboxing:** the WebUI embeds Live Apps in `<iframe sandbox="allow-scripts allow-forms allow-downloads">` (without `allow-same-origin` on untrusted frames unless explicitly same-origin isolated), preventing app scripts from reading gateway cookies or calling `/v1/jobs/*` directly.

## 4. Serverless Live Sandbox Apps Contract

An agent turns any space into a live micro-app by writing files under `/workspace/.glue/app/` (no background server required) or declaring a custom port in `/workspace/.glue/app.json`:

```json
{
  "title": "Team Trip Planner",
  "mode": "static",
  "port": 0,
  "entry": "index.html"
}
```

- **Static + KV mode (default):** `glue-daemon` serves `/workspace/.glue/app/*` on `/v1/jobs/{id}/app/` (confined via `os.OpenRoot`) and exposes a lightweight workspace-backed JSON key-value store at `/apps/{id}/kv` and `/apps/{id}/kv/{key}` (`GET`/`PUT`/`POST`/`DELETE` backed by `/workspace/.glue/app/data.json` with atomic writes), surviving sandbox suspend/resume transparently.
- **Custom port mode:** when `app.json` declares `"port": 3000`, `gateway` proxies `/apps/{id}/*` through `atenet-router` directly to port `3000` inside the sandbox.
- **Serverless auto-wakeup:** on `/apps/{id}/*`, if the AX task is `TASK_STATE_SUSPENDED` (or finished & suspended), `gateway` calls `backend.Resume(ctx, id)` (deduplicated per job ID), waits for readiness (`~0.2s` warm restore), and proxies the request.
- **WebUI Live App Canvas & App-Only View (`webui/static/liveapp.js`):**
  - When `GET /v1/jobs/{id}/app-info` reports `available: true`, desktop view transitions automatically to a split-screen (**Chat ↔ Live App** `<iframe>` with `Reload`, `Open in tab`, `Share App`, and auto-reload on `turn_end` / `job_done`), while narrow viewports show a **Chat / Live App** switcher bar.
  - Guests with `app_only: true` sessions see a clean full-bleed App-Only shell (app title bar + `Reload` + `Open in tab` + optional collapsible **"Ask Agent to tweak"** drawer for `participant`/`editor`, with zero code diffs, checklist, or terminal chrome).

## 5. Portable Open-File Skills, `MEMORY.md`, and AX `Workspace` MCP

Every space uses plain, Git-trackable files instead of proprietary databases (`#670`):

- **Skills:** `jobs/spacecontext.go` scans `.glue/skills/*.md` and `.ax/skills/*.md` (in addition to `AGENTS.md`) and injects concise skill summaries into the system prompt.
- **Shared memory:** `.glue/MEMORY.md` or `MEMORY.md` is loaded into session context so subsequent turns and collaborators share accumulated space knowledge.
- **Dynamic AX MCP:** when AX mounts `$AX_MCP_CONFIG_FILE` from `Workspace.spec.mcp`, Glue loads declared MCP servers via `tools/mcp` automatically.
- **Workspace binding:** `glue --remote --workspace <name>` attaches a job to a pre-warmed AX `Workspace` (reusing its MCP config and base environment).

## 6. Milestone Delivery Plan & Exit Gate

| Milestone | Issues | Deliverable & Independent Verification |
| :--- | :--- | :--- |
| Design | [#663](https://github.com/erain/glue/issues/663) | This design doc + [ADR-0022](adr/0022-shared-spaces-zero-secret-gateway-and-live-apps.md) |
| M1: AX `main` + `y8s` | [#659](https://github.com/erain/glue/issues/659), [#660](https://github.com/erain/glue/issues/660) | Go modules & `axbackend` on `google/ax@d85f9e5`; runnerless `glue-task`; live `y8s` smoke + `TestLiveAX` |
| M2: Zero-Secret Sandbox | [#664](https://github.com/erain/glue/issues/664), [#665](https://github.com/erain/glue/issues/665) | `Gateway` `replaceHeaders` + placeholder mode; `glue remote setup` Secret sync; live proof sandbox holds only placeholder |
| M3: Scoped Share Links | [#666](https://github.com/erain/glue/issues/666), [#667](https://github.com/erain/glue/issues/667) | `gateway` share RBAC + `/s/{token}` + revocation; `glue job share` CLI + `webui/static/share.js` + Chromium E2E |
| M4: Live Sandbox Apps | [#668](https://github.com/erain/glue/issues/668), [#669](https://github.com/erain/glue/issues/669) | `/apps/{id}/` proxy + `/kv` + auto-wakeup + CSP/cookie isolation; split-screen `liveapp.js` + App-Only view + Chromium E2E |
| M5: Skills & AX MCP | [#670](https://github.com/erain/glue/issues/670) | `.glue/skills/*.md`, `.ax/skills/*.md`, `MEMORY.md`, `$AX_MCP_CONFIG_FILE`, `--workspace` |
| M6: E2E & Polish | [#671](https://github.com/erain/glue/issues/671), [#672](https://github.com/erain/glue/issues/672) | `scripts/demo/shared-spaces.sh` live gate on `y8s`; WebUI modularization & full contributor docs cleanup |
| M7: Site & Demo Video | [#673](https://github.com/erain/glue/issues/673), [#674](https://github.com/erain/glue/issues/674) | Zero-to-One Kubernetes tutorial website on Vercel; 1080p end-to-end demo video on Google Drive |

## 7. Live Exit Gate (`scripts/demo/shared-spaces.sh`)

Run the full Phase 5 exit gate against `y8s` (or any AX `main` + Substrate `v1.1.0` cluster via `KUBE_CONTEXT=<ctx>`):

```sh
./scripts/demo/shared-spaces.sh
```

The harness (`scripts/demo/shared-spaces.sh` + `scripts/demo/shared_spaces_driver.go`) deploys a zero-secret `glue-gateway` (`ax.io/credential=true`), creates a live interactive workspace with a persistent `.glue/app/index.html` + `./kv` micro-app, waits for automatic idle suspend (`TASK_STATE_SUSPENDED`), creates `participant`, `viewer`, and `app-only` share links via `glue job share`, proves `viewer` `403` RBAC, wakes the suspended sandbox as an unauthenticated incognito guest (`~1.4s` end to end), confirms persisted KV state survives suspend/resume, applies a guest chat edit + Live App auto-reload, verifies the full-bleed App-Only guest shell, proves instant `401` lockout on revocation, and runs `glue job teleport --no-tui --apply` into a fresh local checkout.

## 8. Zero-to-One Kubernetes Tutorial & Demo Video

- **Tutorial website:** [https://glue-coding.vercel.app/tutorial](https://glue-coding.vercel.app/tutorial) (source: `erain/glue-coding-agent-site`, auto-deployed to Vercel) — step-by-step zero-to-one guide covering Agent Substrate `v1.1.0` + AX `main` installation on Kubernetes, zero-secret `glue-gateway` setup, live micro-app collaboration, open-file Skills/MCP, and automated verification.
- **1080p End-to-End Demo Video:** `glue_shared_spaces_demo.mp4` (`1920x1080`, `30fps`, `2:39`, H.264 + AAC studio narration, showcasing live `y8s` captures) — kept out of Git and hosted on Google Drive (`https://drive.google.com/file/d/13awBcYd7_oESohkUVciJc7KRZE688s5i/view`).

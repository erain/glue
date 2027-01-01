# ADR-0022: Shared Agent Spaces, Zero-Secret AX Gateway Injection, and Live Sandbox Apps

## Status

Accepted, 2027-01-01 ([#663](https://github.com/erain/glue/issues/663), tracker [#675](https://github.com/erain/glue/issues/675)). Builds on [ADR-0020](0020-ax-first-direct-execution.md) and [ADR-0021](0021-opt-in-cluster-gateway-cloudflare-access.md).

## Context

Phase 1–4 established direct-to-AX single-user remote coding jobs (`glue --remote`, `glue job`) and an opt-in in-cluster `glue-gateway` portal authenticated via Cloudflare Access. Extending Glue into collaborative **Shared Agent Spaces** — where an owner shares a running agent workspace with guests and lets the agent publish interactive live micro-apps — introduces three architectural tensions:

1. **Secrets inside shared sandboxes:** passing raw LLM or GitHub tokens into a sandbox via daemon bootstrap leaves credentials exposed inside the container memory space once guests can prompt the agent.
2. **Guest access without accounts:** requiring every collaborator or demo reviewer to be added to an identity provider blocks instant URL sharing, while exposing the owner's `glue-gateway` cookie or broad job-list permissions breaks multi-tenant isolation.
3. **Interactive agent-built web apps without always-on servers:** running persistent web servers per session wastes compute, while serving untrusted agent HTML on the gateway origin risks cookie theft and cross-job API access.

Meanwhile, `google/ax` `main` (`v0.5`-track, backed by Agent Substrate `v1.1.0`) provides immutable `Gateway` resources with `https.effects.replace_headers` (`ate-secret://k8s.io/...`), runnerless container mounting (`AX_RUNNER_VOLUME_IMAGE`), `StreamTaskLogs`, and `Workspace.spec.mcp` (`$AX_MCP_CONFIG_FILE`).

## Decision

1. **Upgrade directly to `google/ax` `main` (`v0.5`-track) + Substrate `v1.1.0`.** Glue drops `v0.3.x` / `v0.4.0-rc` transitional compatibility (per [ADR-0013](0013-pre-1-0-stability-stance.md) pre-1.0 stance), adopts direct `ActorState`-aligned `TaskState` values, treats `CreateGateway` as create-only, and ships a pure runnerless `glue-task` image.
2. **Zero-secret sandboxes via AX `Gateway` `replaceHeaders`.** When cluster `ax.io/credential: "true"` Secrets are configured (`glue remote setup`), `internal/axbackend` attaches `ate-secret://k8s.io/...` `replaceHeaders` rules to the AX `Gateway` and bootstraps `glue-daemon` with `"ax-gateway-placeholder"` sentinel values. Direct CLI execution without cluster Secrets retains the in-memory bootstrap path.
3. **Scoped zero-account share links in `glue-gateway`.** Share tokens (SHA-256 hashed in SQLite) bind a guest session cookie to a single `(job_id, role)` (`viewer`, `participant`, `editor`, plus optional `app_only`), enforce role checks across every HTTP and SSE route, and take effect immediately on revocation (`DELETE /v1/jobs/{id}/shares/{share_id}`).
4. **Serverless Live Sandbox Apps over `atenet-router`.** `glue-gateway` exposes `/apps/{id}/` backed by `glue-daemon`'s `/workspace/.glue/app/` static + JSON `/kv` endpoints (or a declared port in `.glue/app.json`), auto-waking suspended AX tasks on visit via singleflight `Resume`. All `/apps/{id}/*` traffic strips inbound auth/cookie headers, strips upstream `Set-Cookie`, sets restrictive CSP headers, and renders inside sandboxed iframes in the WebUI.
5. **Open-file portable context.** Skills (`.glue/skills/*.md`, `.ax/skills/*.md`), shared memory (`MEMORY.md`), and AX-injected MCP config (`$AX_MCP_CONFIG_FILE`) load automatically from the workspace without proprietary state formats.

## Consequences

- Guests can collaborate in a live agent space or interact with an agent-built micro-app via one revocable URL while the sandbox itself holds zero real API keys and scales down to `0` AX worker slots when idle.
- Single-developer `glue --remote` CLI workflows remain 100% direct-to-AX and unchanged when `glue-gateway` is not deployed.
- All Phase 5 security boundaries (placeholder-only sandbox env, role isolation, revocation, CSP/cookie scrubbing, auto-wakeup) are verified by automated unit, Chromium E2E, and live Kubernetes (`y8s`) tests.

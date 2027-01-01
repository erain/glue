# Contributing to Glue

Glue is built one GitHub issue at a time. The active project tracker
(<https://github.com/erain/glue/issues/392>) is the source of truth for
what to work on next and what is done. (The original `0.x` bootstrap
tracker, [#1](https://github.com/erain/glue/issues/1), is closed and kept
only as the historical record for the P0/P1/P2 milestones.)

This document is the operating contract. The most important rule:

> **No implementation is marked completed without a merged PR that references it.**

Owner-canceled or superseded work may be closed as **not planned**, with a
recorded explanation. It is not delivered functionality. Reopen an issue marked
completed without a linked merged PR. Historical trackers #1 and #110 remain
records; the current direction is in `docs/project-plan.md`.

## Per-Issue Workflow

Every unit of work follows the same shape:

1. **Read the tracker.** Open the active tracker
   ([#392](https://github.com/erain/glue/issues/392)) and pick the next
   unchecked issue from its work queue in the priority order listed there.
2. **Read the issue.** Verify it has all seven required sections (Goal, Scope,
   Out of scope, Implementation notes, Docs update required, Verification
   commands, Acceptance criteria). If anything is missing or stale, edit the
   issue first — do not start coding against an incomplete spec.
3. **Branch.** Create a feature branch named `issue/<number>-<short-slug>`
   (e.g. `issue/3-go-module-scaffold`). Branch from the latest `main`.
4. **Implement.** Stay inside the issue's scope. If you discover work that
   belongs to a different issue, file a follow-up issue rather than expanding
   the current PR.
5. **Update docs in the same PR.** When behavior, architecture, package
   layout, or project status changes, update `docs/design.md`,
   `docs/project-plan.md`, an ADR under `docs/adr/`, or `README.md`
   alongside the code change.
6. **Run verification locally.** Run every command listed in the issue's
   Verification Commands section. Capture the output — you will paste it into
   the closing comment.
7. **Open a draft PR.** Title format: `<short summary> (closes #<number>)`. PR body
   should include:
   - a one-paragraph summary of the change,
   - a `Closes #<number>` line so GitHub auto-closes the issue on merge,
   - the verification command output,
   - any follow-up issues you opened.
8. **CI must be green.** PRs cannot merge until the CI workflow (`go build`,
   `go vet`, `go test ./...`) passes.
9. **Human review.** Leave the PR in draft. Mark ready or merge only when
   the user explicitly asks; then squash-merge and delete the branch.
10. **Close the loop.** If the PR didn't auto-close the issue (because of a
    typo or because the issue was already closed), close it manually. Then post
    a summary comment on the issue containing:
    - the PR number,
    - the verification command output (or a faithful summary if it is large),
    - any caveats or follow-ups for the next session.
11. **Update the tracker.** Edit the active tracker (#392) body to:
    - check off the completed item,
    - update the Current Phase if a milestone advanced,
    - update the Next Recommended Issue,
    - move the closed item into the Completed Work section with a one-line
      summary linking the merged PR.

## Why The Closing Comment Matters

Glue is built to be picked up by a fresh agent or contributor with no prior
context. The closing comment on each issue, plus the tracker, plus the
contents of `docs/`, must be enough to fully reconstruct progress. Don't
treat the closing comment as bookkeeping — it's the handoff to the next
session.

A good closing comment includes:

- one or two sentences on what the PR shipped,
- the literal verification commands and their output,
- any non-obvious decisions or trade-offs made,
- pointers to follow-up issues you filed.

## Verification Discipline

- The verification commands listed in an issue are the minimum, not the maximum.
  If you found a tricky edge case while implementing, add a test for it.
- For loop and runtime work, prefer fake providers over live API calls.
- Live Gemini tests must be gated behind `GEMINI_API_KEY` and must not run in
  CI. Use a build tag, `t.Skip` based on the env var, or both.
- Headless browser end-to-end tests (`webui/e2e_test.go`) are gated behind
  `GLUE_E2E_BROWSER=1` so routine `go test ./...` stays fast and offline. Run
  them locally with Chrome or Chromium installed via:
  `GLUE_E2E_BROWSER=1 go test ./webui -run E2E -count=1 -v` (set
  `GLUE_CHROME_BIN` to override the executable path, or `GLUE_TEST_ARTIFACTS_DIR`
  to choose where failure screenshots and console logs are written). When
  `CI=true` (or `GLUE_E2E_BROWSER_STRICT=1`), a missing browser fails the test
  instead of skipping.
- Never close an issue with red tests, broken builds, or a failing CI run.

## Architecture & Repository Layout

```text
cmd/glue/           CLI entrypoint, TUI (/jobs, /teleport), remote & share commands
gateway/            Optional HTTP/SSE portal (separate Go module: github.com/erain/glue/gateway)
webui/              Embedded zero-dependency ES-module WebUI (api.js, render.js, share.js, liveapp.js, app.js)
internal/axbackend/ Direct AX client, zero-secret Gateway rules, and atenet-router proxy
daemon/             Local/in-sandbox HTTP+SSE daemon & confined Live App/KV server
jobs/               Job spec, lifecycle manager, open-file Skills/MEMORY.md, and AX MCP discovery
loop/, providers/,  Reusable Go agent framework SDK (github.com/erain/glue)
stores/, tools/
deploy/ax/          Runnerless glue-task container image (AX main / Substrate v1.1.0)
scripts/ax-dev/     Reproducible Kubernetes cluster bootstrap (existing cluster e.g. y8s or kind)
scripts/demo/       Live end-to-end exit gates (aha.sh, anywhere.sh, shared-spaces.sh)
```

## Scope Discipline

Every architectural boundary is recorded in [`docs/adr/`](docs/adr/) (notably `ADR-0005` host/framework separation, `ADR-0018` coding-agent + AX direction, `ADR-0020` AX-first direct execution, `ADR-0021` opt-in cluster gateway, and `ADR-0022` Shared Spaces, zero-secret Gateway credentials, and Live Apps). Propose new cross-cutting platform changes via an ADR or issue before opening an implementation PR.

## Local Verification & Tooling Requirements

- **Go:** 1.25+ (CI and `deploy/ax/task-image/Dockerfile` use the current Go toolchain).
- **`gh` CLI:** required for opening PRs, commenting on issues, and updating trackers.
- **Mirror CI locally before opening a PR:**
  ```sh
  test -z "$(gofmt -l .)"
  go vet ./... && go build ./...
  GEMINI_API_KEY="" OPENROUTER_API_KEY="" go test -race ./... -count=1
  (cd gateway && go vet ./... && go build ./... && go test -race ./... -count=1)
  GLUE_E2E_BROWSER=1 go test ./webui -run 'Test.*E2E' -count=1
  ```
- **Live Kubernetes / AX verification:** use `KUBE_CONTEXT=<ctx> ./scripts/ax-dev/up.sh` (existing cluster such as `y8s`, or default local `kind-glue-ax`) and verify with `./scripts/ax-dev/smoke.sh` and `./scripts/demo/shared-spaces.sh`.
- **Tracker integrity:** `scripts/check-tracker.sh --strict --limit 40` audits the "no close without merged PR" rule. See [`docs/issue-automation.md`](docs/issue-automation.md) for the full automation surface.

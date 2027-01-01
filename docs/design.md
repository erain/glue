# Glue Design

Glue is a Go agent harness for building local and programmable agents. It is
inspired by Flue's agent/session/skill model and pi-mono's reusable agent loop:
providers stream assistant events, the loop executes tools, tool results are
fed back into the conversation, and the process repeats until the model stops.

This document is the canonical design reference. GitHub issues are the source
of truth for implementation order and status after the initial bootstrap.

## Goals

- Provide a code-first Go library for defining agents, sessions, tools, skills,
  and providers.
- Make the pi-mono-style agent loop a reusable module that is independent of
  Gemini, CLI code, stores, and filesystem conventions.
- Support local CLI agents as a first-class use case without making the CLI the
  core abstraction.
- Keep model/provider integration pluggable across local and planned remote
  execution modes.
- Persist sessions through file or SQLite stores so coding work can resume.
- Treat documentation and verification as required work for every issue.

## Non-Goals

The current product direction is recorded in
[ADR-0018](adr/0018-framework-coding-and-ax-direction.md)–[ADR-0022](adr/0022-shared-spaces-zero-secret-gateway-and-live-apps.md):
the reusable framework and AX-first remote coding agent (including zero-secret AX
`Gateway` credentials, Shared Spaces, Live Sandbox Apps, and optional
`glue-gateway`) are shipped; Peggy is retired. See [project-plan.md](project-plan.md)
and [remote-mode-phase5-shared-spaces.md](remote-mode-phase5-shared-spaces.md)
for remote execution boundaries.

- **No in-core sandbox orchestrator.** Core `glue` ships a local `Executor`;
  whole-job remote execution delegates sandbox orchestration to AX via
  `internal/axbackend` ([ADR-0020](adr/0020-ax-first-direct-execution.md)).
- **No dynamic Go plugin loading.**
- **No generic deployment platform.** `cmd/glue serve` (introduced under M3 of
  historical tracker [#110](https://github.com/erain/glue/issues/110)) is a local
  daemon for channel adapters to attach to; it is not a hosted
  service abstraction.
- **No implicit parallel tool execution.** `RunRequest.Parallel`
  remains opt-in and preserves transcript order (#17, shipped).
- **No channel concepts in core `glue`.** Telegram, Slack, web,
  IDE-attach, and similar belong in host applications
  and bind to glue Sessions through the daemon
  protocol or in-process API. Glue does not learn about them.
- **No default UI or default policy in core `glue`.** Every product
  concern enters glue only as an interface the host fills in. This is
  the boundary between the framework and host applications;
  see ADR-0005 §1.

For the historical "lifted" non-goals — shell execution, write-side
filesystem, MCP integration, HTTP server, the trigger for automatic
compaction — see ADR-0005 for which interface gates each one.

## Long-Running Agents

The former Peggy milestone introduced reusable long-running capabilities:
summarizing compaction, FTS5 session search, daemon mode, and MCP integration.
These remain supported framework capabilities after Peggy retirement; assistant
channels and scheduling are no longer roadmap goals.
The Executor / Permission / Hook trio is specified in
[`adr/0009-executor-permission-hook.md`](adr/0009-executor-permission-hook.md).
The local daemon protocol is specified in
[`adr/0010-daemon-protocol.md`](adr/0010-daemon-protocol.md).
MCP client integration is specified in
[`adr/0011-mcp-client-integration.md`](adr/0011-mcp-client-integration.md).
The architectural rule that holds the expansion together is in
ADR-0005 §1: every product concern enters glue only as an interface the
host fills in.

**Channels** (Telegram, future TUI / web / IDE) live in product
packages under `agents/<name>/channels/<channel>` per
[`adr/0008-channel-adapter.md`](adr/0008-channel-adapter.md). Core
`glue` stays channel-blind — channels call into `Session.Prompt` and
`Session.Subscribe` the same way the CLI does. Session-id namespacing
(`<channel>:<id>`) keeps CLI sessions, channel sessions, and the
curated memory session distinct in a single store.

## Package Boundaries

The module path is `github.com/erain/glue`.

- `glue`: public library surface. Owns `Agent`, `Session`, options, tools,
  skills, roles, and store interfaces.
- `loop`: provider-agnostic agent loop. Owns turn execution, provider event
  consumption, tool execution, transcript append behavior, and loop events.
- `providers/gemini`: Gemini provider implementation using
  `google.golang.org/genai`.
- `providers/nvidia`: OpenAI-compatible provider for the NVIDIA build
  inference API (`integrate.api.nvidia.com`), implemented over `net/http`
  with no third-party SDK dependency.
- `providers/openrouter`: OpenAI-compatible provider for OpenRouter
  (`openrouter.ai/api/v1`), aggregator of many upstream models. Sends
  attribution headers (`HTTP-Referer`, `X-Title`) and tolerates
  comment-line SSE keep-alives during cold routing.
- `providers/codex`: ChatGPT-subscription-authenticated provider that
  routes through the Codex Responses endpoint
  (`chatgpt.com/backend-api/codex/responses`). Reuses the upstream
  Codex CLI's `auth.json` (the user runs `codex login` once outside
  glue). Designed in ADR 0006; subscription-auth fragility is
  quarantined to this package.
- `providers`: driver-style registry (`Register`, `New`, `Lookup`,
  `Known`, `KeyAvailable`). Each provider sub-package self-registers
  via `init()` so importing `_ "github.com/erain/glue/providers/<name>"`
  makes that name resolvable. Holds factory functions, not constructed
  providers, so registration is cheap and credential-free.
- `stores/file`: file-backed JSON session store with atomic writes.
- `stores/sqlite`: SQLite-backed `Store` with FTS5 over message text;
  implements the optional `Searcher` capability for cross-session
  retrieval. Designed in
  [`adr/0007-memory-layer.md`](adr/0007-memory-layer.md). Pure-Go via
  `modernc.org/sqlite`; `stores/file` stays as the simple option.
- `tools/fs`: filesystem tool factories — `SafeJoin`, `Truncate`,
  `Blocklist`, plus ready-to-register `ReadFileTool`, `FileWrite`,
  `FileEdit`, and the read-only navigation tools `ListDirTool`,
  `FindTool`, `GrepTool`. Outside the core package per ADR 0003 so the
  harness stays free of POSIX coupling.
- `tools/git`: git tool factories — `RunGit`, `BuildPathspec`,
  `DiffBranchTool`, `LogBranchTool`. Shells out to the system `git`
  binary; no Git library dependency.
- `tools/shell`: a permission-gated `shell_exec` tool that runs
  argv-style commands through `glue.Executor` (default local process)
  with a binary allowlist, timeout, and output caps.
- `tools/coding`: assembles the reusable local coding-agent bundle
  (`read_file`, `write_file`, `edit_file`, `list_dir`, `find_files`,
  `grep`, `shell_exec`, git helpers) over the fs/git/shell/executor
  primitives. See [`adr/0012-sdk-coding-agent-peggy-boundary.md`](adr/0012-sdk-coding-agent-peggy-boundary.md).
- `tools/mcp`: a Model Context Protocol client (stdio / Streamable HTTP)
  that maps MCP server tools to permission-gated `glue.Tool` values. See
  [`adr/0011-mcp-client-integration.md`](adr/0011-mcp-client-integration.md).
- `internal/axbackend`: internal AX gRPC (`DialAX`) and control-plane dialing,
  out-of-cluster kubeconfig resolution (`ResolveKubeTarget`), reusable local
  `kubectl port-forward` tunnels (`Connect`, `StopTunnels`), `0600`-cached
  short-lived `PodCertificateRequest` mTLS + bearer token minting, HTTP
  `CONNECT` `RouterTransport` (`ate-target-actor`) with dynamic TLS rotation,
  and direct AX job lifecycle + stateless task discovery (`Backend`,
  `NewBackend`, `DefaultImage`) with per-cluster HMAC task tokens and local
  terminal result caching. Kept strictly internal so root `package glue` has
  zero imports of AX or Substrate SDKs.
- `cmd/glue`: local CLI runner and HTTP+SSE daemon (`run` / `serve` /
  `connect`) built on top of the public library.

The dependency direction is intentionally narrow:

```text
cmd/glue -> glue -> loop
glue    -> providers/gemini only through explicit user construction
glue    -> providers/nvidia only through explicit user construction
glue    -> providers/openrouter only through explicit user construction
glue    -> providers/codex only through explicit user construction
glue    -> stores/file only through explicit user construction
glue    -> stores/sqlite only through explicit user construction
loop    -> no dependency on glue, providers, stores, CLI, or docs
```

## Core Types

Glue uses normalized provider-neutral messages.

- `Message`: user, assistant, or tool result transcript entry.
- `ContentPart`: text, thinking, image, or tool call content.
- `ToolCall`: assistant request to invoke a named tool with JSON arguments.
- `ToolResult`: result returned to the model for a tool call.
- `Tool`: name, description, JSON Schema parameters, and Go executor.
- `Provider`: model backend that streams normalized assistant events.
- `Event`: lifecycle event emitted by the loop and sessions.
- `Store`: persistence interface for session transcripts.

Provider-specific fields may be kept in metadata, but the loop must not depend
on provider-specific event or payload shapes.

## Agent Loop

The `loop` package is the architectural center. Its job is to run a transcript
until the provider stops or the context is canceled.

1. Start with a system prompt, existing messages, available tools, and provider.
   The history is first repaired by `loop.HardenHistory`: assistant tool
   calls missing their result (interrupted turns) get a synthesized error
   result, orphaned results and empty assistant turns are dropped,
   tool-call IDs are normalized, and turns from a different model lose
   their thinking blocks and provider signatures — providers reject all
   of these with opaque 400s otherwise.
2. Ask the provider to stream an assistant response. Transient
   failures (429/5xx, dropped streams) retry with classified backoff
   under `RunRequest.Retry`; context overflow surfaces as a typed
   `*loop.OverflowError` that the session layer answers by compacting
   once and retrying once
   ([ADR-0017](adr/0017-loop-retry-overflow-recovery.md)).
3. Emit text/tool/lifecycle events as provider events arrive.
4. Append the final assistant message to the transcript. A turn that
   narrates a future action without calling a tool gets a bounded
   "Please continue." nudge when `RunRequest.AutoContinue` is set
   (the Gemini narrate-then-stop stall).
5. If the assistant requested tools, execute the requested tools.
6. Append tool result messages in deterministic order.
7. `RunRequest.Steer` (wired to `Session.Steer`) is drained before every model request; each returned text becomes a user message and an `EventSteer` event, so input that arrives mid-run reaches the next turn. `RunRequest.Interrupt` (wired to `Session.Interrupt`) cancels only the current turn: a canceled model request is dropped, canceled tool calls get a `canceled by operator` result, `EventTurnInterrupted` is emitted, and the next turn starts after Steer. An interrupt that arrives between turns is dropped once Steer has run.
8. Guardrails inspect the round: repeated identical calls or
   consecutive all-error rounds first draw a corrective injected
   message, then halt the run with a typed error
   (`RunRequest.Guardrails`).
9. Repeat from step 2 until no tool calls remain.

The concrete P0 entry point is `loop.Run(ctx, loop.RunRequest)`. It returns a
`loop.RunResult` containing both the full transcript and the messages produced by
that run. `RunRequest.Emit` receives event snapshots for callers such as sessions
and CLIs.

By default the loop executes tool calls sequentially in source order, which
keeps the transcript deterministic and simple to verify. Tool arguments
must be JSON objects; missing arguments are treated as `{}`. Unknown
tools, invalid arguments, and executor errors are represented as error
tool results that are visible to the model, rather than crashing the loop.

Setting `RunRequest.Parallel = true` opts callers into concurrent
execution: tool calls within a single assistant message are dispatched in
parallel goroutines, but `EventToolStart`, the executor invocations'
visible side effects on the transcript, and `EventToolEnd` events are
still ordered by assistant source position so the transcript is identical
to a sequential run that took the same set of inputs. Sequential remains
the default until callers explicitly opt in.

The default maximum loop length is 32 assistant turns to prevent accidental
infinite tool cycles. Callers can override this with `RunRequest.MaxTurns`.

The loop must support:

- text-only responses
- one or more tool calls
- repeated tool turns
- provider errors
- tool errors
- invalid tool arguments
- context cancellation
- event streaming for CLI output

When the loop exits because the turn budget (`RunRequest.MaxTurns`) is
exhausted while the assistant still has pending tool calls, it returns
the partial transcript with the last assistant message tagged
`StopReason = StopReasonMaxTurns`. Callers can use this to distinguish
budget exhaustion from a natural stop or provider truncation —
e.g. retry the prompt with a higher budget rather than treating it as a
model error.

## Public Library API

The public API is code-first. A user defines an agent in Go code, configures a
provider, registers tools, chooses a store, and opens sessions.

Target P0 shape:

```go
agent := glue.NewAgent(glue.AgentOptions{
    Provider: gemini.New(gemini.Options{APIKey: os.Getenv("GEMINI_API_KEY")}),
    Model:    "gemini-3.1-pro-preview",
    Tools:    []glue.Tool{weatherTool},
})

session, err := agent.Session(ctx, "local-dev")
if err != nil {
    return err
}

result, err := session.Prompt(ctx, "Use the weather tool for Toronto.")
```

Sessions are in-memory in P0. `Session.Subscribe(func(glue.Event))` registers a
session-level event handler that fires for every prompt run on that session,
and `glue.WithEvents` registers a per-prompt event handler that fires
alongside (both receive the same events for the prompt). The current
`AgentOptions` exposes `Store` (typed [`Store`](#persistence) interface) for
durable session state and reserves `WorkDir`, `Role`, and `Roles` for #13 and
#14 so the public type stays stable as those features land. The default
in-memory behavior is preserved when `Store` is nil.

`PromptJSON(ctx, prompt, outPtr, opts...)` requests structured output and
unmarshals the assistant's final text into a caller-provided non-nil pointer. It
adds JSON-only instructions to the prompt and sets provider options compatible
with Gemini structured output:

- `response_mime_type: application/json`
- `response_json_schema` when `glue.WithJSONSchema(...)` is provided

V1 validation is intentionally limited to JSON decoding into the caller's Go
type. Full JSON Schema validation is out of scope for the first structured
result API.

`glue.SubagentTool` adapts a child `*glue.Agent` into a normal `glue.Tool` for
delegation patterns. Each tool call forwards only the explicit prompt argument
into a fresh child session, using `SubagentOptions.SessionID` as an optional
session-id prefix, and returns the child final text as the tool result. Child
prompt failures are visible to the parent model as error tool results; context
cancellation and deadlines still abort the parent loop.

`Agent.PursueGoal` is the goal-loop primitive — glue's "loop engineering" /
`/goal`. A `GoalSpec` objective drives an autonomous outer loop that wraps the
single-turn loop: a planner decomposes the objective into a verifiable
checklist, then each iteration runs a **maker** (a fresh session seeded from the
durable checklist — a Ralph-style loop, so memory lives in the checklist, not a
growing transcript) followed by a separate **checker** session that audits
against real evidence via `Session.PromptJSON` and decides completion. Guardrails
(max iterations, no-progress detection, token budget) bound it, and `GoalSpec.Emit`
streams progress. The planner may use at most `PlannerMaxToolTurns` (6) tool
turns; if it runs out, or a loop guardrail halts it, a fresh tool-free session
receives a digest of what it observed and must return the plan. The checker gets the same treatment with `CheckerMaxToolTurns` (12): when it runs out of turns or a guardrail halts it, a fresh tool-free session decides the verdict from the evidence it gathered. A maker that runs out of turns or trips a guardrail ends its turn instead of failing the goal, so the checker still judges its edits. The maker≠checker split keeps the writer from grading its own
homework. See [ADR-0016](adr/0016-goal-loop.md). A non-empty `GoalSpec.Checklist`
seeds the loop and skips planning — that is how a paused goal resumes from its
last verified state. When the agent has a `Store`, `PursueGoal` also
checkpoints a durable [`GoalRecord`](../goal_store.go) (objective, status,
checklist, iterations, usage) as namespaced `glue/goal:*` metadata on the
`SessionPrefix` session — a context cancellation persists as `paused` — and
`Agent.LoadGoal` / `Agent.ListGoals` read records back; `GoalSpec.StartIteration`
lets a resumed run continue iteration numbering so maker/checker sessions stay
fresh. The TUI surfaces all of this as `/goal <objective>` with `status` /
`pause` / `resume` (continues the most recent unfinished record, even in a new
process) / `list` / `clear` subcommands, a live checklist card in the
transcript, and a `◎ goal` status-bar segment. `/goal -w` adds worktree
isolation: cmd/glue uses `internal/worktree` to create
`.glue/worktrees/<goal-id>` on branch `goal/<id>`, rebuilds the coding tool
set rooted there via `tui.Config.BuildTools`, and records the root in
`GoalSpec.WorkDir` so resume re-attaches the same worktree. The headless
`glue goal "<objective>"` subcommand runs the same loop without a TUI —
`--list` / `--resume` / `--worktree` / `--max-iterations` / `--budget`, with
the terminal status mapped to the exit code, for unattended goals launched
by cron, CI, or other external schedulers.

## Gemini Provider

The first provider package is `providers/gemini`, implemented with
`google.golang.org/genai`.

Gemini behavior:

- uses an explicit API key or `GEMINI_API_KEY`
- accepts a model from `glue.AgentOptions.Model`, per-call `glue.WithModel`, or
  provider default model
- converts text user and assistant messages to Gemini `Content`
- streams Gemini text deltas (and thinking deltas) as normalized provider events
- maps final stop reason, response id metadata, model version, and usage when
  reported by the SDK
- converts Glue tools to Gemini function declarations
- converts Gemini function calls to normalized tool calls
- converts Glue tool result messages to Gemini function responses, grouping
  consecutive tool-role messages into a single Gemini content per Glue turn

Offline provider tests cover message conversion, config conversion, finish
tool conversion, function response conversion, finish reason mapping, loop
integration, and the live test skip path. Live smoke testing is gated:

```sh
GEMINI_API_KEY=... go test ./providers/gemini -run Live
```

## CLI Runner

The CLI is first-class but thin. It exercises the same library APIs that
applications use.

Target command shape:

```sh
glue run --id <session-id> --prompt "..." --provider <name> --model <model> --store .glue/sessions --env .env
```

The built-in runner selects a provider from the `providers` registry via
`--provider` (`codex`, `gemini`, `nvidia`, `openrouter`; default `gemini`), so
the binary can run as a coding agent on a ChatGPT subscription (`--provider
codex`) without code changes. `--model` defaults to the selected provider's
registry default model. The runner streams text deltas to stdout, persists
sessions through `stores/file`, loads repeatable `.env` files, and uses
`AgentOptions.WorkDir="."` for AGENTS.md, skills, and roles. `--coding`
registers the `tools/coding` bundle behind local terminal permission prompts
(per [ADR-0012](adr/0012-sdk-coding-agent-peggy-boundary.md)). Dynamic Go
source loading and build/deploy targets remain out of scope.

## Context, Skills, And Roles

Glue borrows Flue's Markdown-driven context model:

- `AgentOptions.WorkDir` enables local context discovery.
- `AGENTS.md` contributes project instructions to the system prompt.
- `.agents/skills/<name>/SKILL.md` defines reusable skill instructions.
- `Session.Skill(ctx, name, args, opts...)` renders the named skill with optional
  JSON args and runs it through `Session.Prompt`.
- skills support simple frontmatter: `name:` and `description:`.
- roles can be supplied through `AgentOptions.Roles` or loaded from
  `roles/*.md` under `AgentOptions.WorkDir`.
- roles support simple frontmatter: `name:`, `description:`, and `model:`.
- effective role precedence is call role (`glue.WithRole`) > session role
  (`glue.WithSessionRole`) > agent role (`AgentOptions.Role`).
- model precedence is explicit call model (`glue.WithModel`) > effective role
  model > agent model.

Skills and roles are layered above the loop by the `glue` package. The loop only
sees the final system prompt, messages, tools, and provider.

## Persistence

Glue exposes a small `Store` interface for durable session state. `AgentOptions`
accepts a store, and `Session.Prompt` saves the transcript after each run.

The initial durable implementation is `stores/file`. It writes normalized
session state as JSON and uses temp-file-plus-rename for atomic updates. Session
ids are URL-escaped into `<id>.json` files below the configured directory.
`stores/sqlite` (designed in
[`adr/0007-memory-layer.md`](adr/0007-memory-layer.md)) is the alternative
backend for long-running agents that need cross-session search via FTS5.

Persisted data includes:

- session id
- messages
- metadata
- timestamps
- provider and model identifiers inside messages
- tool calls and tool results inside messages
- usage inside messages when available

Stores may optionally implement the `Searcher` capability for
cross-session retrieval; `Agent.SearchSessions` and `Session.Search`
return `ErrSearchNotSupported` when the active store does not implement
it. See ADR-0007.

## Context Compaction

Long-running sessions can exceed provider context windows. Glue exposes an
explicit, opt-in [`Compactor`](../compactor.go) interface that callers wire
through `AgentOptions.Compactor` and `AgentOptions.CompactionThreshold`.
The agent runs the compactor before every prompt whenever the in-memory
transcript has more than the threshold number of messages; the compactor's
output replaces the in-memory transcript before the loop runs and is
persisted by the next save.

Two built-in policies ship:

- **`KeepRecentMessages(n)`** — keeps the last `n` messages and
  replaces everything older with a single assistant-role marker
  carrying `Metadata["compaction"] = "keep_recent"`. No token model,
  no provider calls; the right default for short-lived agents.
- **`SummarizingCompactor`** — token-aware, summarizes older messages
  via the configured `Provider`. Designed in
  [`adr/0007-memory-layer.md`](adr/0007-memory-layer.md); supersedes
  ADR-0002's "token-aware policy can be added later" note.

## Verification Policy

Every issue must specify verification before work starts. At minimum:

- run `go test ./...` after code changes
- add fake-provider tests for loop behavior
- use offline conversion tests for provider payload mapping
- gate live Gemini tests behind `GEMINI_API_KEY`
- update docs when public behavior, architecture, or project status changes

The full per-issue contributor protocol — branching, PR conventions, closing
comments, and tracker updates — is documented in [`../CONTRIBUTING.md`](../CONTRIBUTING.md).

The daemon uses protocol v2 durable event streams. `glue serve --state-dir`
(default `.glue/state`) stores SQLite events before publishing them. SSE
IDs are sequence numbers; `Last-Event-ID` or `?after=` resumes replay and
live output. Disconnect leaves execution running; DELETE cancels it.
Keepalive comments default to 15 seconds. Finished events survive daemon
restart; in-flight recovery is tracked separately in #405.

Daemon run metadata is stored beside events in SQLite. Authenticated clients
can list `/v1/runs` and inspect `/v1/runs/{id}` after restart. Terminal status
commits with its event; startup marks previously running prompts interrupted
and closes their replay with `run_interrupted`. Permission requests and
retention share the same state database.

Daemon permission requests and their outcomes are persisted with run state.
Run inspection includes pending requests; `/v1/runs/{id}/permissions` lists
request history by state. Restart expires interrupted-run requests, and
late or repeated decisions return conflict instead of releasing a tool.

Daemon history retention defaults to 720 hours (`--retain-runs`). Background
sweeps atomically remove old terminal metadata, events, and permissions;
running runs remain. Shutdown stops sweeps, interrupts active executions,
and waits for their state writes before closing storage.

Goal hosts can observe every planner, maker, and checker session through
`GoalSpec.OnSession`. It runs before the session is prompted, allowing
`Session.Subscribe` to capture loop events from the start. The hook receives
phase and iteration (planner uses 0); the host owns subscription cleanup.
This supports durable job transcripts without changing the goal loop's
provider or tool behavior.

`internal/worktree` shares workspace preparation between the CLI and job
hosts. `Ensure` retains existing goal worktree behavior. Explicit `Prepare`
creates a new worktree or clone at a caller-selected path and branch and
returns its base SHA. Existing destinations are rejected. Default revision
selection prefers cached `origin/HEAD`, then a sole local branch, then local
`main`/`master`; ambiguous repositories require an explicit base reference.
URL clones use the remote default branch or a requested revision. Git errors
omit command arguments and output so credential-bearing URLs are not logged.

`internal/eventlog` provides the common SQLite event envelope and ordered
replay for daemon and job hosts, using the existing `events.sqlite` file.
Hosts insert events inside the same transaction as their own metadata and
publish only after commit. Optional phase and iteration metadata supports
goal session transcripts, including planner iteration zero. Daemon JSON
and transaction behavior remain unchanged when this metadata is absent.

The `jobs` package stores validated coding objectives and `job_created`
events atomically in the shared state database. `Manager.Create` performs
no repository or provider operations; workspace preparation and goal
execution begin only through the separate Start API. Get, List, and Events
read persisted records across manager restart. Provider/model defaults use
the same activity resolver as the CLI. Execution and permission waits use
the same durable event stream.

`jobs.Manager.Start` records the start before detaching execution from its
caller. It prepares a worktree or clone, records the base SHA and goal ID,
and runs the coding goal with tools rooted there. Goal progress and every
planner/maker/checker loop event commit to the shared log; session events
include phase and iteration. Cancel stops an active job; Close joins jobs
and records interrupted outcomes before closing storage. Repeated Start
is rejected.

Jobs emit durable `permission_request` and `job_waiting` events before
waiting for a decision. The manager's Decide API records each decision
before releasing its tool; repeated or canceled requests conflict. Status
stays waiting while any request remains, then returns to running. Hosts
may supply a permission handler; otherwise decisions arrive externally.
Cancellation and shutdown expire pending requests. Wall-clock budgets
cover preparation and execution, stop on completion, and terminate as
budget_limited. Hosts can inject scheduling through Options.AfterFunc.

Job inspection projects progress, usage, and permission history from one
SQLite read snapshot. It never constructs a provider or resumes execution.
The terminal result supplies final progress; unsettled permissions expire
on completion. Filtered listing uses stable creation-time/ID ordering and
an exclusive job ID cursor. Canceling a created job only writes its outcome.

Daemon model choices are available through authenticated `/v1/models`,
including chat/coding defaults and thinking levels without provider I/O.
A shared SSE writer handles resumable run and job streams, idle comments,
and terminal closure; keepalives never resend an already delivered batch.

The daemon accepts an externally owned jobs.Manager and exposes authenticated
job creation, control, inspection, permissions, and resumable event routes.
Creating and starting remain separate operations unless start=true is explicit.
HTTP stream disconnects never cancel a job; DELETE does.

`glue serve --jobs` hosts the durable job manager in its state directory;
`--coding` enables jobs by default and `--jobs=false` overrides it. Startup
requires no model credentials for idle state; active jobs recover automatically.
Ordinary runs construct their provider on first use; jobs construct theirs
only when executing. Shutdown joins both managers before storage closes.

Each jobs.Manager owns an exclusive `<state-dir>/LOCK` for its whole lifetime,
including worker shutdown and storage cleanup. A competing manager fails fast.
The OS releases ownership on process death, allowing a replacement manager to
open the same durable state; the lock file is never unlinked.

Goal hosts can supply Guidance(ctx, iteration), sampled at each maker boundary
after cancellation and budget checks. The maker and its checker receive the
same Operator guidance block. Updates during a turn wait for the next maker;
a callback error stops the loop before that iteration executes.

Job operator messages and delivery acknowledgments live in the event log.
Message(ctx, id, text) persists before accepting; the HTTP messages route
returns 202. At the next maker boundary the manager selects queued guidance,
records delivery, and supplies all accumulated guidance to the maker/checker.
Reopened managers reconstruct guidance and acknowledgments from durable events.

Terminal blocked/max_iterations/budget_limited/interrupted jobs can continue
from their GoalRecord checklist in the same workspace and branch. A single
transaction records the updated iteration limit, resumed event and optional
guidance before execution starts. Explicit continuation resets run budgets.

```mermaid
stateDiagram-v2
    created --> running: start
    running --> waiting_for_input: permission
    waiting_for_input --> running: decision
    running --> blocked
    running --> max_iterations
    running --> budget_limited
    running --> interrupted: shutdown
    blocked --> running: continue
    max_iterations --> running: continue
    budget_limited --> running: continue
    interrupted --> running: continue
    running --> running: process restart
    waiting_for_input --> running: restart and expire permissions
    running --> achieved
```

Restartable hosts can require goal persistence instead of the default
best-effort checkpointing. Initial records precede planning, required failures
stop execution, and terminal success events follow durable success checkpoints.
InitialUsage and StartIteration preserve interrupted-run budget/iteration state;
Agent.SaveGoal allows a host to checkpoint before preparing external resources.

Job start persists an initial GoalRecord and planned workspace before git or
provider work. A completed checkout can be recovered after a lost metadata write
without recreating its branch or following an advanced source HEAD. Existing
job edits are preserved once the base SHA is known. Unsafe/partial directories
fail with repair errors while preserving contents. Jobs require goal saves.

Startup recovery retains checkpoints, workspaces and event sequences, expires
abandoned permissions, and starts fresh sessions at the next iteration boundary.
Token/iteration budgets retain verified progress; wall time includes downtime.
Created and terminal jobs stay idle. A durable terminal goal completes directly.

Permission policies (`auto`, `workspace-auto`, `ask-all`, `yolo`, or custom JSON rules via
`--policy-file`) govern both daemon runs (`daemon.NewPermissionPolicy`) and jobs
(`jobs.Options.Policy`, defaulting to `auto`). Automatic `allow` and
`deny` decisions record `permission_auto {tool, target, decision, rule}` events
without waiting; `ask` decisions emit `permission_request` and enter
`waiting_for_input`. Selecting `yolo` logs a warning to `stderr`.

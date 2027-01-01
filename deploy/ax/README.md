# Glue on AX (`deploy/ax`)

Container image for running Glue durable coding jobs directly as [AX](https://github.com/google/ax) `Task` resources — with zero custom Kubernetes namespaces, ServiceAccounts, PVCs, or Deployments.

## Task Image (`deploy/ax/task-image/Dockerfile`)

- **Base image:** pure runnerless `python:3.12-slim-bookworm` (`ARG BASE_IMAGE`). On AX `main` (`v0.5`-track), `ax-server` mounts `/opt/ax/ax-runner` read-only from `AX_RUNNER_VOLUME_IMAGE`, so task images carry no runner binary.
- **Toolchain:** Go `1.27.3` and Node.js `26.13.0` LTS (with `npm`) from their official tarballs with pinned SHA-256 verification, Python `3.12` with `pip` and `venv` plus `uv 0.13.6`, `gcc`/`g++` with libc headers, `git`, `make`, `ripgrep`, `jq`, `curl`, `ca-certificates`, `bash`, and `/usr/local/bin/glue` built from this repo in a multi-stage build. `scripts/ax-dev/e2e/image-smoke.sh [image]` prints each tool's version and the image size.
- **Default egress:** besides GitHub, the Go module proxy and the model providers, tasks may reach `registry.npmjs.org`, `pypi.org`, and `files.pythonhosted.org` (TLS passthrough on port 443).
- **Optional module cache pre-warm:** pass `--build-arg PREWARM_GOMOD_REPO=<url>` (or set `PREWARM_GOMOD_REPO` / `PREWARM_GOMOD_REF` when running `scripts/ax-dev/build-task-image.sh`) to pre-populate `GOMODCACHE=/go/pkg/mod`.
- **Published image:** `.github/workflows/task-image.yml` builds `deploy/ax/task-image/Dockerfile` directly for `linux/amd64` and `linux/arm64`, and publishes `ghcr.io/erain/glue-task:main` on every push to `main`, `:vX.Y.Z` for release tags, and `:sha-<commit>` for both. Pull requests that touch the image validate `linux/amd64` and run `scripts/ax-dev/e2e/image-smoke.sh`. When no image is configured, `glue` uses the published image matching its own version (`:vX.Y.Z` for a release build, else `:main`); `glue job doctor` shows which image and why.
- **Build & push:** `scripts/ax-dev/build-task-image.sh` (or `KUBE_CONTEXT=y8s scripts/ax-dev/build-task-image.sh` / `make ax-dev-task-image`) pushes `glue-task:dev` to the cluster registry, prints its `@sha256:...` digest, and records `GLUE_TASK_IMAGE` in `${STATE}/images.env`.

## Task Command (`--job-from-ax` and `--token`)

```sh
glue serve --coding --jobs --job-from-ax --listen :8080 --state-dir /workspace/.glue/state --token sha256:<hex>
```

- `--job-from-ax` reads `$AX_METADATA_URL/metadata/v1alpha1/ax/task` (or `AX_TASK_YAML`), leniently decodes `spec.config` (and falls back to `spec.goal.text`), validates the 31 KiB task YAML and 16 KiB `spec.config` limits, and creates the job in `created` status if none exists in `--state-dir`. Startup is idempotent across restarts, makes no outbound network calls, and writes terminal summaries to `$AX_OUTPUT_FILE` when set.
- `--token sha256:<hex>` passes only the one-way SHA-256 verifier of the per-job HMAC bearer token (`daemon.HashToken`), avoiding per-job `Workspace` pre-warm overhead while ensuring `glue serve` verifies bearers without ever holding the raw token.
- **Unprivileged runner execution & egress:** AX `main` (`v0.5`-track) mounts `ax-runner-volume` at `/opt/ax/ax-runner` and executes task commands as unprivileged `UID 1000:1000` (`HOME=/workspace`, `/go` writable in `deploy/ax/task-image/Dockerfile`), with outbound traffic governed by an immutable `v1alpha1.Gateway` (`glue-<jobID>-gw`) bound at `CreateTask` time.
- **Runtime credentials & zero-secret AX Gateway injection:** AX `Task` specs contain zero credential environment variables. When `Options.CredentialSecrets` (or `GLUE_AX_CREDENTIAL_SECRETS`) is configured against Kubernetes Secrets labeled `ax.io/credential: "true"` in `ax-system`, `internal/axbackend` attaches `https.effects.replace_headers` (`ate-secret://k8s.io/default/...`) rules to the task's AX `Gateway` and sends only `"ax-gateway-placeholder"` over `POST /v1/credentials`, so real provider/GitHub keys never enter the sandbox. When gateway Secrets are not configured, `internal/axbackend` falls back to pushing credentials in memory (`POST /v1/credentials`) and `glue serve` holds them in memory only while redacting known credential values and common token shapes (`ghp_…`, `github_pat_…`, `gho_…`, `AIza…`, `sk-…`) before persisting anything under `/workspace/.glue`.

## End-to-End Verification (`y8s` or `kind-glue-ax`)

```sh
KUBE_CONTEXT=y8s source <(KUBE_CONTEXT=y8s scripts/ax-dev/env.sh)
scripts/ax-dev/smoke.sh
scripts/ax-dev/e2e/submit.sh
scripts/demo/shared-spaces.sh
```

#!/usr/bin/env bash
# Copyright (c) 2026 Yu YI
# SPDX-License-Identifier: MIT
# scripts/ax-dev/build-task-image.sh — build and push the runnerless Glue AX task image.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"
# shellcheck source=scripts/ax-dev/versions.env disable=SC1091
source "${SCRIPT_DIR}/versions.env"

log() { printf '==> %s\n' "$*" >&2; }
k() { kubectl --kubeconfig "${KUBECONFIG}" --context "${KUBE_CONTEXT}" "$@"; }

export GOARCH
GOARCH="$(go env GOARCH)"
mkdir -p "${STATE}/docker-config"
if [[ -z "${DOCKER_CONFIG:-}" ]]; then
  export DOCKER_CONFIG="${STATE}/docker-config"
  [[ -f "${DOCKER_CONFIG}/config.json" ]] || printf '{}\n' > "${DOCKER_CONFIG}/config.json"
fi

REG_PF_PID=""
cleanup() {
  local rc=$?
  set +e
  [[ -n "${REG_PF_PID}" ]] && kill "${REG_PF_PID}" >/dev/null 2>&1 && wait "${REG_PF_PID}" 2>/dev/null
  exit "${rc}"
}
trap cleanup EXIT

if [[ "${KUBE_CONTEXT}" == kind-* ]]; then
  if [[ "$(docker inspect -f '{{.State.Running}}' "${REGISTRY_NAME}" 2>/dev/null || true)" != "true" ]]; then
    docker rm -f "${REGISTRY_NAME}" >/dev/null 2>&1 || true
    docker run -d --restart=always --label created-by=agent-substrate \
      -p "127.0.0.1:${REGISTRY_PORT}:5000" -p "[::1]:${REGISTRY_PORT}:5000" \
      --network bridge --name "${REGISTRY_NAME}" registry:3 >/dev/null
  fi
  if docker network inspect kind >/dev/null 2>&1 &&
    [[ "$(docker inspect -f '{{json .NetworkSettings.Networks.kind}}' "${REGISTRY_NAME}" 2>/dev/null || echo null)" == "null" ]]; then
    docker network connect kind "${REGISTRY_NAME}" 2>/dev/null || true
  fi
else
  if ! curl -fsS "http://${REGISTRY_ADDR}/v2/" >/dev/null 2>&1; then
    k -n "${AX_SYSTEM_NAMESPACE}" port-forward svc/registry "${REGISTRY_PORT}:5000" >"${STATE}/registry-pf.log" 2>&1 &
    REG_PF_PID=$!
    for _ in $(seq 1 50); do
      curl -fsS "http://${REGISTRY_ADDR}/v2/" >/dev/null 2>&1 && break
      sleep 0.2
    done
    curl -fsS "http://${REGISTRY_ADDR}/v2/" >/dev/null 2>&1 || { printf 'ERROR: registry %s unreachable\n' "${REGISTRY_ADDR}" >&2; exit 1; }
  fi
fi

[[ -f "${STATE}/images.env" ]] && { # shellcheck disable=SC1090,SC1091
  source "${STATE}/images.env"; }

TAG="${REGISTRY_ADDR}/glue-task:dev"
build_args=(--build-arg "TARGETARCH=${GOARCH}" --build-arg "GO_VERSION=${GO_TOOLCHAIN#go}")
[[ -n "${PREWARM_GOMOD_REPO:-}" ]] && build_args+=(--build-arg "PREWARM_GOMOD_REPO=${PREWARM_GOMOD_REPO}")
[[ -n "${PREWARM_GOMOD_REF:-}" ]] && build_args+=(--build-arg "PREWARM_GOMOD_REF=${PREWARM_GOMOD_REF}")

log "Building runnerless task image ${TAG}..."
docker build "${build_args[@]}" -t "${TAG}" -f "${REPO_ROOT}/deploy/ax/task-image/Dockerfile" "${REPO_ROOT}" >&2
docker push -q "${TAG}" >/dev/null
GLUE_TASK_IMAGE="$(docker inspect --format='{{index .RepoDigests 0}}' "${TAG}")"
IMG_BYTES="$(docker image inspect --format='{{.Size}}' "${TAG}")"

{
  [[ -n "${AX_SERVER_IMAGE:-}" ]] && printf 'export AX_SERVER_IMAGE="%s"\n' "${AX_SERVER_IMAGE}"
  [[ -n "${AX_RUNNER_VOLUME_IMAGE:-}" ]] && printf 'export AX_RUNNER_VOLUME_IMAGE="%s"\n' "${AX_RUNNER_VOLUME_IMAGE}"
  printf 'export AX_DEFAULT_TASK_IMAGE="%s"\nexport GLUE_TASK_IMAGE="%s"\n' "${GLUE_TASK_IMAGE}" "${GLUE_TASK_IMAGE}"
} > "${STATE}/images.env"

log "Pushed ${GLUE_TASK_IMAGE} ($(( IMG_BYTES / 1024 / 1024 )) MiB / ${IMG_BYTES} bytes); recorded in ${STATE}/images.env"
printf '%s\n' "${GLUE_TASK_IMAGE}"

#!/usr/bin/env bash
# Copyright (c) 2026 Yu YI
# SPDX-License-Identifier: MIT
# scripts/ax-dev/up.sh — provision Agent Substrate v1.1.0 + AX main on an existing
# Kubernetes cluster (e.g. KUBE_CONTEXT=y8s) or a local kind cluster (default kind-glue-ax).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/ax-dev/versions.env disable=SC1091
source "${SCRIPT_DIR}/versions.env"

log() { printf '\n==> %s\n' "$*" >&2; }
k() { kubectl --kubeconfig "${KUBECONFIG}" --context "${KUBE_CONTEXT}" "$@"; }

IS_KIND="false"
[[ "${KUBE_CONTEXT}" == kind-* ]] && IS_KIND="true"

"${SCRIPT_DIR}/prereqs.sh"

SUB_DIR="${STATE}/src/substrate"
AX_DIR="${STATE}/src/ax"
export GOARCH
GOARCH="$(go env GOARCH)"
mkdir -p "${STATE}/bin" "${STATE}/src" "${STATE}/docker-config"
if [[ -z "${DOCKER_CONFIG:-}" ]]; then
  export DOCKER_CONFIG="${STATE}/docker-config"
  [[ -f "${DOCKER_CONFIG}/config.json" ]] || printf '{}\n' > "${DOCKER_CONFIG}/config.json"
fi

REG_PF_PID=""
TMP_BOOT_DIR=""
cleanup() {
  local rc=$?
  set +e
  [[ -n "${REG_PF_PID}" ]] && kill "${REG_PF_PID}" >/dev/null 2>&1 && wait "${REG_PF_PID}" 2>/dev/null
  [[ -n "${TMP_BOOT_DIR}" ]] && rm -rf "${TMP_BOOT_DIR}"
  exit "${rc}"
}
trap cleanup EXIT

ensure_checkout() {
  local dir="$1" repo="$2" ref="$3" sha="$4" seed="$5"
  if [[ ! -d "${dir}/.git" ]]; then
    log "Cloning ${repo} into ${dir}..."
    git clone --quiet --reference-if-able "${seed}" "${repo}" "${dir}"
  fi
  if ! git -C "${dir}" rev-parse --verify --quiet "${sha}^{commit}" >/dev/null 2>&1; then
    if [[ -d "${seed}/.git" ]]; then git -C "${dir}" fetch --quiet --tags --force "${seed}" 2>/dev/null || true; fi
    git -C "${dir}" rev-parse --verify --quiet "${sha}^{commit}" >/dev/null 2>&1 || git -C "${dir}" fetch --quiet --tags --force origin
  fi
  if [[ "$(git -C "${dir}" rev-parse HEAD)" != "${sha}" ]] || [[ -n "$(git -C "${dir}" status --porcelain --untracked-files=no)" ]]; then
    git -C "${dir}" checkout --force --quiet "${sha}"
    git -C "${dir}" clean -fdq
  fi
  [[ "$(git -C "${dir}" rev-parse HEAD)" == "${sha}" ]] || { printf 'ERROR: %s HEAD != %s\n' "${dir}" "${sha}" >&2; exit 1; }
}

ensure_checkout "${SUB_DIR}" "${SUBSTRATE_REPO}" "${SUBSTRATE_TAG}" "${SUBSTRATE_COMMIT}" "/home/ubuntu/src/agent-substrate"
ensure_checkout "${AX_DIR}" "${AX_REPO}" "${AX_COMMIT}" "${AX_COMMIT}" "/home/ubuntu/src/ax"

if [[ "${IS_KIND}" == "true" ]]; then
  if [[ ! -x "${STATE}/bin/kind" ]] || [[ "$("${STATE}/bin/kind" --version 2>/dev/null || true)" != *"${KIND_VERSION#v}"* ]]; then
    log "Building kind ${KIND_VERSION} from Substrate tools..."
    ln -sf "$(cd "${SUB_DIR}" && ./hack/run-tool.sh --print-bin-path kind)" "${STATE}/bin/kind"
  fi
fi
if [[ ! -x "${STATE}/bin/kubectl-ate" ]] || [[ "$(cat "${STATE}/bin/.substrate-sha" 2>/dev/null || true)" != "${SUBSTRATE_COMMIT}" ]]; then
  log "Building kubectl-ate (${SUBSTRATE_TAG})..."
  (cd "${SUB_DIR}" && CGO_ENABLED=0 go build -o "${STATE}/bin/kubectl-ate" ./cmd/kubectl-ate)
  printf '%s\n' "${SUBSTRATE_COMMIT}" > "${STATE}/bin/.substrate-sha"
fi
if [[ ! -x "${STATE}/bin/ax" ]] || [[ "$(cat "${STATE}/bin/.ax-sha" 2>/dev/null || true)" != "${AX_COMMIT}" ]]; then
  log "Building ax CLI (${AX_COMMIT:0:12})..."
  (cd "${AX_DIR}" && CGO_ENABLED=0 go build -o "${STATE}/bin/ax" ./cmd/ax)
  printf '%s\n' "${AX_COMMIT}" > "${STATE}/bin/.ax-sha"
fi

if [[ "${IS_KIND}" == "true" ]]; then
  if [[ "${RECREATE_KIND:-false}" == "true" ]] || ! kind get clusters 2>/dev/null | grep -qx "${KIND_CLUSTER_NAME}"; then
    log "Creating kind cluster '${KIND_CLUSTER_NAME}' and registry '${REGISTRY_ADDR}'..."
    if (( $(sysctl -n fs.inotify.max_user_instances 2>/dev/null || echo 0) < 8192 )); then
      sudo -n sysctl -w fs.inotify.max_user_instances=8192 >/dev/null 2>&1 || true
    fi
    (cd "${SUB_DIR}" && KIND_CLUSTER_NAME="${KIND_CLUSTER_NAME}" KIND_REGISTRY_PORT="${REGISTRY_PORT}" ./hack/create-kind-cluster.sh)
  else
    log "Reusing kind cluster '${KIND_CLUSTER_NAME}'..."
    if [[ "$(docker inspect -f '{{.State.Running}}' "${REGISTRY_NAME}" 2>/dev/null || true)" != "true" ]]; then
      docker rm -f "${REGISTRY_NAME}" >/dev/null 2>&1 || true
      docker run -d --restart=always --label created-by=agent-substrate \
        -p "127.0.0.1:${REGISTRY_PORT}:5000" -p "[::1]:${REGISTRY_PORT}:5000" \
        --network bridge --name "${REGISTRY_NAME}" registry:3 >/dev/null
    fi
    if [[ "$(docker inspect -f '{{json .NetworkSettings.Networks.kind}}' "${REGISTRY_NAME}" 2>/dev/null || echo null)" == "null" ]]; then
      docker network connect kind "${REGISTRY_NAME}" 2>/dev/null || true
    fi
  fi
  kind export kubeconfig --name "${KIND_CLUSTER_NAME}" --kubeconfig "${KUBECONFIG}" >/dev/null
else
  log "Using existing Kubernetes cluster context '${KUBE_CONTEXT}' (kubeconfig=${KUBECONFIG})..."
  k get nodes -o wide >&2
  log "Ensuring in-cluster OCI registry (${REGISTRY_ADDR}, NodePort ${REGISTRY_PORT}) in '${AX_SYSTEM_NAMESPACE}'..."
  k create namespace "${AX_SYSTEM_NAMESPACE}" --dry-run=client -o yaml | k apply -f - >/dev/null
  cat <<EOF | k apply -f - >/dev/null
apiVersion: apps/v1
kind: Deployment
metadata:
  name: registry
  namespace: ${AX_SYSTEM_NAMESPACE}
  labels: {app: registry}
spec:
  replicas: 1
  selector: {matchLabels: {app: registry}}
  template:
    metadata: {labels: {app: registry}}
    spec:
      containers:
      - name: registry
        image: registry:3
        ports: [{containerPort: 5000, name: http}]
---
apiVersion: v1
kind: Service
metadata:
  name: registry
  namespace: ${AX_SYSTEM_NAMESPACE}
spec:
  type: NodePort
  selector: {app: registry}
  ports:
  - name: http
    port: 5000
    targetPort: 5000
    nodePort: ${REGISTRY_PORT}
EOF
  k -n "${AX_SYSTEM_NAMESPACE}" rollout status deployment/registry --timeout=180s >&2
  k -n "${AX_SYSTEM_NAMESPACE}" port-forward svc/registry "${REGISTRY_PORT}:5000" >"${STATE}/registry-pf.log" 2>&1 &
  REG_PF_PID=$!
  for _ in $(seq 1 50); do
    curl -fsS "http://${REGISTRY_ADDR}/v2/" >/dev/null 2>&1 && break
    sleep 0.2
  done
  curl -fsS "http://${REGISTRY_ADDR}/v2/" >/dev/null 2>&1 || { printf 'ERROR: in-cluster registry port-forward %s did not become ready\n' "${REGISTRY_ADDR}" >&2; exit 1; }
fi

log "Bootstrapping Agent Substrate ${SUBSTRATE_TAG} on '${KUBE_CONTEXT}' (${GLUE_AX_WORKERS} gVisor worker(s))..."
TMP_BOOT_DIR="$(mktemp -d "${AX_DIR}/.glue-bootstrap-XXXXXX")"
cat > "${TMP_BOOT_DIR}/main.go" <<'GOEOF'
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/google/ax/internal/install/substrate"
)

func main() {
	ctxName := flag.String("context", "", "kube context")
	axNS := flag.String("namespace", "ax-system", "ax namespace")
	workers := flag.Int("workers", 2, "worker replicas")
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if err := substrate.Bootstrap(ctx, substrate.BootstrapOptions{
		KubeContext:    *ctxName,
		AXNamespace:    *axNS,
		WorkerReplicas: *workers,
		RolloutTimeout: 5 * time.Minute,
		Out:            os.Stdout,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "substrate bootstrap: %v\n", err)
		os.Exit(1)
	}
}
GOEOF
(cd "${AX_DIR}" && go run "./$(basename "${TMP_BOOT_DIR}")" --context "${KUBE_CONTEXT}" --namespace "${AX_SYSTEM_NAMESPACE}" --workers "${GLUE_AX_WORKERS}")
rm -rf "${TMP_BOOT_DIR}"; TMP_BOOT_DIR=""

if [[ "${IS_KIND}" != "true" ]]; then
  REPLACEMENT="registry.${AX_SYSTEM_NAMESPACE}.svc.cluster.local:5000"
  log "Pointing atelet --localhost-registry-replacement at ${REPLACEMENT}..."
  k -n ate-system get daemonset atelet -o json \
    | jq --arg r "--localhost-registry-replacement=${REPLACEMENT}" \
      '(.spec.template.spec.containers[0].args) |= map(if startswith("--localhost-registry-replacement=") then $r else . end)' \
    | k apply -f - >/dev/null
  k -n ate-system rollout status daemonset/atelet --timeout=180s >&2
fi

log "Building and pushing ax-server and ax-runner-volume (${AX_COMMIT:0:12}) to ${REGISTRY_ADDR}..."
(
  cd "${AX_DIR}"
  mkdir -p "bin/linux_${GOARCH}"
  CGO_ENABLED=0 GOOS=linux go build -o "bin/linux_${GOARCH}/ax-server" ./cmd/ax-server
  CGO_ENABLED=0 GOOS=linux go build -o "bin/linux_${GOARCH}/ax-runner" ./cmd/ax-runner
)
build_and_push() {
  local tag="$1"; shift
  docker build -q -t "${tag}" "$@" "${AX_DIR}" >/dev/null
  docker push -q "${tag}" >/dev/null
  docker inspect --format='{{index .RepoDigests 0}}' "${tag}"
}
AX_SERVER_IMAGE="$(build_and_push "${REGISTRY_ADDR}/ax-server:dev" --build-arg TARGETARCH="${GOARCH}" -f "${AX_DIR}/Dockerfile.server")"
AX_RUNNER_VOLUME_IMAGE="$(build_and_push "${REGISTRY_ADDR}/ax-runner-volume:dev" --build-arg TARGETARCH="${GOARCH}" -f "${AX_DIR}/Dockerfile.runner-volume")"

log "Installing AX (${AX_COMMIT:0:12}) into '${AX_SYSTEM_NAMESPACE}' via ax install..."
ax --context "${KUBE_CONTEXT}" -n "${AX_SYSTEM_NAMESPACE}" install \
  --server-image "${AX_SERVER_IMAGE}" \
  --runner-volume-image "${AX_RUNNER_VOLUME_IMAGE}"

k annotate namespace ate-system "substrate-commit=${SUBSTRATE_COMMIT}" --overwrite >/dev/null
k annotate namespace "${AX_SYSTEM_NAMESPACE}" "glue.ax-dev/spec=${AX_COMMIT}|${GLUE_AX_WORKERS}" --overwrite >/dev/null

# Allow kubectl ate proxy (ate-system/atenet-client) alongside ax-server on atenet-router.
k -n ate-system create serviceaccount atenet-client --dry-run=client -o yaml | k apply -f - >/dev/null
ROUTER_SPIFFE="spiffe://cluster.local/ns/${AX_SYSTEM_NAMESPACE}/sa/ax-server,spiffe://cluster.local/ns/ate-system/sa/atenet-client"
if ! k -n ate-system get deployment atenet-router -o jsonpath='{.spec.template.spec.containers[0].args}' | grep -q "atenet-client"; then
  log "Allowing atenet-client SPIFFE identity on atenet-router for kubectl ate proxy..."
  k -n ate-system get deployment atenet-router -o json \
    | jq --arg flag "--ingress-allowed-spiffe-ids=${ROUTER_SPIFFE}" \
      '(.spec.template.spec.containers[0].args) |= map(if startswith("--ingress-allowed-spiffe-ids=") then $flag else . end)' \
    | k apply -f - >/dev/null
  k -n ate-system rollout status deployment/atenet-router --timeout=120s >&2
fi

EXISTING_TASK_IMAGE=""
if [[ -f "${STATE}/images.env" ]]; then
  EXISTING_TASK_IMAGE="$(sed -nE 's/^export GLUE_TASK_IMAGE="(.*)"$/\1/p' "${STATE}/images.env" | tail -n1)"
fi
{
  printf 'export AX_SERVER_IMAGE="%s"\n' "${AX_SERVER_IMAGE}"
  printf 'export AX_RUNNER_VOLUME_IMAGE="%s"\n' "${AX_RUNNER_VOLUME_IMAGE}"
  printf 'export AX_DEFAULT_TASK_IMAGE="%s"\n' "${EXISTING_TASK_IMAGE:-python:3.12-slim-bookworm}"
  [[ -n "${EXISTING_TASK_IMAGE}" ]] && printf 'export GLUE_TASK_IMAGE="%s"\n' "${EXISTING_TASK_IMAGE}"
} > "${STATE}/images.env"

log "Cluster context '${KUBE_CONTEXT}' is ready (digests recorded in ${STATE}/images.env)."

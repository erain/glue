#!/usr/bin/env bash
# Copyright (c) 2026 Yu YI
# SPDX-License-Identifier: MIT
# scripts/ax-dev/status.sh — verify ate-system, ax-system, and ax-workers readiness.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=scripts/ax-dev/versions.env disable=SC1091
source "${SCRIPT_DIR}/versions.env"

QUIET="false"
if [[ "${1:-}" == "--quiet" || "${1:-}" == "-q" ]]; then
  QUIET="true"
fi

k() { kubectl --kubeconfig "${KUBECONFIG}" --context "${KUBE_CONTEXT}" "$@"; }

if ! k cluster-info >/dev/null 2>&1; then
  printf 'ERROR: Kubernetes context %q is not reachable (run scripts/ax-dev/up.sh).\n' "${KUBE_CONTEXT}" >&2
  exit 1
fi

WORKER_NS="ate-workers"
if ! k -n "${WORKER_NS}" get workerpool ax-workers >/dev/null 2>&1; then
  WORKER_NS="${AX_SYSTEM_NAMESPACE}"
fi

if [[ "${QUIET}" == "false" ]]; then
  sub_sha="$(k get namespace ate-system -o jsonpath='{.metadata.annotations.substrate-commit}' 2>/dev/null || true)"
  ax_spec="$(k get namespace "${AX_SYSTEM_NAMESPACE}" -o jsonpath='{.metadata.annotations.glue\.ax-dev/spec}' 2>/dev/null || true)"
  printf '=== Cluster context: %s (substrate=%s, ax=%s) ===\n' \
    "${KUBE_CONTEXT}" "${sub_sha:0:12}" "${ax_spec}"
  k get nodes -o wide
fi

for ns in ate-system "${AX_SYSTEM_NAMESPACE}" "${WORKER_NS}"; do
  [[ "${ns}" == "${AX_SYSTEM_NAMESPACE}" || "${ns}" == "ate-system" || "${ns}" == "ate-workers" ]] || continue
  if [[ "${QUIET}" == "false" ]]; then
    printf '\n=== Namespace: %s ===\n' "${ns}"
    k -n "${ns}" get pods
  fi
  k -n "${ns}" wait --for=condition=Ready pod --field-selector=status.phase!=Succeeded --timeout=60s >/dev/null
done

if [[ "${QUIET}" == "false" ]]; then
  printf '\n=== WorkerPool: %s/ax-workers ===\n' "${WORKER_NS}"
  k -n "${WORKER_NS}" get workerpool ax-workers
fi
k -n "${WORKER_NS}" rollout status deployment/ax-workers --timeout=30s >/dev/null

if [[ "${QUIET}" == "false" && -f "${STATE}/images.env" ]]; then
  printf '\n=== Pinned Images (%s/images.env) ===\n' "${STATE}"
  cat "${STATE}/images.env"
fi
printf '\nSTATUS OK: all ate-system, %s, and %s/ax-workers pods Ready.\n' "${AX_SYSTEM_NAMESPACE}" "${WORKER_NS}"

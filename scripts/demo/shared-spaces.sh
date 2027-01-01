#!/usr/bin/env bash
# Copyright (c) 2026 Yu YI
# SPDX-License-Identifier: MIT
#
# shared-spaces.sh runs the Phase 5 Glue Shared Spaces end-to-end exit gate
# against a live Kubernetes cluster (default: y8s) running Agent Substrate v1.1.0,
# AX main, and an in-cluster glue-gateway:
#   1. Zero-secret glue remote setup (ax.io/credential=true Secret; 0 LLM keys in gateway)
#   2. Owner interactive workspace creates a persistent Live Micro-App (.glue/app/index.html + ./kv)
#   3. Idle suspend drops the AX task to TASK_STATE_SUSPENDED (0 AX workers used)
#   4. Incognito guest joins via scoped participant /s/<token> -> triggers serverless wakeup ->
#      confirms persisted KV state survives suspend/resume -> chats with Agent to edit Live App
#   5. Viewer share link gets 403 on mutations; App-Only view hides code/diff chrome
#   6. Owner revokes participant link -> guest immediately receives 401
#   7. glue job teleport brings branch + session briefing home to a clean local checkout
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
KUBE_CONTEXT=${KUBE_CONTEXT:-y8s}
# shellcheck source=/dev/null
[[ -n "${GLUE_AX_CONTEXT:-}" ]] || source <(KUBE_CONTEXT="$KUBE_CONTEXT" "$ROOT/scripts/ax-dev/env.sh")
REPO=${SHARED_SPACES_REPO:-https://github.com/erain/glue-sandbox}
GW_TOKEN=${SHARED_SPACES_TOKEN:-e2e-shared-spaces-$(date +%s)}
GW_PORT=${SHARED_SPACES_GW_PORT:-18815}
REG_PORT=${SHARED_SPACES_REG_PORT:-30500}
KEEP_GATEWAY=${KEEP_GATEWAY:-0}

fail() { echo "SHARED-SPACES FAIL: $*" >&2; exit 1; }
step() { printf '\n== %s\n' "$*"; }

[[ -n "${GEMINI_API_KEY:-}${OPENROUTER_API_KEY:-}" ]] || fail "set GEMINI_API_KEY or OPENROUTER_API_KEY"
gh auth token >/dev/null 2>&1 || [[ -n "${GITHUB_TOKEN:-}${GLUE_GITHUB_TOKEN:-}" ]] || fail "run gh auth login or set GITHUB_TOKEN"

WORK=$(mktemp -d)
export GOCACHE=${GOCACHE:-$(go env GOCACHE)} GOMODCACHE=${GOMODCACHE:-$(go env GOMODCACHE)}
export GLUE_CONFIG_DIR="$WORK/config"
mkdir -p "$WORK/bin" "$GLUE_CONFIG_DIR"

if [[ -n "${GLUE_BIN:-}" ]]; then
  G="$GLUE_BIN"
else
  go build -o "$WORK/bin/glue" "$ROOT/cmd/glue"
  G="$WORK/bin/glue"
fi
go build -o "$WORK/bin/shared_spaces_driver" "$ROOT/scripts/demo/shared_spaces_driver.go"

REG_PF_PID=""
GW_PF_PID=""
JOB_ID=""

cleanup() {
  local rc=$?
  if [[ -n "$JOB_ID" ]]; then
    curl -sf -X DELETE -H "Authorization: Bearer $GW_TOKEN" "http://127.0.0.1:${GW_PORT}/v1/jobs/${JOB_ID}?purge=true" >/dev/null 2>&1 || true
    local slug=${REPO#https://github.com/}
    slug=${slug%.git}
    gh api -X DELETE "repos/$slug/git/refs/heads/glue/$JOB_ID" >/dev/null 2>&1 || true
  fi
  if [[ -n "$GW_PF_PID" ]]; then kill "$GW_PF_PID" >/dev/null 2>&1 || true; fi
  if [[ -n "$REG_PF_PID" ]]; then kill "$REG_PF_PID" >/dev/null 2>&1 || true; fi
  if [[ "$KEEP_GATEWAY" != "1" ]]; then
    "$G" remote down --purge-pvc --context "$KUBE_CONTEXT" >/dev/null 2>&1 || true
  fi
  rm -rf "$WORK"
  exit "$rc"
}
trap cleanup EXIT

step "1. Deploy zero-secret glue-gateway in-cluster on $KUBE_CONTEXT"
export GLUE_AX_REGISTRY="127.0.0.1:${REG_PORT}"
if ! curl -sf "http://127.0.0.1:${REG_PORT}/v2/" >/dev/null 2>&1; then
  kubectl --context="$KUBE_CONTEXT" -n ax-system port-forward --address=127.0.0.1 svc/registry "${REG_PORT}:5000" >"$WORK/reg-pf.log" 2>&1 &
  REG_PF_PID=$!
  for _ in $(seq 1 30); do
    curl -sf "http://127.0.0.1:${REG_PORT}/v2/" >/dev/null 2>&1 && break
    sleep 0.2
  done
fi

"$G" remote setup --build-local --dev-token="$GW_TOKEN" --context "$KUBE_CONTEXT" --save-config=false
# Shorten idle suspend to 10s so the E2E gate proves automatic idle suspension rapidly.
kubectl --context="$KUBE_CONTEXT" -n glue-gateway set env deployment/glue-gateway GLUE_SUSPEND_AFTER=10s >/dev/null
kubectl --context="$KUBE_CONTEXT" -n glue-gateway rollout status deployment/glue-gateway --timeout=120s

# Verify zero-secret Secret boundary: ax-system/glue-ax-credentials labeled ax.io/credential=true,
# and glue-gateway-secrets holds NO GEMINI_API_KEY.
CRED_LABEL=$(kubectl --context="$KUBE_CONTEXT" -n ax-system get secret glue-ax-credentials -o jsonpath='{.metadata.labels.ax\.io/credential}')
[[ "$CRED_LABEL" == "true" ]] || fail "glue-ax-credentials missing ax.io/credential=true label (got '$CRED_LABEL')"
GW_KEYS=$(kubectl --context="$KUBE_CONTEXT" -n glue-gateway get secret glue-gateway-secrets -o jsonpath='{.data}' | python3 -c 'import sys,json; print(" ".join(sorted(json.load(sys.stdin).keys())))')
echo "  glue-ax-credentials label ax.io/credential=$CRED_LABEL"
echo "  glue-gateway-secrets keys: $GW_KEYS"
[[ "$GW_KEYS" != *"GEMINI_API_KEY"* ]] || fail "GEMINI_API_KEY leaked into glue-gateway-secrets"

kubectl --context="$KUBE_CONTEXT" -n glue-gateway port-forward --address=127.0.0.1 svc/glue-gateway "${GW_PORT}:8800" >"$WORK/gw-pf.log" 2>&1 &
GW_PF_PID=$!
for _ in $(seq 1 30); do
  curl -sf "http://127.0.0.1:${GW_PORT}/healthz" >/dev/null 2>&1 && break
  sleep 0.2
done
GW_URL="http://127.0.0.1:${GW_PORT}"
"$G" remote status --context "$KUBE_CONTEXT"

step "2. Owner interactive workspace creates Live Micro-App (.glue/app/index.html + ./kv)"
"$WORK/bin/shared_spaces_driver" owner-create "$GW_URL" "$GW_TOKEN" "$REPO" "$WORK/owner.env"
# shellcheck source=/dev/null
source "$WORK/owner.env"
[[ -n "$JOB_ID" ]] || fail "owner-create did not produce JOB_ID"
echo "  Created interactive space: $JOB_ID"

step "3. Wait for automatic idle suspend to TASK_STATE_SUSPENDED (0 AX workers)"
SUSPENDED=0
for i in $(seq 1 45); do
  ST=$(curl -sf -H "Authorization: Bearer $GW_TOKEN" "${GW_URL}/v1/jobs/${JOB_ID}" | python3 -c 'import sys,json; print(json.load(sys.stdin)["status"])')
  echo "  suspend poll $i: status=$ST"
  if [[ "$ST" == "suspended" ]]; then
    SUSPENDED=1
    break
  fi
  sleep 2
done
[[ "$SUSPENDED" == "1" ]] || fail "job $JOB_ID did not auto-suspend within 90s"

step "4. Create scoped participant, viewer, and app-only share links via glue job share"
PART_JSON=$("$G" job share "$JOB_ID" --server "$GW_URL" --token "$GW_TOKEN" --role participant --label "Guest Collab" --ttl 1h --json)
VIEW_JSON=$("$G" job share "$JOB_ID" --server "$GW_URL" --token "$GW_TOKEN" --role viewer --label "Read Only" --ttl 1h --json)
APP_JSON=$("$G" job share "$JOB_ID" --server "$GW_URL" --token "$GW_TOKEN" --role viewer --app-only --label "App Only" --ttl 1h --json)

PART_ID=$(echo "$PART_JSON" | python3 -c 'import sys,json; print(json.load(sys.stdin)["id"])')
PART_URL=$(echo "$PART_JSON" | python3 -c 'import sys,json; print(json.load(sys.stdin)["url"])')
VIEW_TOK=$(echo "$VIEW_JSON" | python3 -c 'import sys,json; print(json.load(sys.stdin)["token"])')
APP_URL=$(echo "$APP_JSON" | python3 -c 'import sys,json; print(json.load(sys.stdin)["url"])')
"$G" job shares "$JOB_ID" --server "$GW_URL" --token "$GW_TOKEN"

step "5. Verify viewer RBAC (403 on mutations) and guest wakeup + Live App edit + revocation"
VIEW_MSG_CODE=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $VIEW_TOK" -H "Content-Type: application/json" -d '{"text":"forbidden"}' "${GW_URL}/v1/jobs/${JOB_ID}/messages")
[[ "$VIEW_MSG_CODE" == "403" ]] || fail "viewer POST /messages returned $VIEW_MSG_CODE, want 403"
VIEW_KV_CODE=$(curl -s -o /dev/null -w '%{http_code}' -X PUT -H "Authorization: Bearer $VIEW_TOK" -H "Content-Type: application/json" -d '{"count":99}' "${GW_URL}/apps/${JOB_ID}/kv/votes")
[[ "$VIEW_KV_CODE" == "403" ]] || fail "viewer PUT /apps/{id}/kv/votes returned $VIEW_KV_CODE, want 403"
echo "  viewer RBAC verified: POST /messages=403, PUT /apps/kv=403"

"$WORK/bin/shared_spaces_driver" guest-verify "$PART_URL" "$APP_URL" "$GW_URL" "$GW_TOKEN" "$JOB_ID" "$PART_ID"

step "6. Teleport workspace changes + redacted session briefing back locally"
LOCAL_REPO="$WORK/checkout"
git clone -q "$REPO" "$LOCAL_REPO"
(
  cd "$LOCAL_REPO"
  "$G" job teleport "$JOB_ID" --no-tui --apply --server "$GW_URL" --token "$GW_TOKEN"
)
[[ -f "$LOCAL_REPO/KYOTO_NOTES.md" ]] || fail "teleported checkout missing KYOTO_NOTES.md"
grep -q "Shared Live on AX" "$LOCAL_REPO/KYOTO_NOTES.md" || fail "teleported KYOTO_NOTES.md missing guest edit"
echo "  teleported KYOTO_NOTES.md verified locally!"

printf '\nSHARED-SPACES E2E PASS (cluster=%s job=%s)\n' "$KUBE_CONTEXT" "$JOB_ID"

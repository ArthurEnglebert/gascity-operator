#!/usr/bin/env bash
# End-to-end script for a real cluster: install the operator, open a city,
# break things on purpose, check the city comes back, remove everything.
#
# Nothing here has been run by its author: the environment that wrote it has no
# cluster. Every step says what you should see; a step that does not show it
# stops the script and prints what to look at.
#
# Usage:
#   CITY_IMAGE=registry.example.com/gascity-city:dev \
#   OPERATOR_IMAGE=registry.example.com/gascity-operator:dev \
#   CITY_GIT_URL=https://git.example.com/team/example-city.git \
#   hack/e2e.sh [--dry-run] [--keep]
#
# Variables:
#   CITY_IMAGE        required. Image with gc, bd, dolt, git and tmux (images/city/Dockerfile).
#   OPERATOR_IMAGE    required. The operator image (Dockerfile at the root).
#   CITY_GIT_URL      required. https URL of a repository that holds a city (city.toml).
#   REF               git branch or tag (default: main).
#   PATH_IN_REPO      directory of the city inside the repository (default: the root).
#   GIT_CREDENTIALS_SECRET
#                     name of a kubernetes.io/basic-auth Secret that you created in $NS
#                     beforehand, when the repository is private.
#   MODEL_SECRET      name of a Secret in $NS that you created beforehand; it is passed
#                     whole with envFrom (the model provider's token, for example).
#   NS                namespace of the test (default: gascity-e2e).
#   USE_GC_HOME=1     known fallback if the first run fails on HOME: remove HOME from the
#                     city's StatefulSet and set GC_HOME=/gc/home/.gc instead. This edits
#                     an object the operator owns; it only holds while the City spec is
#                     not changed. See docs/install.md.
#   TIMEOUT           how long to wait for a city to open (default: 10m).
#
# Options:
#   --dry-run         print the commands, run nothing (kubectl is not even called).
#   --keep            do not remove anything at the end.
#
# Run it with a kubectl context that points at a cluster you can break: it
# installs CRDs and a ClusterRole, and deletes them at the end.

set -euo pipefail

DRY=0
KEEP=0
for arg in "$@"; do
  case "$arg" in
    --dry-run) DRY=1 ;;
    --keep) KEEP=1 ;;
    -h|--help) sed -n '2,38p' "$0"; exit 0 ;;
    *) echo "unknown option: $arg" >&2; exit 2 ;;
  esac
done

NS="${NS:-gascity-e2e}"
REF="${REF:-main}"
PATH_IN_REPO="${PATH_IN_REPO:-}"
TIMEOUT="${TIMEOUT:-10m}"
CITY="example-city"
DOLT="main"
HERE="$(cd "$(dirname "$0")/.." && pwd)"

if [ "$DRY" = 1 ]; then
  CITY_IMAGE="${CITY_IMAGE:-city-image}"
  OPERATOR_IMAGE="${OPERATOR_IMAGE:-operator-image}"
  CITY_GIT_URL="${CITY_GIT_URL:-https://git.example.com/team/example-city.git}"
fi
: "${CITY_IMAGE:?set CITY_IMAGE}"
: "${OPERATOR_IMAGE:?set OPERATOR_IMAGE}"
: "${CITY_GIT_URL:?set CITY_GIT_URL}"

k() { kubectl -n "$NS" "$@"; }

say() { printf '%s\n' "$*"; }

step() {
  say ""
  say "== $1"
  say "   you should see: $2"
}

# run prints a command and runs it (unless --dry-run).
run() {
  say "+ $*"
  if [ "$DRY" = 0 ]; then "$@"; fi
}

# runsh is run for a command that needs a shell (pipes, redirections).
runsh() {
  say "+ $1"
  if [ "$DRY" = 0 ]; then bash -c "$1"; fi
}

fail() {
  say "" >&2
  say "FAILED: $1" >&2
  shift
  for hint in "$@"; do say "  look at: $hint" >&2; done
  exit 1
}

# until_true DESCRIPTION SECONDS COMMAND...: poll a command until it succeeds.
until_true() {
  local what="$1" limit="$2"
  shift 2
  say "+ wait up to ${limit}s until: $what"
  if [ "$DRY" = 1 ]; then return 0; fi
  local waited=0
  until "$@" >/dev/null 2>&1; do
    sleep 3
    waited=$((waited + 3))
    if [ "$waited" -ge "$limit" ]; then
      fail "timed out after ${limit}s waiting for: $what" \
        "kubectl -n $NS get city,doltcluster,pods" \
        "kubectl -n $NS describe city $CITY" \
        "kubectl -n $NS logs $CITY-0 -c gc"
    fi
  done
}

jp_city() { k get city "$CITY" -o "jsonpath=$1"; }

city_condition() { # TYPE -> status
  jp_city "{.status.conditions[?(@.type==\"$1\")].status}"
}

store_reachable_is() { [ "$(city_condition StoreReachable)" = "$1" ]; }
supervisor_restarts_above() { [ "$(jp_city '{.status.supervisorRestarts}')" -gt "$1" ]; }

pod_restart_count() { k get pod "$CITY-0" -o 'jsonpath={.status.containerStatuses[?(@.name=="gc")].restartCount}'; }
pod_uid() { k get pod "$CITY-0" -o 'jsonpath={.metadata.uid}'; }

# ---------------------------------------------------------------------------
step "0. which cluster" "the name of a cluster you can break"
run kubectl config current-context
run kubectl version --output=yaml

# ---------------------------------------------------------------------------
step "1. install the operator" "the Deployment rolled out; two CRDs; the ClusterRole gascity-supervisor"
runsh "sed 's#gascity-operator:dev#${OPERATOR_IMAGE}#g' '${HERE}/dist/install.yaml' | kubectl apply -f -"
run kubectl -n gascity-system rollout status deployment/gascity-operator --timeout=180s
run kubectl get crd cities.gascity.com doltclusters.gascity.com
run kubectl get clusterrole gascity-supervisor

# ---------------------------------------------------------------------------
step "2. a namespace, and a Dolt" "DoltCluster $DOLT with phase Ready (a Pod dolt on its own volume)"
run kubectl create namespace "$NS"
runsh "kubectl -n '$NS' apply -f - <<'YAML'
apiVersion: gascity.com/v1alpha1
kind: DoltCluster
metadata:
  name: $DOLT
spec: {}
YAML"
run kubectl -n "$NS" wait --for=condition=Ready "doltcluster/$DOLT" --timeout=5m
run kubectl -n "$NS" get doltcluster "$DOLT"

# ---------------------------------------------------------------------------
step "3. a city" "City $CITY with phase Ready after a few minutes: Seeding, then Starting, then Ready"
CITY_LINES=(
  "apiVersion: gascity.com/v1alpha1"
  "kind: City"
  "metadata:"
  "  name: ${CITY}"
  "spec:"
  "  source:"
  "    git:"
  "      url: ${CITY_GIT_URL}"
  "      ref: ${REF}"
)
[ -n "$PATH_IN_REPO" ] && CITY_LINES+=("      path: ${PATH_IN_REPO}")
[ -n "${GIT_CREDENTIALS_SECRET:-}" ] && CITY_LINES+=("      credentialsSecretRef: {name: ${GIT_CREDENTIALS_SECRET}}")
CITY_LINES+=("  supervisor:" "    image: ${CITY_IMAGE}")
[ -n "${MODEL_SECRET:-}" ] && CITY_LINES+=("    envFrom:" "      - secretRef: {name: ${MODEL_SECRET}}")
CITY_YAML="$(printf '%s\n' "${CITY_LINES[@]}")"
say "+ kubectl -n $NS apply -f - <<EOF"
say "$CITY_YAML"
say "EOF"
if [ "$DRY" = 0 ]; then printf '%s\n' "$CITY_YAML" | k apply -f -; fi

if [ "${USE_GC_HOME:-}" = 1 ]; then
  say "   (USE_GC_HOME=1: HOME removed from the StatefulSet, GC_HOME set on the volume)"
  until_true "the StatefulSet exists" 60 k get statefulset "$CITY"
  run kubectl -n "$NS" set env "statefulset/$CITY" -c gc HOME- GC_HOME=/gc/home/.gc
fi

until_true "the Pod exists" 300 k get pod "$CITY-0"
run kubectl -n "$NS" wait --for=condition=Ready "city/$CITY" --timeout="$TIMEOUT"

# ---------------------------------------------------------------------------
step "4. read the status" "phase Ready, conditions Ready, SupervisorRunning and StoreReachable all True, a gcVersion"
run kubectl -n "$NS" get city "$CITY"
runsh "kubectl -n '$NS' get city '$CITY' -o jsonpath='{range .status.conditions[*]}{.type}={.status} ({.reason}){\"\\n\"}{end}'"
if [ "$DRY" = 0 ]; then
  [ "$(city_condition Ready)" = True ] || fail "the city is not Ready"
  [ "$(city_condition SupervisorRunning)" = True ] || fail "SupervisorRunning is not True"
  [ "$(city_condition StoreReachable)" = True ] || fail "StoreReachable is not True"
  [ -n "$(jp_city '{.status.gcVersion}')" ] || fail "gcVersion is empty: the agent has not read /health"
fi

# ---------------------------------------------------------------------------
step "5. the probes, from outside" "/healthz ok, /readyz ok, /state with cityOpen true"
if [ "$DRY" = 0 ]; then
  kubectl -n "$NS" port-forward "pod/$CITY-0" 18080:8080 >/dev/null 2>&1 &
  PF=$!
  trap 'kill $PF 2>/dev/null || true' EXIT
  sleep 3
fi
runsh "curl -fsS http://127.0.0.1:18080/healthz"
runsh "curl -fsS http://127.0.0.1:18080/readyz"
runsh "curl -fsS http://127.0.0.1:18080/state"
if [ "$DRY" = 0 ]; then
  kill "$PF" 2>/dev/null || true
  trap - EXIT
fi

# ---------------------------------------------------------------------------
step "6. delete the Pod" "the Pod comes back on the same volume and the city opens again WITHOUT seeding again (the log says: already seeded)"
if [ "$DRY" = 0 ]; then OLD_UID="$(pod_uid)"; fi
run kubectl -n "$NS" delete pod "$CITY-0" --wait=true
until_true "a new Pod is created" 300 bash -c "[ \"\$(kubectl -n $NS get pod $CITY-0 -o 'jsonpath={.metadata.uid}')\" != '${OLD_UID:-}' ]"
run kubectl -n "$NS" wait --for=condition=Ready "pod/$CITY-0" --timeout="$TIMEOUT"
runsh "kubectl -n '$NS' logs '$CITY-0' -c gc | grep -F 'already seeded'"
if [ "$DRY" = 0 ]; then
  if k logs "$CITY-0" -c gc | grep -q 'Initialized city'; then
    fail "the city was initialized again after a Pod restart" "kubectl -n $NS logs $CITY-0 -c gc"
  fi
fi

# ---------------------------------------------------------------------------
step "7. kill gc inside the Pod" "the agent restarts gc: status.supervisorRestarts goes up, the Pod's restartCount does not"
if [ "$DRY" = 0 ]; then
  RESTARTS_BEFORE="$(pod_restart_count)"
  SUP_BEFORE="$(jp_city '{.status.supervisorRestarts}')"; SUP_BEFORE="${SUP_BEFORE:-0}"
fi
# The loop matches the exact command line of gc; the sh that runs it does not match itself.
run kubectl -n "$NS" exec "$CITY-0" -c gc -- sh -c 'for p in /proc/[0-9]*; do case "$(tr "\0" " " < "$p/cmdline" 2>/dev/null)" in "gc supervisor run "*) kill "${p#/proc/}";; esac; done'
until_true "supervisorRestarts goes above ${SUP_BEFORE:-0}" 180 supervisor_restarts_above "${SUP_BEFORE:-0}"
run kubectl -n "$NS" wait --for=condition=Ready "city/$CITY" --timeout="$TIMEOUT"
if [ "$DRY" = 0 ]; then
  [ "$(pod_restart_count)" = "$RESTARTS_BEFORE" ] || fail "the container was restarted by the kubelet (restartCount changed)" "kubectl -n $NS describe pod $CITY-0"
fi

# ---------------------------------------------------------------------------
step "8. take Dolt away" "StoreReachable goes False, and the city's Pod is NOT restarted (same uid, same restartCount)"
if [ "$DRY" = 0 ]; then POD_UID_BEFORE="$(pod_uid)"; RESTARTS_BEFORE="$(pod_restart_count)"; fi
run kubectl -n "$NS" scale "statefulset/$DOLT-dolt" --replicas=0
until_true "StoreReachable is False" 180 store_reachable_is False
sleep 30
if [ "$DRY" = 0 ]; then
  [ "$(pod_uid)" = "$POD_UID_BEFORE" ] || fail "the city's Pod was replaced while Dolt was down"
  [ "$(pod_restart_count)" = "$RESTARTS_BEFORE" ] || fail "the city's container was restarted while Dolt was down"
  # The operator must not have put replicas back either.
  [ "$(k get statefulset "$DOLT-dolt" -o 'jsonpath={.spec.replicas}')" = 0 ] || fail "the operator scaled Dolt back up by itself"
fi
run kubectl -n "$NS" scale "statefulset/$DOLT-dolt" --replicas=1
run kubectl -n "$NS" wait --for=condition=Ready "doltcluster/$DOLT" --timeout=5m
until_true "StoreReachable is True again" 180 store_reachable_is True

# ---------------------------------------------------------------------------
step "9. a second City in the namespace" "refused: Ready False with reason OnlyOneCityPerNamespace, and no StatefulSet for it"
runsh "kubectl -n '$NS' apply -f - <<YAML
apiVersion: gascity.com/v1alpha1
kind: City
metadata:
  name: second-city
spec:
  source:
    git:
      url: ${CITY_GIT_URL}
  supervisor:
    image: ${CITY_IMAGE}
YAML"
second_refused() { [ "$(k get city second-city -o 'jsonpath={.status.conditions[?(@.type=="Ready")].reason}')" = OnlyOneCityPerNamespace ]; }
until_true "second-city is refused" 120 second_refused
if [ "$DRY" = 0 ]; then
  if k get statefulset second-city >/dev/null 2>&1; then fail "a StatefulSet was created for the second City"; fi
fi
run kubectl -n "$NS" delete city second-city

# ---------------------------------------------------------------------------
if [ "$KEEP" = 1 ]; then
  step "10. clean up" "nothing: --keep was given"
  say "Remove it by hand: kubectl delete namespace $NS; kubectl delete -f dist/install.yaml (with the image sed of step 1)"
  exit 0
fi
step "10. remove everything" "no City, no DoltCluster, no volume, no namespace, no installation left"
run kubectl -n "$NS" delete city "$CITY" --wait=true
run kubectl -n "$NS" delete doltcluster "$DOLT" --wait=true
# Deleting a StatefulSet keeps its volumes: remove them by name.
run kubectl -n "$NS" delete pvc "data-$CITY-0" "dolt-data-$DOLT-dolt-0" --ignore-not-found
run kubectl delete namespace "$NS" --wait=true
runsh "sed 's#gascity-operator:dev#${OPERATOR_IMAGE}#g' '${HERE}/dist/install.yaml' | kubectl delete --ignore-not-found -f -"
run kubectl get crd cities.gascity.com doltclusters.gascity.com --ignore-not-found
say ""
say "Done: the stage 1 scenario ran to the end."

#!/usr/bin/env bash
# End-to-end script for a real cluster: install the operator, open a city,
# break things on purpose, check the city comes back, remove everything.
#
# The steps were first played by hand on a real k3s cluster (the times quoted
# below are the ones seen there); the script as a whole has never been run, and
# neither has the optional "agent in a Pod" step, nor what it now checks (the
# city volume shared with the session Pod, the City that owns the session Pods,
# the NetworkPolicies and the events), nor the optional API_PEER step. The
# volume and the owner need a gc that knows
# GC_K8S_VOLUME_MOUNTS and GC_K8S_OWNER_REFERENCE (docs/install.md says which gc
# does). Every step says what you should
# see; a step that does not show it stops the script and prints what to look at.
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
#   IMAGE_PULL_SECRET name of a kubernetes.io/dockerconfigjson Secret for a private
#                     registry. Create it beforehand in BOTH namespaces, gascity-system
#                     and $NS (create the namespaces first; the script accepts them
#                     already there). It is put on the operator's Deployment, on the
#                     City's supervisor.imagePullSecrets (which the init container uses
#                     too), and left to default for the session Pods: the step 5b checks
#                     that the account of the sessions then carries it.
#   AGENT_POD         optional. The name of an agent template of the city (declared in
#                     its city.toml, with its provider declared too: [providers.x]
#                     base = "builtin:x") whose sessions must run as Pods. Sets
#                     sessions.remoteMatch to that name (a session goes to a Pod when
#                     its name contains it) and adds step 5b, which starts one session
#                     and waits for its Pod. Unset: the step is skipped.
#   STORAGE_CLASS     optional. storageClassName of the city's volume (supervisor.storage). Unset:
#                     the cluster's default class. The Dolt volume always uses the default class.
#   ACCESS_MODE       optional, ReadWriteOnce (the default) or ReadWriteMany. Use ReadWriteMany with a
#                     shared storage class (STORAGE_CLASS) to let the supervisor and the session Pods
#                     run on different nodes; with ReadWriteOnce they all run on the volume's node.
#   API_PEER=1        optional. Sets spec.supervisor.api on the City, with one peer (the label
#                     app=e2e-peer), and adds step 5c: a Pod with that label reads the
#                     supervisor's API at /v0/cities and cannot write, and a Pod without it
#                     reaches the agent's port but not the API's. The last part needs a cluster
#                     that enforces NetworkPolicies. Unset: the City has no API and the step is
#                     skipped.
#   API_PEER_IMAGE    optional. An image with curl for those two Pods (default
#                     curlimages/curl:8.11.1); it must be pullable from the cluster.
#   NS                namespace of the test (default: gascity-e2e).
#   USE_GC_HOME=1     known fallback if the first run fails on HOME: remove HOME from the
#                     city's StatefulSet and set GC_HOME=/gc/home/.gc instead. This edits
#                     an object the operator owns; it only holds while the City spec is
#                     not changed. See docs/install.md.
#   TIMEOUT           how long to wait for a city to open (default: 10m; about 2 minutes
#                     were needed).
#
# Options:
#   --dry-run         print the commands, run nothing (kubectl is not even called).
#   --keep            do not remove anything at the end.
#
# On a cluster that already runs cities: step 1 applies the installation with
# OPERATOR_IMAGE, so the running operator changes image and reconciles every
# City with it; the last step keeps the installation as long as another
# namespace has a City or a DoltCluster.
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
    -h|--help) awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"; exit 0 ;;
    *) echo "unknown option: $arg" >&2; exit 2 ;;
  esac
done

NS="${NS:-gascity-e2e}"
REF="${REF:-main}"
PATH_IN_REPO="${PATH_IN_REPO:-}"
TIMEOUT="${TIMEOUT:-10m}"
IMAGE_PULL_SECRET="${IMAGE_PULL_SECRET:-}"
AGENT_POD="${AGENT_POD:-}"
API_PEER="${API_PEER:-}"
API_PEER_IMAGE="${API_PEER_IMAGE:-curlimages/curl:8.11.1}"
STORAGE_CLASS="${STORAGE_CLASS:-}"
ACCESS_MODE="${ACCESS_MODE:-}"
case "$ACCESS_MODE" in
  ""|ReadWriteOnce|ReadWriteMany) ;;
  *) echo "ACCESS_MODE must be ReadWriteOnce or ReadWriteMany, not: $ACCESS_MODE" >&2; exit 2 ;;
esac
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

# state_field NAME: a number of the agent's /state document, read through a port-forward of its own (the one of
# step 5 is gone with the Pod of step 6). Not through the API server's proxy: that connection comes from the
# control plane's node, which the city's NetworkPolicy does not admit when the Pod runs on another node (seen:
# 502 from the proxy, and this check timing out with a healthy Pod).
state_field() {
  local pf doc=""
  kubectl -n "$NS" port-forward "pod/$CITY-0" 18081:8080 >/dev/null 2>&1 &
  pf=$!
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    doc="$(curl -fsS -m 2 http://127.0.0.1:18081/state 2>/dev/null)" && break
    sleep 1
  done
  kill "$pf" 2>/dev/null || true
  wait "$pf" 2>/dev/null || true
  printf '%s' "$doc" | sed -n "s/.*\"$1\":\([0-9][0-9]*\).*/\1/p"
}

# pod_supervisors prints "COUNT PID PPID" of the processes whose command line is `gc supervisor run`, whether gc
# was started by name (the agent's child) or by its path (the one gc forks itself). The word is built apart so
# that the sh running this script does not match itself.
pod_supervisors() {
  k exec "$CITY-0" -c gc -- sh -c 'S=supervisor; n=0; pid=0; ppid=0
for p in /proc/[0-9]*; do
  case "$(tr "\0" " " < "$p/cmdline" 2>/dev/null)" in
    "gc $S run "*|*"/gc $S run "*)
      n=$((n + 1)); pid="${p#/proc/}"
      while read -r key value; do [ "$key" = "PPid:" ] && ppid="$value"; done < "$p/status";;
  esac
done
echo "$n $pid $ppid"'
}

supervisor_is_the_agents_child() {
  local count pid ppid reported
  read -r count pid ppid <<<"$(pod_supervisors)"
  reported="$(state_field supervisorPid)"
  [ "$count" = 1 ] && [ "$ppid" = 1 ] && [ -n "$reported" ] && [ "$pid" = "$reported" ]
}

pod_restart_count() { k get pod "$CITY-0" -o 'jsonpath={.status.containerStatuses[?(@.name=="gc")].restartCount}'; }
pod_uid() { k get pod "$CITY-0" -o 'jsonpath={.metadata.uid}'; }

# ---------------------------------------------------------------------------
step "0. which cluster" "the name of a cluster you can break"
run kubectl config current-context
run kubectl version --output=yaml

# ---------------------------------------------------------------------------
step "1. install the operator" "the Deployment rolled out; two CRDs; the ClusterRole gascity-supervisor"
if [ -n "$IMAGE_PULL_SECRET" ]; then
  # The Secret has to exist before the Deployment pulls its image, so the namespace is made first
  # (the installation applies it again without harm).
  runsh "kubectl create namespace gascity-system --dry-run=client -o yaml | kubectl apply -f -"
  if [ "$DRY" = 0 ] && ! kubectl -n gascity-system get secret "$IMAGE_PULL_SECRET" >/dev/null 2>&1; then
    fail "the Secret $IMAGE_PULL_SECRET does not exist in gascity-system" \
      "kubectl -n gascity-system create secret docker-registry $IMAGE_PULL_SECRET --docker-server=... --docker-username=... --docker-password=..."
  fi
fi
runsh "sed 's#gascity-operator:dev#${OPERATOR_IMAGE}#g' '${HERE}/dist/install.yaml' | kubectl apply -f -"
if [ -n "$IMAGE_PULL_SECRET" ]; then
  # The Pod of the operator pulls with it (its Deployment is part of the installation, so it is patched
  # after the apply; the first Pod waits in ImagePullBackOff until then).
  run kubectl -n gascity-system patch deployment gascity-operator --type=merge \
    -p "{\"spec\":{\"template\":{\"spec\":{\"imagePullSecrets\":[{\"name\":\"${IMAGE_PULL_SECRET}\"}]}}}}"
fi
run kubectl -n gascity-system rollout status deployment/gascity-operator --timeout=180s
run kubectl get crd cities.gascity.com doltclusters.gascity.com
run kubectl get clusterrole gascity-supervisor

# ---------------------------------------------------------------------------
step "2. a namespace, and a Dolt" "DoltCluster $DOLT Ready (a Pod $DOLT-dolt-0 on its own volume)"
runsh "kubectl create namespace '$NS' --dry-run=client -o yaml | kubectl apply -f -"
if [ -n "$IMAGE_PULL_SECRET" ] && [ "$DRY" = 0 ] && ! k get secret "$IMAGE_PULL_SECRET" >/dev/null 2>&1; then
  fail "the Secret $IMAGE_PULL_SECRET does not exist in $NS" \
    "kubectl -n $NS create secret docker-registry $IMAGE_PULL_SECRET --docker-server=... --docker-username=... --docker-password=..."
fi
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
step "3. a city" "City $CITY with phase Ready after about 2 minutes (119 s seen): Seeding, then Starting, then Ready"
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
if [ -n "$STORAGE_CLASS" ] || [ -n "$ACCESS_MODE" ]; then
  CITY_LINES+=("    storage:")
  [ -n "$STORAGE_CLASS" ] && CITY_LINES+=("      storageClassName: ${STORAGE_CLASS}")
  [ -n "$ACCESS_MODE" ] && CITY_LINES+=("      accessModes: [${ACCESS_MODE}]")
fi
[ -n "$IMAGE_PULL_SECRET" ] && CITY_LINES+=("    imagePullSecrets: [{name: ${IMAGE_PULL_SECRET}}]")
[ -n "${MODEL_SECRET:-}" ] && CITY_LINES+=("    envFrom:" "      - secretRef: {name: ${MODEL_SECRET}}")
# The supervisor's API, read-only, for the Pods labelled app=e2e-peer (step 5c).
[ -n "$API_PEER" ] && CITY_LINES+=("    api:" "      peers:" "      - podSelector: {matchLabels: {app: e2e-peer}}")
# sessions.k8s.imagePullSecrets is left empty on purpose: it defaults to the supervisor's.
[ -n "$AGENT_POD" ] && CITY_LINES+=("  sessions:" "    provider: Hybrid" "    remoteMatch: ${AGENT_POD}")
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
step "4. read the status" "phase Ready, conditions Ready, SupervisorRunning and StoreReachable all True, a gcVersion; two NetworkPolicies ($CITY-supervisor and $CITY-sessions), owned by the City; the volume claim with the access mode asked for; gc's pack cache on an emptyDir, not on the city volume; the supervisor Pod with fsGroupChangePolicy OnRootMismatch"
run kubectl -n "$NS" get city "$CITY"
run kubectl -n "$NS" get networkpolicy "$CITY-supervisor" "$CITY-sessions"
run kubectl -n "$NS" get pvc "data-$CITY-0" -o 'jsonpath={.spec.accessModes}{"\n"}'
run kubectl -n "$NS" get events --field-selector "involvedObject.kind=City,involvedObject.name=$CITY"
runsh "kubectl -n '$NS' get city '$CITY' -o jsonpath='{range .status.conditions[*]}{.type}={.status} ({.reason}){\"\\n\"}{end}'"
if [ "$DRY" = 0 ]; then
  [ "$(city_condition Ready)" = True ] || fail "the city is not Ready"
  [ "$(city_condition SupervisorRunning)" = True ] || fail "SupervisorRunning is not True"
  [ "$(city_condition StoreReachable)" = True ] || fail "StoreReachable is not True"
  [ -n "$(jp_city '{.status.gcVersion}')" ] || fail "gcVersion is empty: the agent has not read /health"
  [ "$(k get networkpolicy "$CITY-supervisor" -o 'jsonpath={.metadata.ownerReferences[0].kind}')" = City ] \
    || fail "the NetworkPolicy $CITY-supervisor is not owned by the City" "kubectl -n $NS get networkpolicy $CITY-supervisor -o yaml"
  k get networkpolicy "$CITY-sessions" >/dev/null 2>&1 || fail "no NetworkPolicy $CITY-sessions" "kubectl -n $NS get networkpolicy"
  want_mode="${ACCESS_MODE:-ReadWriteOnce}"
  [ "$(k get pvc "data-$CITY-0" -o 'jsonpath={.spec.accessModes[0]}')" = "$want_mode" ] \
    || fail "the volume claim does not have the access mode $want_mode" "kubectl -n $NS get pvc data-$CITY-0 -o yaml"
fi

# gc's pack cache must be the node's disk, not the city volume (docs/install.md, "The pack cache"): on a network
# file system gc fails every command for tens of seconds after each session creation. The cache directory must be
# a mount point of its own, whose source is the Pod's emptyDir (the kubelet's "kubernetes.io~empty-dir"), whatever
# file system the node's disk has; and gc's directory above it must belong to the user the Pod runs as (the
# kubelet makes a missing mount point as root, and gc could not write its registry there).
CACHE_DIR=/gc/home/.gc/cache
cache_mount_source() {
  k exec "$CITY-0" -c gc -- sh -c 'while read -r id parent dev root mp rest; do [ "$mp" = "$1" ] && echo "$root"; done < /proc/self/mountinfo; exit 0' sh "$CACHE_DIR"
}
cache_is_an_emptydir() { case "$(cache_mount_source)" in *kubernetes.io~empty-dir*) return 0 ;; *) return 1 ;; esac; }
say "+ the cache directory $CACHE_DIR is mounted from an emptyDir, and /gc/home/.gc is the Pod's user's"
if [ "$DRY" = 0 ]; then
  cache_is_an_emptydir \
    || fail "the pack cache $CACHE_DIR is not on an emptyDir (mount source: '$(cache_mount_source)')" \
      "kubectl -n $NS get statefulset $CITY -o yaml (volumes: pack-cache; volumeMounts of the gc container)" \
      "kubectl -n $NS exec $CITY-0 -c gc -- sh -c 'cat /proc/self/mountinfo'"
  cache_fs="$(k exec "$CITY-0" -c gc -- stat -f -c %T "$CACHE_DIR")"
  say "   the file system of $CACHE_DIR: $cache_fs; of /gc: $(k exec "$CITY-0" -c gc -- stat -f -c %T /gc)"
  case "$cache_fs" in nfs*) fail "the pack cache is on a network file system ($cache_fs)" "kubectl -n $NS get statefulset $CITY -o yaml" ;; esac
  [ "$(k exec "$CITY-0" -c gc -- sh -c 'echo "$(stat -c %u /gc/home/.gc) $(id -u)"' | tr -d '\r' | awk '{ print ($1 == $2) }')" = 1 ] \
    || fail "/gc/home/.gc does not belong to the user the Pod runs as: gc cannot write its registry there" \
      "kubectl -n $NS exec $CITY-0 -c gc -- ls -ld /gc/home/.gc" "the init container (--mkdir=/gc/home/.gc)"
fi

# The supervisor's Pod must not make the kubelet walk the whole city volume each time it mounts it
# (docs/install.md, "The city volume: access mode"): with a driver that applies the group to the files, that is
# slow, and it changes the modes of the files.
say "+ the supervisor's Pod has fsGroupChangePolicy OnRootMismatch"
if [ "$DRY" = 0 ]; then
  [ "$(k get pod "$CITY-0" -o 'jsonpath={.spec.securityContext.fsGroupChangePolicy}')" = OnRootMismatch ] \
    || fail "the supervisor's Pod does not have fsGroupChangePolicy: OnRootMismatch" \
      "kubectl -n $NS get pod $CITY-0 -o jsonpath='{.spec.securityContext}'" \
      "supervisor.podSecurityContext of the City (a policy set there is kept)"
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
if [ -n "$AGENT_POD" ]; then
  step "5b. an agent in a Pod" "within 2 minutes a Pod labelled app=gc-agent is Running (about 30 s seen), run by the account $CITY-agent; with IMAGE_PULL_SECRET, that account and the Pod list the Secret"
  # The Pods of sessions are created by gc, in the namespace of the city, with the label app=gc-agent.
  # The session name is new each time, so a start held back by earlier failures does not apply.
  run kubectl -n "$NS" exec "$CITY-0" -c gc -- gc --city "/gc/cities/$CITY" session new "$AGENT_POD" --no-attach --wait-timeout 120s
  agent_pod_running() { [ -n "$(k get pods -l app=gc-agent --field-selector=status.phase=Running -o name)" ]; }
  until_true "an agent Pod is Running" 180 agent_pod_running
  if [ "$DRY" = 0 ]; then
    [ "$(k get pods -l app=gc-agent -o 'jsonpath={.items[0].spec.serviceAccountName}')" = "$CITY-agent" ] \
      || fail "the agent Pod does not run as $CITY-agent" "kubectl -n $NS get pods -l app=gc-agent -o yaml"
    if [ -n "$IMAGE_PULL_SECRET" ]; then
      k get serviceaccount "$CITY-agent" -o 'jsonpath={.imagePullSecrets[*].name}' | grep -qw "$IMAGE_PULL_SECRET" \
        || fail "the account $CITY-agent does not list $IMAGE_PULL_SECRET" "kubectl -n $NS get serviceaccount $CITY-agent -o yaml"
      k get pods -l app=gc-agent -o 'jsonpath={.items[0].spec.imagePullSecrets[*].name}' | grep -qw "$IMAGE_PULL_SECRET" \
        || fail "the agent Pod does not list $IMAGE_PULL_SECRET" "kubectl -n $NS get pods -l app=gc-agent -o yaml"
    fi
  fi

  # The session Pod holds the city: a file it writes on /workspace is read from the supervisor's Pod, because
  # both mount the same volume (the operator passes GC_K8S_VOLUME_MOUNTS). A gc that does not know that
  # variable copies the city into the Pod instead, and the file stays there.
  AGENT_POD_NAME=""
  PROBE_FILE=".e2e-session-probe"
  if [ "$DRY" = 0 ]; then AGENT_POD_NAME="$(k get pods -l app=gc-agent -o 'jsonpath={.items[0].metadata.name}')"; fi
  say "+ the session Pod (label app=gc-agent) writes /workspace/$PROBE_FILE; the supervisor reads /gc/cities/$CITY/$PROBE_FILE"
  if [ "$DRY" = 0 ]; then
    k get pod "$AGENT_POD_NAME" -o 'jsonpath={.spec.volumes[*].persistentVolumeClaim.claimName}' | grep -qw "data-$CITY-0" \
      || fail "the session Pod does not mount the city volume data-$CITY-0" \
        "kubectl -n $NS get pod $AGENT_POD_NAME -o yaml" "the gc of the city image: it must know GC_K8S_VOLUME_MOUNTS (docs/install.md)"
    SESSION_CONTAINER="$(k get pod "$AGENT_POD_NAME" -o 'jsonpath={.spec.containers[0].name}')"
    k exec "$AGENT_POD_NAME" -c "$SESSION_CONTAINER" -- sh -c "echo from-the-session > /workspace/$PROBE_FILE" \
      || fail "the session Pod cannot write on /workspace" \
        "the user and group of the Pods (supervisor.podSecurityContext, GC_K8S_RUN_AS_USER, GC_K8S_FS_GROUP): kubectl -n $NS get pod $AGENT_POD_NAME -o yaml"
    [ "$(k exec "$CITY-0" -c gc -- cat "/gc/cities/$CITY/$PROBE_FILE" 2>/dev/null)" = from-the-session ] \
      || fail "a file written by the session on /workspace is not read from the supervisor" \
        "kubectl -n $NS get pod $AGENT_POD_NAME -o yaml (volumes, volumeMounts)" "the gc of the city image: it must know GC_K8S_VOLUME_MOUNTS"
    k exec "$CITY-0" -c gc -- rm -f "/gc/cities/$CITY/$PROBE_FILE"
  fi

  # The same policy in the session Pod, when the gc of the image knows GC_K8S_FS_GROUP_CHANGE_POLICY (not
  # upstream yet: docs/install.md). Without it the kubelet walks the volume for every session: a warning, not a
  # failure.
  say "+ the session Pod has fsGroupChangePolicy OnRootMismatch (a warning if the gc of the image does not know GC_K8S_FS_GROUP_CHANGE_POLICY)"
  if [ "$DRY" = 0 ]; then
    if [ "$(k get pod "$AGENT_POD_NAME" -o 'jsonpath={.spec.securityContext.fsGroupChangePolicy}')" = OnRootMismatch ]; then
      say "   ok: $AGENT_POD_NAME carries fsGroupChangePolicy OnRootMismatch"
    else
      say "WARNING: the session Pod $AGENT_POD_NAME has no fsGroupChangePolicy OnRootMismatch: the gc of the image does not know GC_K8S_FS_GROUP_CHANGE_POLICY (docs/install.md), and the kubelet walks the city volume for each session"
    fi
  fi
else
  say ""
  say "== 5b. an agent in a Pod: skipped (set AGENT_POD to an agent template of the city to run it)"
fi

# ---------------------------------------------------------------------------
if [ -n "$API_PEER" ]; then
  step "5c. the supervisor's API, for a peer" "the ConfigMap $CITY-supervisor and the Service $CITY-api; supervisor.toml read-only in the Pod; a Pod labelled app=e2e-peer reads /v0/cities (200, the city in the answer) by the Service's names, is refused (421) by an IP and cannot write; a Pod without the label reaches the agent's port (200) but times out on the API's"
  API_URL="http://$CITY-api:8372"
  run kubectl -n "$NS" get configmap "$CITY-supervisor" -o 'jsonpath={.data.supervisor\.toml}'
  run kubectl -n "$NS" get service "$CITY-api"
  runsh "kubectl -n '$NS' get networkpolicy '$CITY-supervisor' -o jsonpath='{range .spec.ingress[*]}{.ports[*].port}{\" <- \"}{.from[*]}{\"\\n\"}{end}'"
  runsh "kubectl -n '$NS' logs '$CITY-0' -c gc | grep -i 'mutation endpoints disabled' || true"
  if [ "$DRY" = 0 ]; then
    k get configmap "$CITY-supervisor" >/dev/null 2>&1 || fail "no ConfigMap $CITY-supervisor" "kubectl -n $NS get configmap"
    k get service "$CITY-api" >/dev/null 2>&1 || fail "no Service $CITY-api" "kubectl -n $NS get service"
    # What gc reads: the file, on its path, read-only.
    k exec "$CITY-0" -c gc -- grep -q 'bind = "0.0.0.0"' /gc/home/.gc/supervisor.toml \
      || fail "/gc/home/.gc/supervisor.toml in the Pod does not hold the bind the operator wrote" \
        "kubectl -n $NS exec $CITY-0 -c gc -- cat /gc/home/.gc/supervisor.toml" "kubectl -n $NS get statefulset $CITY -o yaml (volumes, volumeMounts)"
    if k exec "$CITY-0" -c gc -- sh -c ': >> /gc/home/.gc/supervisor.toml' >/dev/null 2>&1; then
      fail "supervisor.toml is writable in the Pod: it must be mounted read-only" "kubectl -n $NS get statefulset $CITY -o yaml"
    fi
    # The agent's own probes are loopback calls, unchanged by the bind.
    [ "$(city_condition SupervisorRunning)" = True ] || fail "SupervisorRunning is not True with the API open" "kubectl -n $NS logs $CITY-0 -c gc"
  fi

  # Two Pods that only sleep, so that each check is a kubectl exec of curl: one with the peer's label, one without.
  run kubectl -n "$NS" run e2e-peer --image="$API_PEER_IMAGE" --restart=Never --labels=app=e2e-peer --command -- sleep 3600
  run kubectl -n "$NS" run e2e-other --image="$API_PEER_IMAGE" --restart=Never --command -- sleep 3600
  run kubectl -n "$NS" wait --for=condition=Ready pod/e2e-peer pod/e2e-other --timeout=3m
  # api_code POD URL [CURL OPTIONS]: the HTTP status, or 000 when nothing answered within 10 s.
  api_code() {
    local pod="$1" url="$2"
    shift 2
    k exec "$pod" -- curl -sS -m 10 -o /dev/null -w '%{http_code}' "$@" "$url" 2>/dev/null || true
  }
  if [ "$DRY" = 0 ]; then
    CLUSTER_IP="$(k get service "$CITY-api" -o 'jsonpath={.spec.clusterIP}')"
    say "+ the peer reads $API_URL/v0/cities, by the Service's short name and by its .svc name"
    [ "$(api_code e2e-peer "$API_URL/v0/cities")" = 200 ] \
      || fail "the Pod labelled app=e2e-peer cannot read $API_URL/v0/cities" \
        "kubectl -n $NS exec e2e-peer -- curl -sS -m 10 -i $API_URL/v0/cities" \
        "kubectl -n $NS get networkpolicy $CITY-supervisor -o yaml (a rule on port 8372 from the peer's label)" \
        "kubectl -n $NS get endpoints $CITY-api"
    k exec e2e-peer -- curl -sS -m 10 "$API_URL/v0/cities" | grep -q "$CITY" \
      || fail "the answer of /v0/cities does not list the city $CITY" "kubectl -n $NS exec e2e-peer -- curl -sS -m 10 $API_URL/v0/cities"
    [ "$(api_code e2e-peer "http://$CITY-api.$NS.svc:8372/health")" = 200 ] \
      || fail "the peer cannot read the API by $CITY-api.$NS.svc" "kubectl -n $NS get configmap $CITY-supervisor -o yaml (allowed_hosts)"
    say "+ the peer, by the Service's IP (a Host that is not listed), is refused with 421"
    [ "$(api_code e2e-peer "http://$CLUSTER_IP:8372/health")" = 421 ] \
      || fail "a request by the Service's IP did not give 421 (allowed_hosts is not enforced, or the API is not the one the operator configured)" \
        "kubectl -n $NS exec e2e-peer -- curl -sS -i http://$CLUSTER_IP:8372/health"
    say "+ the peer cannot write: the API is read-only (no allowMutations)"
    case "$(api_code e2e-peer "$API_URL/v0/city" -X POST -H 'X-GC-Request: 1' -H 'Content-Type: application/json' -d '{}')" in
      2??) fail "a POST on /v0/city was accepted by a read-only API" "kubectl -n $NS get configmap $CITY-supervisor -o yaml (no allow_mutations)" ;;
    esac

    say "+ the Pod without the label reaches the agent's port (a witness that it works), and times out on the API's"
    [ "$(api_code e2e-other "http://$CITY:8080/healthz")" = 200 ] \
      || fail "the Pod without the label cannot reach the agent's port: it is not a fair witness of the policy" \
        "kubectl -n $NS exec e2e-other -- curl -sS -m 10 -i http://$CITY:8080/healthz" "kubectl -n $NS get networkpolicy -o yaml"
    [ "$(api_code e2e-other "$API_URL/v0/cities")" = 000 ] \
      || fail "a Pod that is not a peer reached the API: the cluster does not enforce NetworkPolicies, or another policy admits it" \
        "kubectl -n $NS get networkpolicy -o yaml" "the CNI of the cluster (k3s enforces them unless it was started with --disable-network-policy)"
  fi
  run kubectl -n "$NS" delete pod e2e-peer e2e-other --wait=false
else
  say ""
  say "== 5c. the supervisor's API, for a peer: skipped (set API_PEER=1 to run it)"
fi

# ---------------------------------------------------------------------------
step "6. delete the Pod" "the Pod comes back on the same volume and the city opens again WITHOUT seeding again (the log says: already seeded), in about 2 minutes (121 s seen)"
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
step "7. kill gc inside the Pod" "the agent restarts gc in the same Pod: status.supervisorRestarts goes up (1 seen), the container's restartCount does not, and the Pod ends with ONE gc supervisor run, the agent's own child (parent PID 1, and the PID the agent reports on /state)"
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
# Only one gc supervisor run, and it is the agent's child. A gc register that ran while gc was stopping can
# start a second one, detached, which the agent must stop; such a one also has the PID 1 as its parent (it was
# adopted), so the parent is not enough: the agent reports the PID of the child it waits for on /state
# (supervisorPid), and that is the PID that must be found.
until_true "the Pod has one gc supervisor run, and it is the agent's child" 120 supervisor_is_the_agents_child

# ---------------------------------------------------------------------------
step "8. take Dolt away" "StoreReachable goes False in under 75 s, and the city's Pod is NOT restarted (same uid, same restartCount); Ready stays True meanwhile (the city still answers: that is gc's behavior); StoreReachable is True again less than a minute after Dolt returns"
if [ "$DRY" = 0 ]; then POD_UID_BEFORE="$(pod_uid)"; RESTARTS_BEFORE="$(pod_restart_count)"; fi
run kubectl -n "$NS" scale "statefulset/$DOLT-dolt" --replicas=0
until_true "StoreReachable is False" 180 store_reachable_is False
say "   Ready while Dolt is down (True is expected): $( [ "$DRY" = 0 ] && city_condition Ready )"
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
if [ -n "$AGENT_POD" ]; then
  step "10. delete the City" "the session Pods (label app=gc-agent) go with it, within 3 minutes: the City owns them (the operator passes GC_K8S_OWNER_REFERENCE) and Kubernetes' garbage collector removes what an owner leaves"
  if [ "$DRY" = 0 ]; then
    [ "$(k get pods -l app=gc-agent -o 'jsonpath={.items[0].metadata.ownerReferences[0].kind}')" = City ] \
      || fail "the session Pod is not owned by the City" \
        "kubectl -n $NS get pods -l app=gc-agent -o yaml (ownerReferences)" "the gc of the city image: it must know GC_K8S_OWNER_REFERENCE (docs/install.md)"
    [ "$(k get pods -l app=gc-agent -o 'jsonpath={.items[0].metadata.ownerReferences[0].uid}')" = "$(jp_city '{.metadata.uid}')" ] \
      || fail "the session Pod's owner is not this City (the uid differs)" "kubectl -n $NS get pods -l app=gc-agent -o yaml"
  fi
  run kubectl -n "$NS" delete city "$CITY" --wait=true
  no_session_pods() { [ -z "$(k get pods -l app=gc-agent -o name)" ]; }
  until_true "no session Pod is left" 180 no_session_pods
else
  say ""
  say "== 10. delete the City: its session Pods are checked only with AGENT_POD (see 5b)"
fi
step "11. remove everything" "no City, no DoltCluster, no volume, no namespace, no installation left"
run kubectl -n "$NS" delete city "$CITY" --wait=true --ignore-not-found
run kubectl -n "$NS" delete doltcluster "$DOLT" --wait=true
# Deleting a StatefulSet keeps its volumes: remove them by name.
run kubectl -n "$NS" delete pvc "data-$CITY-0" "dolt-data-$DOLT-dolt-0" --ignore-not-found
run kubectl delete namespace "$NS" --wait=true
# Removing the installation removes the CRDs, and with them every City and
# DoltCluster of the cluster: never do it while another namespace has one.
others=""
[ "$DRY" = 1 ] || others="$(kubectl get cities.gascity.com,doltclusters.gascity.com -A -o name 2>/dev/null | head -n 1)"
if [ -n "$others" ]; then
  say "The installation is kept: this cluster has other City or DoltCluster objects, which removing the CRDs would delete."
else
  runsh "sed 's#gascity-operator:dev#${OPERATOR_IMAGE}#g' '${HERE}/dist/install.yaml' | kubectl delete --ignore-not-found -f -"
  run kubectl get crd cities.gascity.com doltclusters.gascity.com --ignore-not-found
fi
say ""
say "Done: the stage 1 scenario ran to the end."

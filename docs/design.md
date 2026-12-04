# A Kubernetes operator for Gas City — design proposal

Status: **proposed, not implemented.** No code exists yet; this document is the
first deliverable, to be agreed with the Gas City maintainers before any code
(see `CONTRIBUTING.md`: design changes and multi-PR work start with an issue).

All `path:line` references point into `gastownhall/gascity` at `main`
(`a34ec5761`, 2026-12-04) unless stated otherwise. A statement without a
reference is either general Kubernetes behaviour or something we have not
established; the latter is marked **(unverified)** and collected in
[§17](#17-open-questions-and-unverified-points).

Contents: [1 Summary](#1-summary) · [2 Problem](#2-problem) ·
[3 Goals and non-goals](#3-goals-and-non-goals) · [4 Prior art](#4-prior-art-in-the-repository) ·
[5 Architecture](#5-architecture) · [6 Objects](#6-objects) ·
[7 Reconciliation](#7-what-reconciliation-creates-and-watches) ·
[8 Lifecycle](#8-lifecycle) · [9 State](#9-state-and-backup) · [10 Mayor](#10-the-mayor) ·
[11 Several cities](#11-several-cities) · [12 Security](#12-security) ·
[13 Asks of `gc`](#13-what-this-asks-of-gc) · [14 Alternatives](#14-alternatives-rejected) ·
[15 Delivery plan](#15-delivery-plan) · [16 Tooling](#16-tooling) ·
[17 Open questions](#17-open-questions-and-unverified-points)

---

## 1. Summary

Gas City already has a native Kubernetes **session provider**: the supervisor
creates one Pod per agent session (`internal/runtime/k8s/provider.go`,
`pod.go`). What it does not have is anything that runs *the supervisor itself*
on a cluster. `contrib/k8s/` ships the pieces (a Dolt StatefulSet, RBAC, a
controller Dockerfile, a deploy script) but no object that says "this city
should be running here", and nothing that keeps it running correctly.

The proposal is a small operator with **one custom resource, `City`**. A `City`
describes one Gas City supervisor, the city directory it runs, the storage it
keeps its state on, the Dolt server it talks to, and the settings its agent Pods
get. The controller reconciles it into a single-replica StatefulSet, volumes,
RBAC and a Dolt endpoint; reports honest readiness; wakes the mayor after a
restart; and removes agent Pods that died.

Three rules shape everything below:

1. **The operator does not redo what `gc` does.** The session provider keeps
   creating and deleting agent Pods. The operator only does what an *operator
   of the cluster* does by hand today.
2. **The city stays a directory.** `engdocs/design/machine-wide-supervisor-v0.md:504`
   rejected "Cities as CRDs" because it would replace the directory with a
   database. This proposal does not: a `City` object *deploys* a supervisor and
   points it at a directory on a volume. The directory remains the source of
   truth for the city's configuration and state.
3. **Where the binary cannot tell the truth, fix the binary** (§13), instead of
   teaching the operator to guess. Every such change is listed separately so it
   can become its own upstream issue; the operator's first stage works with the
   stock binary.

---

## 2. Problem

Running a city on Kubernetes today means writing, by hand, the glue below. These
are facts from operating a deployment of `gc` v1.5.1 (plus two local patches,
§13 G5/G6) on a small cluster; each maps to a section of this design.

| # | Observed | Section |
|---|---|---|
| P1 | `GET /v0/city/<name>/status` returned 200 and a normal body while the Dolt server was unreachable (traffic blocked for 6 min); the city could neither read nor write a bead. An external guard that probes Dolt itself had to be written. | §7.3, G1 |
| P2 | Start-up takes 3 min 25 s to 12 min between `gc supervisor run` and the city being open; `/v0/city/<name>/status` answers 404 meanwhile. Phases seen in the log: bead store 1–2.5 min, session adoption 4–7 min. A liveness probe or a restart-happy guard kills a healthy start. | §7.3 |
| P3 | After a node or host loss, agent Pods stay in `Error` indefinitely (seen in three namespaces). Nothing removes them. | §8.5, G3 |
| P4 | After a Pod restart nothing wakes the mayor: its session exists, with its conversation, but sits asleep. A loop `gc session wake mayor` and then a "you were restarted" message are run from a script. | §10, G7 |
| P5 | Memory of the supervisor container grows with the number of coder sessions (1.8 GiB with two active tasks, 2.5 GiB with three, 2.3 GiB right after a restart with four sessions). The container, which also hosts the mayor, was OOM-killed three times in two days at 6 GiB. | §7.2, §10 |
| P6 | The mayor and the controller cannot be separated: the supervisor listens on loopback by default, the client refuses plain `http` off loopback, a non-loopback bind with mutations requires a write-auth key, and many commands answer "does not support a remote city yet". | §10, §7.6 |
| P7 | `gc session submit` returns an error ("composer drained but busy state was never observed") although the message was delivered; retrying delivers it twice. | §10, G8 |
| P8 | `gc rig add` against an external Dolt tries user `root` even with `GC_DOLT_USER` set; the workaround is `bd init --server --external …` by hand, copying a `.beads/config.yaml`, then `gc rig add --adopt`. | G9 |
| P9 | The supervisor's home directory, the city and the mayor's home are node directories or NFS exports mounted by hand. | §9 |
| P10 | The Pod is a hand-written Deployment (`strategy: Recreate`, "never two supervisors on the same directory") with a shell wrapper that restarts the supervisor 10 s after each exit. | §7.1 |

None of these is exotic. Together they are the reason an operator is worth
having: the cluster is the supervisor of the supervisor, and it should be told
what "healthy" means.

---

## 3. Goals and non-goals

### Goals

- **G-1 Declare a city as a cluster object.** One manifest produces a running
  supervisor with the city directory, volumes, RBAC and Dolt endpoint it needs.
- **G-2 Honest health.** Start-up, readiness and liveness mean three different
  things and are wired to different signals (§7.3). Dolt reachability is reported
  but never causes a restart.
- **G-3 Safe restarts and upgrades.** At most one supervisor per city directory,
  at all times; graceful stop with sessions preserved; version changes are
  explicit.
- **G-4 Recovery without a human.** After a Pod or node restart the mayor is
  awake and told what happened; dead agent Pods are removed.
- **G-5 Keep state on volumes.** The city directory, `GC_HOME` and the mayor's
  home are persistent volumes, snapshot-able as one unit.
- **G-6 Least privilege.** The operator and the agent Pods get the smallest RBAC
  that works; Secrets are referenced, never copied.
- **G-7 Testable on kind.** Every delivery stage (§15) runs on a `kind` cluster;
  `contrib/k8s/kind/harness.sh` already shows how.

### Non-goals

- **Not managing agent Pods.** Creating, listing, stopping and observing agent
  Pods stays in `internal/runtime/k8s`. The operator never creates a Pod named
  like an agent session. (It *removes* terminated ones, §8.5; that is garbage
  collection, not management.)
- **Not a second source of truth for city configuration.** Agents, formulas,
  orders, packs, rigs and named sessions live in the city directory
  (`city.toml`, `pack.toml`, `orders/`, …; `internal/citylayout/layout.go:13-32`).
  The operator seeds the directory once and never rewrites it (§7.5).
- **Not a Dolt operator.** `Managed` mode provisions one plain Dolt StatefulSet
  of the shape already in `contrib/k8s/dolt-statefulset.yaml` — enough for tests
  and small cities. HA, replication and backups of Dolt belong to a real Dolt
  operator or to the user's database platform (`External` mode).
- **Not a replacement for the hybrid provider or for `gc` flags.** Local tmux
  sessions, `GC_SESSION=hybrid` and `remote_match`
  (`cmd/gc/providers.go:1406-1425`, `internal/config/config.go:1821-1824`) are
  city configuration and stay so.
- **Not multi-replica.** A city has one supervisor (§8.3). Scale-out is by
  sessions (Pods), not by supervisors.
- **No decisions about agents.** What the mayor does after waking is the
  mayor's business (Zero Framework Cognition); the operator only delivers the
  wake and the note it was told to deliver.

---

## 4. Prior art in the repository

| Existing | What it gives | What is missing |
|---|---|---|
| `internal/runtime/k8s/` — native session provider | Agent Pods labelled `app=gc-agent`, `gc-session`, `gc-agent` with `RestartPolicy: Never` and no `ownerReferences` (`pod.go:636-646`); restricted-PSS defaults (`internal/runtime/k8s/AGENTS.md`); Secret projection (`internal/config/k8s_secret_projection.go`) | Listing is every Running `gc-agent` Pod of the namespace (`provider.go:978-1013`): not city-scoped, Running only; nothing sweeps dead Pods |
| `contrib/k8s/*.yaml` | Namespace, `gc-controller` Role (pods, pods/exec, pods/log, configmaps — `controller-rbac.yaml`), agent Role (`rbac.yaml`), Dolt StatefulSet, event-cleanup CronJob | Examples to `kubectl apply`, not a lifecycle |
| `contrib/k8s/Dockerfile.controller`, `contrib/session-scripts/gc-controller-k8s` | A controller image with `tini` as PID 1 and a `deploy` verb that copies the city into a Pod | The image `CMD` ends in `gc start --foreground` (`Dockerfile.controller:67-75`), which `cmd_start.go:459,562` documents as the *legacy standalone controller* ("Use `gc supervisor run` for foreground operation"); the deploy copies the city in with `kubectl` once |
| `contrib/k8s/kind/harness.sh` | A bounded, advisory kind smoke with a report | Tests the example manifests, not a controller |
| `engdocs/design/machine-wide-supervisor-v0.md:504` | A considered "no" to "Cities as CRDs" | See below |

**On the earlier "no".** That alternative was weighed for a *local developer
tool* and rejected because it "introduces a dependency on a central store" and
"violates the city-as-directory principle". Neither applies to an operator whose
`City` object only says *where and how to run one supervisor*: Kubernetes is
already the central store for everything else in the namespace, and the city
remains a directory on a PersistentVolume. We cite it so the maintainers can say
whether that distinction is enough.

---

## 5. Architecture

```
 kubectl apply City ──►  City (namespaced, gascity.com/v1alpha1)
                                │
                  gascity-operator (controller-runtime)
                                │ owns (ownerReferences → City)
   ┌────────────────────────────┼────────────────────────────────────┐
   │ namespace "example" (one city per namespace by default, §11)    │
   │                                                                  │
   │  StatefulSet example-city (replicas: 1)                          │
   │    Pod example-city-0                                            │
   │     ├ init: seed        (once: copy city dir onto the volume)    │
   │     └ container gc      tini → gc supervisor run                 │
   │          GC_HOME=/gc-home  city=/cities/<cityName>  mayor=/home/gc│
   │          probes: startup → /health, readiness → city /health,    │
   │                  liveness → /health  (loopback, exec curl)       │
   │  PVC  example-city-data   (city/, gc-home/, home/ as subPaths)   │
   │  ServiceAccount example-city-supervisor + Role  (pods, exec…)    │
   │  ServiceAccount example-city-agent  + Role      (minimal)        │
   │  Dolt:  External → Secret ref   |  Managed → StatefulSet+Service │
   │                                                                  │
   │  agent Pods  app=gc-agent …  ◄── created by gc (provider), not   │
   │                                  by the operator; the operator   │
   │                                  only sweeps dead ones           │
   └──────────────────────────────────────────────────────────────────┘
```

The operator runs once per cluster (or per tenant, §11) as an ordinary
Deployment. It never runs inside a city's namespace.

---

## 6. Objects

### 6.1 One CRD: `City`

**Why one.** Every additional CRD is an API to version, document, RBAC and
migrate. We considered four and keep one:

| Candidate | Decision | Reason |
|---|---|---|
| `City` | **Keep** | The unit with its own lifecycle: one supervisor, one directory, one store binding. |
| `DoltServer` | Rejected for v1alpha1 | Every city has its own database today; sharing one server across cities is not a goal (§11). A `spec.store.dolt.managed` block on `City` is enough, and `External` needs only a reference. Revisit if two cities must share a server's lifecycle. |
| `Rig` | Rejected | A rig is declared in the city's configuration; a `Rig` object would be a second, drifting copy of what `gc rig add` and `city.toml` already say (and P8 is a `gc` bug, not a missing object). |
| `CityBackup` / `CityRestore` | Deferred to stage 5 | One-shot actions fit a CR (they have a start, an end, a result). v1alpha1 uses `spec.persistence` + volume snapshots; a CRD is added only if a snapshot cron is not enough. |

The API group below, `gascity.com`, is a placeholder: **the group name and the
`v1alpha1` version are the maintainers' call.**

### 6.2 `City.spec`

| Field | Type | Meaning |
|---|---|---|
| `cityName` | string, default `metadata.name` | The name under which the supervisor knows the city, used in every `/v0/city/<cityName>/…` route (§7.3, §10). In `gc` it is `workspace.name`, else a `gc register --name` alias, else **the base name of the city directory** (`internal/cityinit/config.go:41-49`, `internal/supervisor/registry.go:102-113`; `gc register` help, `cmd_register.go:27-31`), and must match `validCityName`. The operator makes it deterministic: it mounts the city at `/cities/<cityName>` (not `/city`) and checks at seed time that `city.toml` has no conflicting `workspace.name` (§7.5). |
| `image` | string, required | Image holding `gc`, `bd` and `curl` (the probe). Runs the supervisor. |
| `imagePullSecrets` | []LocalObjectReference | |
| `versions.gc` | string, optional | If set, compared with what the running binary reports (`/health` `version`, `huma_handlers_supervisor.go:286`) and a condition is raised on drift. **Not available before stage 4**: until the API is reachable from the operator (§7.6) the operator cannot read `/health` (no Service, no `pods/exec`, §7.4). Informational: the image decides what runs. |
| `versions.bd` | — | **Dropped.** `/health` does not report the `bd` version (`huma_handlers_supervisor.go:40-46`), so there is nothing to compare it with. The `bd` version is whatever `image` contains; tag the image accordingly. |
| `source` | object | Seed for the city directory, applied **once** (§7.5). One of `git{url, ref, path, credentialsSecretRef}`, `configMap{name}`, `existing{}` (adopt a populated volume — the migration path). |
| `persistence.accessMode` | `ReadWriteOncePod` (default) \| `ReadWriteOnce` \| `ReadWriteMany` | `ReadWriteOncePod` (stable since Kubernetes 1.29, needs a CSI driver) limits a volume to one **Pod object** at a time, enforced by the scheduler and kubelet from the Pod objects in the API. It is a guard against two Pods on one claim, **not a fence for a lost node** (§8.4). |
| `persistence.size`, `.storageClassName`, `.existingClaim` | | One claim, three `subPath`s (§9). `existingClaim` adopts a claim that already holds a city. |
| `store.dolt.mode` | `External` \| `Managed` | |
| `store.dolt.external` | `{host, port, database, credentialsSecretRef}` | Secret keys `user`, `password`. `database` is the store identity (the provider refuses a hosted endpoint without it, `pod.go:397-398`); if omitted it is read from the city's beads configuration (`.beads/config.yaml` of the city directory) and the `City` is `Failed` if neither exists. The supervisor gets `GC_DOLT_HOST`/`GC_DOLT_PORT` as plain values and the credentials **from the Secret by `secretKeyRef`**; a non-loopback host is projected into agent Pods (`pod.go:366-395`), and **the credentials must reach agent Pods by `agents.secretEnv` too, not by copy** (§12). |
| `store.dolt.managed` | `{image, storage{size,class}, resources, maxConnections}` | Operator-owned Dolt StatefulSet + Service, shaped like `contrib/k8s/dolt-statefulset.yaml`. |
| `agents` | object | Settings of the agent Pods the provider creates: `image`, `prebaked`, `resources{requests,limits}`, `priorityClassName`, `nodeSelector`, `tolerations`, `affinity`, `podSecurity{runAsUser,runAsGroup,fsGroup}`, `secretEnv[]`, `secretMounts[]`. Projected to `GC_K8S_*` variables (`config.go:2026-2065`; env wins over TOML). |
| `agents.cleanup` | `{failedPodTTL: 1h, succeededPodTTL: 10m}` | §8.5. |
| `supervisor.resources`, `.nodeSelector`, `.tolerations`, `.affinity` | | The supervisor Pod (which also hosts the mayor in `Local` mode, §10). |
| `supervisor.envFrom` | []SecretRef | Provider credentials (e.g. a long-lived model token) as Secret references. Never copied into `status`. |
| `supervisor.startupBudget` | duration, default `30m` | An **operator-side timer**, not a probe setting: how long `Starting` may last before the `City` is marked `Degraded` with reason `StartupTimeout` (§7.3). It never restarts anything. |
| `supervisor.terminationGracePeriodSeconds` | int, default 60 | Must exceed `daemon.shutdown_timeout` + 15 s (`config.go:2973-2990`). |
| `mayor.session` | string, default `mayor` | The named session to wake. |
| `mayor.wake` | bool, default `true` | Wake it after each start (§10). |
| `mayor.resumeNote` | `{text}` or `{configMapKeyRef}` | Message delivered once per start, after the city opens. |
| `recovery.nodeLoss` | `Wait` (default) \| `ForceDeleteAfter{duration}` | §8.4. |
| `suspend` | bool | Scale the supervisor to zero, sessions preserved (SIGTERM mode `preserve`, `cmd_supervisor.go:325,454`). |

### 6.3 `City.status`

```yaml
status:
  observedGeneration: 3
  phase: Ready            # Pending | Seeding | Starting | Ready | Degraded | Suspended | Failed
  supervisor:
    podName: example-city-0
    podUID: 6d3c…         # identity of the Pod instance the mayor was already woken for
    startedAt: "2026-12-04T10:02:11Z"
    startupPhase: running # from the supervisor's own phase list once G2 exists; empty before
    version: v1.6.0       # as reported by /health; empty until stage 4 (§6.2 versions.gc)
  store:
    reachable: true       # the operator's own TCP connect to the Dolt port, not the supervisor's claim
    lastCheckedAt: "…"
  mayor:
    wokenForPodUID: 6d3c…
    noteDeliveredAt: "…"
  agents:
    running: 3
    sweptTotal: 2         # dead Pods removed by the operator
  conditions:
    - {type: SeedComplete,    status: "True"}
    - {type: SupervisorReady, status: "True"}   # = pod Ready = city open
    - {type: StoreReachable,  status: "True"}   # informational: never restarts anything
    - {type: MayorAwake,      status: "True"}
    - {type: VersionInSync,   status: "True"}   # from stage 4 only (needs the API); absent before
```

`status` carries identities, counts, timestamps and booleans. It never carries a
Secret value, an error body from the supervisor or Dolt (which can quote
credentials), or a session transcript (§12).

### 6.4 A complete example

```yaml
apiVersion: gascity.com/v1alpha1
kind: City
metadata:
  name: example-city
  namespace: example
spec:
  image: registry.example/gascity/gc:1.6.0
  versions: {gc: "1.6.0"}
  source:
    git:
      url: https://git.example/team/example-city.git
      ref: main
      credentialsSecretRef: {name: example-city-git}   # keys: username, password
  persistence:
    accessMode: ReadWriteOncePod
    size: 20Gi
    storageClassName: fast
  store:
    dolt:
      mode: External
      external:
        host: dolt.example.svc
        port: 3307
        credentialsSecretRef: {name: example-city-dolt}   # keys: user, password
  agents:
    image: registry.example/gascity/gc-agent:1.6.0
    prebaked: true
    resources:
      requests: {cpu: 200m, memory: 512Mi}
      limits:   {cpu: "2",  memory: 2Gi}
    priorityClassName: gascity-agents
    secretMounts:
      - {secret: example-city-model-credentials, mountPath: /etc/gascity/credentials}
    cleanup: {failedPodTTL: 1h, succeededPodTTL: 10m}
  supervisor:
    resources:
      requests: {cpu: "1",  memory: 4Gi}
      limits:   {memory: 8Gi}
    envFrom:
      - secretRef: {name: example-city-model-token}
    startupBudget: 30m
  mayor:
    session: mayor
    wake: true
    resumeNote:
      text: >-
        The pod restarted and your session was woken. Check city status,
        agents, orders and mail, then resume what was in progress.
  recovery:
    nodeLoss: Wait
```

---

## 7. What reconciliation creates and watches

### 7.1 The supervisor: a StatefulSet of one, not a Deployment

| | StatefulSet (`replicas: 1`) | Deployment (`Recreate`) |
|---|---|---|
| Stable identity and per-pod volume | yes | no |
| At-most-one on node loss | **yes**: the controller will not start `-0` elsewhere until the old Pod is confirmed gone | no: a Deployment replaces the Pod, and with a ReadWriteMany volume (NFS) two supervisors can briefly share a directory |
| Volume handling | `volumeClaimTemplates`, or `existingClaim` | a hand-made claim |
| Cost | A node loss stalls recovery until resolved (§8.4) | Faster, less safe |

The city directory is single-writer state (`gc` takes a controller lock and a
`GC_HOME` flock — `cmd_supervisor.go:405-412` and `cmd_supervisor_lifecycle.go:909` describe the
lock and the port-collision probe; we have **not** established how they behave on
NFS **(unverified)**). The cluster should enforce at-most-one itself, so the
default is the StatefulSet plus `ReadWriteOncePod`.

The Pod runs `tini` as PID 1 (it reaps the `bd`/`dolt`/`git` children that
reparent to `gc`; rationale in `Dockerfile.controller:52-61`) and
`gc supervisor run` — **not** `gc start --foreground`, which is the legacy path
(`cmd_start.go:459,562`). Environment set by the operator:

| Variable | Value | Why |
|---|---|---|
| `GC_HOME` | `/gc-home` (volume) | registry, `supervisor.toml`, `secrets.env` live here (`internal/supervisor/config.go`, `cmd_supervisor_lifecycle.go:1923`) |
| `GC_SUPERVISOR_PRESERVE_SESSIONS_ON_SIGNAL` | `1` | SIGTERM stops the supervisor but leaves agent sessions running (`cmd_supervisor.go:325,454-458`); the next supervisor adopts them |
| `GC_DOLT_HOST` / `GC_DOLT_PORT` / `GC_DOLT_USER` / `GC_DOLT_PASSWORD` | from `store.dolt` | §6.2 |
| `GC_K8S_NAMESPACE`, `GC_K8S_IMAGE`, `GC_K8S_SERVICE_ACCOUNT`, `GC_K8S_PREBAKED`, `GC_K8S_{CPU,MEM}_{REQUEST,LIMIT}`, `GC_K8S_PRIORITY_CLASS_NAME`, `GC_K8S_NODE_SELECTOR`, `GC_K8S_TOLERATIONS`, `GC_K8S_AFFINITY`, `GC_K8S_RUN_AS_*`, `GC_K8S_FS_GROUP` | from `spec.agents` | Provider settings (`provider.go:62-65,225-237` for the scheduling keys, `provider.go:90-106` for the others; `config.go:2026-2065`). Env overrides TOML, so the `City` is authoritative for where and how agent Pods run; those keys in `city.toml` are ignored. |
| `GC_SESSION` | *not set* | The session provider is city configuration (`[session] provider`), not an operator concern |
| `GC_DISABLE_USAGE_METRICS` | passthrough only if the user sets it in `supervisor.env` | |

### 7.2 Volumes, memory, Service, scheduling

- **One PVC, three subPaths** — `city/` → `/cities/<cityName>` (the mount
  path fixes the directory base name, hence the default city name; §6.2
  `cityName`), `gc-home/` → `/gc-home`,
  `home/` → the mayor's home (§9). One claim is one snapshot.
- **No Service in stage 1.** The API listens on loopback (default bind
  `127.0.0.1`, port 8372: `internal/supervisor/config.go:147-150`), and nothing
  in the cluster needs it. A headless Service exists only for StatefulSet
  identity. A real Service arrives with the non-loopback API in stage 4 (§7.6).
- **Memory.** The supervisor's footprint grows with concurrent sessions (P5).
  We have no code-level explanation and do not guess one; the operator only
  makes the limit a first-class field (`supervisor.resources`) and records the
  last termination reason (`OOMKilled`) in a condition so it is visible. Asking
  `gc` for a number is G12.
- **Scheduling.** `nodeSelector`, `tolerations`, `affinity` pass through. The
  operator adds nothing implicit — in particular no toleration seconds beyond
  the cluster default (§8.4).

### 7.3 Probes — and what they are wired to

Everything below uses the stock binary. `curl` is in the base image
(`Dockerfile.base:62,162`). Probes are `exec` probes against loopback because
the supervisor binds loopback by default and a non-loopback bind turns the API
read-only unless `allow_mutations` is set (`cmd_supervisor.go:1665-1672`; write-auth is then
required, `:1686-1693`).

| Probe | Command (against `127.0.0.1:8372`) | Meaning | Why this signal |
|---|---|---|---|
| **startup** | `GET /health` → 2xx | The supervisor's HTTP listener is up | `/health` is registered at supervisor scope (`huma_handlers_supervisor.go:210`) and answers `"ok"` unconditionally (`:285`), including while the city is still starting (its `startup` block says `ready:false`, `:267-282`). It passes within seconds, long before the city opens, so it bounds nothing about the city; its job is only to hold liveness back until the process listens (a generous `failureThreshold` suffices). |
| **readiness** | `GET /v0/city/<cityName>/health` → 2xx | The city is **open** | City-scoped routes answer 404 `city not found or not running` until the city runtime exists (`city_scope.go:47-53,75-78`; `supervisor.go:474-481`); the per-city `/health` (`supervisor_city_routes.go:39`, `handler_status.go:1457`) then returns 200. With `curl -f` a 404 is a failed probe, which is exactly "not ready". |
| **liveness** | `GET /health` → 2xx, `failureThreshold` × period ≈ 3 min | The supervisor process still answers | Mirrors the rule of the hand-written guard: silent for 3 min → restart. It is **independent of Dolt and of city state**: a closed city must not restart the supervisor, because a start-up legitimately takes 12 min and because, with Dolt down, the supervisor retries by itself. |

**Start-up budget.** `supervisor.startupBudget` is *not* a probe budget (the
start-up probe above passes in seconds, and a failed readiness probe triggers
nothing). It is a timer the operator keeps: from the Pod start, while
`SupervisorReady` is not true, once `startupBudget` has elapsed (default 30 min;
P2 measured 3.5–12 min) the `City` gets condition `Degraded` with reason
`StartupTimeout` and an Event. The Pod is **not** restarted — a city stuck in
`adopting_sessions` (§8.1) needs a decision, and restarting would only repeat
the 4–7 min adoption. The condition clears when the city opens. With G2/G16 the
operator can additionally report *which* phase it is stuck in (stage 4).

**Dolt.** The operator opens a plain **TCP connection** to the configured Dolt
host and port every 30 s and sets `StoreReachable`. It does **not** authenticate:
a MySQL login needs the Dolt password, and the operator never reads the value of
a Secret (§11, §12). The honest limit: a TCP connect proves the port answers
(the P1 case, traffic blocked, is caught), not that the database is readable,
the credentials valid or the schema intact. A deeper check belongs in `gc`
itself (G1). If a user wants it in the operator anyway, that is a separate,
explicit choice: the operator would read the Dolt Secret, and §11, §12 and the
RBAC (§7.4) would have to say so. The operator's egress to Dolt is allowed in
the per-city `NetworkPolicy` (§11). This is the guard the hand-written
deployment had to write (P1), in its weakest useful form. It **never** restarts the supervisor
and never changes `Ready`; it sets a condition and emits an Event. Making the
binary report it itself is G1: today the per-city `/health` is constant, and
`/status` surfaces a store failure only as `partial_errors` inside a 200 body
(`handler_status.go:562-571`), computed by a closed-history scan cached for 3 min
(`store_health.go:14-17`) — neither is usable as a probe.

*Why not `/readiness`?* `/v0/readiness` and `/v0/city/{name}/readiness` exist
(`huma_handlers_supervisor.go:211`, `supervisor_city_routes.go:47`) but describe
the readiness of **providers** (`handler_provider_readiness.go`), not of the
city; they are not an "is the city open" signal.

**Honest limits of stage 1:** readiness says "the city runtime exists", not "the
city can read a bead"; the supervisor's start-up *phase* is not visible to the
operator (the phase list is `supervisor.go:653-662`, reachable only through
`/health`/`/v0/cities` over the API); and `/health`'s `startup` block describes
**the first city only** (`huma_handlers_supervisor.go:50,267`) — fine, since
each supervisor here runs exactly one.

### 7.4 RBAC

Two ServiceAccounts per city, both namespaced. Their rules are the two ClusterRoles the chart ships (`gascity-supervisor`, `gascity-agent`), attached by a namespaced RoleBinding the operator creates (see "The operator's own" below), so the *grants* are namespace-local.

**`<city>-supervisor`** — what the provider needs. Starting point: `contrib/k8s/controller-rbac.yaml`
(pods get/list/watch/create/update/patch/delete; `pods/exec` create; `pods/log` get;
configmaps all verbs). The operator proposes to **narrow it**, to be confirmed against
the provider's actual calls **(unverified)**:

- `pods`: `get, list, watch, create, update, patch, delete`
- `pods/exec`: `create` — required by the provider for nudge/peek/meta
  (the manifest says so; `controller-rbac.yaml`)
- `pods/log`: `get`
- `configmaps`: **dropped** unless the city selects the ConfigMap-based beads or
  events providers (they are the only consumers cited in the manifest comments).
  With Dolt-backed beads they are unused.

**`<city>-agent`** — `rbac.yaml` grants `pods: get`, with the comment "Agent pods
only need TCP access to Dolt — no K8s API access needed". The operator creates the
ServiceAccount with `automountServiceAccountToken: false` and **no Role**, unless
the provider is shown to need the token **(unverified)**.

**The operator's own** ClusterRole. Kubernetes RBAC cannot express some of what
a first draft wants, so the real rules are:

- `City` and its `status`/`finalizers`: all verbs.
- StatefulSets, Services, PVCs, ServiceAccounts, RoleBindings, NetworkPolicies,
  ConfigMaps, CronJobs: create/get/list/watch/update/patch/delete.
- **No `Role` verbs for pod permissions, and no `pods/exec`.** RBAC's escalation
  rule would force the operator to hold every permission of any Role it creates
  (so it would hold `pods/exec`). Instead the **chart ships a ClusterRole
  `gascity-supervisor`** (the narrowed rules of the supervisor above) and a
  ClusterRole `gascity-agent`, and the operator is granted the **`bind`** verb on
  `clusterroles`, restricted by `resourceNames` to exactly those two. It then
  creates namespaced **RoleBindings** to them without holding their rules. §12's
  "no `pods/exec`" is then literally true.
- **Secrets.** RBAC cannot restrict by label: `create`, `list` and `watch` cannot
  be narrowed by `resourceNames` or selector, and `resourceNames` applies only to
  `get`/`update`/`delete`. The operator creates **one Secret per city, with a
  name it chooses** (`<city>-write-key`, stage 4), so it needs `create` on
  `secrets` (unrestricted in kind, one named object per city in practice) and
  `get`/`update`/`delete` on that name; it holds no `list`/`watch` on Secrets. It
  does not read Dolt, git or provider Secrets (§12). Before stage 4 it creates no
  Secret.
- **Pods.** `get`/`list`/`watch`/`delete` on agent Pods (§8.5), also `get` on
  Nodes for node-loss handling (§8.4).
- **Scope.** A ClusterRole bound by a ClusterRoleBinding applies to **every
  namespace**; RBAC cannot say "namespaces that hold a `City`". Choose per
  deployment: (i) cluster-wide (default, simplest, widest blast radius), or
  (ii) `--watch-namespace` with a namespaced RoleBinding per watched namespace,
  created by the cluster admin (narrow, one chart value per tenant). Multi-tenant
  clusters should use (ii) (§11).

### 7.5 Seeding the city directory

An init container populates `/cities/<cityName>` **once**, when the volume has
no `city.toml`. Sources: `git` (shallow clone), `configMap` (small cities only —
ConfigMaps cap at 1 MiB), or `existing{}` (adopt; check that `city.toml` is
there). In every case the seed step reads `workspace.name` from `city.toml`: if
it is set and differs from `spec.cityName`, the `City` goes `Failed`
(`CityNameMismatch`) rather than probing a name that cannot match; if it is
unset, the directory base name (`<cityName>`) is the name (the path above), and
the supervisor is registered with the same name (G14). After that the operator never touches the directory: it is mutable
state that the mayor and agents edit (formulas, orders, prompts), and a
continuous sync would overwrite their work. Updating configuration is therefore
done by the city itself, or by `gc reload`/a PR to the seed repository followed
by whatever the team does today. A declarative "re-seed" is an open question
(Q6).

(`POST /v0/city` — "scaffold + register", `huma_handlers_supervisor.go:212-214,389-396`
— *creates* a new city; it does not adopt an existing directory, so it is not
the seed path.) How a seeded directory becomes a *registered* city is **not
established (unverified, G14)**: `gc init --from` copies an example city (`cmd_init.go:434`)
and `--no-start` skips registration (`:451`), while `gc register` "starts the
supervisor if needed" (`cmd_register.go:33`). Stage 1 must prove one
non-interactive sequence (`gc init --no-start` + a registry write, or
`gc register --yes` against a not-yet-running supervisor) on kind. If none is
clean, that is a `gc` change.

### 7.6 Control path from the operator to the supervisor

Stage 1 needs **no** control path: it observes (Pod readiness, its own Dolt
check) and garbage-collects (Kubernetes API). Waking the mayor and delivering a
note need *mutations*. There are two ways:

1. **In-Pod.** A sidecar or the main container runs `gc session wake` /
   `gc session submit` against loopback. This is what the hand-written deployment
   does with a shell loop; it works with the stock binary but puts logic back in
   a script inside the Pod and inherits P7.
2. **Over the API, from the operator.** `POST /v0/city/{city}/session/{id}/wake`
   exists (`supervisor_city_routes.go:466`) and so does `…/submit` and
   `…/messages` (`:411,419`), with an outcome endpoint for the async request
   (`GET /v0/city/{city}/request/{requestId}`, `:425`). It requires a
   **non-loopback bind, `allow_mutations`, and a write-auth verify key**
   (`cmd_supervisor.go:1665-1693`; `internal/supervisor/config.go:41-70` lists
   `write_auth_verify_key`, `write_auth_required`, `write_auth_allow_unverified`).
   The operator generates a keypair, keeps the private key in a Secret only it
   can read, hands the public key to the supervisor, and signs short-lived
   grants. This is the control plane upstream already built; it also removes the
   "remote city not supported yet" dead end for the *operator's* needs (P6) since
   it speaks HTTP, not the CLI.

**What write-auth does to in-Pod clients (established).** With a verify key
configured, *every* mutation under `/v0/city/{cityName}` needs a signed grant,
and "the in-city gc client and the dashboard SPA send only the CSRF header and
mint no grant, so enabling the gate turns their direct city mutations away with
a clear 401"; only a remote `gc` context with a `grant_command` mints grants
(`internal/api/writeauth.go:16-27`; `docs/reference/config.md:74`;
`cmd/gc/remote_client.go:103-108`; the minting helper is `cmd/gc-write-mint/main.go`).
So the plan "non-loopback bind + write-auth + a `Local` mayor driving the city
from the CLI in the Pod" **does not work as is**: the mayor's and every in-Pod
`gc` client's mutations would get 401. Two ways out, neither free:

- **(a) A second grant authority for the Pod.** `write_auth_verify_key` takes
  several `kid:pubkey` entries (`config.md:74`). The operator's key signs the
  operator's grants; a second keypair (private half in a Secret mounted into the
  supervisor Pod, public half in the verify list) backs a `grant_command`
  context for in-Pod clients. Costs: the Pod can then sign anything the gate
  checks, so the gate no longer separates "operator" from "workload" — it only
  shuts out other Pods, which the `NetworkPolicy` already does; and many
  commands refuse a remote context ("does not support a remote city yet",
  P6/G11), so which in-Pod mayor commands still work **is not established**
  (U3).
- **(b) A loopback exemption in `gc`** (new ask **G17**): when the request
  arrives on the loopback listener, treat it as the in-city client and skip the
  grant. This would need a second listener or a trusted-peer rule that does not
  exist today.

The plan: option 2 is the target for stage 4 **only for the operator's own
calls and for the `AgentPod` mayor**; in the `Local` model, stage 3's in-Pod wake
(option 1, the smallest form: one sidecar, no retry loop on `submit`) stays
until (a) is proven on kind or G17 lands. Stage 4 therefore *enables write-auth
last*, after the Pod-side grant path works, and its kind test includes "the
mayor's CLI mutations still succeed".

---

## 8. Lifecycle

### 8.1 First start

1. `City` created → finalizer added → PVC (or `existingClaim` check) → ServiceAccounts/Roles → Dolt (`Managed` only, wait Ready).
2. StatefulSet created; `status.phase = Seeding` while the init container runs.
3. Supervisor starts; `Starting` until the readiness probe passes. During
   this window `/v0/city/<cityName>/…` answers 404 (P2) and nothing is
   restarted. The operator times the window itself (`startupBudget`, §7.3):
   past the budget the `City` is `Degraded` (`StartupTimeout`) and an Event is
   emitted; nothing is restarted, because a city stuck in `adopting_sessions`
   is a human's call, not a probe's.
4. Readiness passes → `Ready`; then the mayor wake (§10).

### 8.2 Pod restart (crash, OOM, eviction, node drain)

Kubernetes recreates `-0` on the same volume. The new Pod gets a new `podUID`;
the operator compares it with `status.mayor.wokenForPodUID` and, once the
city is open again, performs the wake + note **exactly once for that Pod
instance**. Agent Pods are not touched: with `…PRESERVE_SESSIONS_ON_SIGNAL=1` a
graceful stop leaves them running, and the new supervisor adopts them
(`adopting_sessions`, 4–7 min in P2). After a hard kill (OOM) agent Pods still
exist; whether adoption handles them equally is **(unverified)** and part of the
stage-2 test.

### 8.3 Version update

`spec.image` change → StatefulSet rolling update, one replica:

1. Kubernetes sends SIGTERM; `gc` stops without killing sessions
   (`cmd_supervisor.go:454-458`), within `terminationGracePeriodSeconds`
   (≥ `shutdown_timeout` + 15 s; default config gives 20 s, `config.go:2988-2990`;
   operator default 60 s).
2. The old Pod is gone **before** the new one starts (StatefulSet semantics) —
   never two supervisors on one directory.
3. New supervisor starts, adopts sessions, opens the city, mayor woken for the
   new Pod.

The operator never changes the image on its own; `versions.gc` only detects drift (from stage 4).
Rollback is changing `spec.image` back — **but** a StatefulSet whose new revision never becomes Ready does not roll back by itself: after restoring `spec.image` the stuck Pod must be deleted by hand (the operator never does it for the update path). A schema or on-disk migration done by a
newer `gc` is not undone by that — the upgrade note must say so, and `suspend`
plus a volume snapshot (§9) is the safe precaution.

### 8.4 Node loss

Default Kubernetes behaviour: the node becomes `NotReady`, Pods get the
`node.kubernetes.io/unreachable` toleration for 300 s, then are marked for
eviction. A StatefulSet Pod on an unreachable node is **not** recreated
elsewhere until the node object is deleted or the Pod is force-deleted
(at-most-one). A `ReadWriteOnce` block volume additionally cannot attach to a
second node until detached.

- `recovery.nodeLoss: Wait` (default): do nothing; the city is `Degraded`
  (`SupervisorReady=False`, reason `NodeUnreachable`) until the node returns or
  an admin deletes the node/Pod. Safe, slow, and loud.
- `recovery.nodeLoss: ForceDeleteAfter{10m}`: after the node has been
  `NotReady` for the given time, the operator force-deletes the supervisor Pod.
  **Risk, and what does *not* protect against it.** If the node is partitioned
  but alive, the old supervisor keeps running while the new one starts.
  `ReadWriteOncePod` does **not** prevent that: it is enforced from the Pod
  objects in the API, and once the old Pod is force-deleted nothing counts it
  any more. What is left is the volume's attach logic (multi-attach errors, or a
  forced detach after a delay depending on version and flags), and nothing
  fences the storage of a node that is cut off but alive. **No safety guarantee
  is claimed for this setting**; it is documented as "may split-brain on a
  partitioned live node". With `ReadWriteMany` the risk is direct and the
  operator refuses the combination.
- **The Kubernetes mechanism made for this case** is the *non-graceful node
  shutdown* procedure: an administrator who has **confirmed the node is
  really off** adds the taint `node.kubernetes.io/out-of-service` (`NoExecute`),
  which makes the control plane delete the Pods and detach the volumes
  immediately. The operator does **not** apply it (a human, or a fencing system,
  decides the node is dead); it reports `Degraded` reason `NodeUnreachable` and
  its message names that taint. `ForceDeleteAfter` is therefore the
  convenience for people who accept the risk; `Wait` plus the taint is the safe
  path.

Agent Pods on the lost node follow Kubernetes rules: they are bare Pods with
`RestartPolicy: Never` (`pod.go:646`), so they are never rescheduled. **What `gc`
does about them is not established.** A Pod on an unreachable node keeps
`status.phase=Running` in the API (the node controller only flips the `Ready`
condition), then stays `Terminating` after eviction, so the provider's
`status.phase=Running` listing (`provider.go:980`) does **not** drop it.
`IsRunning` fails on the exec (`provider.go:658-667`) but
`ObserveLivenessWithError` refuses to read an exec failure as absence
(`:670-672`). Whether `gc` starts a replacement, waits, or keeps counting the
dead Pod as alive **(unverified, U10)** is a **stage-2 kind test** (cordon and
stop the kind node, observe `gc`). Pods stuck in `Terminating` on a gone node
are not reached by the sweep either (§8.5): what removes them is deleting the
`Node` object (the pod garbage collector then deletes the orphaned Pods) or the
`out-of-service` taint of §8.4. The operator does neither on its own.

### 8.5 Cleaning up terminated agent Pods

Why they stay: nothing in the provider sweeps by phase. `Stop` deletes the Pods
of a *named session* in any phase (`provider.go:628-650`), and the periodic
listing sees only `status.phase=Running` (`:980`) — so a `Failed`/`Error` Pod of a
session that was replaced under another Pod name is never revisited. (We read
`provider.go`, `pod.go`, `seams.go`; a grep for sweep/reap/orphan finds no
sweeper. The kind test in stage 2 confirms it empirically.)

The operator's sweep, per `City`:

- Select Pods in the city's namespace with label `app=gc-agent` in phase
  `Failed` (or `Succeeded`) whose age exceeds `agents.cleanup.failedPodTTL`
  (default 1 h — long enough to read the logs; `Succeeded`: 10 min). Age is
  the time since the newest container `state.terminated.finishedAt`, falling
  back to `status.startTime`, then `creationTimestamp` (an evicted Pod has no
  terminated container).
- Delete with a UID precondition. Never touch `Pending`/`Running`/`Terminating`
  (a `Terminating` Pod on a lost node is the node-loss case of §8.4, not a
  sweep case).
- Record the count in `status.agents.sweptTotal` and emit an Event with the Pod
  names only.

**The sweep is namespace-scoped because the Pods carry no city identity**
(labels are `app`, `gc-session`, `gc-agent`: `pod.go:636-640`). That is why one
city per namespace is the default (§11); labelling Pods with the city is G3,
and with it two cities could share a namespace. The operator's RBAC for this is
`pods: get,list,watch,delete` in the city's namespace.

### 8.6 Deletion

`City` deletion with the default `persistence.reclaimPolicy: Retain` removes the
workload, Roles and (for `Managed` Dolt) the Dolt StatefulSet but **keeps the
PVCs** (the city claim and, in `Managed` mode, the Dolt claim); `Delete` removes
them. The finalizer scales the supervisor to zero (a SIGTERM, so sessions are
preserved), then removes the agent Pods of the namespace — they belong to the
city being deleted — before releasing the object. A `City` whose supervisor
cannot be reached still deletes: the finalizer never waits on the supervisor
beyond the termination grace period.

---

## 9. State and backup

| Path | Content | Survives | Notes |
|---|---|---|---|
| `/cities/<cityName>` | `city.toml`, `pack.toml`, `.gc/` (runtime, cache, services), prompts, formulas, orders, hooks — `internal/citylayout/layout.go:13-32`, `runtime.go:14-20` | volume | mutable by the mayor and agents |
| `/gc-home` (`GC_HOME`) | machine-wide registry, `supervisor.toml`, `secrets.env` | volume | `secrets.env` is credential material: never copied into any `status`, log or backup that leaves the namespace |
| `home/` | the mayor's home, including its conversation/session files in `Local` mode | volume | what makes "resume" possible after a restart; lost if it is an `emptyDir` |
| Dolt data | beads | Dolt's own volume | `Managed`: operator StatefulSet's PVC; `External`: not ours |
| Agent Pod workspaces | per-session, `emptyDir` or prebaked | no | by design (`provider.go`, `AGENTS.md` for the runtime) |

Replace "node directories or hand-mounted NFS" (P9) with PVCs. Backup in v1alpha1
is by **VolumeSnapshot of the single claim** (the user's `VolumeSnapshotClass`; a
`spec.persistence.snapshot{schedule, retain, className}` creates a CronJob that
creates the snapshot object — nothing else). Consistency: a snapshot of a live
directory is crash-consistent, which is what `gc`/Dolt already tolerate after a
SIGKILL **(unverified for the city directory)**; for a quiescent snapshot the
operator offers `suspend: true` first. Dolt backups in `External` mode are the
database owner's. A restore object is stage 5.

---

## 10. The mayor

Today the mayor is a tmux session inside the supervisor's container
(`GC_SESSION=hybrid`: names matching `remote_match` go to Pods, the rest stay in
local tmux — `providers.go:1406-1425`). Two models:

| | **A. `Local` — mayor in the supervisor Pod** (today) | **B. `AgentPod` — mayor as a Pod like any agent** |
|---|---|---|
| What changes | nothing in the city | `remote_match` routes the mayor to the k8s provider; its home needs its own persistent volume (the provider's pods are staged/`emptyDir`) **(unverified how much of the home survives)** |
| Memory | mayor + supervisor share one limit; P5 was an OOM of this combined container | separate limits: a mayor OOM no longer kills the supervisor and vice versa |
| Restart coupling | supervisor Pod restart = mayor restart (conversation resumes from `home/`) | with `PRESERVE_SESSIONS_ON_SIGNAL` the mayor survives supervisor restarts |
| Wake after restart | needed (P4) | needed only if the mayor Pod itself dies |
| Remote control | in-Pod CLI works against loopback **only while write-auth is off**; once stage 4 enables it, every in-Pod mutation is refused with 401 unless a Pod-side `grant_command` context (§7.6 a) or G17 exists, and that context is itself limited by "remote city" gaps | all control goes through the API with signed grants; the mayor is just another remote session, but P6 gaps apply to it too |
| Cost | none today; **stage 4 then costs a Pod-side grant authority (§7.6 a) or G17**, or stage 4 stays operator-only and the in-Pod wake stays | a PVC for the mayor, a provider change to mount it (G13), and a behaviour we have not tested |

**Recommendation:** ship `Local` first (it is what runs today, and the
operator's value does not depend on the mayor model); keep the API shaped so
`mayor.mode: AgentPod` can be added without breaking `v1alpha1`; evaluate B on
the test city in stage 4. Decision for the owner (see the report).

**What the operator does for the mayor** (the same in both models):

1. Wait until the city is open (readiness).
2. Request wake of `mayor.session` (route under `/v0/city/<cityName>/`). The route is `POST …/session/{id}/wake`
   (`supervisor_city_routes.go:466`); its documented refusals include
   "wake-will-not-start" cases (`:467-471`), which the operator surfaces as a
   `MayorAwake=False` reason, never as a retry storm. The first thing to check
   (G7) is whether `[[named_session]] mode = "always"`
   (`config.go:474-480`, "keep the canonical session controller-managed") already
   makes the controller do this; if it does, the operator's wake is a fallback
   only. We have **not** established why P4 happens.
3. Deliver `resumeNote` **once per Pod instance** through the async submit route,
   whose result is read from `/request/{id}` — so a delivered-but-unobserved
   nudge is counted as delivered (the in-process rule is `runtime.NudgeDelivered`,
   `runtime.go:169-172`) and never retried. The CLI behaviour behind P7 is a
   different code path; we did not establish where it diverges (G8).
4. Record `status.mayor.{wokenForPodUID,noteDeliveredAt}`.

---

## 11. Several cities

**Default: one `City` per namespace.** Reasons, all from the code: agent Pods carry
no city label and the provider's listing is namespace-wide
(`provider.go:1005-1013` states it: "a same-named session of another city in that
namespace is listed too and can mask this city's session dying"); the cleanup
sweep is namespace-scoped (§8.5); the in-cluster Dolt alias and the beads runner
use fixed names per namespace (`k8s-backlog.md` #12: "Multiple cities sharing a
namespace would conflict"). A namespace is also the natural unit for
`ResourceQuota`, `NetworkPolicy` and RBAC.

**Several cities in one namespace** is allowed only after G3 (a city label on
agent Pods, selected by the provider and the sweep) *and* a per-city name for
every shared fixed-name object. Until then the operator **rejects** a second
`City` in a namespace (admission webhook in stage 2; a `Failed` condition
before that).

**Different owners.** Operator deployed once, cluster-scoped, watching all
namespaces (its ClusterRole then applies to every namespace, §7.4) — or one
instance per tenant with `--watch-namespace`, which is the right choice when
owners do not trust each other. Isolation
between owners is Kubernetes' usual set, which the operator helps with and does
not replace: per-namespace ServiceAccounts and Roles (§7.4); a default-deny
`NetworkPolicy` the operator creates per city (egress of the city's Pods to
Dolt, DNS, the cluster API and what `spec` lists; ingress only from the
operator's namespace on the API port once it exists). The operator's **own**
egress to a Dolt in `External` mode (the TCP check, §7.3) is not governed by a
policy in the city's namespace: it is allowed by the operator namespace's
policy, and the Dolt side must admit the operator's namespace for the
`StoreReachable` check to pass (a `Managed` Dolt gets an ingress rule for it); `Secret` references resolve **only within the City's own
namespace**; the operator mounts them into Pods and does not read their values
(the only Secret whose value it reads is the signing key it generated itself,
§7.6); and an
operator-level allow-list rejects `spec.source.git` URLs and images a tenant is
not permitted to use.

---

## 12. Security

- **Operator privileges.** §7.4. No cluster-admin, no `pods/exec` (it receives
  `bind` on two shipped ClusterRoles instead of the rules themselves), no `list`
  or `watch` on Secrets. Its `secrets` rights are `create` plus `get`/`update`/`delete`
  by name on the one Secret it makes per city — RBAC cannot narrow `create` by
  label.
- **Dolt credentials and agent Pods (checked, one link unverified).** The provider
  copies the controller's environment into the agent container: "Auth creds
  (GC_DOLT_USER, GC_DOLT_PASSWORD, BEADS_DOLT_*_USER/PASSWORD) intentionally pass
  through" (`internal/runtime/k8s/pod.go:796`), and `GC_DOLT_USER`/`GC_DOLT_PASSWORD`
  are among the projected keys (`cmd/gc/bd_env.go:1229-1239`). If the
  supervisor's variables come from `secretKeyRef`, `gc` still sees the *value*
  and would write it as a **literal env value of the agent Pod object**, readable
  by anyone with `pods get` in the namespace. We did not trace `cfgEnv` end to
  end to the Pod, so this is **(unverified)** — but the safe design does not
  depend on it: the operator projects the Dolt credentials into agent Pods with
  **`agents.secretEnv`** (`secretKeyRef` entries), which the provider already
  allows for `*DOLT*_USER/_PASSWORD` (`K8sSecretEnvNameReserved`,
  `internal/config/k8s_secret_projection.go:17-23`), and the operator tells the
  user to grant `pods get` only to people who may read the Pod spec. The
  remaining leak, if confirmed, is `gc` itself copying a Secret-sourced variable
  as a literal (G18).
- **Secrets by reference only.** `credentialsSecretRef`, `envFrom`, `secretMounts`
  point at Secrets in the City's namespace. The operator mounts or projects them
  into Pods; it never reads their value except the key it generated itself. The
  provider already validates that Secret projections cannot replace `GC_*`/`BEADS_*`
  controller variables (`k8s_secret_projection.go:17-27`); the operator relies on
  it and applies the same rule to `supervisor.envFrom`.
- **Never in `status`, Events or logs:** Secret data; response bodies from the
  supervisor, Dolt or git (they can echo credentials); transcripts. Events carry
  object names and reasons only. The operator logs the same.
- **Pod security.** Supervisor and agent Pods meet the restricted Pod Security
  Standard where the images allow it: non-root, `allowPrivilegeEscalation: false`,
  drop ALL, `RuntimeDefault` seccomp — matching what the provider already does for
  agent Pods (`internal/runtime/k8s/AGENTS.md`). The legacy `LINUX_USERNAME` path
  needs UID 0 and is **not** supported by the operator.
- **Supply chain.** Images by digest where possible; `versions.gc` drift is a
  condition, not an auto-update.
- **The API plane.** Loopback until stage 4. Then: write-auth required and a
  verify key from a Secret, read-auth optional (`internal/supervisor/config.go:41-70`),
  a `NetworkPolicy` that admits only the operator, and `allowed_hosts` set to the
  Service name. `write_auth_allow_unverified` is **never** set. A non-loopback
  bind makes the API read-only until `allow_mutations` is set
  (`cmd_supervisor.go:1667`); write-auth is required after that. Enabling it
  refuses the in-Pod `gc` client's mutations (§7.6), so it is the last step of
  stage 4.
- **Admission.** An `allowedImages`/`allowedGitHosts` operator policy, so a tenant
  cannot point a City at an arbitrary image with the operator's identity.

---

## 13. What this asks of `gc`

Each item is a separate upstream issue. Items marked ▲ are needed for the
operator to be more than a workaround; the rest improve it. Evidence is what we
read; **(unverified)** is what we did not.

| ID | Change | Evidence |
|---|---|---|
| ▲ **G1** | City `/health` (and/or a new `/readyz`) reflects store reachability and returns non-2xx when the bead store cannot be read | per-city handler is constant `"ok"` (`handler_status.go:1457-1465`); store failure is only `partial_errors` in a 200 `/status` (`:562-571`) |
| ▲ **G2** | Supervisor-scope readiness that is correct per city and not only for "the first city", with a non-2xx status when not ready | `huma_handlers_supervisor.go:258-292` (always `"ok"`; first-city `startup`); phase list `supervisor.go:653-662`; lets probes be plain `httpGet` |
| ▲ **G3** | Label agent Pods with the city (and optionally an annotation for the controller identity); scope `ListRunning` and `Stop` selectors by it | labels `pod.go:636-640`; shared listing `provider.go:1005-1013` |
| **G4** | Optional Pod-level TTL for terminated agent Pods in the provider, so a deployment without the operator does not leak either | no sweeper found (§8.5) |
| **G5** | Make the k8s client rate limit configurable (`GC_K8S_CLIENT_QPS`/`BURST`) | `buildRESTConfig` sets none (`provider.go:1757-1768`); a change exists on an unmerged upstream branch (`9dc715b87`, "raise the provider's client-go QPS/Burst"); not in `main` |
| **G6** | Confirm `GetLastActivity` semantics | `main` takes only the newest `window_activity` and documents that `session_activity` is pinned at creation (`provider.go:1015-1030`); a local patch took the newer of both. Whether `main` fully covers it is **(unverified)** — re-test on the target version before carrying the patch |
| ▲ **G7** | After a supervisor restart, resume sessions that were awake (at least `mode="always"` named sessions) without an external wake | `NamedSession.Mode` `config.go:474-480`; the cause of P4 **(unverified)** |
| **G8** | `gc session submit` must treat "delivered, busy state not observed" as success | `tmux.go:340` (`ErrNudgeSubmitDeliveredUnobserved` wraps `ErrNudgeDeliveredUnobserved`); the in-process rule counts it as delivered (`runtime.go:169-172`); the CLI path that surfaces it as an error was **not** traced |
| **G9** | `gc rig add` against an external Dolt must use the configured user, not `root` | `cmd_rig_endpoint.go:707-711` falls back to `"root"` when the state's user is empty; why `GC_DOLT_USER` does not reach it was **not** traced |
| **G10** | `gc import credential add` should reject (or honour) a `host:port/path` match | `normalizeCredentialMatch` rejects URLs, userinfo, whitespace but not `:` (`cmd_import_credential.go:368-386`); that the matcher compares host only was **not** traced (`internal/gitcred/match.go`) |
| **G11** | Keep widening remote-city support in the CLI | `remote_target.go:136`; the operator avoids needing it by using the HTTP API |
| **G12** | Document (or expose a metric for) supervisor memory as a function of sessions | P5 is anecdotal; no code explanation offered |
| **G13** | Let the provider mount a persistent volume for a session (needed for `mayor.mode: AgentPod`) | agent Pods are staged/`emptyDir` (`provider.go:261-490`); **(unverified)** whether an existing knob covers it |
| **G14** | A supported non-interactive way to register a city with a not-yet-running supervisor (or let `supervisor run` take a city path) | `cmd_register.go:22-33` "starts the supervisor if needed"; `cmd_init.go:451`; `POST /v0/city` scaffolds a *new* city (`huma_handlers_supervisor.go:212-214,389-396`), it does not adopt one |
| **G15** | Fix `contrib/k8s/Dockerfile.controller` to run the supported entrypoint | its `CMD` execs `gc start --foreground` (`:67-75`), described as the legacy standalone controller (`cmd_start.go:459,562`) |
| **G16** | Per-phase timestamps in `/v0/cities` (`phases_completed` is names only) | `supervisor.go:21-29`; lets `startupBudget` be tuned from data |
| **G17** | Let the in-city client keep working when write-auth is on (loopback/trusted-peer exemption, or an in-Pod grant source) | `internal/api/writeauth.go:16-27`: the in-city client mints no grant and is refused with 401 |
| **G18** | Do not copy a variable that came from a Secret as a literal into the agent Pod spec; keep `secretKeyRef` end to end | `pod.go:796` lets Dolt credentials pass through as values; `bd_env.go:1229-1239`; the full path to the Pod was not traced (unverified) |

---

## 14. Alternatives rejected

**A Helm chart alone.** A chart renders the StatefulSet, volumes and RBAC and
would cover §7.1–7.4. It cannot do what needs a running controller: Dolt
reachability as a condition, "wake the mayor once per Pod instance", the dead-Pod
sweep, a finalizer that stops the supervisor gracefully, the at-most-one node-loss
policy, or a status other tools can read. It is also the right *packaging* for
the operator itself and for a plain city without those features, and we expect to
ship one (stage 2) — as the way to install the operator and a minimal `City`, not
as a substitute for it.

**Everything in the `gc` binary.** `gc` could learn to create its own StatefulSet,
sweep Pods and publish readiness. But the first thing that must be decided
happens *before* `gc` runs (create the volume, schedule one Pod, fence it), and
`gc` cannot supervise itself across a Pod loss. Most of the in-binary work
(G1–G3, G7) is still required and is listed in §13, which is the part of "move it
into the binary" that survives. The rest would make `gc` depend on cluster
objects it cannot own, and the primitive test
(`engdocs/contributors/primitive-test.md`) says this is deployment plumbing for a
consumer layer, not an SDK primitive.

**An operator that also manages agent Pods.** Tempting (a CRD per session, real
`ownerReferences`, no sweep needed). Rejected: it duplicates the provider's
Pod construction (identity, rig projection, staged workspace, Secret projection —
`pod.go`, `provider.go:261-490`), which changes every release; it moves a
latency-sensitive path (a session start) behind a second reconcile loop; and it
makes `gc`'s own sessions model (beads, session store, `ListRunning`) disagree
with the cluster's truth. The operator stays out of the session lifecycle by rule.

---

## 15. Delivery plan

Each stage is shippable and passes on a `kind` cluster. Stage 1 is deliberately
small and uses the stock `gc`.

| Stage | Delivers | Test on kind |
|---|---|---|
| **1 — `City` and a correct supervisor** | CRD, controller skeleton; `City` → StatefulSet (1), PVC, ServiceAccounts/Roles, headless Service; `Managed` and `External` Dolt; seed from `configMap`/`existing`; exec probes (§7.3); `StoreReachable` condition; `City.status` | apply a `City`; Pod becomes Ready only when the city is open (404 → 200 on `/v0/city/<cityName>/health`); block Dolt → `StoreReachable=False`, Pod **not** restarted; kill the Pod → comes back on the same volume; delete → PVC retained |
| **2 — Sweep, upgrade, admission** | dead-Pod sweep (§8.5); image update with preserved sessions (§8.3); `git` seed; webhook rejecting a second City per namespace; Helm chart | create Failed agent Pods → swept after TTL, Running untouched; stop the kind node under a running agent Pod and record what `gc` does (U10); update `spec.image` → one supervisor at all times, sessions adopted; confirm the sweep need empirically (no sweeper in provider) |
| **3 — Mayor recovery (in-Pod)** | wake + note once per Pod instance via the smallest sidecar; `MayorAwake` | restart the Pod: mayor woken once, note delivered once; second restart again once |
| **4 — API control plane** | non-loopback bind, `allow_mutations`, then write-auth key, operator-signed grants, a Pod-side grant path for in-Pod clients (§7.6 a) or G17, `NetworkPolicy`; wake/note over the API; `startupPhase`, `supervisor.version` and `VersionInSync` in status | same as 3 without the sidecar; wrong key → refused; second City gets its own key; **with write-auth on, the mayor's in-Pod CLI mutation still succeeds (or the stage stays operator-only)** |
| **5 — Backup, restore, `AgentPod` mayor** | snapshot schedule; `CityRestore` if needed; `mayor.mode: AgentPod` behind G13 | snapshot → delete → restore; mayor survives a supervisor restart |

Order with `gc` changes: G1, G2, G3 ideally land before stage 2's webhook is
relaxed; none blocks stage 1. G14 may block stage 1's seed (§7.5) — if it does,
stage 1 is blocked on a small `gc` PR, and the kind test names the exact
sequence that works.

---

## 16. Tooling

**kubebuilder + controller-runtime, in Go.** The same language and module
conventions as `gc`, the standard scaffolding for CRDs, webhooks, envtest and
RBAC generation, and the library the kind harness's authors can already read.
`internal/runtime/k8s` uses `client-go` directly; controller-runtime sits on it
and shares the types (`corev1`, `appsv1`), so Pod/StatefulSet builders could
eventually be shared with `internal/runtime/k8s` if the maintainers want one
module.

We considered a Python operator (`kopf`) and a shell/`kubectl` reconciler. Both
are faster to start; neither fits a project whose build, tests and review
(`bazel test`, nogo, generated artifacts — `CONTRIBUTING.md`) are Go-first, and
shell is exactly the hand-written glue the operator replaces (`contrib/session-scripts/*`).

Testing: `envtest` for the reconciler; the kind harness pattern
(`contrib/k8s/kind/harness.sh`) for end-to-end, with the same bounded,
report-emitting shape.

---

## 17. Open questions and unverified points

**For the maintainers** (the proposal's questions; see `proposition-amont.md`):

- Q1. In-tree under `contrib/` (or a new top-level directory) or a separate
  repository? An operator changes at the pace of Kubernetes and CRD versions, not
  of `gc` releases — but G1–G3 and G7 couple the two.
- Q2. Does the "Cities as CRDs" rejection (`machine-wide-supervisor-v0.md:504`)
  stand for this narrower use (§4)?
- Q3. API group and version (`gascity.com/v1alpha1` is a placeholder).
- Q4. Which `gc` changes of §13 would be accepted, and in what order?

**Not established** (each resolved by stage 1/2 tests or by reading more code):

- U1. How a seeded directory is registered non-interactively (§7.5, G14).
- U2. Whether the controller/`GC_HOME` locks hold on NFS/RWX volumes (§7.1).
- U3. Which in-Pod `gc` commands still work through a `grant_command` context
  once write-auth is on (§7.6 a). (That the plain in-city client is refused is
  *established*: `internal/api/writeauth.go:16-27`.)
- U4. Whether supervisor RBAC can drop `configmaps`, and whether agent Pods need
  a service-account token at all (§7.4).
- U5. Whether session adoption after a *hard* kill matches the graceful case (§8.2).
- U6. The cause of P4 (mayor not woken): `mode="always"` or something else (§10, G7).
- U7. Where `gc session submit` diverges from the API rule (G8); why `GC_DOLT_USER`
  does not reach `rig add` (G9); whether the credential matcher ignores ports (G10).
- U8. Whether a city snapshot taken while live is restorable (§9).
- U9. `GetLastActivity` parity (G6).
- U10. What `gc` does with agent Pods on a lost node, which stay `Running` or
  `Terminating` in the API (§8.4); added to the stage-2 kind test.
- Q5. Should `City` accept `mayor.mode: AgentPod` in `v1alpha1` already, as a
  rejected-value enum, to avoid a later schema break?
- Q6. A declarative re-seed of the city directory (§7.5)?

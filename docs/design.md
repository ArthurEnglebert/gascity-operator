# A Kubernetes operator for Gas City — design proposal (revision 2)

Status: **proposed, not implemented.** No code exists yet; this document is the
first deliverable, to be agreed with the Gas City maintainers before any code
(see `CONTRIBUTING.md`: design changes and multi-PR work start with an issue).

Revision 2 changes the shape of revision 1. Revision 1 was "one `City` = one
supervisor = one Dolt, the mayor inside the supervisor Pod, no automatic
recovery from a lost node". Revision 2 is: **a Dolt server managed by the
operator and shared by many cities; a pool of supervisor replicas on which the
operator places cities; the mayor in a Pod of its own; automatic recovery from a
lost node behind a lease.** [§1](#1-summary) lists what moved.

All `path:line` references point into `gastownhall/gascity` at `main`
(`a34ec5761`, 2026-12-04) unless stated otherwise. A statement without a
reference is either general Kubernetes behaviour or something we have not
established; the latter is marked **(unverified)** and collected in
[§19](#19-open-questions-and-unverified-points). Two statements about Dolt come
from commands run on a throwaway local server of Dolt **2.4.1**, not from the
repository (the repository ships no Dolt source); they are marked *(tested on
2.4.1)* and must be repeated on 2.6.0, the minimum `gc` requires.

Contents: [1 Summary](#1-summary) · [2 Problem](#2-problem) ·
[3 Goals and non-goals](#3-goals-and-non-goals) · [4 Prior art](#4-prior-art-in-the-repository) ·
[5 Architecture](#5-architecture) · [6 Objects](#6-objects) ·
[7 Managed Dolt](#7-managed-dolt) · [8 The supervisor pool](#8-the-supervisor-pool) ·
[9 Placement](#9-placement) ·
[10 Reconciliation](#10-what-reconciliation-creates-and-watches) ·
[11 The mayor](#11-the-mayor) · [12 Lifecycle](#12-lifecycle) ·
[13 State](#13-state-and-backup) · [14 Owners and security](#14-owners-and-security) ·
[15 Asks of `gc`](#15-what-this-asks-of-gc) · [16 Alternatives](#16-alternatives-rejected) ·
[17 Delivery plan](#17-delivery-plan) · [18 Tooling](#18-tooling) ·
[19 Open questions](#19-open-questions-and-unverified-points)

---

## 1. Summary

Gas City already has a native Kubernetes **session provider**: the supervisor
creates one Pod per agent session (`internal/runtime/k8s/provider.go`,
`pod.go`). What it does not have is anything that runs *the supervisor itself*,
or the database it needs, on a cluster. `contrib/k8s/` ships the pieces (a Dolt
StatefulSet, RBAC, a controller Dockerfile, a deploy script) but no object that
says "this city should be running here", and nothing that keeps it running
correctly.

The proposal is a small operator with **three custom resources**:

| Resource | Says | Reconciled into |
|---|---|---|
| `DoltCluster` | "this installation has a managed Dolt" | one or more Dolt StatefulSets, their Services and volumes, and the per-city databases and accounts on them ([§7](#7-managed-dolt)) |
| `SupervisorPool` | "run this many supervisor replicas, each able to host several cities" | one StatefulSet of N ordinals, a volume per ordinal, a lease per ordinal, RBAC ([§8](#8-the-supervisor-pool)) |
| `City` | "this city should run" | a *placement* on a replica, a database and an account on the Dolt, a seeded directory, a mayor Pod's volume ([§9](#9-placement), [§11](#11-the-mayor)) |

What changed since revision 1, and where each point is argued:

1. **Managed Dolt by default**, one server shared per installation, one database
   and one account per city; propagated to the supervisors by files, not
   process environment ([§7](#7-managed-dolt)). External Dolt stays possible.
2. **A pool of supervisor replicas**, not one supervisor per city. Replicas are
   *not interchangeable*: each carries its cities' directories on its own
   volume ([§8](#8-the-supervisor-pool)). The operator places cities on
   replicas ([§9](#9-placement)).
3. **One pool per owner**; the owner is the namespace ([§14](#14-owners-and-security)).
4. **The mayor is a Pod of its own** from the first stage, created by `gc`'s
   session provider with a persistent volume ([§11](#11-the-mayor)). This needs
   changes in `gc`; they are listed and sized ([§15](#15-what-this-asks-of-gc)).
5. **Lost node: automatic recovery** after a delay, behind a **lease** that makes
   the old supervisor stop itself; refused on node-local storage
   ([§12.4](#124-node-loss-and-the-lease)).
6. **Several cities per supervisor are blocked by `gc` today** (agent Pods carry
   no city label; the provider's listing, stop and adoption are namespace-wide,
   [§8.1](#81-what-gc-does-today-for-several-cities)). The first stage therefore
   has one city per replica, one replica per pool and one pool per namespace; the
   second city, and the second replica, arrive with the label
   ([§17](#17-delivery-plan)).
7. **The control path shrinks**: the API stays on the loopback, the operator does
   not call it; a small *pool agent* inside the supervisor Pod seeds, registers,
   wakes and reports ([§10.4](#104-the-pool-agent), [§10.5](#105-control-path)).

Three rules from revision 1 still shape everything:

1. **The operator does not redo what `gc` does.** The session provider keeps
   creating and deleting agent Pods. The operator only does what an *operator
   of the cluster* does by hand today. It does not create or stop agent Pods
   (it removes terminated ones, [§12.5](#125-cleaning-up-terminated-agent-pods)),
   never reads the value of a Secret (a commitment about its **code**, not an RBAC
   limit: [§10.3](#103-rbac) says what the rights do and do not prevent), and does
   not enter Pods.
2. **The city stays a directory.** `engdocs/design/machine-wide-supervisor-v0.md:504`
   rejected "Cities as CRDs" because it would replace the directory with a
   database. This proposal does not: a `City` object says *where a directory
   runs and on what database*; the directory remains the source of truth for the
   city's configuration and state ([§4](#4-prior-art-in-the-repository)).
3. **Where the binary cannot tell the truth, fix the binary** ([§15](#15-what-this-asks-of-gc)),
   instead of teaching the operator to guess. Liveness never looks at the
   database; the database is reported, never a restart reason.

---

## 2. Problem

Running a city on Kubernetes today means writing, by hand, the glue below. P1–P10
are facts from operating a deployment of `gc` v1.5.1 (plus two local patches) on a
small cluster; P11–P13 are what a first trial of `main` showed, and what a
shared deployment adds. Each maps to a section of this design.

| # | Observed | Section |
|---|---|---|
| P1 | `GET /v0/city/<name>/status` returned 200 and a normal body while the Dolt server was unreachable (traffic blocked for 6 min); the city could neither read nor write a bead. An external guard that probes Dolt itself had to be written. | [§10.2](#102-probes--and-what-they-are-wired-to), G1 |
| P2 | Start-up takes 3 min 25 s to 12 min between `gc supervisor run` and the city being open; `/v0/city/<name>/status` answers 404 meanwhile. Phases seen in the log: bead store 1–2.5 min, session adoption 4–7 min. A liveness probe or a restart-happy guard kills a healthy start. | [§10.2](#102-probes--and-what-they-are-wired-to) |
| P3 | After a node or host loss, agent Pods stay in `Error` indefinitely (seen in three namespaces). Nothing removes them. | [§12.5](#125-cleaning-up-terminated-agent-pods), G4 |
| P4 | After a Pod restart nothing wakes the mayor: its session exists, with its conversation, but sits asleep. A loop `gc session wake mayor` and then a "you were restarted" message are run from a script. (A trial of `main` with local tmux sessions woke the mayor by itself 22 s after the supervisor started; not yet seen with sessions in Pods.) | [§11.4](#114-waking-the-mayor-and-the-resume-note), G7 |
| P5 | Memory of the supervisor container grows with the number of coder sessions (1.8 GiB with two active tasks, 2.5 GiB with three, 2.3 GiB right after a restart with four sessions). The container, which also hosts the mayor, was OOM-killed three times in two days at 6 GiB. | [§8.4](#84-capacity), [§11](#11-the-mayor) |
| P6 | The mayor and the controller cannot be separated: the supervisor listens on loopback by default, the client refuses plain `http` off loopback, a non-loopback bind with mutations requires a write-auth key, and many commands answer "does not support a remote city yet". | [§11.3](#113-how-the-mayor-talks-to-the-city) |
| P7 | `gc session submit` returned an error ("composer drained but busy state was never observed") although the message was delivered; retrying delivered it twice. Fixed on `main` (`08ec7f0bc`, #5977). | [§11.4](#114-waking-the-mayor-and-the-resume-note) |
| P8 | `gc rig add` against an external Dolt tried user `root` even with `GC_DOLT_USER` set; the workaround is `bd init --server --external …` by hand, then `gc rig add --adopt`. | [§7.5](#75-what-the-account-asks-of-the-binary), G9, G19 |
| P9 | The supervisor's home directory, the city and the mayor's home are node directories or NFS exports mounted by hand. | [§13](#13-state-and-backup) |
| P10 | The Pod is a hand-written Deployment (`strategy: Recreate`, "never two supervisors on the same directory") with a shell wrapper that restarts the supervisor 10 s after each exit. | [§10.1](#101-the-supervisor-pod) |
| P11 | The Dolt of reference is `contrib/k8s/dolt-statefulset.yaml`: one StatefulSet, `root` with an empty password and `GRANT ALL` on everything (`:42-51`). Every city that shares it can read and drop every other city's data; every new city means database and credentials made by hand. | [§7](#7-managed-dolt) |
| P12 | One supervisor per city does not scale: a supervisor idling with one empty city held 130 MB in a trial, and each city needs its own volume, RBAC, Service and probes. `gc supervisor run` already hosts several cities (`cmd/gc/cmd_supervisor.go`, registry in `internal/supervisor/registry.go`). | [§8](#8-the-supervisor-pool) |
| P13 | `gc` of `main` does not recognise `bd` 1.4.0-rc.4 (its command tree matches no pinned inventory: 1.3.0, 1.3.2, 1.3.4) and opens the city in single storage; `bd` 1.4 refuses a Dolt server older than 2.6.0; `gc` wants the `dolt` binary 2.6.0+ (`internal/doltversion/doltversion.go:17`). Versions have to be pinned together. | [§7.6](#76-versions), [§10.1](#101-the-supervisor-pod) |

None of these is exotic. Together they are the reason an operator is worth
having: the cluster is the supervisor of the supervisor, and it should be told
what "healthy" means.

---

## 3. Goals and non-goals

### Goals

- **G-1 Declare a city as a cluster object.** One manifest, with every default,
  produces a running city: a database and an account on the managed Dolt, a place
  on a supervisor replica, a directory, a mayor.
- **G-2 Honest health.** Start-up, readiness and liveness mean three different
  things and are wired to different signals ([§10.2](#102-probes--and-what-they-are-wired-to)).
  Dolt reachability is reported but never causes a restart.
- **G-3 Safe restarts, upgrades and node loss.** At most one supervisor writes a
  city directory at any time, enforced by a lease and not by hope; graceful stop
  with sessions preserved; version changes are explicit.
- **G-4 Recovery without a human.** After a Pod restart the mayor is awake and
  told what happened; after a node loss **the supervisor replica** comes back by itself after a
  delay, on storage that allows it (**the mayor's Pod and the agent Pods on the
  lost node do not**: they need the `out-of-service` taint or the deletion of the
  `Node`, [§12.4](#124-node-loss-and-the-lease), point 6); dead agent Pods are removed.
- **G-5 Scale by replicas.** More cities on more supervisor replicas, one or `n`
  replicas per owner, placement decided by the operator and visible in `status`.
- **G-6 Keep state on volumes and in Dolt.** City directories and the mayor's home
  are persistent; beads are in Dolt; both snapshot-able.
- **G-7 Least privilege.** The operator, the supervisors, the mayor and the agent
  Pods get the smallest RBAC that works; a city's account sees only its databases;
  Secrets are referenced, never copied, and the operator's code reads none (a
  commitment of behaviour, qualified in [§10.3](#103-rbac)).
- **G-8 Testable on kind.** Every delivery stage ([§17](#17-delivery-plan)) runs on
  a `kind` cluster; `contrib/k8s/kind/harness.sh` already shows how.

### Non-goals

- **Not managing agent Pods.** Creating, listing, stopping and observing agent
  Pods stays in `internal/runtime/k8s`. The operator never creates a Pod named
  like an agent session. (It *removes* terminated ones, [§12.5](#125-cleaning-up-terminated-agent-pods);
  that is garbage collection, not management.) **The mayor Pod is therefore not
  created by the operator either** ([§11](#11-the-mayor)): the operator only
  prepares its volume.
- **Not a second source of truth for city configuration.** Agents, formulas,
  orders, packs, rigs and named sessions live in the city directory
  (`city.toml`, `pack.toml`, `orders/`, …; `internal/citylayout/layout.go:13-32`).
  The operator seeds the directory once and never rewrites it, with two named
  exceptions that are not configuration: the Dolt credentials file and the
  registration in the supervisor's registry ([§10.4](#104-the-pool-agent)).
- **Not a database-as-a-service.** `DoltCluster` runs Dolt for Gas City: databases,
  accounts, upgrades, a backup hook, and — later — partitions and replicas of a
  server. It does not expose Dolt to other applications, offer arbitrary SQL
  users or tune Dolt beyond the few fields in [§6.2](#62-doltcluster).
- **Not a replacement for the hybrid provider or for `gc` flags.** Local tmux
  sessions, `GC_SESSION=hybrid` and `remote_match`
  (`cmd/gc/providers.go:1406-1425`, `internal/config/config.go:1821-1824`) are city
  configuration and stay so; the mayor's routing to a Pod *uses* `remote_match`.
- **No decisions about agents.** What the mayor does after waking is the mayor's
  business (Zero Framework Cognition); the operator only prepares what it needs
  and delivers the note it was told to deliver.
- **No automatic rebalancing.** A city moves only when asked ([§9.4](#94-moving-a-city)),
  because a move stops its sessions.

---

## 4. Prior art in the repository

| Existing | What it gives | What is missing |
|---|---|---|
| `internal/runtime/k8s/` — native session provider | Agent Pods labelled `app=gc-agent`, `gc-session`, `gc-agent` with `RestartPolicy: Never` and no `ownerReferences` (`pod.go:628-650`); restricted-PSS defaults (`internal/runtime/k8s/AGENTS.md`); Secret projection (`internal/config/k8s_secret_projection.go`) | The listing is every Running `gc-agent` Pod of the namespace and says so in a comment (`provider.go:1002-1011`): not city-scoped, Running only; nothing sweeps dead Pods; no persistent volume for a session ([§11.2](#112-what-the-provider-does-today)) |
| `gc supervisor run` — several cities per supervisor | A registry of cities (`$GC_HOME/cities.toml`, `internal/supervisor/registry.go`), `/v0/cities` with a `running` flag per city (`internal/api/supervisor.go:22-29`), per-city routes, per-city locks | Facts and gaps in [§8.1](#81-what-gc-does-today-for-several-cities) |
| `contrib/k8s/*.yaml` | Namespace, `gc-controller` Role, agent Role (`rbac.yaml`), Dolt StatefulSet, event-cleanup CronJob | Examples to `kubectl apply`, not a lifecycle; `root` without a password |
| `contrib/k8s/Dockerfile.controller`, `contrib/session-scripts/gc-controller-k8s` | A controller image with `tini` as PID 1 and a `deploy` verb that copies the city into a Pod | The image `CMD` ends in `gc start --foreground` (`Dockerfile.controller:67-75`), the *legacy standalone controller* (`cmd_start.go:459,562`), which runs **without the API**: the trial confirmed the API only comes with `gc supervisor run` |
| `contrib/k8s/kind/harness.sh` | A bounded, advisory kind smoke with a report | Tests the example manifests, not a controller |
| `docs/runbooks/remote-hardened-city.md` | The documented recipe for a remote city: `0.0.0.0` bind, `allow_mutations`, write-auth key, `grant_command` context, `replicas: 1` and `strategy: Recreate` imposed on the operator of the cluster | A front end for TLS is the user's job |
| `engdocs/design/machine-wide-supervisor-v0.md:504` | A considered "no" to "Cities as CRDs" | See below |

**On the earlier "no".** That alternative was weighed for a *local developer
tool* and rejected because it "introduces a dependency on a central store" and
"violates the city-as-directory principle". Neither applies to an operator whose
`City` object only says *where and on what database to run one city directory*:
Kubernetes is already the central store for everything else in the namespace,
and the city remains a directory on a PersistentVolume. Revision 2 sharpens the
point rather than blurring it: the `City` object holds **no configuration of the
city** — not its agents, formulas or orders — and there is still no database of
cities beyond the cluster's own. We cite the earlier decision so the maintainers
can say whether that distinction is enough. The same document says what it expects
of several cities in one supervisor — "one supervisor bug takes down all cities",
"CPU/memory pressure is shared", tenant isolation not implemented
(`machine-wide-supervisor-v0.md:397-422,443-452`) — and §8, §9 and §14 are written
to those limits.

---

## 5. Architecture

```
 kubectl apply  DoltCluster   SupervisorPool   City
                     │              │            │      (namespaced, gascity.com/v1alpha1)
                     └──────────────┼────────────┘
                       gascity-operator (controller-runtime)
                                    │ owns (ownerReferences)
 ┌──────────────────────────────────┼────────────────────────────────────────┐
 │ namespace "example" — the owner; one pool, one DoltCluster by default       │
 │                                                                              │
 │  Dolt  StatefulSet example-dolt-0 (+ Service)   PVC data, privileges.db       │
 │    │   databases:  city_a  city_b …        accounts: one per city           │
 │    │                                                                         │
 │  provisioner Jobs ── (admin Secret mounted; operator never reads it)         │
 │                                                                              │
 │  StatefulSet example-pool (replicas: N)                                      │
 │    Pod example-pool-0  ── PVC pool-data-0   /cities/<cityName>/  (many)      │
 │     └ container gc:  tini → pool-agent → gc supervisor run                   │
 │         pool-agent: lease keeper · seed · credentials file · register ·     │
 │                     wake + note · /state for the operator                    │
 │    Pod example-pool-1  ── PVC pool-data-1   …                                │
 │  Lease example-pool-0, example-pool-1 …  (coordination.k8s.io)               │
 │                                                                              │
 │  PVC <city>-mayor-home   (one per City; mounted by the mayor Pod)            │
 │                                                                              │
 │  agent Pods (and the mayor Pod)  app=gc-agent …  ◄── created by gc's         │
 │     provider, not by the operator; the operator only sweeps dead ones        │
 └──────────────────────────────────────────────────────────────────────────────┘
```

The operator runs once per cluster (or per tenant, [§14](#14-owners-and-security)) as
an ordinary Deployment. It never runs inside an owner's namespace.

Who talks to whom: the operator talks to the Kubernetes API, to Dolt's TCP port
(a plain connect, [§10.2](#102-probes--and-what-they-are-wired-to)) and to each
pool agent's `/state` endpoint ([§10.5](#105-control-path)). It never calls the
supervisor's API, never opens a SQL session (Jobs do, [§7.2](#72-databases-and-accounts-per-city)),
and never reads the value of a Secret.

---
## 6. Objects

### 6.1 Three CRDs, and why each earns its place

Every CRD is an API to version, document, RBAC and migrate. We weighed seven
candidates and keep three. For each, what could have stayed a field:

| Candidate | Decision | Reason, and what the alternative would cost |
|---|---|---|
| `City` | **Keep** | The unit with its own lifecycle: one directory, one database binding, one place on a replica, one mayor. Everything a user edits day to day. Cannot be a field of anything. |
| `SupervisorPool` | **Keep** | Many cities share one pool; the replica count, image, volumes, capacity, node-loss policy and the *default agent Pod settings* are properties of the pool, not of a city, and the pool has its own rolling update. **It could be fields of `City` only if every city had its own supervisor** — which is revision 1 and what choice 2 of the owner rejects. |
| `DoltCluster` | **Keep** | The managed Dolt outlives every city and is shared by all of them; its storage, version, number of servers and replication change at their own pace and are operated differently from supervisors (an upgrade of Dolt is not an upgrade of `gc`). **It could be `SupervisorPool.spec.dolt` if a Dolt were never shared by two pools**; we keep it separate because an owner may run two pools (say production and trial) on one Dolt, and because partitions and replicas are about Dolt, not about supervisors. |
| `Rig` | Rejected | A rig is declared in the city's configuration; a `Rig` object would be a second, drifting copy of what `gc rig add` and `city.toml` already say. Its database *is* a concern of the operator (the account must be granted on it): that is the list `City.spec.dolt.databases`, a field, not an object (§7.2). |
| `DoltDatabase` / `DoltAccount` | Rejected | One database and one account per city is *derived* state of `City`; it is shown in `City.status.dolt`. Separate objects would be created by nobody but the operator and edited by nobody. Revisit if cities ever need several accounts. |
| `Mayor` | Rejected | The mayor is a named session of the city (`[[named_session]]`) that `gc` itself creates and wakes; the operator prepares its volume and delivers a note. Both are `City.spec.mayor`. |
| `CityBackup` / `CityRestore` / `CityMove` | Deferred | One-shot actions fit a CR (they have a start, an end, a result), and a *move* ([§9.4](#94-moving-a-city)) is the best candidate. v1alpha1 uses `City.spec.placement` plus volume snapshots; a CRD is added only if a field and a condition prove too small. |

The API group below, `gascity.com`, is a placeholder: **the group name and the
`v1alpha1` version are the maintainers' call.**

**Defaults that make a city a few lines.** The install bundle can create, in an owner's
namespace, a `DoltCluster` and a `SupervisorPool` both named `default`
(`defaults.create: true`): a kustomize base in stage 1, a value of the Helm chart
from stage 2. A `City` without `dolt.clusterRef`
or `poolRef` uses those two. Without them the `City` stays `Pending` with reason
`NoPool` or `NoDolt`; the operator never creates a pool or a Dolt on its own
because a `City` was applied (an object a user did not write is an object a user
does not own).

### 6.2 `DoltCluster`

**What it is.** Managed Dolt for the cities of one owner. `mode: Managed`
(default) runs the servers; `mode: External` points at a server somebody else runs.

| Field | Type | Meaning |
|---|---|---|
| `mode` | `Managed` (default) \| `External` | |
| `version` | string, default = the version the operator release pins (≥ `2.6.0`) | Image tag of `dolthub/dolt`. **Minimum 2.6.0** ([§7.6](#76-versions)); a lower value is refused (a CEL rule on the CRD; the webhook of stage 2 adds the message). |
| `image` | string, optional | Overrides the registry/repository; the tag still comes from `version`. |
| `servers` | int, default `1` | The **partitions**: how many Dolt servers (StatefulSet ordinals) the databases are spread over. A city lives on exactly one server ([§7.3](#73-partitions)). **v1alpha1 accepts only `1` until stage 5**; the field exists so that adding servers is not a schema change. |
| `replication` | `{mode: None \| Standby, standbys: int}`, default `None` | Per server: a standby copy for failover ([§7.4](#74-replication)). **v1alpha1 accepts only `None` until stage 5.** |
| `storage` | `{size, storageClassName, accessMode}` | One volume per server, `ReadWriteOnce` (default). Also holds Dolt's privilege file ([§7.2](#72-databases-and-accounts-per-city)). |
| `resources` | | Requests and limits of the Dolt container. |
| `maxConnections` | int, default `500` | Passed as `--max-connections` (as in `contrib/k8s/dolt-statefulset.yaml`). |
| `placement` | `{maxDatabasesPerServer: int}` | Used only when `servers > 1`. |
| `admin` | `{secretName}`, default `<name>-admin` | Where the provisioner finds the administration account ([§7.2](#72-databases-and-accounts-per-city)). Generated by a bootstrap Job when absent; **the operator never reads it**. |
| `external` | `{host, port, adminSecretRef}` | `mode: External` only. With `adminSecretRef` set, the operator provisions databases and accounts on that server exactly as for a managed one (the Jobs use that Secret). Without it, accounts are not managed: each `City` carries its own `dolt.external.credentialsSecretRef` (revision 1 behaviour). |
| `backup` | `{schedule, retain, className}` | A hook for volume snapshots of the server volumes (§13). |

```yaml
status:
  observedGeneration: 2
  phase: Ready               # Pending | Provisioning | Ready | Degraded
  version: 2.6.0             # what the running servers report: unverified how (§19, U12)
  servers:
    - {ordinal: 0, podName: example-dolt-0, ready: true, databases: 3, endpoint: example-dolt-0.example-dolt.example.svc:3306}
  conditions:
    - {type: ServersReady,     status: "True"}
    - {type: AdminProvisioned, status: "True"}   # the admin Secret exists and the Jobs can log in
```

`status` carries counts, names and booleans, never a credential, and never an
error body from Dolt (which can quote them).

### 6.3 `SupervisorPool`

**What it is.** A StatefulSet of `replicas` supervisor Pods. Each Pod runs
`gc supervisor run` and hosts the cities the operator places on it.

| Field | Type | Meaning |
|---|---|---|
| `image` | string, required | Image holding `gc`, `bd`, the `dolt` client and `curl`. Versions are pinned together ([§7.6](#76-versions)). |
| `imagePullSecrets` | []LocalObjectReference | |
| `versions.gc` | string, optional | Compared with `/health` `version` (`huma_handlers_supervisor.go:286`), reported by the pool agent ([§10.5](#105-control-path)); raises a condition on drift. Informational: the image decides what runs. `versions.bd` stays **dropped** (`/health` does not report it, `huma_handlers_supervisor.go:40-46`). |
| `replicas` | int, default `1` | Replicas are **not interchangeable** ([§8.2](#82-why-replicas-are-not-interchangeable)). Lowering the count is refused while a replica still hosts a city ([§8.5](#85-adding-and-removing-a-replica)). |
| `autoscale` | `{enabled: bool, maxReplicas: int}`, default off | When on, the operator raises `replicas` by one when a city cannot be placed ([§9.3](#93-when-no-replica-has-room)). **It never lowers it.** |
| `capacity` | `{maxCitiesPerReplica: int, maxSessionsPerReplica: int}` | The placement ceiling ([§9.1](#91-the-default-rule)). **`maxCitiesPerReplica` is capped at `1` until the city label exists in `gc` (G3)** (a schema bound in stage 1, the webhook from stage 2) ([§8.1](#81-what-gc-does-today-for-several-cities)); the default is `1`. |
| `storage` | `{size, storageClassName, accessMode, reclaimPolicy}` | One claim **per ordinal** (`volumeClaimTemplates`), `ReadWriteOnce` default; `ReadWriteOncePod` is *not* offered: it is no fence for a lost node ([§12.4](#124-node-loss-and-the-lease)), and a restore or copy Job that has to read the volume while the supervisor Pod holds it could never mount it. |
| `supervisor` | `{resources, nodeSelector, tolerations, affinity, envFrom, terminationGracePeriodSeconds, startupBudget}` | Settings of the supervisor Pod. `envFrom` takes Secret references for provider credentials (a long-lived model token) shared by the pool's cities. `terminationGracePeriodSeconds` default 60 (must exceed `daemon.shutdown_timeout` + 15 s, `config.go:2973-2990`) **for one city: on SIGTERM the cities stop one after another** (§8.1), so the grace period must grow with `maxCitiesPerReplica`; it makes no difference while a replica holds one city (stages 1–2), and the pool agent **relays SIGTERM to `gc` and waits for it to exit before it releases the lease**. `startupBudget` default `30m`: an **operator-side timer**, never a restart ([§10.2](#102-probes--and-what-they-are-wired-to)). |
| `agentDefaults` | `{image, prebaked, resources, priorityClassName, nodeSelector, tolerations, affinity, podSecurity, cleanup}` | Settings of the agent Pods **and of the mayor Pod** the provider creates, projected to the `GC_K8S_*` variables of the supervisor process (`config.go:2026-2065`; `provider.go:90-161`). **They are on the pool, not on the city, because they are process environment**: the provider is built once per city but reads namespace, image, resources and scheduling from the supervisor's environment, and the `[session.k8s]` keys of those names are read by no non-test code (`provider.go:121-161`, `cmd/gc/providers.go:1426-1428`). Cities in one supervisor therefore share them until G20. **The agent namespace is not a field: it is always the pool's own namespace** (`GC_K8S_NAMESPACE` comes from the Pod's own namespace by the downward API). Everything the agent and mayor Pods need is local to one namespace — the mayor claim `<city>-mayor-home`, the projected Secrets (`agents.secretMounts`, resolved only in the owner's namespace, [§14](#14-owners-and-security)), the `<pool>-agent` ServiceAccount, the supervisor's `pods` rights (a namespaced RoleBinding) and Dolt's `NetworkPolicy` — so a different agent namespace would need cross-namespace RBAC, claims, Secrets and policies, which this design does not do. `cleanup: {failedPodTTL: 1h, succeededPodTTL: 10m}`. |
| `secretMounts` | []{secret, mountPath} | Secrets mounted **into the supervisor Pod**, e.g. credentials for a private `git` seed. Pod volumes are fixed at Pod creation, so changing this list rolls the replicas; a `City` may only name a Secret listed here ([§10.4](#104-the-pool-agent)). |
| `recovery` | `{nodeLoss: Wait \| ForceDeleteAfter, forceDeleteAfter: duration, lease{duration, renewDeadline, retryPeriod}}` | [§12.4](#124-node-loss-and-the-lease). Defaults: `Wait`; lease `120s` / `90s` / `15s` (why long: [§12.4](#124-node-loss-and-the-lease)). |
| `suspend` | bool | Scale to zero, sessions preserved (SIGTERM mode `preserve`, `cmd_supervisor.go:325,454`). |

```yaml
status:
  observedGeneration: 3
  phase: Ready                 # Pending | Starting | Ready | Degraded | Suspended
  replicas:
    - ordinal: 0
      podName: example-pool-0
      podUID: 6d3c…            # the Pod instance the operator last saw holding the lease
      ready: true
      lease: {holder: 6d3c…, renewedAt: "…"}
      cities: [example-city]
      used: {cities: 1, sessionWeight: 10}
      fencing: LeaseAndAttach  # LeaseAndAttach | LeaseOnly | None   (§12.4)
  conditions:
    - {type: Ready,           status: "True"}
    - {type: NodeLossSafe,    status: "True"}   # False if the volume is node-local (§12.4)
```

### 6.4 `City`

**What it is.** One Gas City, placed on a replica of a pool, stored in a database
of a Dolt, with its directory seeded once and its mayor in a Pod of its own.

| Field | Type | Meaning |
|---|---|---|
| `cityName` | string, default `metadata.name` | The name under which the supervisor knows the city, used in every `/v0/city/<cityName>/…` route. In `gc` it is a `gc register --name` alias if one was given, else the **site-bound workspace name** (`.gc/site.toml`), else the legacy `workspace.name` of `city.toml`, else **the base name of the city directory** (`cmd/gc/cmd_register.go:27-31`, `internal/config/site_binding.go:20,85`, `internal/cityinit/config.go:41-49`, `internal/supervisor/registry.go:102-113`), and must match `validCityName`. The operator makes it deterministic: the directory is `/cities/<cityName>` on the replica's volume, and the seed fails if `.gc/site.toml` or `city.toml` carries a conflicting workspace name ([§10.4](#104-the-pool-agent)). Unique within a pool. |
| `poolRef` | `{name}`, default `default` | Same namespace only, by construction: a name-only reference. |
| `placement` | `{replica: int}` | Optional **pin** to an ordinal. Changing it asks for a move ([§9.4](#94-moving-a-city)). Otherwise the operator chooses and records the choice in `status`. |
| `capacity` | `{sessionWeight: int}`, default `10` | How much of a replica's `maxSessionsPerReplica` this city is expected to use. A hint, not a limit (`gc` has no per-city limit we know of). |
| `dolt` | `{clusterRef: {name}, databases: []string}` | The managed Dolt (default `default`). The city's own database is always created; **`databases` lists additional database names the account must reach** — in practice the databases of the city's rigs, which `gc` names after each rig's issue prefix (`cmd/gc/beads_provider_lifecycle.go:928-959`) ([§7.2](#72-databases-and-accounts-per-city)). |
| `dolt.external` | `{host, port, database, credentialsSecretRef}` | A city on an external server that is *not* a `DoltCluster` (revision 1 form). Mutually exclusive with `clusterRef`. |
| `source` | object | Seed for the city directory, applied **once**. One of `git{url, ref, path, credentialsSecretRef}`, `configMap{name}`, `existing{}` (adopt a populated directory on the replica's volume — the migration path). `credentialsSecretRef` must name a Secret in the pool's `secretMounts`. |
| `agents` | `{secretEnv[], secretMounts[]}` | Secret references projected into the city's agent Pods and mayor Pod by the provider. They are **written into the seeded `city.toml` `[session.k8s]` at seed time** (these two keys are the ones read from TOML, `cmd/gc/providers.go:1426-1428`; there is no environment form we found), so later changes are made in the city, not by the operator. |
| `mayor` | `{session, wake, resumeNote, storage{size, storageClassName}}` | `session` default `mayor`. `wake` default `true`. `resumeNote`: `{text}` or `{configMapKeyRef}`, delivered once per supervisor Pod instance after the city opens. `storage`: the mayor's home volume, default 5 Gi, **one claim per city named `<city>-mayor-home`** ([§11.1](#111-the-model)). |
| `deletionPolicy` | `Retain` (default) \| `Delete` | What happens to the city's directory, its mayor volume and its database when the `City` is deleted ([§12.6](#126-deletion)). The account is always dropped. |
| `suspend` | bool | Stop the city: the pool agent unregisters it. **Today that stops the city's sessions, without exception** — an unregister in `gc` is always destructive ([§8.1](#81-what-gc-does-today-for-several-cities); `cmd/gc/cmd_supervisor.go:1385-1457,2047-2072`) — and the mayor Pod goes with them; its volume, the directory, the database and the account stay. G22 (an unregister that keeps sessions) would change that. (`SupervisorPool.spec.suspend` is different: it stops the *process* with SIGTERM in preserve mode, so every city on the replica keeps its sessions.) |

```yaml
status:
  observedGeneration: 4
  phase: Ready                 # Pending | Provisioning | Seeding | Starting | Ready | Degraded | Moving | Suspended | Failed
  placement:
    pool: default
    replica: 0                 # ordinal; sticky once Ready
    podName: default-0
    since: "2026-12-04T10:02:11Z"
    reason: LeastCities        # LeastCities | Pinned | Moved
  dolt:
    cluster: default
    server: 0
    database: example_city     # name only (`-` becomes `_`, §7.2)
    account: u_3f9a1c7e        # name only (`u_` + 8 hex); the password is in a Secret the operator never reads
    credentialsGeneration: 2   # bumped by a rotation (§7.2)
  supervisor:
    podUID: 6d3c…              # the Pod instance the mayor was already woken for
    version: v1.6.0            # as reported by the pool agent; empty until it reports
  mayor:
    volume: example-city-mayor-home
    wokenForPodUID: 6d3c…
    noteDeliveredAt: "…"
  agents:
    running: 3
    sweptTotal: 2              # dead Pods removed by the operator
  conditions:
    - {type: Placed,           status: "True"}
    - {type: DoltProvisioned,  status: "True"}
    - {type: SeedComplete,     status: "True"}
    - {type: Registered,       status: "True"}   # the replica's registry lists the city
    - {type: CityOpen,         status: "True"}   # /v0/cities says running (§10.2)
    - {type: StoreReachable,   status: "True"}   # informational: never restarts anything
    - {type: MayorAwake,       status: "True"}
```

`status` carries identities, counts, timestamps and booleans. It never carries a
Secret value, an error body from the supervisor or Dolt, or a session transcript
([§14](#14-owners-and-security)).

### 6.5 The minimal city, and complete examples

**One city, everything default** (the install bundle created `default` of both kinds):

```yaml
apiVersion: gascity.com/v1alpha1
kind: City
metadata: {name: example-city, namespace: example}
spec:
  source: {git: {url: https://git.example/team/example-city.git, ref: main}}
```

That is the whole manifest. It gets: a database `example_city` and an account `u_<8 hex>` on
the `default` Dolt; a place on a `default` replica (the first one with room,
[§9](#91-the-default-rule)); `/cities/example-city` seeded from `git`; a 5 Gi
mayor volume; the mayor woken after every start with the default note.

**The three objects of a small installation, with the bundle's defaults spelled out:**

```yaml
apiVersion: gascity.com/v1alpha1
kind: DoltCluster
metadata: {name: default, namespace: example}
spec: {}                       # Managed, the pinned version, 1 server, 20Gi, root-less
---
apiVersion: gascity.com/v1alpha1
kind: SupervisorPool
metadata: {name: default, namespace: example}
spec:
  image: registry.example/gascity/gc:1.6.0
  agentDefaults: {image: registry.example/gascity/gc-agent:1.6.0}
```

**A complete example, every field that matters:**

```yaml
apiVersion: gascity.com/v1alpha1
kind: DoltCluster
metadata: {name: default, namespace: example}
spec:
  mode: Managed
  version: 2.6.0
  servers: 1                   # partitions: >1 accepted from stage 5
  replication: {mode: None}    # Standby accepted from stage 5
  storage: {size: 50Gi, storageClassName: fast-network}
  resources: {requests: {cpu: 500m, memory: 1Gi}, limits: {memory: 4Gi}}
  maxConnections: 500
  backup: {schedule: "0 3 * * *", retain: 7, className: snapshots}
---
apiVersion: gascity.com/v1alpha1
kind: SupervisorPool
metadata: {name: default, namespace: example}
spec:
  image: registry.example/gascity/gc:1.6.0
  versions: {gc: "1.6.0"}
  replicas: 2                  # from stage 3: the schema allows 1 until G3 (§8.1)
  autoscale: {enabled: true, maxReplicas: 4}   # from stage 3, same reason
  capacity: {maxCitiesPerReplica: 1, maxSessionsPerReplica: 40}   # 1 until G3
  storage: {size: 20Gi, storageClassName: fast-network, accessMode: ReadWriteOnce}
  supervisor:
    resources: {requests: {cpu: "1", memory: 4Gi}, limits: {memory: 8Gi}}
    envFrom: [{secretRef: {name: example-model-token}}]
    startupBudget: 30m
  agentDefaults:
    image: registry.example/gascity/gc-agent:1.6.0
    prebaked: true
    resources:
      requests: {cpu: 200m, memory: 512Mi}
      limits:   {cpu: "2",  memory: 2Gi}
    priorityClassName: gascity-agents
    cleanup: {failedPodTTL: 1h, succeededPodTTL: 10m}
  secretMounts:
    - {secret: example-git-credentials, mountPath: /secrets/example-git-credentials}
  recovery:
    nodeLoss: ForceDeleteAfter
    forceDeleteAfter: 10m
    lease: {duration: 120s, renewDeadline: 90s, retryPeriod: 15s}
---
apiVersion: gascity.com/v1alpha1
kind: City
metadata: {name: example-city, namespace: example}
spec:
  cityName: example-city
  poolRef: {name: default}
  dolt:
    clusterRef: {name: default}
    databases: [example_rig_api]      # the database of a rig named by its issue prefix
  source:
    git:
      url: https://git.example/team/example-city.git
      ref: main
      credentialsSecretRef: {name: example-git-credentials}   # listed in the pool's secretMounts
  agents:
    secretMounts:
      - {secret: example-model-credentials, mountPath: /etc/gascity/credentials}
  mayor:
    session: mayor
    wake: true
    storage: {size: 5Gi}
    resumeNote:
      text: >-
        The supervisor restarted and your session was woken. Check city status,
        agents, orders and mail, then resume what was in progress.
  deletionPolicy: Retain
```

---
## 7. Managed Dolt

### 7.1 Shape

A `DoltCluster` in `Managed` mode becomes, per server (`servers` ordinals):

- a **StatefulSet** `<name>` (`dolthub/dolt:<version>`), a headless Service
  `<name>` and one `ReadWriteOnce` claim per ordinal, shaped like
  `contrib/k8s/dolt-statefulset.yaml` (TCP probes, `--max-connections`);
- the server runs from a **config file** (`dolt sql-server --config`), which
  supports `listener.host/port/max_connections`, `data_dir`, `privilege_file`
  and `${VAR}` interpolation (`dolt sql-server --help`, Dolt 2.4.1). The
  privilege file (`.doltcfg/privileges.db` by default) lives under `data_dir`,
  hence on the claim: **accounts and grants survive a restart** *(tested on 2.4.1:
  users and grants were still there after stopping and restarting the server)*;
- `require_secure_transport` stays **off**: `gc` sets no TLS option on its direct
  SQL connections (`internal/doltpool/pool.go:80-98` builds the DSN without one) and
  its `dolt` CLI calls pass `--no-tls` (`gc-beads-bd.sh:435-437`). The port is protected by a
  `NetworkPolicy` that admits only the pool's Pods, agent and mayor Pods
  (`app=gc-agent`), the provisioner Jobs and the operator ([§14](#14-owners-and-security));
- the **Prometheus metrics port** (`metrics.port` in the same config) is switched
  on, because the decision to partition ([§7.3](#73-partitions)) needs a measure.

**No `root` for everyone.** On first start Dolt creates `root@localhost`, `event_scheduler`
and an internal local user; `root` exists for `localhost` only *(tested on 2.4.1:
`SELECT user, host FROM mysql.user` on a fresh server)*. That is why the
reference manifest has to create `root@'%'` with an empty password
(`dolt-statefulset.yaml:42-51`), which is P11. The managed server never does that.
Its init container creates one administration account `gc_admin@'%'` with
`ALL … WITH GRANT OPTION`, with the password from the admin Secret by
`secretKeyRef`, then drops `root@localhost` *(tested on 2.4.1: after the drop,
`root` is refused, `gc_admin` still provisions, and both survive a restart)*.
Reaching the server as `root` is then a `kubectl exec` into the Dolt Pod, which
is the break-glass path and is documented as such.

### 7.2 Databases and accounts per city

**Who does it: a Job, not the controller.** Creating a database and an account
needs the administration password. The operator must not read Secret values
([§1](#1-summary), rule 1), so the work is done by a short-lived **provisioner
Job** that the operator creates and watches, and that holds what the operator
does not:

| Item | Where it lives |
|---|---|
| Admin password | Secret `<dolt>-admin`, **generated by a bootstrap Job** when the `DoltCluster` is created (random, never shown to the operator), mounted into the Dolt init container and into provisioner Jobs by `secretKeyRef` |
| Provisioner identity | A ServiceAccount with `get/create/update/patch` on Secrets **in the owner's namespace**, granted by a namespaced RoleBinding to a ClusterRole the chart ships (the operator holds `bind` on it, not the rules — the same device as [§10.3](#103-rbac)). Namespace-wide Secret access for the Job's lifetime is the price of names that are only known at run time; the Job is the operator's own code and lives seconds |
| City account | `u_<8 hex of sha256(namespace/cityName)>`: stable, short, free of the characters a city name may carry. The database is `<cityName with - → _>`, suffixed with 4 hex digits if two cities on one server would collide |
| City password | Random, generated by the Job, written **into a per-replica Secret `<pool>-<ordinal>-dolt`, key `<cityName>`**, never into a Secret per city (see below) |

**What the Job does** (idempotent: every statement is re-runnable):

1. `CREATE DATABASE IF NOT EXISTS` for the city's database and for each name in
   `City.spec.dolt.databases`.
2. `CREATE USER IF NOT EXISTS '<account>'@'%' IDENTIFIED BY <password>` then
   `ALTER USER … IDENTIFIED BY <password>` (so a re-run converges on the Secret's
   value) *(tested on 2.4.1: `ALTER USER` takes effect at once, the old password is
   refused)*.
3. `GRANT ALL ON <database>.*` — **one literal grant per database, never a
   pattern, never a global privilege.** *(Tested on 2.4.1: a grant on a pattern
   such as `` `acme\_%`.* `` is stored but gives no access to `acme_rig1`; per-database
   grants make `SHOW DATABASES`, `USE` and queries see only those databases; a
   global `CREATE` lets the account create databases **and then lists every
   database on the server**, which is the opposite of isolation.)* A database
   removed from the list is `REVOKE`d.
4. Write the password into the replica's Secret, then exit 0. The operator reads
   only the Job's status.

**Why a per-replica Secret.** The supervisor Pod's volumes are fixed when the
Pod is created, so a Secret per city could not be mounted into a running
replica when a city is added. One Secret per replica, mounted whole, is a
projected directory whose files appear when a key is added (kubelet refreshes it
on its sync period) — **(unverified: the refresh delay; it is not instant)**. A
Secret *per city* would roll the replica on every new city. The pool agent
([§10.4](#104-the-pool-agent)) copies each key into the city's `.beads/.env`.

**Why a file and not the process environment.** `gc` resolves the Dolt user from
`GC_DOLT_USER` *first*, then from the scope's `.beads/config.yaml`
(`internal/doltauth/auth.go:84-89`), and the password from `GC_DOLT_PASSWORD`
first, then the scope's `.beads/.env` (`BEADS_DOLT_PASSWORD`), then
`BEADS_DOLT_PASSWORD`, then `~/.config/beads/credentials` keyed by host and port
(`internal/doltauth/auth.go:95-122`). In a supervisor that hosts several cities
a process-wide `GC_DOLT_USER`/`GC_DOLT_PASSWORD` would override every city's own
account, and the credentials file keyed by `host:port` cannot tell two accounts
on one server apart. So **the pool Pod sets neither variable**, and each city's
user is in its `.beads/config.yaml` (written at seed time, [§10.4](#104-the-pool-agent))
and its password in `<city>/.beads/.env`. Rig scopes have their own `.beads/`
directories and so need the same file: whether the agent must write one per
rig scope **is not established (U13)**.

**Rotation.** An annotation `gascity.com/rotate-dolt-credentials: "<any new
value>"` on the `City` re-runs the Job with a new password and bumps
`status.dolt.credentialsGeneration`. The Job writes the generation as a second
key (`<cityName>.generation`, not secret) that the pool agent reports in `/state`
([§10.5](#105-control-path)); the pool agent also checks, with its own login, that
the new password works and reports a boolean. What rotation costs, honestly:
`gc` reads `.beads/.env` at each resolution, so new connections from the
supervisor use the new password; **agent Pods already running keep the old value**
(the restart fingerprint hashes an allow-list of environment
variables with no `GC_DOLT_USER` or `GC_DOLT_PASSWORD` entry,
`internal/runtime/fingerprint.go:315-347`) and fail on their next *new*
connection until the provider respawns them; whether a long-lived store
connection of the supervisor reconnects with the new password is **not
established (U14)**. Rotation is therefore a maintenance action, not a routine
one, and v1alpha1 has no automatic schedule for it.

**Deleting a city.** The account is always dropped. The database is kept by
default (`deletionPolicy: Retain`, [§12.6](#126-deletion)); `Delete` drops it
after the directory is gone. A retained database keeps its `project_id`, so a
new `City` of the same name that adopts the directory (`source.existing`) finds
its store again; `gc` refuses a directory whose `project_id` does not match the
database's (`cmd/gc/dolt_project_id.go:656-671`).

### 7.3 Partitions

`servers: N` creates N Dolt StatefulSet ordinals (`<name>-0 … <name>-N-1`, each
with its own claim and its own admin account on its own privilege file; the
admin Secret is shared). **A city lives on exactly one server**, chosen when it
is provisioned (`LeastDatabases`, ties to the lowest ordinal, optionally capped
by `placement.maxDatabasesPerServer`) and recorded in `City.status.dolt.server`;
its `.beads/config.yaml` carries that server's host and port. The binding is
**sticky**: `gc` re-reads `config.yaml` on every call, but a change of database
host is "restart-only" for the supervisor's long-lived store
(`cmd/gc/beads_reload_store_guard.go:53-54`), and the data would have to be
copied. Moving a city to another server is therefore a *migration* (stop the
city, copy its databases between servers, rewrite the endpoint with
`gc rig set-endpoint` / `gc beads city use-external` — both exist,
`cmd/gc/cmd_rig_endpoint.go:103-116` — start it again), **not designed in detail
here and not in v1alpha1**. The field is there so that adding servers is
additive.

**When to partition** — a proposal, to be checked against a measure before
stage 5: connections (from the processlist, by account) sustained above 60 % of
`maxConnections`, or Dolt's CPU sustained above one core, or write latency
visible to `bd` calls. Stage 1 runs one server and records these numbers
through the metrics port.

### 7.4 Replication

**What the repository says: nothing.** There is no replication, cluster mode or
read replica anywhere in `gc`'s code, docs or `contrib/k8s`, and a Dolt
connection target has **one** host, port and socket
(`internal/beads/contract/connection.go:69-83`): neither `gc` nor `bd` has a
notion of a separate read endpoint or write endpoint (a search for `read_only`,
`replica`, `readonly` in the connection and `bd` environment code finds none
that is about a replica).

**What Dolt itself offers.** The binary documents a `cluster:` section of the
server config "for running this server in a replicated cluster" and points at its
replication page (`dolt sql-server --help`, Dolt 2.4.1, which names
`https://dolthub.com/docs/sql-reference/server/replication`); it also has remotes,
`dolt backup`, and a `remotesapi.port` that lets a server be cloned or pulled
from. **We have not read that page** (no network from here) and keep what we
remember of it out of the design: how many standbys, the promotion procedure,
what is lost on a crash, and whether a standby can serve reads are all
**(unverified, U15)**. The design depends on none of them.

**What that means for the object.** Because `gc` has one endpoint, a replica
can only be a **failover copy**, never a read-scaling copy: writes and reads go
to the primary through one Service. `replication.mode: Standby` would add, per
server, standbys, and a Service that selects the current primary by label.
Promotion would be **manual or operator-assisted, never automatic in
v1alpha1** (an automatic promotion with a possibly-alive old primary is the same
split-brain problem as [§12.4](#124-node-loss-and-the-lease), for the database).
Whether `bd` survives a failover without a restart of the supervisor is **not
established** (U14). Until stage 5 the field is accepted only as `None`.

### 7.5 What the account asks of the binary

The per-city account is the point where `gc` stops being compatible with the
reference Dolt. What the code does today with a user that is not `root`
(**G9**, reproduced by the trial with `gc start`):

| Where | Behaviour | Needed |
|---|---|---|
| Direct SQL helpers: identity and schema preflight, `ensure-project-id` (`cmd/gc/dolt_project_id.go:580-588`, `cmd/gc/dolt_sql_health.go:499-503`, `:727-729`; used on external endpoints by `cmd/gc/beads_preflight_checker.go:114,265`) | Fall back to user **`root`** when the user is empty; their only password source is the environment variable `GC_DOLT_PASSWORD`; they never read `GC_DOLT_USER` | Resolve user and password **per scope** through `internal/doltauth` like the rest |
| `gc rig set-endpoint` / `gc beads city use-external` (`cmd/gc/cmd_rig_endpoint.go:707-711`) | Fall back to `root`; password from `.beads/.env` or the credentials file, deliberately not the environment (`:667-686`) | Same |
| `gc init` with the newer transport flags (`cmd/gc/init_hosted_dolt.go:277-286`) | Records host, port and database only: **the user is never written to disk**. The plain `--dolt-host` path does write `dolt.user` (`:511-525`) | Write the user in both paths — the operator uses the plain path ([§10.4](#104-the-pool-agent)) |
| `internal/doltauth/auth.go:84-122` | Environment first, then scope file | **No change**, but the pool Pod must not set `GC_DOLT_USER`/`GC_DOLT_PASSWORD` |
| Per-pack orders and `gc dolt-cleanup --force` (`cmd/gc/cmd_dolt_cleanup.go:1175`: `DROP DATABASE` on test-prefixed names, plus a server-wide purge) | Target `city.toml [dolt].host` with the city's credentials | **Must not run against a shared Dolt.** With per-database privileges the damage is bounded to the city's own databases, and the server-wide purge needs a privilege the account does not have (**the exact privilege is not established, U16**); whether the seed can switch those orders off is **not established (U16)** |

Privileges the city account uses, beyond `SELECT/INSERT/UPDATE/DELETE` on one
database: `CREATE DATABASE IF NOT EXISTS` is issued **only when `USE <db>` fails**
(`examples/bd/assets/scripts/gc-beads-bd.sh:594`), which the provisioner
prevents by creating the databases first; `CREATE TABLE metadata` and the
`_project_id` upsert (`cmd/gc/dolt_project_id.go:656-682`) are covered by
`ALL` on the database; `information_schema.SCHEMATA` and `SHOW DATABASES`
see only the granted databases *(tested on 2.4.1)*. **What `bd`'s schema
migrations need is not established** (the `bd` source is not in the repository;
stage 1 runs them as the city account and the kind test fails if they fail, U16).

**Database names of rigs (G19).** The database of a rig is named after its issue
prefix (`defaultScopeDoltDatabase`, `cmd/gc/beads_provider_lifecycle.go:931-939`)
and `gc rig add` has no `--database` option (`cmd/gc/cmd_rig.go:239-248`). On a
Dolt shared by several cities, **two cities with a rig prefixed `api` collide on
one database `api`**. Today the only defence is that the second `bd init` finds
a database whose `project_id` does not match and `gc` refuses it. The operator's
mitigation is `City.spec.dolt.databases`: the owner lists the rig databases
(the workaround of P8 gives them unique names through `--database`), the
provisioner creates and grants them, and nothing else is reachable. The real fix
is G19.

### 7.6 Versions

Pinned together, in the image and in `DoltCluster.spec.version`:

- **Dolt ≥ 2.6.0** on both sides. `gc` requires the `dolt` *binary* at 2.6.0 or
  more for any `bd` city, external included
  (`internal/doltversion/doltversion.go:17`,
  `cmd/gc/init_provider_readiness.go:680,744-755`), and uses it against external
  servers (CREATE/USE in the beads script, the pack commands), so **the supervisor
  image carries the `dolt` client**. `bd` 1.4 refuses a *server* older than 2.6.0
  (trial, point 2). `DoltCluster` refuses `version` below 2.6.0.
- **`bd` at a version `gc` knows.** `gc` of `main` pins inventories for `bd`
  1.3.0, 1.3.2 and 1.3.4 and opens the city in single storage with 1.4.0-rc.4
  (trial, point 1). Until `gc` knows 1.4, the image pins `bd` **1.3.4**. `bd` 1.4
  sends anonymous usage statistics by default and `bd metrics off` turns them off
  (trial, point 4); whether 1.3.4 has the same switch, and where it is stored,
  is **(unverified)**: the image build runs it if it exists, and the stage-1 test
  checks that no outbound traffic leaves the Pods.
- The **Dolt server's own version** is whatever `version` says; the Pod that wrote
  this document has Dolt 2.4.1, which is *below* the minimum, so every *tested on
  2.4.1* statement in this document is repeated on 2.6.0 in the stage-1 kind test.

---

## 8. The supervisor pool

### 8.1 What `gc` does today for several cities

All of this is read from the code at `a34ec5761`; nothing was run.

| Question | What the code does |
|---|---|
| **How is a city registered?** | `$GC_HOME/cities.toml`, TOML `[[cities]] path, name`, rigs and pending requests (`internal/supervisor/config.go:289-292`, `registry.go:31-61`); a read-modify-write is guarded by a flock on `cities.toml.lock` and an atomic rename (`registry.go:341-369`); names are unique, re-registering a path is a no-op (`registry.go:130-147`). |
| **Is a registration picked up by a running supervisor?** | **Yes, without a restart.** A ticker runs a reconcile every `patrol_interval` (default 10 s) and a SIGHUP or the socket `reload` command triggers one at once (`cmd/gc/cmd_supervisor.go:1836-1874,720-732`; `internal/supervisor/config.go:160-163`). `gc register` writes the registry, makes sure a supervisor runs, asks it to reload and waits for the city to run (`cmd/gc/cmd_supervisor_city.go:465-508`). `POST /v0/city` scaffolds, registers and reloads without waiting (202, `:537-571`). (The design note's "fsnotify on cities.toml", `machine-wide-supervisor-v0.md:331-333`, does not match the code: it polls.) |
| **How are cities started?** | Bounded parallelism, **2 by default** (`GC_SUPERVISOR_BOOT_CONCURRENCY`, `cmd/gc/supervisor_boot_schedule.go:23-39`); each start is config, controller lock, bead store, formulas, session provider, image check, runtime, socket, adoption barrier, then `running` (`cmd/gc/cmd_supervisor.go:2191-2909`, phase list `cmd/gc/city_registry.go:472-479`). **One goroutine runs the reconcile loop and waits for every start of the wave**, so a slow start delays other starts, unregisters and reloads (`busy` after 5 s, `timeout` after 5 min) (`supervisor_boot_schedule.go:126-128,189-195`). A failed start has its own backoff (10 s up to 5 min, 1 h for structural failures) and panics are recovered per city (`cmd/gc/cmd_supervisor.go:1997-2010`). |
| **What says a city is up?** | `GET /v0/cities` lists `{name, path, running, status, error, phases_completed}` per city (`internal/api/supervisor.go:22-29`) and stays open with read-auth on (`huma_handlers_supervisor.go:249-256`). `running` is the per-city signal; a failed city shows `init_failed` under its **directory base name**, not its registered name (`city_registry.go:539-557`). **`/health` is not per city**: always `"ok"`, with a `startup` block describing one city, the first of an unordered list (`huma_handlers_supervisor.go:258-293`, `city_registry.go:512-517`, inferred). |
| **What does removing a city do?** | **Always destructive.** Cancel, wait `shutdown_timeout` (then up to 5× that, forced), quiesce, shut the bead provider down; sessions get a graceful two-pass stop and the tmux server is torn down (`cmd/gc/cmd_supervisor.go:1385-1457,2047-2072`, `cmd/gc/city_runtime.go:5410-5496`). We found no unregister that keeps the sessions. `gc stop` and `gc unregister` restore the registry entry if the wait fails (`cmd_supervisor_city.go:966-1003`). |
| **And SIGTERM?** | With `GC_SUPERVISOR_PRESERVE_SESSIONS_ON_SIGNAL=1` every city is stopped one after another **keeping sessions and the bead provider** (`cmd/gc/cmd_supervisor.go:449-458,1898-1935`; `city_runtime.go:5376-5379`). It is one mode for the whole process. |
| **A directory that disappears** | After **3 consecutive reconcile cycles** (about 30 s) the supervisor **unregisters a city whose directory is absent** (`staleCityDirAbsentThreshold = 3`, `cmd/gc/cmd_supervisor.go:1972,2232-2265`). A volume that is briefly unmounted loses the registration silently (G23). The pool agent re-registers from its desired list ([§10.4](#104-the-pool-agent)), which makes this self-healing but not free. |
| **Ports** | One API port per supervisor (default 8372); a city's `[api] port` is ignored (`cmd/gc/cmd_supervisor.go:2469-2473`). Managed Dolt is per city, which the pool does not use (every city has an external endpoint). |
| **Locks** | All are `flock(2)`, not pid files (`internal/platform/filelock/filelock_unix.go:13-31`). Supervisor lock: `<RuntimeDir>/supervisor.lock`, exclusive and non-blocking, one per supervisor (`cmd/gc/cmd_supervisor.go:233-256`), and **`RuntimeDir()` returns `GC_HOME` first whenever `GC_HOME` is set to anything other than `$HOME/.gc`, and only otherwise `$XDG_RUNTIME_DIR/gc`** (`UsesIsolatedGCHomeOverride`, `internal/supervisor/config.go:264-287`): setting `GC_HOME` to a volume puts the lock *and the control socket* on that volume, and `XDG_RUNTIME_DIR` is then ignored. City lock: `<city>/.gc/controller.lock`, exclusive, held for the city's whole life (`cmd/gc/controller.go:127-141`). **Their behaviour on a network filesystem, and what happens when a lock is lost, is not established (U2).** |
| **Per-city k8s provider** | The provider is *constructed* once per city (`cmd/gc/runtime_registry.go:90-91`, `providers.go:1426-1437`) but reads namespace, image, context, CPU/memory, service account, prebaked and scheduling **from the supervisor's environment** (`internal/runtime/k8s/provider.go:120-171,223-241`). Two cities in one supervisor cannot target different namespaces or images (G20). `GC_SESSION` overrides every city's provider. |
| **Several cities, one namespace** | Agent Pods are named after the session (`SanitizeName(session)`, `provider.go:283-288`; `pod.go:443`) with labels `app`, `gc-session`, `gc-agent` and **no city** (`pod.go:628-641`). A second `mayor` in the same namespace gets `ErrSessionExists` (`provider.go:287-296`). The contrib example avoids it with `session_template = "{{.City}}-{{.Agent}}"` (`contrib/k8s/example-city.toml:26`). **The listing is namespace-wide and says so** (`provider.go:1002-1011`), the adoption barrier adopts every listed session that has no bead (`cmd/gc/adoption_barrier.go:68-82`), and stop targets get no ownership filter (`cmd/gc/session_lifecycle_parallel.go:6351-6420`). **Inferred, and serious:** stopping or adopting in city A can touch city B's Pods. The archived backlog says the same in its own words: "Multiple cities sharing a namespace would conflict" (`engdocs/archive/backlogs/k8s-backlog.md:82-85`). |

**Consequence for the pool, and the line it draws.** Registering and starting
several cities in one supervisor works today. **Running them with the Kubernetes
provider in one namespace does not**, because of the last row. The pool's agent
Pods and mayor Pods are created in the pool's own namespace (a pool field is not
offered: [§6.3](#63-supervisorpool), `agentDefaults`), so **until `gc` labels Pods
with their city and scopes listing, stop and adoption by it (G3) there is one city
per replica, one replica per pool and one pool per namespace**. Replicas of one
pool share the namespace, so their cities' `mayor` Pods would collide exactly
like two cities of one supervisor; a second pool in the namespace would too.
(Stage 1 is still the new shape — pool, Dolt, mayor Pod, lease — with one replica
and one city; what G3 buys is the second.) **How stage 1 keeps these bounds
without an admission webhook** (the webhook is stage 2): the CRD schema carries
them as validation — `capacity.maxCitiesPerReplica` and `replicas` have
`maximum: 1` (a CEL rule on the CRD, removed in the release that depends on G3);
`poolRef` and `clusterRef` are name-only references, so they can only name an
object of the same namespace by construction; and **the controller refuses the
rest by condition**: a second `SupervisorPool` in a namespace gets `Ready=False`,
reason `OnlyOnePoolPerNamespace`, and creates nothing (the older one by
`creationTimestamp` wins). Stage 2's webhook only moves the same refusals to
admission time, where the user sees them before the object exists. `contrib`'s
workaround, a city name in `session_template`, only avoids the *name* clash, not
the listing, the stop or the adoption; the seed sets it anyway as a second line
of defence.

### 8.2 Why replicas are not interchangeable

A supervisor replica **carries the directories of its cities**: `city.toml`,
`.gc/` (runtime, cache), prompts, formulas, orders, hooks
(`internal/citylayout/layout.go:13-32`, `runtime.go:14-20`), edited by the mayor
and the agents. That state is not in Dolt and not reproducible from the seed.
Three ways to hold it:

| | **V1 — a volume per ordinal; cities are subdirectories** | **V2 — a volume per city** | **V3 — one shared `ReadWriteMany` volume** |
|---|---|---|---|
| Shape | StatefulSet `volumeClaimTemplates`; `/cities/<cityName>` on the ordinal's claim | A claim per city mounted into whichever replica hosts it | One RWX claim (NFS-like) mounted by every replica; moving a city is only unregister here, register there |
| Add a city | `mkdir` and seed, **no Pod change** | A new volume in a running Pod: **Kubernetes cannot do it**; the Pod spec changes and the replica is rolled, restarting all its cities (4–7 min of adoption each) | `mkdir`, no Pod change |
| Move a city | Copy its directory between replicas ([§9.4](#94-moving-a-city)); the city stops meanwhile | Re-attach: unmount and mount on another Pod — again a Pod spec change | None: just re-register |
| Exclusion of two writers | The lease ([§12.4](#124-node-loss-and-the-lease)) **plus** attach exclusion of a block volume when the storage has it | The same, per city | **Only the lease and the flock**, with no attach exclusion; `flock` on such filesystems is **unverified (U2)** |
| Replicas interchangeable? | **No** (each owns its cities' state) | No, per city | Yes — but then the registry (`GC_HOME`) must be per replica and the lease per city |

**Choice: V1.** It is the only one that adds a city without touching a running
Pod *and* keeps a second line of defence on block storage. V2 fails on the
Kubernetes limit above; V3 is the shape of the current NFS setup (P9) and is
attractive for "move for free", but it relies entirely on a lease and on `flock`
semantics we have not established. **The cost of V1**, stated so nobody finds it
later: a replica is a failure and capacity unit with its own volume, moving a
city is a copy and a restart of its sessions (stage 4), and removing a replica
means emptying it first. V3 stays listed as an alternative and a question to the
owner ([§19](#19-open-questions-and-unverified-points), Q8).

### 8.3 The replica's volume

One claim per ordinal, two `subPath`s of it, and two emptyDirs:

| Mount | subPath | Content |
|---|---|---|
| `/cities` | `cities/` | `/cities/<cityName>` per city (the mount path fixes the directory base name, which is the city's default name) |
| `/gc-user/.gc` (= `$HOME/.gc`, the default `GC_HOME`) | `gc-home/` | the registry `cities.toml`, `supervisor.toml`, `secrets.env` |
| `/gc-user` (`HOME`) | *emptyDir* | the rest of the supervisor user's home (nothing in it is kept) |
| `/run/gc` (`XDG_RUNTIME_DIR`) | *emptyDir* | the supervisor lock and its control socket |

**`GC_HOME` is deliberately not set.** `RuntimeDir()` ignores `XDG_RUNTIME_DIR` as soon
as `GC_HOME` differs from `$HOME/.gc` (`internal/supervisor/config.go:264-287`), so
`GC_HOME=/some/volume` would put the supervisor lock and its Unix socket on the
volume. The operator instead **sets `HOME=/gc-user`** (an emptyDir) and mounts the
volume's `gc-home/` at `/gc-user/.gc`, which *is* the default home, so
`UsesIsolatedGCHomeOverride()` is false and `XDG_RUNTIME_DIR=/run/gc` applies.
The registry (`RegistryPath()` is `DefaultHome()/cities.toml`) stays on the volume;
the lock and socket stay on an emptyDir. Why: a Unix socket belongs on a local
filesystem, and **the supervisor lock then lives in the Pod, so it excludes
nothing across Pods**. The cross-Pod exclusion is the lease; the per-city
`.gc/controller.lock` is on the volume and protects each city's directory wherever
`flock` works (U2). (`supervisorSocketPathCandidates` also lists the socket path
under the default home as a second candidate, `cmd/gc/cmd_supervisor.go:289-299`;
it is the volume path and stays unused.) If `HOME` cannot be changed for an image,
the fallback is the other way round: `GC_HOME` on the volume, and lock and socket
**on the volume** too, which makes the supervisor lock a second cross-Pod
exclusion *if* `flock` works there, and puts a socket on a possibly network
filesystem; that is then part of U2.

### 8.4 Capacity

The supervisor's memory grows with the number of concurrent sessions (P5), with
no explanation in the code we can offer; a supervisor idling with one empty city
held about 130 MB in the trial. We therefore **make the limit a first-class
field** (`supervisor.resources`) and plan on **sessions**, not cities: the
ceiling is `capacity.maxSessionsPerReplica` against the sum of the cities'
`sessionWeight`. The pool agent reads the container's own `memory.current` and
`memory.max` and its last OOM kill from the kubelet status and reports them; the
operator sets a condition and does nothing more (no eviction). What the memory
of a *city* is, as opposed to its sessions, is **not established**. Because one
supervisor bug or one OOM takes down every city on it
(`machine-wide-supervisor-v0.md:443-452`), `maxCitiesPerReplica` is a blast-radius
choice as much as a capacity one. With the mayor in its own Pod (§11) the
largest memory consumer measured in P5 (the mayor's session) is no longer in this
limit.

### 8.5 Adding and removing a replica

- **Add.** Raise `replicas`, or let `autoscale` do it. The StatefulSet creates
  the next ordinal and its claim; the new replica is a placement candidate once
  it is Ready ([§9](#9-placement)). It is empty, so nothing restarts.
- **Remove.** Lowering `replicas` is **refused** (condition `ScaleDownBlocked`
  with the names of the cities still there) while the highest ordinal hosts a
  city. To vacate it the owner moves each city away ([§9.4](#94-moving-a-city)),
  then lowers the count. The StatefulSet deletes the Pod but **keeps the claim**
  (`storage.reclaimPolicy: Retain` default); a later scale-up reuses it, so a
  retained replica must be emptied of stale city directories first (the pool
  agent renames a directory it was not asked to host to `<city>.orphan-<date>`
  rather than registering it).
- **Update.** `spec.image` or `supervisor` changes roll one ordinal at a time
  (StatefulSet order). A replica restarts **all** its cities, so the blast radius
  of an update is the capacity of one replica. A replica reports Ready when
  every city it was asked to host has reached a final state, running or
  `init_failed` (a failed city is reported on its own `City`, it does not block
  the rollout) ([§10.2](#102-probes--and-what-they-are-wired-to)).

---

## 9. Placement

### 9.1 The default rule

The operator places a `City` on a replica of its pool. **The rule, first
version:** among the replicas that are Ready, not draining and not at a ceiling
(`usedCities < maxCitiesPerReplica` and `usedWeight + sessionWeight ≤
maxSessionsPerReplica`), take the one with the **fewest cities**, break ties by
the **lowest summed weight**, then by the **lowest ordinal**. `placement.replica`
pins it. The choice is written to `City.status.placement` (`reason:
LeastCities` or `Pinned`) **before** anything is created for the city, and is
**sticky**: no later change of load ever moves a city.

There is **one pool per owner** and the owner is the namespace ([§14](#14-owners-and-security)):
the cities of one person never land on a replica of another, because a `City`
can only reference a pool of its own namespace (name-only references). Two owners who want
to share supervisors are not supported in v1alpha1: the isolation inside one
supervisor is that of `machine-wide-supervisor-v0.md:397-422`, i.e. none.

### 9.2 What the operator observes, and what it writes

From each pool agent's `/state` ([§10.5](#105-control-path)), every 30 s: the
replica's desired, registered and running cities, a per-city
final-or-starting flag, memory against limit, the last OOM, the lease holder and
its renewal, and the credentials checks. From Kubernetes: Pod readiness and
node. **Not observed in stage 1:** the number of running sessions per city (the
API route that counts them is **not established**), so the first rule uses the
*declared* weights only; measured sessions join the rule once a count is
available (G12 asks for it as a metric).

Written: `City.status.placement{pool, replica, podName, since, reason}`,
conditions `Placed` / `Registered` / `CityOpen`, and on the pool
`status.replicas[].used`.

### 9.3 When no replica has room

The `City` stays `Pending`, with `Placed=False`, reason `NoCapacity`, a message
that names both ceilings and the fix (raise `replicas` or `capacity`), and an
Event. If `autoscale.enabled` and `replicas < maxReplicas` the operator raises
`replicas` by one and the `City` waits (`WaitingForReplica`) until the new
replica is Ready; at `maxReplicas` it stays `NoCapacity` and is retried whenever
the pool changes. **A placed city is never evicted to make room.** Until G3,
`maxCitiesPerReplica` is `1`, so in stage 1 "no room" means "all replicas hold a
city" and autoscale is the way to a second city **only after** the agent
namespace limit of [§8.1](#81-what-gc-does-today-for-several-cities) is lifted:
the schema bound (stage 1) and the webhook (stage 2) reject `replicas > 1` until then.

### 9.4 Moving a city

A move is requested by changing `City.spec.placement.replica` (or by the owner
draining a replica to remove it, [§8.5](#85-adding-and-removing-a-replica)).
**It stops the city's sessions** — unregistering in `gc` is destructive
([§8.1](#81-what-gc-does-today-for-several-cities)) — and that is the cost to
weigh before asking. Steps, driven by the operator through `status` and executed
by the two pool agents:

1. The operator sets `phase: Moving` and `status.placement.target`.
2. **Source agent:** `gc unregister` the city (wait for the stop), flush, mark
   the directory read-only for transfer. The mayor's Pod is deleted by the
   stop; its volume `<city>-mayor-home` is **per city, not per replica**, so it
   survives and the conversation resumes on the target (subject to G21).
3. **Transfer.** The source agent serves the directory as a tar stream on its
   Pod IP, the target agent pulls it with a pool-wide transfer token (a Secret
   generated by the bootstrap Job, mounted in every replica), checks a checksum
   and extracts it to `/cities/<cityName>`. Admitted by the pool's own
   `NetworkPolicy` only.
4. **Credentials.** The provisioner Job is re-run with the target replica: the
   password key moves from `<pool>-<src>-dolt` to `<pool>-<dst>-dolt` (the
   account is unchanged; the Dolt database is **not** moved or copied — it is
   not on the volume).
5. **Target agent:** write `.beads/.env`, `gc register`, wait for `running`.
   The operator then sets `status.placement.replica = target`.
6. **Source agent:** rename the old directory to `<cityName>.moved-<date>` and
   keep it for `moveRetention` (default 24 h) before deleting it.

Any failure before step 5 aborts: the source agent re-registers the city from its
untouched directory, the `City` goes `Degraded` with reason `MoveFailed`, and the
Dolt side has not changed. **The size of a city directory is not established
(U17)**; if it is large, transfer time is the downtime.

---
## 10. What reconciliation creates and watches

### 10.1 The supervisor Pod

A StatefulSet of `replicas` (not a Deployment: stable identity and a claim per
ordinal; the controller never starts `-n` elsewhere until the old Pod is
confirmed gone, and the lease adds a second guard, [§12.4](#124-node-loss-and-the-lease)).
Per Pod:

| Part | Content |
|---|---|
| init container `install` | Copies the `pool-agent` binary from the operator's agent image into an emptyDir (`/opt/gascity`), so the owner's `gc` image needs no rebuild |
| container `gc` | `tini` as PID 1 (it reaps the `bd`/`dolt`/`git` children that reparent to `gc`; rationale in `Dockerfile.controller:52-61`) → **`pool-agent run -- gc supervisor run`**. The agent is the supervisor's parent: it takes the lease first, starts `gc`, renews, and **kills `gc` if the lease is lost** ([§12.4](#124-node-loss-and-the-lease)); if `gc` exits, the agent exits and the kubelet restarts the container (this replaces the 10 s shell wrapper of P10) |
| volumes | the ordinal's claim (§8.3), the `-cities` ConfigMap, the per-replica `-dolt` Secret, the pool's `secretMounts`, emptyDirs for `/gc-user` and `/run/gc` |
| probes | §10.2 |

`gc supervisor run`, **not** `gc start --foreground`: the latter is the legacy
standalone controller (`cmd_start.go:459,562`) and serves **no API**, as the trial
confirmed (trial, point 6; `Dockerfile.controller:67-75` still ends in it, G15).
Environment set by the operator:

| Variable | Value | Why |
|---|---|---|
| `HOME` | `/gc-user` (emptyDir), with the volume's `gc-home/` mounted at `/gc-user/.gc` | the default `GC_HOME` is `$HOME/.gc` (registry, `supervisor.toml`, `secrets.env`: `internal/supervisor/config.go:216-253`, `cmd_supervisor_lifecycle.go:1923`) |
| `GC_HOME` | **not set** | setting it to a volume moves the supervisor lock and socket onto that volume and makes `XDG_RUNTIME_DIR` void (`config.go:264-287`, [§8.3](#83-the-replicas-volume)) |
| `XDG_RUNTIME_DIR` | `/run/gc` (emptyDir) | the supervisor lock and control socket stay local |
| `GC_SUPERVISOR_PRESERVE_SESSIONS_ON_SIGNAL` | `1` | SIGTERM stops the supervisor and keeps sessions and the bead provider (`cmd_supervisor.go:325,449-458`); the next supervisor adopts them |
| `GC_K8S_NAMESPACE`, `GC_K8S_IMAGE`, `GC_K8S_SERVICE_ACCOUNT`, `GC_K8S_PREBAKED`, `GC_K8S_{CPU,MEM}_{REQUEST,LIMIT}`, `GC_K8S_PRIORITY_CLASS_NAME`, `GC_K8S_NODE_SELECTOR`, `GC_K8S_TOLERATIONS`, `GC_K8S_AFFINITY`, `GC_K8S_RUN_AS_*`, `GC_K8S_FS_GROUP` | from `spec.agentDefaults` | provider settings (`provider.go:62-65,90-161,223-241`; `config.go:2026-2065`). The environment overrides TOML, so the pool is authoritative for where and how agent and mayor Pods run |
| `GC_SUPERVISOR_BOOT_CONCURRENCY` | pass-through only if the owner sets it | default 2 (`supervisor_boot_schedule.go:23-39`) |
| `GC_DOLT_USER`, `GC_DOLT_PASSWORD`, `GC_DOLT_HOST`, `GC_DOLT_PORT` | **never set** | they would override every city's own endpoint and account ([§7.2](#72-databases-and-accounts-per-city)); each city carries its own in `.beads/` |
| `GC_SESSION` | *not set* | it would override every city's provider (`cmd_supervisor.go:3181-3190`) |
| `GC_DISABLE_USAGE_METRICS` | pass-through only if the owner sets it | |

### 10.2 Probes — and what they are wired to

Everything below uses the stock binary and the pool agent. `curl` is in the base
image (`Dockerfile.base:62,162`). The API listens on the loopback by default
(`internal/supervisor/config.go:147-150`), so probes that need it are `exec`
probes; a non-loopback bind turns the API read-only unless `allow_mutations` is
set (`cmd_supervisor.go:1665-1672`) and the operator does not need one ([§10.5](#105-control-path)).

| Probe | Against | Meaning | Why this signal |
|---|---|---|---|
| **startup** | `exec curl -f 127.0.0.1:8372/health` | The supervisor's HTTP listener is up | `/health` is registered at supervisor scope (`huma_handlers_supervisor.go:210`) and answers `"ok"` unconditionally (`:285`), long before any city opens; its job is only to hold liveness back until the process listens |
| **readiness** | `httpGet` the pool agent `/ready` (pod port) | **Every city the replica was asked to host has reached a final state: `running`, or `init_failed`** | The agent reads `GET /v0/cities` (`internal/api/supervisor.go:22-29`; `running`, `status`) on the loopback. `/health`'s `startup` block describes one city only (`huma_handlers_supervisor.go:50,267`) and the per-city `/v0/city/<name>/health` is a constant `"ok"` once it exists (`handler_status.go:1457-1465`), so neither is used. A failed city does **not** hold the Pod unready, otherwise one broken city would block every rolling update of its replica; it is reported on its own `City` (`CityOpen=False`) |
| **liveness** | `exec curl -f 127.0.0.1:8372/health`, `failureThreshold` × period ≈ 3 min | The supervisor process still answers | Independent of Dolt and of every city's state: a closed city must not restart the supervisor, because a start-up legitimately takes 12 min and because, with Dolt down, the supervisor retries by itself. Losing the lease is handled by the agent, not by a probe |

**Start-up budget.** `supervisor.startupBudget` is an operator-side timer
(default 30 min; P2 measured 3.5–12 min **for one city**; the boot concurrency is
2, so a replica with several cities takes longer). While a `City` is not
`CityOpen` once the budget has elapsed since its placement or the Pod start, the
operator sets `Degraded` reason `StartupTimeout` on the **City** and emits an
Event. Nothing is restarted: a city stuck in `adopting_sessions` needs a
decision, and restarting would repeat the 4–7 min adoption for every city on the
replica. The agent can say *which* phase a city is in from `/v0/cities`
(`phases_completed`, names only until G16).

**Dolt.** The operator opens a plain **TCP connection** to the Dolt Service every
30 s and sets `StoreReachable` on the `DoltCluster` and on each `City` it hosts.
It does not authenticate: a login needs a password and the operator never reads
one. A TCP connect proves the port answers (the P1 case) and nothing more. The
**pool agent adds what the operator cannot**: it logs in with each city's own
account (it holds the file) and reports `credentialsOK` per city in `/state`;
the operator surfaces it as `StoreReachable` reason `CredentialsRejected`. Neither
check **ever** restarts the supervisor or changes `Ready`; they set a condition and
emit an Event. Making the binary report store health itself is G1: today the per-city `/health`
is constant and `/status` surfaces a store failure only as `partial_errors`
inside a 200 body (`handler_status.go:562-571`), from a scan cached for 3 min
(`store_health.go:14-17`).

*Why not `/readiness`?* `/v0/readiness` describes the readiness of **providers**
(`handler_provider_readiness.go`), not of the city.

### 10.3 RBAC

The ServiceAccounts, all namespaced. Their rules are ClusterRoles the
chart ships, attached by namespaced RoleBindings the operator creates, so
the *grants* are namespace-local and the operator **never holds the rules** (the
`bind` device below).

| ServiceAccount | Rules | Used by |
|---|---|---|
| `<pool>-supervisor` | `pods`: `get, list, create, delete`; `pods/exec`: `create`; `leases`: `get, update` in the namespace; `configmaps`: `get, list, watch` in the namespace (its own desired-state map and seed `configMap` sources); nothing on Secrets (the kubelet mounts them) | the supervisor Pod |
| `<pool>-agent` | **none**, and `automountServiceAccountToken: false` **set on the ServiceAccount itself**, so the Pods the provider builds do not mount a token (the provider never disables it, `pod.go:645`) | agent Pods and the mayor Pod |
| `<dolt>-provisioner` | `secrets`: `get, create, update, patch` in the namespace | provisioner and bootstrap Jobs ([§7.2](#72-databases-and-accounts-per-city)) |
| `<dolt>` | none | the Dolt Pods |
| operator | below | the controller |

The supervisor's rules start from `contrib/k8s/controller-rbac.yaml` and are
**narrowed to what the provider calls**: the only API calls in
`internal/runtime/k8s` are pods create, get, delete and list, and `pods/exec`
create (`exec.go:36-75`), plus a `kubectl exec -it` for attach
(`provider.go:733-750`). `watch`, `update`, `patch`, `pods/log` and `configmaps`
exist in the contrib manifest for older scripts. The kind test of stage 1 runs a
whole city under exactly these rules; **whether `gc` inside an agent Pod needs a
service-account token is not established (U4)** (`contrib/k8s/rbac.yaml:16-21`
says agents need none).

**The operator's own ClusterRole.** Kubernetes RBAC cannot express some of what a
first draft wants, so the real rules are:

- The three CRDs and their `status`/`finalizers`: all verbs.
- StatefulSets, Services, PVCs, ServiceAccounts, RoleBindings, NetworkPolicies,
  ConfigMaps, Jobs, CronJobs, Leases: create/get/list/watch/update/patch/delete.
  VolumeSnapshots when backups are on.
- **No `Role` verbs for pod or secret permissions, no `pods/exec`.** RBAC's
  escalation rule would force the operator to hold every permission of any
  Role it creates. Instead the **chart ships ClusterRoles**
  (`gascity-supervisor`, `gascity-provisioner`) and the operator is granted
  **`bind`** on `clusterroles`, restricted by `resourceNames` to exactly those, and
  creates namespaced **RoleBindings**. The operator holds `leases` itself.
- **Secrets: no verb for the operator, and that is a commitment, not a boundary.**
  The operator's ClusterRole has no `secrets` rule, its code creates no Secret and
  reads none: the bootstrap Job generates the admin Secret, the provisioner Job writes
  the per-replica Secrets. (Revision 1 granted `create` plus `get/update/delete` by
  name for a write-auth key; with no operator-held key that is gone.) **But the
  operator can create a Job or a StatefulSet that runs under `<dolt>-provisioner`,
  and it holds `bind` on `gascity-provisioner`; in Kubernetes the right to create a
  Pod with a ServiceAccount is that ServiceAccount's rights.** A compromised
  operator can therefore read every Secret of the namespaces it manages. What we
  guarantee is that *the operator's own code* never reads a Secret value, so no
  Secret can leak through its logs, Events or `status`; what bounds the damage of a
  compromise is the deployment choice of [§14](#14-owners-and-security)
  (`--watch-namespace`, one operator per tenant), not RBAC.
- **Pods.** `get/list/watch/delete` on Pods (agent-Pod sweep, [§12.5](#125-cleaning-up-terminated-agent-pods);
  force deletion of a supervisor Pod, [§12.4](#124-node-loss-and-the-lease)); `get/list/watch` on
  Nodes (node loss) and on PersistentVolumes and StorageClasses (**to refuse
  node-local volumes**, [§12.4](#124-node-loss-and-the-lease)).
- **Scope.** A ClusterRole bound by a ClusterRoleBinding applies to **every
  namespace**; RBAC cannot say "namespaces that hold a `City`". Choose per
  deployment: (i) cluster-wide (default, widest blast radius), or (ii)
  `--watch-namespace` with a namespaced RoleBinding per watched namespace,
  created by the cluster administrator. Multi-owner clusters use (ii) ([§14](#14-owners-and-security)).

### 10.4 The pool agent

A small Go binary, built and released with the operator (not part of `gc`),
running inside the supervisor Pod as the parent of `gc supervisor run`. It is
**workload-side**: it may hold what the workload holds (the replica's Dolt
Secret, the `gc` CLI); the operator never enters the Pod. Its duties:

1. **Lease** — [§12.4](#124-node-loss-and-the-lease).
2. **Desired state.** It reads a ConfigMap `<pool>-<n>-cities` (a volume, live)
   that the operator writes: for each city placed on this replica, its name, seed
   source, Dolt endpoint (host, port, database, user, extra databases), the
   settings of the seed overlay and a generation. **No secret in it.**
3. **Seed**, once per city, when `/cities/<cityName>/city.toml` is absent:
   `git` (shallow clone, credentials from a file under `/secrets/<name>`, which
   must be in the pool's `secretMounts`), `configMap` (read by `get` through the
   API), or `existing{}` (adopt, and check `city.toml` is there). It reads the
   workspace name from **both** `.gc/site.toml` (the site-bound name, which `gc`
   prefers, `cmd/gc/cmd_register.go:27-31`) and `city.toml` (the legacy field; `gc`
   warns that it is deprecated, `internal/config/site_binding.go:20,85`) — this
   matters most for `existing{}`, whose directory may already carry either: if one
   is set and differs from
   `spec.cityName` the `City` goes `Failed` (`CityNameMismatch`) instead of
   probing a name that cannot match.
4. **Seed overlay** (the only time the operator writes configuration):
   `[session] provider = "k8s"` and `session_template = "{{.City}}-{{.Agent}}"`
   (the contrib example's second line of defence, [§8.1](#81-what-gc-does-today-for-several-cities));
   the city's `agents.secretEnv`/`secretMounts` into `[session.k8s]`; a named
   session for the mayor with `mode = "always"` if the city has none;
   the Dolt endpoint and **user** into `.beads/config.yaml`, and the database
   into `.beads/metadata.json`. Which `gc`/`bd` sequence produces that on a
   seeded directory without interaction (`gc init --dolt-host … --dolt-user …`
   for a new city, `gc beads city use-external` or `bd init --server --external`
   plus `gc rig add --adopt` for an existing one) **is not established (U1,
   G14)**; stage 1 must prove one and the kind test names it.
5. **Credentials.** For each city it copies the key `<cityName>` of the replica's
   `-dolt` Secret into `<city>/.beads/.env` (`BEADS_DOLT_PASSWORD=…`, mode 0600,
   atomic rename) whenever it changes. The two files it writes after the seed
   (`.beads/.env` and, on a rebind, the endpoint) are **the only edits to a
   city directory the operator's code makes after seeding**; neither is
   configuration the mayor or agents own.
6. **Register.** For each city of the desired list that is not registered:
   `gc register /cities/<cityName> --name <cityName>`, which writes the registry,
   asks the **running** supervisor to reload and waits for the city to run
   (`cmd_supervisor_city.go:465-508`). For each registered city that is **no longer**
   in the list: `gc unregister` (destructive, [§8.1](#81-what-gc-does-today-for-several-cities)) —
   **but only on a list whose generation is strictly newer than the last one the
   agent applied, and never on an empty list**: the projected ConfigMap refreshes
   slowly and can be stale or momentarily empty, and an unregister stops the city's
   sessions. The operator asks for a removal by bumping the generation with the city
   gone (and, for a move or a deletion, by the explicit step of §9.4 / §12.6);
   a directory under `/cities` that no list names is renamed `<name>.orphan-<date>`,
   never registered. The agent reconciles every 30 s, which also repairs a
   registration the supervisor dropped after a missing directory (G23).
   It always starts `gc supervisor run` **first, with whatever registry is on the
   volume**, then registers hot: the registry file format is `gc`'s and the agent
   does not write it.
7. **Wake and note** — [§11.4](#114-waking-the-mayor-and-the-resume-note).
8. **Report** — [§10.5](#105-control-path).
9. **Never:** create or stop agent Pods, call the supervisor's API from outside
   the Pod, write anywhere but `/cities`, the registry under `$HOME/.gc` (through
   `gc`), its own state under `$HOME/.gc/pool-agent`, and the two files above.

### 10.5 Control path

**No non-loopback API, no write-auth, no operator credentials for `gc`.** In
revision 1 the operator woke the mayor and delivered the note through the
supervisor's API, which needed a non-loopback bind, `allow_mutations`, a
write-auth verify key and signed grants, and which turned the in-Pod `gc` client
away with a 401 (`internal/api/writeauth.go:16-27`, G17). Neither need survives:
the mayor is no longer in the Pod, and the pool agent's mutations are loopback
calls, which need no grant on a loopback bind. So **G17 falls** and the API plane
stays closed in stages 1–3.

The operator learns what it needs from the agent's `GET /state` and
`GET /ready` (HTTP on the Pod IP, a fixed port, read-only, admitted by the
pool's `NetworkPolicy` from the operator's namespace only):

```json
{ "replica": 0, "podUID": "…", "gcVersion": "v1.6.0",
  "lease": {"holder": "…", "renewedAt": "…"},
  "memory": {"current": 3221225472, "limit": 8589934592, "lastOOM": null},
  "cities": [ {"name": "example-city", "desired": true, "registered": true,
               "status": "running", "phasesCompleted": ["loading_config", "…"],
               "credentialsOK": true, "credentialsGeneration": 2,
               "mayor": {"session": "mayor", "state": "awake"},
               "noteDeliveredAt": "…"} ] }
```

It carries names, counts, timestamps and booleans — **no secret, no response
body from `gc`, Dolt or git, no transcript.** It exists so the operator needs no
credential for `gc` at all. The one remaining piece of the old path is *the mayor
reaching the city*, which is [§11.3](#113-how-the-mayor-talks-to-the-city) and is
the part that does need `gc` changes.

---

## 11. The mayor

### 11.1 The model

The mayor is **a session `gc` creates through its own session provider, in a Pod
of its own, with a persistent home volume.** The operator does not create the
Pod. Reasons:

- `[[named_session]] mode = "always"` already makes the controller keep it:
  `ComputeAwakeSet` adds `named-always` to the desired set on every reconcile
  (`cmd/gc/compute_awake_set.go:326-339`) and the reconciler recreates a dead
  one (`cmd/gc/session_reconcile.go:122-126,161-171`); the `--resume` comes from
  the agent provider's resume command (`session_lifecycle_parallel.go:1878-1882`).
  None of it is specific to tmux. **A Pod the operator created itself would sit
  beside a session the controller also wants, and the controller would very
  likely start a second mayor (not established, but the code gives it no reason
  not to).**
- The provider already builds the environment, projects the Dolt endpoint and
  the Secrets, stages the workspace and sets the remote-stage marker
  (`pod.go:366-395,563-572,833-846`, `provider.go:1625,1667`).
- It leaves one waking mechanism, not two.

What the operator does for the mayor is therefore small: **create the claim**
`<city>-mayor-home` (`City.spec.mayor.storage`, `ReadWriteOnce`), name it in the
seed overlay, and keep it ([§12.6](#126-deletion)). What it buys over revision 1's
`Local` mayor: the mayor's memory is no longer in the supervisor's limit (P5), a
supervisor restart does not restart the mayor (sessions are preserved on a
graceful stop), and a mayor OOM does not take the supervisor down.

### 11.2 What the provider does today

Read from `internal/runtime/k8s` at `a34ec5761`; nothing was run.

| Question | Today |
|---|---|
| Volumes of a session Pod | `ws`, an emptyDir at `/workspace` (not for prebaked images); read-only Secret volumes (default `claude-credentials`); a `city` emptyDir when the city path differs from the work dir; an init container `stage` (`pod.go:579-620,680-698`). `RestartPolicy: Never`, image always pulled (`:646-650`) |
| Home and conversation | `CLAUDE_CONFIG_DIR=/home/gcagent/.claude`, on **no volume** (`pod.go:869`, `hostenv.go:68-73`). Transcripts are `$CLAUDE_CONFIG_DIR/projects/<slug>/<id>.jsonl` (`internal/worker/transcript/discovery.go:199-209`, `internal/sessionlog/reader.go:657-675`) |
| Is there a knob for a PVC? | **No.** No PVC, existing claim, per-session volume or home mount; the only extra mount is the read-only Secrets (`secret_mounts`) (`internal/config/config.go:2030-2067`, `provider.go:88-161`) |
| Staging | The supervisor streams the city as tar through `pods/exec` into every **new** Pod and runs `gc init --from` there; nothing is copied back (`staging.go:28-91`, `provider.go:1314-1360`) |
| Pod restart | `Start` on an existing session deletes and recreates a Pod that is not alive (`provider.go:288-334`): **always a new Pod**; `/home/gcagent/.claude`, `/workspace` and tmux scrollback are lost |
| Resume | The key is `session_key` on the session bead (in Dolt); Claude runs with `--session-id`, then `--resume <key>` (`internal/worker/builtin/profiles.go:268-276`). **Before each start the supervisor looks for the transcript on its own disk**, using its own work dir; for a Pod session it reads "absent", **clears `session_key`** and starts a fresh conversation (`cmd/gc/session_lifecycle_parallel.go:1499-1527`, `reconcile_effect_launch.go:157-159`). A persistent home in the Pod would not fix this (G21) |
| Routing | `provider = "k8s"` for the whole city, or `"hybrid"` with a single substring `remote_match` (`providers.go:1409-1424`) |
| Adoption | After a supervisor restart: list running Pods, make sure each has a session bead, stamp identity values into the Pod's tmux environment (`adoption_barrier.go:42-120,330-350`) |

So the mayor Pod needs, **in `gc`**: a persistent volume for a session (**G13**:
a claim, by a name template, mounted as the home of sessions marked persistent) and
the resume probe made aware of remote runtimes (**G21**: a runtime whose
transcripts are not on the supervisor's disk is "not probeable", not "absent").
Without them the mayor still runs in its own Pod, but starts a **fresh
conversation at every Pod death** — a degraded mode the kind test records and the
report names, not a silent one.

### 11.3 How the mayor talks to the city

This is where a separate mayor stops being free. Two paths exist, and the first
stage must find out which one holds.

**Path A — a staged Pod, like every agent (nothing new on the wire).** The Pod
has a copy of the city, `bd` talks to Dolt directly with the city's account
(`pod.go:366-395`; `bd` never goes through the API, `bd_env.go:558-643,769-798`),
`gc prime` and `gc hook` render from the copy. **But on a city with split
storage the staged Pod refuses `mail`, `nudges`, `sessions`, `orders` and
`workflows` "until worker-site transport (CN-2) exists"**
(`cmd/gc/remote_stage.go:128-142`, `storage_boot.go:487-510`), and no supervisor
API URL reaches the Pod (`GC_SUPERVISOR_URL` is set only for pack commands,
`cmd_commands.go:500-518`). The mayor's prompt uses all of `gc bd`, `gc status`,
the whole `gc mail` family, `rig add`, `agent add`, `sling`, `session peek` and
`handoff` (`cmd/gc/prompts/mayor.md:22-63`). On **unified storage** the refusal
does not apply; whether the rest then works from a Pod, and whether a unified
city can still be created (`gc init` writes a "born-split" city by default since
`1f0c10495`), **is not established (U18)**.

**Path B — a remote context to the supervisor's API.** The server has what the
mayor needs: bead create/update/close, mail send/reply, sling, session wake and
submit (`supervisor_city_routes.go:223-266,364,408-471`). The **client** is the
gap. Which `gc` commands accept a remote city today, and which the mayor needs
(`cmd/gc/remote_client.go`, `cmd/gc/main.go:694-703`):

| Command the mayor uses | Remote today |
|---|---|
| `gc sling` (2 arguments, inline text, `--stdin`, `-f`, `--on`) | **yes** (`sling_remote.go:30-43,129-155`) |
| `gc session peek`, `gc session list`, `gc beads list/show` (not `gc bd`), `gc mail peek`, `gc events`, `gc rig add` | **yes** (`cmd_session.go:1040,2860`, `cmd_beads.go:158,304`, `cmd_mail.go:2597`, `cmd_events.go:379`, `cmd_rig.go:149`) |
| `gc bd …` | **no** (`cmd_bd.go:1108`) |
| `gc status` | **no** (`cmd_citystatus.go:172`) |
| `gc mail inbox/send/read/reply/check/count…` | **no** (`cmd_mail.go:569,2170,3100`) |
| `gc handoff`, `gc agent add`, `gc rig list` | **no** (`cmd_handoff.go:296`, `cmd_agent.go:691`, `cmd_rig.go:718`) |
| `gc session wake/submit/new/kill/attach`, `gc nudge` | **no** (`cmd_session.go:193,1851,3015,3359,3627`, `cmd_session_wake.go:97`) |
| `gc prime`, `gc hook` (the agent's own start-up hooks) | **no** (`cmd_prime.go:341`, `cmd_hook.go:372`) |

Of what the mayor's prompt names, **only `sling`, `session peek` and `rig add`
work remotely**. The rest is G11 (`cmd/gc/remote_target.go:135-137`, "remote
support is being enabled incrementally"). The transport needs more than commands:

- the client **refuses `http` to anything but a loopback host**, with no override
  (`internal/clientcontext/clientcontext.go:227-230`): the supervisor serves
  plain HTTP only (`cmd_supervisor.go:1751`, `config.go:40-70`). So a **TLS
  terminating sidecar** in the supervisor Pod, with a cluster-internal CA (from
  cert-manager when present, else generated by a bootstrap Job), and `ca_file`
  in the mayor's context (G24 asks whether upstream would rather take a
  documented in-cluster-trust option than have every deployment build this);
- a non-loopback bind with `allow_mutations` and a **write-auth verify key**
  (`cmd_supervisor.go:1665-1693`); `allowed_hosts` must name the Service or the
  server answers 421 (`internal/api/supervisor.go:293-300`);
- a context in `$GC_HOME/contexts.toml` with a `grant_command` that runs
  `gc-write-mint` (`clientcontext.go:37-58`, `cmd/gc-write-mint/main.go`), whose
  private key is a Secret mounted in the mayor Pod. A grant is single-use, bound
  to one request, valid at most 2 minutes (+30 s skew) and **scoped to a city,
  not to an action** (`internal/api/writeauth.go:61-64,67-116`; **limiting to
  actions on the server is not established**, only a custom minter could filter).
  The verify keys are a supervisor-wide list (`kid:pubkey,…`,
  `writeauth.go:319-347`) and **binding a key to one city is not established**:
  within a pool, holding the mayor's key means being able to write to every city
  of that supervisor. That is acceptable only because a pool has one owner (§14);
- read-auth stays **off**: `gc` mints no read grant, so enabling it breaks the
  mayor's remote reads (`internal/api/readauth.go:35-38`);
- the mayor's process must set **no `GC_CITY*`** variable: a remote selector with
  a local one is a hard error (`remote_target.go:223-226`).

Because `gc prime` and `gc hook` are refused remotely, Path B is in practice **A
plus B**: the staged copy renders the prompt and runs `bd`, the remote context
carries the mutations the supervisor must own.

**Choice for stage 1.** Start with **A on unified storage if it can be created
(U18)** and have the *mayor smoke test* run every command of the table above
from the mayor Pod, one by one, recording pass or fail. That test decides:
everything that fails on A is a command G11 must make remote (and Path B's
transport then enters stage 1), or a fix upstream (CN-2). The doc does not
pretend to know the result. Path B's TLS, write-auth and `Service` are designed
here and **cost a stage of their own** (§17, stage 4) if A is enough for the
mayor.

### 11.4 Waking the mayor and the resume note

1. The **controller** wakes and keeps a `mode = "always"` session, including after
   a restart; the trial of `main` with local sessions had the mayor open and woken
   within 22 s of the supervisor starting (trial, point 5). **That is the P4
   fix; whether it holds with sessions in Pods is not established (U6, G7)** and
   is the first thing stage 1 tests.
2. The **fallback**, in the pool agent: if, once the city is open and after two
   patrol intervals, the mayor session is not awake, the agent runs
   `gc --city /cities/<cityName> session wake <session>` on the loopback, **once
   per supervisor start**. The route refuses "wake-will-not-start" cases
   (`supervisor_city_routes.go:466-471`: "the API never starts the runtime
   itself"); the agent reports the refusal as `MayorAwake=False` with a reason,
   never retries in a loop.
3. The **note** (`resumeNote`) is delivered by `gc session submit` on the loopback,
   **once per supervisor start**. The CLI error of P7 is fixed on `main`; the
   agent treats "delivered, busy state not observed" as delivered. It keeps a
   marker under `$HOME/.gc/pool-agent/` with the supervisor's start time, so a
   crash of the *agent* between delivery and marker can deliver twice
   (at-least-once, stated to the mayor's author in the default note).
4. It reports `mayor.state` and `noteDeliveredAt`; the operator copies them to
   `City.status.mayor`.

### 11.5 What must live first in our copy of `gc`

The operator can be built without any of these; **the stages that need them wait
for them.** Each is carried in our copy first (a branch of `gc` we build the image
from) and proposed upstream **at the same time** as its own issue.

| Item | Needed by | Carry first? |
|---|---|---|
| **G9** per-scope Dolt user and password in the direct-SQL helpers | stage 1 (per-city account) | Yes: no operator without it |
| **G13** persistent volume for a session | stage 1 (mayor conversation) | Yes |
| **G21** resume probe aware of remote runtimes | stage 1 (mayor conversation) | Yes |
| **G11** remote commands for the mayor | stage 1 **if** the mayor smoke fails on Path A | Yes, minimal set from the smoke's failures |
| **G14** non-interactive seeding/registration sequence | stage 1 if the stock sequence of U1 fails | Yes if needed |
| **G3** city label and scoped list/stop/adopt | stage 3 (second city per supervisor, second replica) | Yes |
| **G20** per-city k8s settings read from `city.toml` | stage 3 (cities with different agent images in one supervisor) | Optional: the pool can stay homogeneous |
| **G5** client rate limit | before many sessions per supervisor | Yes: a patch exists on an unmerged upstream branch (`9dc715b87`) |
| **G19** database naming namespace for rigs | stage 3 (several cities with rigs on one Dolt) | Yes |
| **G22** unregister that preserves sessions | stage 4 (cheaper moves) | Optional |

---
## 12. Lifecycle

### 12.1 First start

1. `City` created → finalizer → **placement** ([§9](#9-placement); `Pending` if no room) → the operator ensures
   the mayor claim `<city>-mayor-home`.
2. **Provisioning.** Provisioner Job: database, account, grants, password into the
   replica's Secret ([§7.2](#72-databases-and-accounts-per-city)). `phase = Provisioning`.
3. The operator adds the city to the replica's `-cities` ConfigMap. The pool agent
   seeds, writes `.beads/.env`, registers. `phase = Seeding`, then `Starting`.
4. The supervisor starts the city: `/v0/cities` shows it not `running` until it
   opens (P2); the operator times the window itself (`startupBudget`, §10.2) and
   restarts nothing.
5. `CityOpen` → `Ready`; then the mayor ([§11.4](#114-waking-the-mayor-and-the-resume-note)).

For the first `City` of a pool the sequence starts one step earlier: the
`DoltCluster` (bootstrap Job, StatefulSet, `AdminProvisioned`) and the
`SupervisorPool` (StatefulSet, Leases) must be Ready.

### 12.2 Supervisor Pod restart (crash, OOM, eviction, node drain)

Kubernetes recreates `<pool>-<n>` on the same claim. The new Pod's agent takes the
lease (immediately if the old one released it, [§12.4](#124-node-loss-and-the-lease)),
starts `gc supervisor run` with the registry that is on the volume — so **every
city of the replica comes back without the operator doing anything** — and
re-asserts the desired list. All of the replica's cities restart together, and
each adopts its sessions (`adopting_sessions`, 4–7 min in P2; boot concurrency 2
makes a replica with several cities slower). Agent Pods, **the mayor's included,
are not touched**: with `…PRESERVE_SESSIONS_ON_SIGNAL=1` a graceful stop leaves
them running. After a hard kill (OOM) they still exist as Pods; whether adoption
treats them like the graceful case is **(unverified, U5)** and part of the stage-1
test. The wake and the note happen once per supervisor start ([§11.4](#114-waking-the-mayor-and-the-resume-note)).

### 12.3 Version updates

**`SupervisorPool.spec.image`** → rolling update, **one ordinal at a time**:
SIGTERM, `gc` stops without killing sessions (`cmd_supervisor.go:454-458`) within
`terminationGracePeriodSeconds` (≥ `shutdown_timeout` + 15 s; the default config
gives 20 s, `config.go:2988-2990`; operator default 60 s), the agent (which relayed the SIGTERM and waited for `gc` to exit) **releases the
lease**, the old Pod is gone before the new one starts (StatefulSet semantics),
the new agent takes the lease at once. A replica restarts all its cities, so the
blast radius of an update is one replica's capacity; the next ordinal waits for
this one's readiness (§10.2). The operator never changes an image on its own;
`versions.gc` only detects drift. Rollback is changing `spec.image` back — **but** a
StatefulSet whose new revision never becomes Ready does not roll back by itself:
after restoring the image the stuck Pod must be deleted by hand (the operator
never does it on the update path). A schema or on-disk migration done by a newer
`gc` is not undone; `suspend` plus a volume snapshot is the safe precaution.

**`DoltCluster.spec.version`** → rolling update of the Dolt StatefulSet, one
ordinal at a time. **A server restart is an outage for every city on it:** each
supervisor retries by itself while Dolt is down (it never restarts for it,
§10.2), and `StoreReachable` goes `False` meanwhile. Dolt's on-disk format may
change between versions; whether a downgrade is possible is **(unverified)** —
so the operator refuses a *lower* `version` than the one last observed, and the
procedure says: take a volume snapshot first.

### 12.4 Node loss and the lease

Default Kubernetes behaviour: the node becomes `NotReady`, Pods get the
`node.kubernetes.io/unreachable` toleration for 300 s, then are marked for
eviction. A StatefulSet Pod on an unreachable node is **not** recreated elsewhere
until the node object is deleted or the Pod is force-deleted (at-most-one). A
`ReadWriteOnce` block volume additionally cannot attach to a second node until it
is detached, which for an unhealthy node waits for a timeout after the Pod
object is gone (a fixed delay in the controller manager, version dependent,
**unverified here**, U11) — so recovery by force deletion costs
`forceDeleteAfter` **plus** that delay on such storage.

**`recovery.nodeLoss: Wait`** (default): the operator does nothing. The replica
is `Degraded` (`NodeUnreachable`) and so is every `City` on it, until the node
returns or an administrator deletes the node or the Pod. The safe procedure it
names in the message is the Kubernetes mechanism made for this case, the
*non-graceful node shutdown*: an administrator who has **confirmed the node is off**
adds the taint `node.kubernetes.io/out-of-service` (`NoExecute`), which deletes
the Pods and detaches the volumes at once. The operator never applies it (a human
or a fencing system decides the node is dead).

**`recovery.nodeLoss: ForceDeleteAfter`** — the owner's choice of automatic
recovery. The mechanism is **a lease, and the operator refuses it where the lease
is not enough.**

**The lease.** One `coordination.k8s.io/v1` Lease per ordinal, `<pool>-<n>`,
created by the operator. The **pool agent** is the only holder. It uses the
Lease object and the acquisition rule of client-go's leader election — a
candidate decides the lease is free by **measuring locally** how long the record
has not changed, not by comparing wall-clock stamps (no clock-synchronisation
requirement) — and a graceful stop **releases** the lease at once (rolling
updates are not slowed down). **It does not use client-go's renewal loop for the
kill**, and this is deliberate: that loop retries every `RetryPeriod` and gives up
after `RenewDeadline`, so a holder can stay in place for up to `RetryPeriod +
RenewDeadline` after its last successful renewal (105 s with the defaults below,
leaving 15 s of margin instead of 30), and client-go says itself that it does not
promise fencing. That description of client-go comes from a review that could not re-read its
source here and is **to be confirmed in that source in stage 2**; the design does not depend on it
because the agent keeps **its own timer**: it records the monotonic time taken
*just before sending* each successful renewal, and a watchdog that wakes every
second (`watchdogPeriod`, 1 s, not an API field) kills `gc` as soon as
`now − lastRenewalSent > renewDeadline`, whatever the library's loop is doing.
Defaults `duration 120s`, `renewDeadline 90s`, `retryPeriod 15s`.

1. **The holder protects the directory.** A pool agent must hold the lease
   **before it starts `gc supervisor run`**, and keeps renewing it. If it has not
   renewed within `renewDeadline` — the API server unreachable, the node
   partitioned — its watchdog **kills `gc` (SIGKILL)** and the agent exits. A
   partitioned old supervisor therefore stops at most `renewDeadline +
   watchdogPeriod` after the instant its last successful renewal was *sent* (a
   point no later than the one the API server recorded), plus the time to deliver
   the signal.
2. **The newcomer waits.** The recreated Pod's agent does not start `gc` until it
   has acquired the lease, i.e. until it has seen the record unchanged for
   `duration` **on its own clock, from its own first observation of that
   record**, which is never earlier than the last renewal. Between the old
   holder's last renewal and the earliest takeover there are at least
   `duration − renewDeadline − watchdogPeriod` = **29 s** for the signal to land
   (local timers on both sides; no clock skew involved, but clock *rate*
   differences and scheduling delays are, and a stalled agent is the frozen-process
   case below).
3. **The operator's delete is conditional.** It force-deletes the replica's
   Pod only when **all** hold: the node (or the Pod) has been unreachable for
   `forceDeleteAfter`; **its own observation** of the Lease record shows no
   renewal for more than `duration`; and **the volume is not node-local**.

**Refused, with a message.** Once a claim is bound the operator reads its
PersistentVolume. If the volume is local to a node (`spec.local`, `spec.hostPath`,
or a required `nodeAffinity` term) the replica gets `NodeLossSafe=False`, reason
`NodeLocalVolume`, with the message "the volume of replica N lives on node X;
force-deleting the Pod would start a supervisor with no directory (or never);
use network storage or `nodeLoss: Wait`", and **behaves as `Wait`**. This matters in practice: the default
StorageClass of k3s is node-local. When the volume is network storage the
condition says which fence is left: `fencing: LeaseAndAttach` (a block volume with
attach exclusion) or `LeaseOnly` (an NFS-like volume where nothing but the lease
and `flock` stops two writers).

**What the lease protects** — the city directories and the replica's registry,
which are single-writer files. **What it does not**, said plainly:

1. **A frozen process is not a partitioned one.** If the old node's VM is paused or
   the process is stopped (SIGSTOP, stuck I/O) and thaws *after* the newcomer
   started, the old agent and `gc` wake together and may write before the agent's
   next check. The window is bounded by the agent's check period, **not zero**;
   closing it needs fencing support in the storage layer (an attach exclusion
   helps on block volumes; nothing does on NFS), which `gc`'s writes do not
   carry.
2. **Dolt.** The lease fences the *directory*, not the *database*. A frozen old
   supervisor that thaws still holds a connection and credentials, and two
   controllers on one city database double-run orders and start agents twice.
   The remedy is to make takeover **rotate the city's Dolt password** (the
   provisioner Job, §7.2), so the old process fails on its next connection; it is
   an option (`recovery.rotateOnTakeover`, default **off**, stage 2) because
   rotation is disruptive ([§7.2](#72-databases-and-accounts-per-city)).
3. **A control-plane outage longer than `renewDeadline` stops every supervisor
   of the cluster**, even on healthy nodes: they cannot renew, so they kill `gc`.
   Cities stop being orchestrated; agent Pods, being separate Pods, keep running
   and the supervisors adopt them on return. The long defaults (90 s deadline)
   trade recovery latency, already dominated by `forceDeleteAfter`, for fewer
   stops on a brief outage.
4. **`flock` on network storage** is not established (U2): the per-city
   `controller.lock` is the second line only where it works.
5. **Agent Pods on the lost node** are bare Pods with `RestartPolicy: Never`
   (`pod.go:646`) and are never rescheduled. A Pod on an unreachable node keeps
   `phase=Running` in the API until eviction, then stays `Terminating`, so the
   provider's `phase=Running` listing (`provider.go:980`) does not drop it;
   `IsRunning` fails on the exec (`provider.go:658-667`) but
   `ObserveLivenessWithError` refuses to read an exec failure as absence
   (`:670-672`). What `gc` does about them — start a replacement, wait, or count
   the dead Pod as alive — **is not established (U10)** and is a stage-2 kind test.
   `Terminating` Pods on a gone node are removed by deleting the `Node` object
   or by the `out-of-service` taint; the operator does neither.
6. **The mayor's Pod is not recovered by `ForceDeleteAfter`, although it now
   has a volume.** It is one of those bare Pods, and its home is a
   `ReadWriteOnce` claim (§11.1). If its node is lost, the Pod stays `Running`
   and then `Terminating` in the API, so the provider does not see it as gone
   (point 5) and **does not start another mayor**; and a new Pod could not attach
   `<city>-mayor-home` while the old Pod object exists anyway (on a block volume;
   on an NFS-like volume nothing would stop two Pods writing one conversation,
   which is a reason not to force it). The operator's sweep never deletes a
   `Running` or `Terminating` Pod, and `ForceDeleteAfter` applies to the
   **supervisor** Pod only. So after a node loss **the supervisor replica comes
   back by itself; the mayor does not, until an administrator adds the
   `out-of-service` taint (or deletes the `Node`, or the Pod)**, which makes the
   control plane delete the Pods and detach the volume at once. What it would take
   to cover it: (a) an operator that also force-deletes the mayor's Pod under the
   same three conditions — but nothing then fences a *partitioned, alive* mayor
   writing to its home, since the lease protects the replica's directories, not
   this volume; (b) a lease kept by a wrapper in the mayor's Pod, which belongs in
   the provider (an extension of G13), not in the operator; (c) a request to `gc`
   to treat a Pod on an unreachable node as gone after a delay (U10). None is in
   v1alpha1; the condition `MayorAwake=False` reason `NodeUnreachable` and its
   message name the taint.

### 12.5 Cleaning up terminated agent Pods

Why they stay: nothing in the provider sweeps by phase. `Stop` deletes the Pods of
a *named session* in any phase (`provider.go:628-650`), and the periodic listing
sees only `status.phase=Running` (`:980`), so a `Failed`/`Error` Pod of a session
replaced under another Pod name is never revisited. (We read `provider.go`,
`pod.go`, `seams.go`; a search for sweep/reap/orphan finds no sweeper; the stage-2
kind test confirms it.) The operator's sweep, per pool:

- Select Pods in the **agent namespace** with label `app=gc-agent` in phase
  `Failed` (or `Succeeded`) whose age exceeds `agentDefaults.cleanup.failedPodTTL`
  (default 1 h; `Succeeded` 10 min). Age is the newest container
  `state.terminated.finishedAt`, falling back to `status.startTime`, then
  `creationTimestamp`.
- Delete with a UID precondition. Never touch `Pending`, `Running` or
  `Terminating`. This includes the mayor Pod: a `Failed` mayor Pod is swept like any
  other **after the TTL**, and the controller recreates it.
- Record the count in `City.status.agents.sweptTotal` **when the Pod can be
  attributed to a city** (after G3; before it, on the pool), emit an Event with
  names only.

The sweep needs no city identity because a dead Pod belongs to nobody useful, but
the *count per city* does, which is one more reason for G3.

### 12.6 Deletion

**`City`** with the default `deletionPolicy: Retain`: the finalizer (1) asks the
pool agent to `gc unregister` the city, which stops its sessions (destructive,
[§8.1](#81-what-gc-does-today-for-several-cities); a mayor Pod goes with them);
(2) removes the city's agent Pods from the agent namespace — they belong to the
city being deleted (by **exact** name until G3: the names carry the city through
`session_template` as `<city>-<agent>`, and a prefix match would catch another
city's `<city>-v2-mayor`; harmless while an agent namespace holds one city, which is
all it can until G3); (3) runs the provisioner Job in *drop* mode: the account is
dropped, its key removed from the replica's Secret; (4) **keeps** the directory
(renamed `<cityName>.retired-<date>`), the database and the mayor's volume;
then releases the object. `Delete` also drops the database (listed ones
included), removes the directory and deletes the mayor claim. The finalizer never
waits on a supervisor beyond the termination grace period.

**`SupervisorPool`** deletion is refused while a `City` references it. **`DoltCluster`**
deletion is refused while a `City` references it, and keeps its claims by default.

---

## 13. State and backup

| Path | Content | Survives | Notes |
|---|---|---|---|
| `/cities/<cityName>` | `city.toml`, `pack.toml`, `.gc/` (runtime, cache, services), prompts, formulas, orders, hooks — `internal/citylayout/layout.go:13-32`, `runtime.go:14-20` | the replica's claim | mutable by the mayor and agents |
| `$HOME/.gc` (`/gc-user/.gc`) | the registry, `supervisor.toml`, `secrets.env` | the replica's claim | `secrets.env` is credential material: never copied into any `status`, log or backup that leaves the namespace |
| mayor home | the mayor's `~/.claude` and workspace, **including its conversation** | `<city>-mayor-home` | what makes "resume" possible; lost if it is an emptyDir (today, [§11.2](#112-what-the-provider-does-today)) |
| Dolt data | beads, one database per city, and Dolt's privilege file | the Dolt server's claim | `External`: not ours |
| Credentials | per-replica Secret, and `.beads/.env` in each city | Secret; the file is regenerated | the files are in the city directory: **a snapshot of the replica's claim contains passwords** |
| Agent Pod workspaces | per-session, `emptyDir` or prebaked | no | by design (`AGENTS.md` of the runtime) |

Backup in v1alpha1 is by **VolumeSnapshot**: one per replica claim (it holds
*all* the replica's cities), one per mayor claim, one per Dolt server claim
(`spec.backup` on the `DoltCluster`, and `spec.storage` hooks on the pool, create
a CronJob that creates the snapshot objects — nothing else). Consistency: a
snapshot of a live directory or of a live Dolt data directory is crash-consistent;
whether `gc` and Dolt recover cleanly from it is **unverified (U8)**. `dolt backup`
exists in the binary and is the safer path for the database; stage 5 chooses.
A quiescent snapshot of a replica needs `suspend: true` first, which stops *every*
city on it. Restore objects are stage 5. Cities restored from a snapshot of the
directory find a Dolt password that may no longer match the database's: the
provisioner Job runs again and the file is rewritten.

---

## 14. Owners and security

**One owner = one namespace.** A pool, its `DoltCluster` (one by default) and its
cities live in one namespace; `Secret` references resolve **only within it**; a
`City` may reference only a pool and a `DoltCluster` of its own namespace
(name-only references). The pool is the unit of trust: within one supervisor there is no
isolation between cities (`machine-wide-supervisor-v0.md:397-422`) — they share the
process, its environment (`supervisor.envFrom`), the agent Pod settings, the
service accounts and, on Path B, the mayor's signing key. **Two parties who do
not trust each other need two namespaces and two pools.** The operator is
deployed once per cluster (its ClusterRole then applies to every namespace,
[§10.3](#103-rbac)) or once per tenant with `--watch-namespace`; multi-owner
clusters should use the second.

- **Operator privileges.** §10.3: no cluster-admin, no `pods/exec`, **no `secrets`
  rule in its own ClusterRole**, `bind` on the shipped ClusterRoles. That is a
  limit of what its *code* does, not of what a compromised operator could do: it
  can run a Job under `<dolt>-provisioner`, which holds namespace-wide Secret access
  for the seconds it runs, so a compromised operator can reach every Secret of the
  namespaces it manages (§10.3). Multi-owner clusters limit that with one operator
  per tenant.
- **Dolt isolation.** A city's account sees only the databases it was granted,
  one literal grant each, no global privilege (*tested on 2.4.1*, §7.2). The shared
  administration account exists only in the admin Secret. The Dolt port admits only
  the pool's Pods, agent and mayor Pods, the Jobs and the operator.
- **Dolt credentials and agent Pods.** The provider copies the controller's
  environment into the agent container: "Auth creds (GC_DOLT_USER, GC_DOLT_PASSWORD,
  BEADS_DOLT_*_USER/PASSWORD) intentionally pass through" (`pod.go:796`). A value
  resolved from a scope's `.beads/.env` (§7.2) is therefore very likely written as a
  **literal env value of the Pod object**, readable by anyone with `pods get` in the
  namespace; and it is not in the restart fingerprint (§7.2). We did not trace
  `cfgEnv` end to end to the Pod, so this is **(unverified)**, but the design does
  not depend on it: the account is per city and reaches only that city's
  databases, `pods get` is granted only to the owner's people, and the leak, if
  confirmed, is `gc` copying a Secret-sourced value as a literal (G18).
- **Secrets by reference only.** `credentialsSecretRef`, `envFrom`, `secretMounts`
  point at Secrets in the owner's namespace. The provider already validates that
  Secret projections cannot replace `GC_*`/`BEADS_*` controller variables
  (`internal/config/k8s_secret_projection.go:17-27`); the operator applies the same
  rule to `supervisor.envFrom`.
- **Never in `status`, Events or logs:** Secret data; response bodies from the
  supervisor, Dolt or git (they can echo credentials); transcripts. Events carry
  object names and reasons only. The pool agent's `/state` is held to the same
  rule.
- **Pod security.** Supervisor, mayor and agent Pods meet the restricted Pod Security
  Standard where the images allow it: non-root, `allowPrivilegeEscalation: false`,
  drop ALL, `RuntimeDefault` seccomp (what the provider already does for agent
  Pods, `internal/runtime/k8s/AGENTS.md`). `Dockerfile.controller` keeps a *named*
  user, which `runAsNonRoot` refuses without a numeric `runAsUser`: the pool sets
  one **(unverified for our image)**. The legacy `LINUX_USERNAME` path needs UID 0
  and is **not** supported. Whether the `dolthub/dolt` image runs as non-root is
  **unverified**.
- **Supply chain.** Images by digest where possible; `versions.gc` drift is a
  condition, not an auto-update. The pool agent and provisioner images are released
  with the operator and pinned by digest in the chart.
- **The API plane.** Loopback only in stages 1–3. If Path B is needed (§11.3):
  write-auth required with a verify key list, a `NetworkPolicy` admitting only the
  mayor Pods, TLS on a sidecar, `allowed_hosts` set to the Service name,
  `write_auth_allow_unverified` **never** set, read-auth off (it breaks `gc`'s own
  remote reads).
- **Admission.** An operator-level allow-list (`allowedImages`, `allowedGitHosts`,
  `allowedStorageClasses`) so a tenant cannot point a pool at an arbitrary image
  with the operator's identity; **a second pool in a namespace, or a second replica
  of a pool, is refused until G3** (§8.1: by the CRD schema and a controller
  condition in stage 1, by this webhook from stage 2).

---

## 15. What this asks of `gc`

Each item is a separate upstream issue. **▲** = a prerequisite of the stage named
in "Needed by"; the rest improve the operator. "Carry first" = built into our copy
of `gc` before it is proposed upstream ([§11.5](#115-what-must-live-first-in-our-copy-of-gc)).
G1–G18 keep their numbers from revision 1; **what changed in revision 2** is the
last column.

| ID | Change | Evidence | Revision 2 |
|---|---|---|---|
| **G1** | City `/health` (and/or a new `/readyz`) reflects store reachability and returns non-2xx when the bead store cannot be read | per-city handler is constant `"ok"` (`handler_status.go:1457-1465`); store failure is only `partial_errors` in a 200 `/status` (`:562-571`) | **No longer a prerequisite**: the operator's TCP check and the agent's login check cover it (§10.2); still worth having |
| **G2** | Supervisor `/health` correct per city | `huma_handlers_supervisor.go:258-293`: constant `"ok"`, `startup` of one city | **Mostly met**: `/v0/cities` has `running` per city (`internal/api/supervisor.go:22-29`) and the pool agent uses it. Left: a non-2xx supervisor readiness; `init_failed` shown under the directory base name, not the registered name (`city_registry.go:539-557`) |
| ▲ **G3** | **Label agent Pods with the city and scope listing, stop and adoption by it** | labels `pod.go:628-641`; namespace-wide listing says so in a comment, `provider.go:1002-1011`; adoption `adoption_barrier.go:68-82`; stop `session_lifecycle_parallel.go:6351-6420` | **Prerequisite of stage 3**: without it, one city per replica and one replica per agent namespace (§8.1). Carry first. Touches the selectors at `provider.go:288,632,677,762,885,980,1183,1196`, `ListRunningShared` and existing unlabeled Pods |
| **G4** | Optional Pod-level TTL for terminated agent Pods in the provider | no sweeper found (§12.5) | Unchanged |
| **G5** | Configurable k8s client rate limit | `buildRESTConfig` sets none (`provider.go:1757-1768`); unmerged upstream branch (`9dc715b87`, "raise the provider's client-go QPS/Burst") | **Carry first, before many sessions per supervisor** (a pool multiplies them) |
| ~~G6~~ | `GetLastActivity` semantics | `1cec55a31` (#8570): "ssh/k8s read the window output clock for last activity" | **Falls**: fixed on `main` |
| **G7** | After a supervisor restart, resume sessions that were awake | `named-always` desired on every reconcile (`compute_awake_set.go:326-339`); not tmux-specific (`session_lifecycle_parallel.go:1878-1882`); the trial woke a tmux mayor at +22 s | **Downgraded to a test (U6)**: probably already true with sessions in Pods; the pool agent's single `wake` is the fallback |
| ~~G8~~ | `gc session submit` treats "delivered, busy state not observed" as success | `08ec7f0bc` (#5977) on `main` | **Falls**: fixed on `main` |
| ▲ **G9** | **A non-`root` Dolt account must work everywhere**, per scope: (a) the direct-SQL helpers resolve user and password through `internal/doltauth` instead of falling back to `root` and reading only `GC_DOLT_PASSWORD`; (b) the same for `gc rig set-endpoint` / `use-external`; (c) the newer `gc init` transport path writes the user; and the pool needs `GC_DOLT_*` *unset* to be safe | §7.5 table: `dolt_project_id.go:580-588`, `dolt_sql_health.go:499-503,727-729`, `cmd_rig_endpoint.go:707-711`, `init_hosted_dolt.go:277-286`; the trial reproduced it with `gc start` | **Prerequisite of stage 1.** Carry first. The exact failing call of the trial is not traced (U7) |
| ~~G10~~ | Credential matching on `host:port/path` | our reading found the port ignored on both sides, by design | **Falls**: no operator need |
| **G11** | Remote support in the CLI for what a mayor uses: `gc bd`, `gc status`, `gc mail` (all), `gc handoff`, `gc agent add`, `gc session wake/submit/nudge`, `gc prime`, `gc hook` | table in §11.3 (`remote_target.go:135-137`; the routes exist, `supervisor_city_routes.go:223-266,364,408-471`) | **Prerequisite of stage 1 only if the mayor smoke fails on Path A**, and of Path B (stage 4). Minimal set from the failures. Carry first |
| **G12** | Document, or expose a metric for, supervisor memory as a function of sessions; and a per-city session count | P5 anecdotal; the count route is not established (§9.2) | Now useful to placement and to `maxSessionsPerReplica` |
| ▲ **G13** | **A persistent volume for a session** (a claim by name template mounted as the home of sessions marked persistent) | agent Pods have no PVC knob (§11.2: `pod.go:579-620`, `provider.go:88-161`) | **Prerequisite of stage 1** (the mayor's conversation). Carry first |
| **G14** | A supported non-interactive way to register a city and seed `.beads` on a seeded directory | `cmd_register.go:22-33` "starts the supervisor if needed"; `POST /v0/city` scaffolds a *new* city (`cmd/gc/cmd_supervisor_city.go:537-571`) | **Hot registration works today** (`cmd_supervisor_city.go:465-508`); what is left is the sequence that makes a *seeded* directory point at a given Dolt user and database (U1), proven by the stage-1 kind test; carry if the stock sequence fails |
| **G15** | `contrib/k8s/Dockerfile.controller` runs the supported entrypoint | `CMD` is `gc start --foreground` (`:67-75`); the trial confirmed it serves no API | **Informational**: the operator ships its own image and pool agent |
| **G16** | Per-phase timestamps in `/v0/cities` | `supervisor.go:21-29`, `city_registry.go:472-479` | Unchanged (tunes `startupBudget`) |
| ~~G17~~ | The in-city client keeps working when write-auth is on | `internal/api/writeauth.go:16-27` | **Falls**: the API stays loopback and the mayor is not in the Pod (§10.5) |
| **G18** | Do not copy a Secret-sourced variable as a literal into the agent Pod spec | `pod.go:796`; `bd_env.go:1229-1239`; full path not traced | Unchanged; more relevant with per-city accounts (§14) |
| **G19** | **A database naming namespace for rigs**: `gc rig add --database` or a configurable prefix | `defaultScopeDoltDatabase` names a rig's database after its prefix (`beads_provider_lifecycle.go:931-939`); no `--database` on `rig add` (`cmd_rig.go:239-248`) | **New.** Prerequisite of stage 3 (several cities with rigs on one Dolt); until then `City.spec.dolt.databases` |
| **G20** | Per-city k8s settings from `[session.k8s]`: namespace, image, resources, scheduling | read by no non-test code (`provider.go:121-161`, `providers.go:1426-1428`); only `run_as_*`, `fs_group` and the secret keys reach the provider | **New.** Until then the pool is homogeneous (`agentDefaults`) |
| ▲ **G21** | **The resume probe must not read "transcript absent" for a runtime whose transcripts are not on the supervisor's disk** | `session_lifecycle_parallel.go:1499-1527`; `reader.go:657-680` | **New. Prerequisite of stage 1** (the mayor's conversation). Carry first |
| **G22** | Unregister (or a `move`) that keeps sessions | removal is always destructive (`cmd_supervisor.go:1385-1457`, `city_runtime.go:5410-5496`); only SIGTERM has a preserve mode, per process | **New**, optional: makes a move cheaper (stage 4) |
| **G23** | An opt-out, or a longer threshold, for auto-unregistering a city whose directory is absent | `staleCityDirAbsentThreshold = 3` (`cmd_supervisor.go:1972,2232-2265`) | **New.** The pool agent re-registers every 30 s, so it is a nuisance, not a blocker |
| **G24** | A way for an in-cluster client to reach the supervisor without a TLS front end: documented trust option, or a TLS listener | the client refuses `http` off loopback with no override (`clientcontext.go:227-230`); the supervisor serves plain HTTP only (`cmd_supervisor.go:1751`) | **New**, only for Path B. A security decision for the maintainers |

---

## 16. Alternatives rejected

**A Helm chart alone.** A chart renders the StatefulSets, volumes and RBAC. It
cannot do what needs a running controller: per-city accounts and databases,
placement, the lease-guarded recovery, the dead-Pod sweep, a finalizer that
stops a city gracefully, conditions other tools can read. It is the right
*packaging* for the operator and for the defaults of §6.1, and we ship one (stage
2) — as the way to install it, not as a substitute.

**Everything in the `gc` binary.** `gc` could create its own StatefulSet and
databases. But the first thing that must be decided happens *before* `gc` runs
(create the volume, schedule one Pod, fence it, create the account), and `gc`
cannot supervise itself across a Pod loss. The parts that belong in `gc` are §15.
The primitive test (`engdocs/contributors/primitive-test.md`) says the rest is
deployment plumbing for a consumer layer.

**An operator that also manages agent Pods** (a CRD per session, real
`ownerReferences`). Rejected: it duplicates the provider's Pod construction
(`pod.go`, `provider.go:261-490`), moves a latency-sensitive path behind a second
reconcile loop, and makes `gc`'s session model disagree with the cluster's truth.
**This extends to the mayor**: a Pod created by the operator would sit beside a
session the controller also wants (§11.1).

**One supervisor per city** (revision 1). Rejected by the owner: one supervisor
is 130 MB idle plus its own volume, RBAC, Service and probes, and it does not scale
to many mayors. It survives as a *configuration*: a pool of one replica with
`maxCitiesPerReplica: 1`, which is exactly stage 1.

**External Dolt only.** Possible (`mode: External`), but it leaves every owner to
provision databases and accounts by hand and to deal with P11. Managed by default
is the owner's choice. **A Dolt per city** is also possible and needs no new
object: one `DoltCluster` per `City`; it gives total isolation at the price of a
server (memory, a volume) per city.

**Per-city volumes, or one shared RWX volume** instead of a volume per ordinal:
compared in §8.2 (V2, V3), with the reasons and what V1 costs.

**Fencing by storage alone**, or **`Wait` plus the `out-of-service` taint only**.
The first is not available on NFS-like storage and not under our control; the
second is the safe default and stays so (§12.4). The lease is the addition that
makes automatic recovery possible where the storage allows it, with its limits
written down.

**A pool-wide leader election** (one holder for the whole pool). It would stop
every replica when the API server hiccups for one of them and does nothing for
the directories, which are per replica.

---

## 17. Delivery plan

Each stage is shippable and passes on a `kind` cluster. **Unlike revision 1, stage
1 cannot run on the stock binary**: a non-`root` Dolt account is the point of
the first stage and `gc` does not support it yet (G9, reproduced). The kind images
pin Dolt 2.6.0 and `bd` 1.3.4 (§7.6).

| Stage | Delivers | Needs from `gc` (our copy first) | Test on kind |
|---|---|---|---|
| **1 — One city in the new shape** | The three CRDs (`servers: 1`, `replication: None`, `replicas: 1`, `maxCitiesPerReplica: 1`, bounds in the CRD schema); **install manifests (kustomize) with `defaults.create`**, and the controller's refusals of §8.1 (a second pool per namespace); bootstrap and provisioner Jobs; managed Dolt with `gc_admin` and no `root@%`; per-city database, account and literal grants; per-replica Secret and the city's `.beads/.env`; the pool agent (lease, seed, overlay, register, wake and note, `/state`); probes (§10.2); `StoreReachable` and `credentialsOK`; mayor claim; `NetworkPolicy`s; narrowed RBAC; `City.status` | **G9, G13, G21** (▲); **G11 and G14** if the smoke or U1 fail | Apply the three objects → Dolt Ready; the city's account sees **only** its databases (a second database made by hand is invisible and `USE` is denied); the Pod is Ready only when the city is `running` (§10.2); **the seed sequence of U1 works non-interactively and is named**; block Dolt → `StoreReachable=False`, nothing restarted; delete the supervisor Pod → back on the same claim, registry intact, city re-registered, mayor woken and noted **once**; delete the mayor Pod → back with the same home (and, with G21, the same conversation); **the mayor smoke: every command of §11.3's table run from the mayor Pod, pass/fail recorded**; rotate the credentials once and record what breaks (U14); `migrations` as the city account (U16); no outbound usage statistics; the narrowed RBAC runs the whole city; delete the `City` → account dropped, database, directory and mayor volume kept |
| **2 — Sweep, update, lease, admission** | Dead-Pod sweep (§12.5); rolling update with preserved sessions (§12.3); `git` seed with credentials from the pool's `secretMounts`; admission webhook (the same bounds at admission time, allow-lists); the Helm chart (the kustomize bundle of stage 1 stays supported); **the lease and `ForceDeleteAfter`** with refusal on node-local volumes (§12.4); `rotateOnTakeover` option | G5 | Failed agent Pods swept after the TTL, Running untouched; stop the kind node under a running agent Pod and record what `gc` does (U10); update `spec.image` → one supervisor at all times, lease released and taken at once, sessions adopted; **pause the node's container: the old agent kills `gc` within `renewDeadline` + 1 s of its last sent renewal, the newcomer starts no earlier than `duration` after its first sight of the last record, never two writers; measure both gaps and read client-go's renewal loop to settle the `RetryPeriod + RenewDeadline` question**; a `local-path` volume → `NodeLossSafe=False`, `Wait`; an API-server outage longer than `renewDeadline` stops the supervisors and they come back |
| **3 — Several cities per supervisor and per pool** | Placement (§9), `maxCitiesPerReplica` above 1, `autoscale`, `replicas > 1`, `sessionWeight`, per-city sweep counts | **G3** (▲), **G19**, G5; G20 optional | Two cities on one replica: stopping A leaves B's mayor Pod and agent Pods untouched, adoption does not cross; add a third city to a **running** replica without restarting the supervisor; a city with no room → `Pending: NoCapacity` → autoscale adds a replica → placed; two cities with a rig of the same prefix on one Dolt: refused or isolated |
| **4 — Move, scale-down, remote mayor** | Move (§9.4), replica removal (§8.5), `versions.gc` and `VersionInSync`, **Path B transport** (TLS sidecar, write-auth, mayor context) if the stage-1 smoke demanded it | G11 in full (if B), **G24**, G22 optional | Move a city: sessions stop, directory copied, registered on the target, Dolt unchanged, mayor conversation kept; abort mid-move restores the source; lower `replicas` blocked then allowed; wrong key refused; the mayor's CLI mutation works through the context |
| **5 — Dolt partitions and replication, backup, restore** | `servers > 1` and the migration of a city between servers; `replication: Standby` with operator-assisted promotion; snapshot schedules; `CityRestore` if needed | none known | Two servers: cities spread, one city migrated; a standby takes over after a manual promotion; snapshot → delete → restore; Dolt snapshot restore (U8) |

**Order with `gc` changes.** G9, G13 and G21 are on stage 1's critical path: the
operator can be written in parallel, but stage 1 does not close until our copy
carries them, and each is proposed upstream **in the same week** as its own small
issue, with the kind test as evidence. The upstream design ticket is published
first and stage 1 is coded without waiting for the maintainers' answer (the
owner's choice 5), knowing the code may move.

---

## 18. Tooling

**kubebuilder + controller-runtime, in Go.** The same language and module
conventions as `gc`, the standard scaffolding for CRDs, webhooks, envtest and RBAC
generation. `internal/runtime/k8s` uses `client-go` directly; controller-runtime
sits on it and shares the types (`corev1`, `appsv1`), so Pod and StatefulSet
builders could eventually be shared with `internal/runtime/k8s` if the maintainers
want one module. **Three binaries and images** come out of the repository: the
**operator**, the **pool agent** (uses client-go's Lease lock and acquisition rule; the
renewal timer and the kill are its own, §12.4) and the **provisioner** (a Go program
that talks the MySQL protocol to Dolt and writes Secrets; it carries the `dolt`
client only if a statement needs it).

We considered a Python operator (`kopf`) and a shell/`kubectl` reconciler. Both are
faster to start; neither fits a project whose build, tests and review (`bazel
test`, nogo, generated artifacts — `CONTRIBUTING.md`) are Go-first, and shell is
exactly the hand-written glue the operator replaces (`contrib/session-scripts/*`).

Testing: `envtest` for the reconcilers; the kind harness pattern
(`contrib/k8s/kind/harness.sh`) for end-to-end, with the same bounded,
report-emitting shape; a Dolt container for the provisioner's SQL (the grants,
the rotation), run against the pinned Dolt version.

---

## 19. Open questions and unverified points

**For the maintainers** (the proposal's questions; see `proposition-amont.md`):

- Q1. In-tree under `contrib/` (or a new top-level directory) or a separate
  repository? An operator changes at the pace of Kubernetes and CRD versions, not
  of `gc` releases — but G3, G9, G13 and G21 couple the two.
- Q2. Does the "Cities as CRDs" rejection (`machine-wide-supervisor-v0.md:504`)
  stand for this narrower use, where the `City` holds no configuration (§4)?
- Q3. API group and version (`gascity.com/v1alpha1` is a placeholder).
- Q4. Which `gc` changes of §15 would be accepted, and in what order?
- Q5. A persistent volume for a session (G13) and a resume probe that knows about
  remote runtimes (G21): is there a plan, or a shape they prefer?
- Q6. G24: a documented in-cluster trust option, or TLS on the supervisor?

**For the owner of the deployment** (defaults in the report):

- Q7. A re-seed of the city directory by the operator (§10.4) stays out: the
  directory is the city's, not ours.
- Q8. **Which storage do the volumes have?** Network block storage (attach
  exclusion), or NFS-like only? It decides `fencing` (§12.4) and whether V3 is
  worth building (§8.2). Node-local storage cannot use `ForceDeleteAfter`.
- Q9. Should takeover rotate the city's Dolt password by default
  (`rotateOnTakeover`, §12.4)? It narrows the Dolt window and costs a rotation each time.

**Not established** (each resolved by a kind test or by reading more code):

- U1. The non-interactive sequence that makes a seeded directory point at a given
  Dolt user and database (§10.4, G14).
- U2. Whether the supervisor lock, the registry lock and the per-city
  `controller.lock` hold on network and NFS-like volumes, and what happens when a
  lock is lost (§8.1, §12.4).
- ~~U3~~ Retired with G17.
- U4. Whether agent Pods need a service-account token, and whether the narrowed
  supervisor RBAC is enough (§10.3).
- U5. Whether session adoption after a *hard* kill matches the graceful case (§12.2).
- U6. Whether `mode="always"` wakes and resumes a mayor whose session is a Pod
  (§11.4, G7).
- U7. Which exact call failed in the trial's `gc start` with a non-`root` account
  (G9); the CLI path of the P8 workaround.
- U8. Whether a snapshot of a live city directory or of a live Dolt data
  directory is restorable (§13).
- ~~U9~~ Retired with G6.
- U10. What `gc` does with agent Pods on a lost node, which stay `Running` or
  `Terminating` in the API (§12.4).
- U11. The attach and detach delay of the storage in use after a node loss
  (§12.4).
- U12. How the operator learns the running Dolt version (`DoltCluster.status.version`).
- U13. Whether each **rig** scope needs its own `.beads/.env` (§7.2).
- U14. Whether the supervisor's long-lived store reconnects with a new password,
  or to a new primary after a failover (§7.2, §7.4).
- U15. Dolt's replication: what the `cluster:` section and `remotesapi` give,
  promotion, whether a standby serves reads (§7.4). Not read.
- U16. The exact privileges of `bd`'s schema migrations and of the server-wide
  purge in `gc dolt-cleanup`, and whether the seed can switch those orders off
  (§7.5).
- U17. The size of a city directory (§9.4).
- U18. Whether the mayor's commands work from a staged Pod on unified storage, and
  whether a unified city can still be created (§11.3).
- U19. The refresh delay of the per-replica Secret's projected files (§7.2).

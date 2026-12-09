# A Kubernetes operator for Gas City — design proposal (revision 3)

Status: **proposed, not implemented.** No code exists yet; this document is the
first deliverable, to be agreed with the Gas City maintainers before any code
(see `CONTRIBUTING.md`: design changes and multi-PR work start with an issue).

Revision 3 simplifies revision 2 after the owner's decisions of 2026-12-04.
Revision 1 was "one `City` = one supervisor = one Dolt, the mayor inside the
supervisor Pod, no automatic recovery from a lost node". Revision 2 was "a Dolt
managed by the operator and shared by many cities; a pool of supervisor replicas
on which the operator places cities; the mayor in a Pod of its own; automatic
recovery from a lost node behind a lease". Revision 3 is: **a Dolt server managed
by the operator; one supervisor per city, in a StatefulSet of one; several mayors
per city, each in a Pod of its own with a home of its own, discovered by the
operator and switchable on and off; automatic recovery from a lost node behind a
lease.** The pool, the placement and the moves are gone. [§1](#1-summary) lists
what moved.

All `path:line` references point into `gastownhall/gascity` at `main`
(`a34ec5761`, 2026-12-04) unless stated otherwise. A statement without a
reference is either general Kubernetes behaviour or something we have not
established; the latter is marked **(unverified)** or **(inferred)** and collected
in [§19](#19-open-questions-and-unverified-points). Two statements about Dolt come
from commands run on a throwaway local server of Dolt **2.4.1**, not from the
repository (the repository ships no Dolt source); they are marked *(tested on
2.4.1)* and must be repeated on 2.6.0, the minimum `gc` requires. The facts about
several mayors in one city come from a trial of 2026-12-04 on a throwaway city
(local tmux sessions, `gc` at `a34ec5761`), summarised as P14, and from reading the
code; **nothing in this document has been run with the mayors in Pods.**

Contents: [1 Summary](#1-summary) · [2 Problem](#2-problem) ·
[3 Goals and non-goals](#3-goals-and-non-goals) · [4 Prior art](#4-prior-art-in-the-repository) ·
[5 Architecture](#5-architecture) · [6 Objects](#6-objects) ·
[7 Managed Dolt](#7-managed-dolt) · [8 The supervisor](#8-the-supervisor) ·
[9 The mayors](#9-the-mayors) ·
[10 Reconciliation](#10-what-reconciliation-creates-and-watches) ·
[11 Mayor Pods](#11-mayor-pods-what-gc-does-and-what-it-needs) · [12 Lifecycle](#12-lifecycle) ·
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

The proposal is a small operator with **two custom resources**:

| Resource | Says | Reconciled into |
|---|---|---|
| `DoltCluster` | "this installation has a managed Dolt" | one or more Dolt StatefulSets, their Services and volumes, and the per-city databases and accounts on them ([§7](#7-managed-dolt)) |
| `City` | "this city should run" | a supervisor (a StatefulSet of one Pod, one volume, one lease), a database and an account on the Dolt, a seeded directory, and — as `gc` creates them — a Pod and a home volume for each of its mayors ([§8](#8-the-supervisor), [§9](#9-the-mayors)) |

What changed since revision 2, and where each point is argued:

1. **`SupervisorPool` is gone: one supervisor per city.** A `City` is a StatefulSet of one
   Pod with its own volume and lease; the settings the pool carried are a `supervisor`
   section of `City`, and the agent-Pod settings an `agents` section. Placement, ceilings,
   autoscale, volumes per ordinal, the move protocol, the per-replica Secret and the city
   list the agent had to apply all go with it ([§6.1](#61-two-crds-and-why-each-earns-its-place),
   [§8.4](#84-what-gets-simpler-than-the-pool)).
2. **Several mayors per city.** A mayor is a `[[named_session]]` of the city's pack; there
   are three kinds — the city mayor, mayors by subject (several sessions of one template),
   mayors by rig (`scope = "rig"`, born with `gc rig add`). The operator **discovers** them
   from `gc`'s API instead of declaring them, so the city stays a directory ([§9.2](#92-where-the-list-comes-from)).
3. **A Pod and a home volume per mayor.** Each mayor runs in a Pod created by `gc`'s
   provider; the operator creates one claim per mayor, named by a function of the session
   name, and keeps it when a rig is removed unless told otherwise. G13 and G21 are asked for
   **N sessions, not one** ([§9.3](#93-one-pod-and-one-home-per-mayor)).
4. **A switch per mayor, and an honest answer on "sleeps by itself, wakes when needed".**
   The operator exposes `state: Auto | On | Off` per mayor, which the city agent turns into
   `gc session wake` / `suspend`. **The automatic form is not available today for a mayor in a Pod**:
   `gc` can wake a session for work or for a mail sent with `--notify`, but cannot put an
   interactive session on the k8s provider to sleep by itself; what that needs is G27 and G28
   ([§9.4](#94-switching-mayors-on-and-off)).
5. **One city per namespace until G3.** Revision 2 blocked several cities in one supervisor
   because the provider's listing, adoption and stop are namespace-wide. That is now **established
   by reading the code**, and it binds one level up: two supervisors in one agent namespace
   adopt and stop each other's Pods. The operator admits one `City` per namespace; G3 is asked
   only to lift that bound, not for any number of mayors ([§8.1](#81-what-gc-does-for-one-city)).
6. **NFS accepted, protected by the lease alone** ([§8.2](#82-the-volume), [§12.4](#124-node-loss-and-the-lease)),
   **no change of the Dolt password at a takeover by default**, and **stage 1 (one supervisor,
   one city) is the final form**, not a step towards a pool ([§17](#17-delivery-plan)).
7. **The delivery plan is redrawn**: the "several cities per supervisor" and "move" stages
   fall; "several cities per namespace" (G3, G19) and "mayors that sleep by themselves" (G27,
   G28) are stages 3 and 4.

Kept from revision 2: managed Dolt by default (one per namespace, a database and an account
per city, partitions and replication in the object but accepted only later), the mayors in
Pods of their own created by `gc`'s provider, recovery from a lost node behind a lease, the
upstream ticket first and stage 1 coded without waiting for the answer, and the three
choices of revision 2 the owner did not object to: the owner is the namespace; the agent-Pod settings
live with the supervisor (now with the city); the API of `gc` stays on the loopback of the Pod.

Three rules from revision 1 still shape everything:

1. **The operator does not redo what `gc` does.** The session provider keeps
   creating and deleting agent and mayor Pods. The operator only does what an *operator
   of the cluster* does by hand today. It does not create or stop agent Pods or mayors' Pods
   (it removes terminated ones, [§12.5](#125-cleaning-up-terminated-agent-pods)),
   never reads the value of a Secret (a commitment about its **code**, not an RBAC
   limit: [§10.3](#103-rbac) says what the rights do and do not prevent), and does
   not enter Pods.
2. **The city stays a directory.** `engdocs/design/machine-wide-supervisor-v0.md:504`
   rejected "Cities as CRDs" because it would replace the directory with a
   database. This proposal does not: a `City` object says *where a directory
   runs and on what database*; the directory remains the source of truth for the
   city's configuration and state — **including its mayors**, which the operator reads
   and never writes ([§4](#4-prior-art-in-the-repository), [§9.2](#92-where-the-list-comes-from)).
3. **Where the binary cannot tell the truth, fix the binary** ([§15](#15-what-this-asks-of-gc)),
   instead of teaching the operator to guess. Liveness never looks at the
   database; the database is reported, never a restart reason.

---

## 2. Problem

Running a city on Kubernetes today means writing, by hand, the glue below. P1–P10
are facts from operating a deployment of `gc` v1.5.1 (plus two local patches) on a
small cluster; P11–P13 are what a first trial of `main` showed, and what a
shared deployment adds; P14 is what a trial of several mayors in one city showed. Each maps to a section of this design.

| # | Observed | Section |
|---|---|---|
| P1 | `GET /v0/city/<name>/status` returned 200 and a normal body while the Dolt server was unreachable (traffic blocked for 6 min); the city could neither read nor write a bead. An external guard that probes Dolt itself had to be written. | [§10.2](#102-probes--and-what-they-are-wired-to), G1 |
| P2 | Start-up takes 3 min 25 s to 12 min between `gc supervisor run` and the city being open; `/v0/city/<name>/status` answers 404 meanwhile. Phases seen in the log: bead store 1–2.5 min, session adoption 4–7 min. A liveness probe or a restart-happy guard kills a healthy start. | [§10.2](#102-probes--and-what-they-are-wired-to) |
| P3 | After a node or host loss, agent Pods stay in `Error` indefinitely (seen in three namespaces). Nothing removes them. | [§12.5](#125-cleaning-up-terminated-agent-pods), G4 |
| P4 | After a Pod restart nothing wakes the mayor: its session exists, with its conversation, but sits asleep. A loop `gc session wake mayor` and then a "you were restarted" message are run from a script. (A trial of `main` with local tmux sessions woke the mayor by itself 22 s after the supervisor started; not yet seen with sessions in Pods.) | [§11.3](#113-waking-the-mayors-and-the-resume-note), G7 |
| P5 | Memory of the supervisor container grows with the number of coder sessions (1.8 GiB with two active tasks, 2.5 GiB with three, 2.3 GiB right after a restart with four sessions). The container, which also hosts the mayor, was OOM-killed three times in two days at 6 GiB. | [§8.3](#83-capacity), [§9](#9-the-mayors) |
| P6 | The mayor and the controller cannot be separated: the supervisor listens on loopback by default, the client refuses plain `http` off loopback, a non-loopback bind with mutations requires a write-auth key, and many commands answer "does not support a remote city yet". | [§11.2](#112-how-the-mayors-talk-to-the-city) |
| P7 | `gc session submit` returned an error ("composer drained but busy state was never observed") although the message was delivered; retrying delivered it twice. Fixed on `main` (`08ec7f0bc`, #5977). | [§11.3](#113-waking-the-mayors-and-the-resume-note) |
| P8 | `gc rig add` against an external Dolt tried user `root` even with `GC_DOLT_USER` set; the workaround is `bd init --server --external …` by hand, then `gc rig add --adopt`. | [§7.5](#75-what-the-account-asks-of-the-binary), G9, G19 |
| P9 | The supervisor's home directory, the city and the mayor's home are node directories or NFS exports mounted by hand. | [§8.2](#82-the-volume), [§13](#13-state-and-backup) |
| P10 | The Pod is a hand-written Deployment (`strategy: Recreate`, "never two supervisors on the same directory") with a shell wrapper that restarts the supervisor 10 s after each exit. | [§10.1](#101-the-supervisor-pod) |
| P11 | The Dolt of reference is `contrib/k8s/dolt-statefulset.yaml`: one StatefulSet, `root` with an empty password and `GRANT ALL` on everything (`:42-51`). Every city that shares it can read and drop every other city's data; every new city means database and credentials made by hand. | [§7](#7-managed-dolt) |
| P12 | A supervisor idling with one empty city held 130 MB in a trial, and each city needs its own volume, RBAC, probes and lease. The owner's decision is **one supervisor per city** (§1), so this cost is accepted and the operator's job is to make it zero manual work; `gc supervisor run` could host several cities (`cmd/gc/cmd_supervisor.go`, registry in `internal/supervisor/registry.go`) and the proposal does not use that. | [§8](#8-the-supervisor) |
| P13 | `gc` of `main` does not recognise `bd` 1.4.0-rc.4 (its command tree matches no pinned inventory: 1.3.0, 1.3.2, 1.3.4) and opens the city in single storage; `bd` 1.4 refuses a Dolt server older than 2.6.0; `gc` wants the `dolt` binary 2.6.0+ (`internal/doltversion/doltversion.go:17`). Versions have to be pinned together. | [§7.6](#76-versions), [§10.1](#101-the-supervisor-pod) |
| P14 | One city, several mayors, in one supervisor with local sessions: a second and third mayor of one template (`[[named_session]]`) were active 17 s after the pack was edited; one rig-scoped mayor per rig appeared 20–40 s after `gc rig add`; five mayors and one helper session held 1.8 GB (about 300 MB each); a city mayor and a rig mayor exchanged `gc mail` in 2 min 20 s. `gc session suspend` stopped a mayor and `gc session wake` restarted it with `--resume`; but a mayor with `mode = "on_demand"` and `idle_timeout = "1m"` never went to sleep (observed 5 and 18 min), and mail to a suspended mayor did not wake it (3 min). | [§9](#9-the-mayors) |

None of these is exotic. Together they are the reason an operator is worth
having: the cluster is the supervisor of the supervisor, and it should be told
what "healthy" means.

---

## 3. Goals and non-goals

### Goals

- **G-1 Declare a city as a cluster object.** One manifest, with every default,
  produces a running city: a database and an account on the managed Dolt, its own
  supervisor, a directory, a mayor.
- **G-2 Honest health.** Start-up, readiness and liveness mean three different
  things and are wired to different signals ([§10.2](#102-probes--and-what-they-are-wired-to)).
  Dolt reachability is reported but never causes a restart.
- **G-3 Safe restarts, upgrades and node loss.** At most one supervisor writes a
  city directory at any time, enforced by a lease and not by hope; graceful stop
  with sessions preserved; version changes are explicit.
- **G-4 Recovery without a human.** After a Pod restart the mayors that are meant
  to be awake are awake and told what happened; after a node loss **the supervisor**
  comes back by itself after a delay, on storage that allows it (**the mayors' Pods
  and the agent Pods on the lost node do not**: they need the `out-of-service` taint
  or the deletion of the `Node`, [§12.4](#124-node-loss-and-the-lease), point 6);
  dead agent Pods are removed.
- **G-5 Several mayors, switched on and off.** A city has as many mayors as its
  configuration declares (a city mayor, mayors by subject, a mayor by rig), each in
  a Pod of its own with a home of its own, each switched on or off from the `City`
  object ([§9](#9-the-mayors)). More cities means more `City` objects, each with its
  own supervisor: no placement, no pool.
- **G-6 Keep state on volumes and in Dolt.** The city directory and each mayor's
  home are persistent; beads are in Dolt; both snapshot-able.
- **G-7 Least privilege.** The operator, the supervisor, the mayors and the agent
  Pods get the smallest RBAC that works; a city's account sees only its databases;
  Secrets are referenced, never copied, and the operator's code reads none (a
  commitment of behaviour, qualified in [§10.3](#103-rbac)).
- **G-8 Testable on kind.** Every delivery stage ([§17](#17-delivery-plan)) runs on
  a `kind` cluster; `contrib/k8s/kind/harness.sh` already shows how.

### Non-goals

- **Not managing agent Pods.** Creating, listing, stopping and observing agent
  Pods stays in `internal/runtime/k8s`. The operator never creates a Pod named
  like an agent session. (It *removes* terminated ones, [§12.5](#125-cleaning-up-terminated-agent-pods);
  that is garbage collection, not management.) **The mayors' Pods are therefore not
  created by the operator either** ([§9](#9-the-mayors)): the operator only
  prepares their volumes and, on request, asks `gc` to suspend or wake a mayor.
- **Not a second source of truth for city configuration.** Agents, formulas,
  orders, packs, rigs and named sessions live in the city directory
  (`city.toml`, `pack.toml`, `orders/`, …; `internal/citylayout/layout.go:13-32`).
  The operator seeds the directory once and never rewrites it, with two named
  exceptions that are not configuration: the Dolt credentials file and the
  registration in the supervisor's registry ([§10.4](#104-the-city-agent)).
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
- **No scheduling of mayors by demand in v1alpha1.** The operator switches a mayor
  on or off when the `City` says so. "Sleeps by itself, wakes when needed" is a
  property of `gc`'s lifecycle, which does not give it today on a Pod
  ([§9.4](#94-switching-mayors-on-and-off)); the operator exposes it as soon as `gc`
  does, and does not rebuild it on the outside.

---

## 4. Prior art in the repository

| Existing | What it gives | What is missing |
|---|---|---|
| `internal/runtime/k8s/` — native session provider | Agent Pods labelled `app=gc-agent`, `gc-session`, `gc-agent` with `RestartPolicy: Never` and no `ownerReferences` (`pod.go:628-650`); restricted-PSS defaults (`internal/runtime/k8s/AGENTS.md`); Secret projection (`internal/config/k8s_secret_projection.go`) | The listing is every Running `gc-agent` Pod of the namespace and says so in a comment (`provider.go:1002-1011`): not city-scoped, Running only; nothing sweeps dead Pods; no persistent volume for a session ([§11.1](#111-what-the-provider-does-today)) |
| `gc supervisor run` — a registry of cities | A registry (`$GC_HOME/cities.toml`, `internal/supervisor/registry.go`), `/v0/cities` with a `running` flag per city (`internal/api/supervisor.go:22-29`), per-city routes, per-city locks. It can host several cities; **the operator uses it with exactly one** | Facts in [§8.1](#81-what-gc-does-for-one-city) |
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
and the city remains a directory on a PersistentVolume. Revisions 2 and 3 sharpen the
point rather than blurring it: the `City` object holds **no configuration of the
city** — not its agents, formulas or orders — and there is still no database of
cities beyond the cluster's own. We cite the earlier decision so the maintainers
can say whether that distinction is enough. The same document says what it expects
of several cities in one supervisor — "one supervisor bug takes down all cities",
"CPU/memory pressure is shared", tenant isolation not implemented
(`machine-wide-supervisor-v0.md:397-422,443-452`). This proposal does not pay that
price: **one city per supervisor**, so none of those limits is crossed by the operator.

---

## 5. Architecture

```
 kubectl apply  DoltCluster   City        (namespaced, gascity.com/v1alpha1)
                     │          │
                     └──────────┘
                gascity-operator (controller-runtime)
                          │ owns (ownerReferences)
 ┌────────────────────────┼─────────────────────────────────────────────────────┐
 │ namespace "example" — the owner; one City until G3, one DoltCluster by default │
 │                                                                                │
 │  Dolt  StatefulSet example-dolt-0 (+ Service)   PVC data, privileges.db         │
 │    │   databases:  example_city …              accounts: one per city          │
 │                                                                                │
 │  provisioner Jobs ── (admin Secret mounted; operator never reads it)           │
 │                                                                                │
 │  StatefulSet example-city (1 replica)   Lease example-city  (coordination.k8s.io)│
 │    Pod example-city-0  ── PVC data   /cities/<cityName>/   Secret example-city-dolt│
 │     └ container gc:  tini → city-agent → gc supervisor run                     │
 │         city-agent: lease keeper · seed · credentials file · register once ·   │
 │                     discover mayors · switch · wake + note · /state            │
 │                                                                                │
 │  mayors, one Pod each (created by gc's provider, not by the operator):          │
 │     Pod example-city-mayor              ── PVC gc-home-mayor-…            (city)│
 │     Pod example-city-mayor-research     ── PVC gc-home-mayor-research-…   (subj.)│
 │     Pod example-city-alpha--rig-mayor   ── PVC gc-home-alpha-rig-mayor-…  (rig) │
 │       Pod names come from gc's session_template, claim names from the identity; │
 │       the operator prepares the PVCs from what the city agent discovers (§9.3)  │
 │                                                                                │
 │  agent Pods  app=gc-agent …  ◄── created by gc's provider; the operator only    │
 │     sweeps dead ones                                                           │
 └────────────────────────────────────────────────────────────────────────────────┘
```

The operator runs once per cluster (or per tenant, [§14](#14-owners-and-security)) as
an ordinary Deployment. It never runs inside an owner's namespace.

Who talks to whom: the operator talks to the Kubernetes API, to Dolt's TCP port
(a plain connect, [§10.2](#102-probes--and-what-they-are-wired-to)) and to the
city agent's `/state` endpoint ([§10.5](#105-control-path)). It never calls the
supervisor's API, never opens a SQL session (Jobs do, [§7.2](#72-databases-and-accounts-per-city)),
and never reads the value of a Secret. The mayors talk to each other by `gc mail`
([§9.5](#95-what-a-mayors-pod-sees)), which is not the operator's business.

---

## 6. Objects

### 6.1 Two CRDs, and why each earns its place

Every CRD is an API to version, document, RBAC and migrate. Revision 2 kept three
(`DoltCluster`, `SupervisorPool`, `City`); with one supervisor per city the second no
longer earns its place. For each candidate, what could have stayed a field:

| Candidate | Decision | Reason, and what the alternative would cost |
|---|---|---|
| `City` | **Keep** | The unit with its own lifecycle: one directory, one database binding, one supervisor, its mayors. Everything a user edits day to day. Cannot be a field of anything. |
| `DoltCluster` | **Keep** | The managed Dolt outlives every city and is shared by the cities of one namespace; its storage, version, number of servers and replication change at their own pace and are operated differently from supervisors (an upgrade of Dolt is not an upgrade of `gc`). **It could be `City.spec.dolt` if a Dolt were never shared by two cities**; we keep it separate because sharing is the point of managed Dolt, and because partitions and replicas are about Dolt, not about a city. |
| `SupervisorPool` | **Dropped** (kept in revision 2) | It existed for four reasons, none of which survives. (1) *Many cities share a pool*: now one supervisor per city. (2) *Replica count, placement, capacity, autoscale, the volume per ordinal*: gone with the pool ([§8.4](#84-what-gets-simpler-than-the-pool)). (3) *The default agent-Pod settings*: they are environment variables of **one** supervisor, hence of one city; they become `City.spec.agents`. (4) *A rolling update of its own*: a StatefulSet of one replica per city rolls independently. What remains, the supervisor's image, resources, storage, lease and secrets, is `City.spec.supervisor`. **The one thing a pool gave that a field does not is a place for settings shared by several cities** (one image, one storage class): the answer is **operator-wide defaults** below, not an object nobody would write by hand per city. |
| `Rig` | Rejected | A rig is declared in the city's configuration; a `Rig` object would be a second, drifting copy of what `gc rig add` and `city.toml` already say. Its database *is* a concern of the operator (the account must be granted on it): that is the list `City.spec.dolt.databases`, a field, not an object ([§7.2](#72-databases-and-accounts-per-city)). |
| `Mayor` | Rejected | A mayor is a named session of the city (`[[named_session]]`) that `gc` itself creates, wakes and sleeps. The operator **discovers** them, prepares a volume for each and can switch each ([§9](#9-the-mayors)); the list is the city's configuration and is **not** copied into an object, which would be the second source of truth the `City` must not be ([§4](#4-prior-art-in-the-repository)). What the owner can say about one mayor (`state`, a size) is a list entry of `City.spec.mayors.sessions`; what the operator sees is `City.status.mayors`. |
| `DoltDatabase` / `DoltAccount` | Rejected | One database and one account per city is *derived* state of `City`; it is shown in `City.status.dolt`. Separate objects would be created by nobody but the operator and edited by nobody. Revisit if cities ever need several accounts. |
| `CityBackup` / `CityRestore` | Deferred | One-shot actions fit a CR (they have a start, an end, a result). v1alpha1 uses volume snapshots; a CRD is added only if a field and a condition prove too small (stage 5). A *move* is a restore on another volume: no object of its own. |

The API group below, `gascity.com`, is a placeholder: **the group name and the
`v1alpha1` version are the maintainers' call.**

**Defaults that make a city a few lines.** Two places, neither an object a user owns:

- **Operator-wide defaults**, a ConfigMap read by the operator (`supervisor.image`,
  `agents.image`, the storage class, the resource requests): they are read when a `City`'s
  StatefulSet is **created** and written into it, so **a later change of a default never rolls
  an existing city** — the operator never changes an image on its own. A city adopts a new
  default when its owner sets the field.
- **The `DoltCluster` named `default`** that the install bundle creates in an owner's
  namespace (`defaults.create: true`: a kustomize base in stage 1, a value of the Helm chart from
  stage 2). A `City` without `dolt.clusterRef` uses it. Without it the `City` stays `Pending` with
  reason `NoDolt`; the operator never creates a Dolt on its own because a `City` was applied (an
  object a user did not write is an object a user does not own).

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

### 6.3 `City`

**What it is.** One Gas City: a supervisor of its own (a StatefulSet of one Pod), its
directory seeded once, a database and an account on a Dolt, a lease, and the mayors that
`gc` creates in Pods of their own.

| Field | Type | Meaning |
|---|---|---|
| `cityName` | string, default `metadata.name` | The name under which the supervisor knows the city, used in every `/v0/city/<cityName>/…` route. In `gc` it is a `gc register --name` alias if one was given, else the **site-bound workspace name** (`.gc/site.toml`), else the legacy `workspace.name` of `city.toml`, else **the base name of the city directory** (`cmd/gc/cmd_register.go:27-31`, `internal/config/site_binding.go:20,85`, `internal/cityinit/config.go:41-49`, `internal/supervisor/registry.go:102-113`), and must match `validCityName`. The operator makes it deterministic: the directory is `/cities/<cityName>` on the city's volume, and the seed fails if `.gc/site.toml` or `city.toml` carries a conflicting workspace name ([§10.4](#104-the-city-agent)). |
| `dolt` | `{clusterRef: {name}, databases: []string}` | The managed Dolt (default `default`, same namespace, a name-only reference). The city's own database is always created; **`databases` lists additional database names the account must reach** — in practice the databases of the city's rigs, which `gc` names after each rig's issue prefix (`cmd/gc/beads_provider_lifecycle.go:928-959`) ([§7.2](#72-databases-and-accounts-per-city)). |
| `dolt.external` | `{host, port, database, credentialsSecretRef}` | A city on an external server that is *not* a `DoltCluster`. Mutually exclusive with `clusterRef`. |
| `source` | object | Seed for the city directory, applied **once**. One of `git{url, ref, path, credentialsSecretRef}`, `configMap{name}`, `existing{}` (adopt a populated directory on the city's volume — the migration path). `credentialsSecretRef` must name a Secret in `supervisor.secretMounts`. |
| `supervisor` | `{image, imagePullSecrets, versions, resources, nodeSelector, tolerations, affinity, envFrom, terminationGracePeriodSeconds, startupBudget, storage, secretMounts, recovery}` | The supervisor Pod ([§8](#8-the-supervisor), [§10.1](#101-the-supervisor-pod)). `image`: holds `gc`, `bd`, the `dolt` client and `curl`, versions pinned together ([§7.6](#76-versions)); default from the operator defaults. `versions.gc` is compared with `/health` `version` (`huma_handlers_supervisor.go:286`) and raises a condition on drift (informational; `versions.bd` stays **dropped**, `/health` does not report it, `huma_handlers_supervisor.go:40-46`). `envFrom`: Secret references for provider credentials (a long-lived model token). `terminationGracePeriodSeconds` default 60 (must exceed `daemon.shutdown_timeout` + 15 s, `config.go:2973-2990`, for one city); the city agent **relays SIGTERM to `gc` and waits for it to exit before it releases the lease**. `startupBudget` default `30m`: an **operator-side timer**, never a restart ([§10.2](#102-probes--and-what-they-are-wired-to)). `storage`: `{size, storageClassName, accessMode, reclaimPolicy}`, **one claim**, `ReadWriteOnce` (default) or `ReadWriteMany` (NFS-like, `fencing: LeaseOnly`); `ReadWriteOncePod` is not offered ([§8.2](#82-the-volume)). `secretMounts`: Secrets mounted **into the supervisor Pod** (credentials for a private `git` seed); the volumes of a Pod are fixed at its creation, so changing the list rolls the Pod. `recovery`: `{nodeLoss: Wait \| ForceDeleteAfter, forceDeleteAfter, rotateOnTakeover, lease{duration, renewDeadline, retryPeriod}}` ([§12.4](#124-node-loss-and-the-lease)); defaults `Wait`, `rotateOnTakeover: false` (**the owner's decision: no change of the Dolt password at a takeover by default**), lease `120s` / `90s` / `15s`. |
| `agents` | `{image, prebaked, resources, priorityClassName, nodeSelector, tolerations, affinity, podSecurity, cleanup, secretEnv[], secretMounts[]}` | Settings of **every Pod the provider creates for this city: the agent Pods and the mayors' Pods**. They are projected to the `GC_K8S_*` variables of the supervisor process (`config.go:2026-2065`; `provider.go:90-161`) — **on the `City`, because the supervisor is the city's, so the environment is too** (revision 2 had to put them on the pool; G20 falls). **One value of CPU and memory serves every Pod**, mayor or coder (`provider.go:156-159`; G25). **The agent namespace is not a field: it is always the city's own namespace** (`GC_K8S_NAMESPACE` by the downward API): the mayors' claims, the projected Secrets (resolved only in the owner's namespace, [§14](#14-owners-and-security)), the `<city>-agent` ServiceAccount, the supervisor's `pods` rights (a namespaced RoleBinding) and Dolt's `NetworkPolicy` are all local to one namespace, and a different agent namespace would need cross-namespace RBAC, claims, Secrets and policies, which this design does not do. `cleanup: {failedPodTTL: 1h, succeededPodTTL: 10m}`. `secretEnv`/`secretMounts`: Secret references projected into the Pods; **written into the seeded `city.toml` `[session.k8s]` at seed time** (these two keys are the ones read from TOML, `cmd/gc/providers.go:1426-1428`), so later changes are made in the city, not by the operator. |
| `mayors` | `{citySession, wake, resumeNote, storage, orphanPolicy, orphanGrace, sessions[]}` | The mayors, which the operator **discovers** ([§9](#9-the-mayors)); nothing here declares one. `citySession` (default `mayor`) names the city mayor for display and for the wake. `wake` (default `true`): the city mayor is woken once per supervisor start if it is not awake ([§11.3](#113-waking-the-mayors-and-the-resume-note)). `resumeNote`: `{text}` or `{configMapKeyRef}`, delivered once per supervisor start to each mayor that is awake then. `storage`: `{size, storageClassName}`, the **home volume of each mayor**, default `2Gi` ([§9.3](#93-one-pod-and-one-home-per-mayor)). `orphanPolicy` (`Retain` default \| `Delete`) and `orphanGrace` (default `24h`): what becomes of the volume of a mayor that disappears from the list. `sessions[]`: `{name, state}` — **one entry per mayor the owner wants to switch**, `state` one of `Auto` (default: `gc` decides), `On`, `Off` (`OnDemand` is reserved and refused until `gc` can honour it) ([§9.4](#94-switching-mayors-on-and-off)). |
| `deletionPolicy` | `Retain` (default) \| `Delete` | What happens to the city's directory, its mayors' volumes and its database when the `City` is deleted ([§12.6](#126-deletion)). The account is always dropped. |
| `suspend` | bool | Scale the StatefulSet to zero with SIGTERM in preserve mode (`cmd_supervisor.go:325,454`): **the sessions keep running**, including the mayors' Pods, until their own lifecycle ends them; the volume, the directory, the database and the account stay. It is **not** an unregister: an unregister in `gc` is always destructive and stops the sessions ([§8.1](#81-what-gc-does-for-one-city)). |

```yaml
status:
  observedGeneration: 4
  phase: Ready                 # Pending | Provisioning | Seeding | Starting | Ready | Degraded | Suspended | Failed
  dolt:
    cluster: default
    server: 0
    database: example_city     # name only (`-` becomes `_`, §7.2)
    account: u_3f9a1c7e        # name only (`u_` + 8 hex); the password is in a Secret the operator never reads
    credentialsGeneration: 2   # bumped by a rotation (§7.2)
  supervisor:
    podName: example-city-0
    podUID: 6d3c…              # the Pod instance the notes were last delivered for
    version: v1.6.0            # as reported by the city agent; empty until it reports
    lease: {holder: 6d3c…, renewedAt: "…"}
    fencing: LeaseOnly         # LeaseAndAttach | LeaseOnly | None   (§8.2, §12.4)
  mayors:                      # discovered, §9.2
    - identity: mayor          # the city mayor
      kind: City               # City | Subject | Rig
      mode: always             # as `gc` reports it
      state: active            # gc's state: active | asleep | suspended | creating | reserved-unmaterialized | …
      desired: Auto            # what spec.mayors.sessions asks (Auto if not listed)
      volume: {name: gc-home-mayor-a1b2c3, phase: Bound}
    - identity: alpha/rig-mayor
      kind: Rig
      mode: always
      state: asleep
      desired: Off
      volume: {name: gc-home-alpha-rig-mayor-9f8e7d, phase: Bound}
  agents:
    running: 3
    sweptTotal: 2              # dead Pods removed by the operator
  conditions:
    - {type: Provisioned,      status: "True"}   # database, account, grants, the city's Secret
    - {type: SeedComplete,     status: "True"}
    - {type: Registered,       status: "True"}   # the registry lists the city
    - {type: CityOpen,         status: "True"}   # /v0/cities says running (§10.2)
    - {type: StoreReachable,   status: "True"}   # informational: never restarts anything
    - {type: MayorsDiscovered, status: "True"}   # the last /status read succeeded
    - {type: MayorAwake,       status: "True"}   # the city mayor, and every session with desired On
    - {type: NodeLossSafe,     status: "True"}   # False if the volume is node-local (§12.4)
    - {type: Ready,            status: "True"}
```

`status` carries identities, counts, timestamps and booleans. It never carries a
Secret value, an error body from the supervisor or Dolt, or a session transcript
([§14](#14-owners-and-security)).

### 6.4 The minimal city, and a complete example

**One city, everything default** (the install bundle created the `default` `DoltCluster`; the operator
defaults name the images):

```yaml
apiVersion: gascity.com/v1alpha1
kind: City
metadata: {name: example-city, namespace: example}
spec:
  source: {git: {url: https://git.example/team/example-city.git, ref: main}}
```

That is the whole manifest. It gets: a database `example_city` and an account `u_<8 hex>` on the
`default` Dolt; a supervisor of its own with a 20 Gi volume; `/cities/example-city` seeded from `git`; the
city mayor, and a 2 Gi home volume for it and for every other named session that appears later (a mayor by
subject, a mayor by rig); the city mayor woken after every start with the default note. **Nothing about the
mayors is declared**: they come from the pack.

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
kind: City
metadata: {name: example-city, namespace: example}
spec:
  cityName: example-city
  dolt:
    clusterRef: {name: default}
    databases: [example_rig_api]      # the database of a rig named by its issue prefix
  source:
    git:
      url: https://git.example/team/example-city.git
      ref: main
      credentialsSecretRef: {name: example-git-credentials}   # listed in supervisor.secretMounts
  supervisor:
    image: registry.example/gascity/gc:1.6.0
    versions: {gc: "1.6.0"}
    resources: {requests: {cpu: "1", memory: 2Gi}, limits: {memory: 4Gi}}
    envFrom: [{secretRef: {name: example-model-token}}]
    storage: {size: 20Gi, storageClassName: shared-nfs, accessMode: ReadWriteMany}   # NFS: LeaseOnly
    startupBudget: 30m
    secretMounts:
      - {secret: example-git-credentials, mountPath: /secrets/example-git-credentials}
    recovery:
      nodeLoss: ForceDeleteAfter
      forceDeleteAfter: 10m
      lease: {duration: 120s, renewDeadline: 90s, retryPeriod: 15s}
  agents:
    image: registry.example/gascity/gc-agent:1.6.0
    prebaked: true
    resources:
      requests: {cpu: 200m, memory: 512Mi}
      limits:   {cpu: "2",  memory: 2Gi}
    priorityClassName: gascity-agents
    secretMounts:
      - {secret: example-model-credentials, mountPath: /etc/gascity/credentials}
  mayors:
    citySession: mayor
    storage: {size: 2Gi}
    orphanPolicy: Retain
    orphanGrace: 24h
    sessions:
      - {name: mayor-infra, state: Off}        # asleep until the owner says On
      - {name: alpha/rig-mayor, state: Auto}   # gc decides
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
  `NetworkPolicy` that admits only the owner's supervisor Pods, agent and mayor Pods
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
| Provisioner identity | A ServiceAccount with `get/create/update/patch` on Secrets **in the owner's namespace**, granted by a namespaced RoleBinding to a ClusterRole the chart ships (the operator holds `bind` on it, not the rules — the same device as [§10.3](#103-rbac)). RBAC cannot restrict `create` to a name, and the admin Secret and each city's Secret live in the same namespace, so the rule is namespace-wide for the Job's lifetime; the Job is the operator's own code and lives seconds |
| City account | `u_<8 hex of sha256(namespace/cityName)>`: stable, short, free of the characters a city name may carry. The database is `<cityName with - → _>`, suffixed with 4 hex digits if two cities on one server would collide |
| City password | Random, generated by the Job, written **into the city's own Secret `<city>-dolt`** (key `password`, plus a non-secret key `generation`), mounted by the supervisor Pod |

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
4. Write the password into the city's Secret `<city>-dolt`, then exit 0. The operator
   reads only the Job's status.

**Why a Secret per city, and why before the Pod.** With one supervisor per city the
Pod's volume list is known when the `City` is created, so the city's Secret is an
ordinary `secret` volume of its StatefulSet; the provisioner Job runs **first** and
the StatefulSet is created after it succeeds (revision 2's "one Secret per replica,
keys added later" and its refresh question disappear with the pool). A **rotation**
does change a Secret under a running Pod: the kubelet refreshes a mounted Secret on
its sync period — **(unverified: the delay; it is not instant)** — and the city
agent ([§10.4](#104-the-city-agent)) copies the key into the city's `.beads/.env`
whenever it changes.

**Why a file and not the process environment.** `gc` resolves the Dolt user from
`GC_DOLT_USER` *first*, then from the scope's `.beads/config.yaml`
(`internal/doltauth/auth.go:84-89`), and the password from `GC_DOLT_PASSWORD`
first, then the scope's `.beads/.env` (`BEADS_DOLT_PASSWORD`), then
`BEADS_DOLT_PASSWORD`, then `~/.config/beads/credentials` keyed by host and port
(`internal/doltauth/auth.go:95-122`). A process-wide `GC_DOLT_USER`/`GC_DOLT_PASSWORD`
would take precedence over the city's own account (and over every rig scope's), and the
credentials file keyed by `host:port` cannot tell two accounts on one server apart. So
**the supervisor Pod sets neither variable**, and the city's user is in its
`.beads/config.yaml` (written at seed time, [§10.4](#104-the-city-agent)) and its
password in `<city>/.beads/.env`. Rig scopes have their own `.beads/`
directories and so need the same file: whether the agent must write one per
rig scope **is not established (U13)**.

**Rotation.** An annotation `gascity.com/rotate-dolt-credentials: "<any new
value>"` on the `City` re-runs the Job with a new password and bumps
`status.dolt.credentialsGeneration`. The Job writes the generation as a second
key (`generation`, not secret) of the city's Secret that the city agent reports in `/state`
([§10.5](#105-control-path)); the city agent also checks, with its own login, that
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
| `gc init` with the newer transport flags (`cmd/gc/init_hosted_dolt.go:277-286`) | Records host, port and database only: **the user is never written to disk**. The plain `--dolt-host` path does write `dolt.user` (`:511-525`) | Write the user in both paths — the operator uses the plain path ([§10.4](#104-the-city-agent)) |
| `internal/doltauth/auth.go:84-122` | Environment first, then scope file | **No change**, but the supervisor Pod must not set `GC_DOLT_USER`/`GC_DOLT_PASSWORD` |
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

## 8. The supervisor

One `City` = one StatefulSet of **one** Pod running `gc supervisor run` for **one**
city, one volume, one lease. Revision 2 spread cities over a pool of replicas;
that is gone ([§8.4](#84-what-gets-simpler-than-the-pool)).

### 8.1 What `gc` does for one city

All of this is read from the code at `a34ec5761`; nothing was run, except where
the trial of 2026-12-04 is named.

| Question | What the code does |
|---|---|
| **How is a city registered?** | `$GC_HOME/cities.toml`, TOML `[[cities]] path, name`, rigs and pending requests (`internal/supervisor/config.go:289-292`, `registry.go:31-61`); a read-modify-write is guarded by a flock on `cities.toml.lock` and an atomic rename (`registry.go:341-369`); re-registering a path is a no-op (`registry.go:130-147`). The operator registers **one** city, once. |
| **Is a registration picked up by a running supervisor?** | **Yes, without a restart.** A ticker runs a reconcile every `patrol_interval` (default 10 s) and a SIGHUP or the socket `reload` command triggers one at once (`cmd/gc/cmd_supervisor.go:1836-1874,720-732`; `internal/supervisor/config.go:160-163`). `gc register` writes the registry, makes sure a supervisor runs, asks it to reload and waits for the city to run (`cmd/gc/cmd_supervisor_city.go:465-508`). With one city this matters once, at first start. |
| **How is the city started?** | Config, controller lock, bead store, formulas, session provider, image check, runtime, socket, adoption barrier, then `running` (`cmd/gc/cmd_supervisor.go:2191-2909`, phase list `cmd/gc/city_registry.go:472-479`). A failed start has its own backoff (10 s up to 5 min, 1 h for structural failures) and panics are recovered per city (`cmd/gc/cmd_supervisor.go:1997-2010`). The boot concurrency (2 by default, `supervisor_boot_schedule.go:23-39`) is irrelevant with one city. |
| **What says the city is up?** | `GET /v0/cities` lists `{name, path, running, status, error, phases_completed}` (`internal/api/supervisor.go:22-29`) and stays open with read-auth on (`huma_handlers_supervisor.go:249-256`). `running` is the signal; a failed city shows `init_failed` under its **directory base name**, not its registered name (`city_registry.go:539-557`). **`/health` is not per city**: always `"ok"`, with a `startup` block describing the first city of a list (`huma_handlers_supervisor.go:258-293`, `city_registry.go:512-517`, inferred) — with one city that block is that city, which the agent still does not use ([§10.2](#102-probes--and-what-they-are-wired-to)). |
| **What does removing the city do?** | **Always destructive.** Cancel, wait `shutdown_timeout` (then up to 5× that, forced), quiesce, shut the bead provider down; sessions get a graceful two-pass stop and the tmux server is torn down (`cmd/gc/cmd_supervisor.go:1385-1457,2047-2072`, `cmd/gc/city_runtime.go:5410-5496`). We found no unregister that keeps the sessions. |
| **And SIGTERM?** | With `GC_SUPERVISOR_PRESERVE_SESSIONS_ON_SIGNAL=1` the city is stopped **keeping sessions and the bead provider** (`cmd/gc/cmd_supervisor.go:449-458,1898-1935`; `city_runtime.go:5376-5379`). That is what a rolling update and a Pod restart rely on. |
| **A directory that disappears** | After **3 consecutive reconcile cycles** (about 30 s) the supervisor **unregisters a city whose directory is absent** (`staleCityDirAbsentThreshold = 3`, `cmd/gc/cmd_supervisor.go:1972,2232-2265`). A volume that is briefly unmounted loses the registration silently (G23). The city agent re-registers ([§10.4](#104-the-city-agent)), which makes this self-healing but not free. |
| **Ports** | One API port per supervisor (default 8372); a city's `[api] port` is ignored (`cmd/gc/cmd_supervisor.go:2469-2473`). |
| **Locks** | All are `flock(2)`, not pid files (`internal/platform/filelock/filelock_unix.go:13-31`). Supervisor lock: `<RuntimeDir>/supervisor.lock`, exclusive and non-blocking (`cmd/gc/cmd_supervisor.go:233-256`), and **`RuntimeDir()` returns `GC_HOME` first whenever `GC_HOME` is set to anything other than `$HOME/.gc`, and only otherwise `$XDG_RUNTIME_DIR/gc`** (`UsesIsolatedGCHomeOverride`, `internal/supervisor/config.go:264-287`). City lock: `<city>/.gc/controller.lock`, exclusive, held for the city's whole life (`cmd/gc/controller.go:127-141`). **Their behaviour on a network filesystem, and what happens when a lock is lost, is not established (U2).** |
| **The k8s provider's settings** | The provider is *constructed* once per city but reads namespace, image, context, CPU/memory, service account, prebaked and scheduling **from the supervisor's environment** (`internal/runtime/k8s/provider.go:120-171,223-241`; `cmd/gc/runtime_registry.go:90-91`, `providers.go:1426-1437`). With one city per supervisor **environment variables are per city**, so the pool-wide compromise of revision 2 (and G20, per-city settings read from `city.toml`) is not needed. `GC_SESSION` overrides the city's provider. |

**Cities that share a namespace — established, not inferred.** The Pods the provider
builds for sessions carry the labels `app=gc-agent`, `gc-session=<label>`,
`gc-agent=<alias or agent>` and one annotation (`gc-session-name`); **no label names the
city or the supervisor** (`internal/runtime/k8s/pod.go:445-452,628,636-640`). The listing
selects `app=gc-agent` in phase Running and says itself that it is "complete but not
city-scoped" (`provider.go:978-999,1002-1011`); the selector is hard-coded and there is no
option to scope it (`:980`). What follows from it, read in the code:

- **The adoption barrier** lists with no prefix (`cmd/gc/adoption_barrier.go:75`) and adopts every
  running Pod that has no open bead *in the city's own store*, creating a session bead for it
  and, when the Pod has no instance token, writing a new one into it (`adoption_barrier.go:130-193,237-242,265-288,304,330-357`;
  `provider.go:838-846`). A city started in a namespace where another city's Pods run **adopts
  those Pods**.
- **A city's shutdown stops every listed Pod**: the stop list is built from
  `ListRunningWithAttestation(sp, "")` and every name becomes a stop target; the beads only add
  metadata (`cmd/gc/city_runtime.go:5410,5465-5478`, `cmd/gc/session_lifecycle_parallel.go:6351-6420`).
  So **stopping city A deletes city B's running Pods**; standalone `gc stop` does the same for
  everything not in its desired set, and its comment assumes "per-city socket isolation"
  (`cmd/gc/cmd_stop.go:1203-1204,1214-1236`).
- **Starting** a session whose Pod name another city already uses gets `ErrSessionExists`, or,
  if that Pod's tmux is dead past a 360 s grace, **deletes the other city's Pod**
  (`provider.go:285-329`).
- The one guard that exists, `ListRunningShared`, is used only to confirm a stop
  (`cmd/gc/cmd_stop.go:1274,1323`); the ownerless-reap fence compares `GC_CITY_PATH`, which the Pod
  rewrites to `/workspace` (`cmd/gc/runtime_ownerless_reap.go:129-137`, `pod.go:834-835`), so it does
  not hold there either (inferred).
- `session_template = "{{.City}}-{{.Agent}}"` (`contrib/k8s/example-city.toml:26`) only makes the
  *names* distinct; adoption and shutdown still list with `""`.

**Consequence, and the line it draws.** Revision 2 allowed several cities in one
supervisor and had to forbid them for this reason. Revision 3 has one city per
supervisor and **the same reason still binds one level up**: *two `City` objects in one
Kubernetes namespace would be two supervisors with two providers in one agent
namespace*, each able to adopt and stop the other's Pods. Until `gc` scopes its
listing, adoption and stop to the city (**G3**), **the operator admits one `City` per
agent namespace**, and that is the only isolation that exists today. Stage 1 enforces it
the way revision 2 enforced its bounds, without an admission webhook (the webhook is stage
2): the controller sets `Ready=False`, reason `OnlyOneCityPerNamespace`, on every `City`
of a namespace except the oldest by `creationTimestamp`, and creates nothing for it; the
install bundle's `City` CRD carries no field that could name another namespace. Stage 2's
webhook moves the same refusal to admission time. **What G3 buys is no longer "a second city
per supervisor" but "a second city per namespace"**, hence a second city on the same managed
Dolt ([§7](#7-managed-dolt)); until then a namespace has one `City` and, in practice, one
`DoltCluster` for it. Several cities in several namespaces are fine today, each with its own
`DoltCluster`; whether a `City` may use the `DoltCluster` of another namespace is not designed
([§16](#16-alternatives-rejected)).

### 8.2 The volume

One claim, `data`, from the StatefulSet's `volumeClaimTemplates`, two `subPath`s of it
and two emptyDirs:

| Mount | subPath | Content |
|---|---|---|
| `/cities/<cityName>` | `city/` | the city directory (the mount path fixes its base name, which is the city's default name) |
| `/gc-user/.gc` (= `$HOME/.gc`, the default `GC_HOME`) | `gc-home/` | the registry `cities.toml`, `supervisor.toml`, `secrets.env` |
| `/gc-user` (`HOME`) | *emptyDir* | the rest of the supervisor user's home (nothing in it is kept) |
| `/run/gc` (`XDG_RUNTIME_DIR`) | *emptyDir* | the supervisor lock and its control socket |

The **rigs'** directories are on this volume too: a rig is a path that `gc rig add` records
and the supervisor reads (`cmd/gc/cmd_rig.go:149`); the operator puts none anywhere and the
seed's `source` is the city directory only. Where the rigs' working copies live, how large
they are and how they get there (a clone by the mayor, an `existing{}` volume) is the city's
business; **what it costs a rig-scoped mayor in a Pod is in [§9.5](#95-what-a-mayors-pod-sees)**.

**`GC_HOME` is deliberately not set.** `RuntimeDir()` ignores `XDG_RUNTIME_DIR` as soon
as `GC_HOME` differs from `$HOME/.gc` (`internal/supervisor/config.go:264-287`), so
`GC_HOME=/some/volume` would put the supervisor lock and its Unix socket on the
volume. The operator instead **sets `HOME=/gc-user`** (an emptyDir) and mounts the
volume's `gc-home/` at `/gc-user/.gc`, which *is* the default home, so
`UsesIsolatedGCHomeOverride()` is false and `XDG_RUNTIME_DIR=/run/gc` applies.
The registry (`RegistryPath()` is `DefaultHome()/cities.toml`) stays on the volume;
the lock and socket stay on an emptyDir. Why: a Unix socket belongs on a local
filesystem, and **the supervisor lock then lives in the Pod, so it excludes
nothing across Pods**. The cross-Pod exclusion is the lease; the city's
`.gc/controller.lock` is on the volume and protects the directory wherever `flock` works
(U2). (`supervisorSocketPathCandidates` also lists the socket path under the default home
as a second candidate, `cmd/gc/cmd_supervisor.go:289-299`; it is the volume path and stays
unused.) If `HOME` cannot be changed for an image, the fallback is the other way round:
`GC_HOME` on the volume, and lock and socket **on the volume** too, which makes the
supervisor lock a second cross-Pod exclusion *if* `flock` works there, and puts a socket on
a possibly network filesystem; that is then part of U2.

**Which storage.** The owner's decision (2026-12-04) is **yes to NFS-like storage,
protected by the lease alone.** `supervisor.storage.accessMode` therefore takes
`ReadWriteOnce` (default) or `ReadWriteMany`, and the operator records what stands
between two writers in `status.supervisor.fencing`: `LeaseAndAttach` (a block volume
with attach exclusion) or `LeaseOnly` (an NFS-like volume: the lease, plus `flock` where
it works). Only a volume **local to a node** is refused for automatic recovery
([§12.4](#124-node-loss-and-the-lease)). `ReadWriteOncePod` is *not* offered: it is no
fence for a lost node, and a restore or copy Job that has to read the volume while the
supervisor Pod holds it could never mount it. What the lease does not cover on NFS is in
[§12.4](#124-node-loss-and-the-lease), and whether `flock` holds there is **U2**, a stage-1
test, not an assumption.

### 8.3 Capacity

The supervisor's memory grew with the number of concurrent sessions in the field (P5),
with no explanation in the code we can offer; a supervisor idling with one empty city
held about 130–144 MB (P12, trial). It is a first-class field,
`supervisor.resources`. **With the mayors in Pods of their own the largest consumer measured
in P5 — the mayors' sessions, about 300 MB each in the trial with local sessions (P14) —
is no longer in this limit;** it moves to the mayors' Pods, which are sized by
`agents.resources` ([§9.3](#93-one-pod-and-one-home-per-mayor)), so the supervisor's memory
now follows the number of *agent* sessions only. The city agent reads the container's own
`memory.current` and `memory.max` and its last OOM kill from the kubelet status and reports
them; the operator sets a condition and does nothing more (no eviction). What the memory of
the city itself is, as opposed to its sessions, is **not established**.

### 8.4 What gets simpler than the pool

Everything in this list existed in revision 2 and is **gone**, not postponed:

| Revision 2 | Revision 3 |
|---|---|
| `SupervisorPool` object, its `status`, one pool per namespace | a `supervisor` section of `City`; one pool-like thing per `City` by construction |
| N ordinals, `replicas`, `autoscale`, scale-down refused while a city is there, claims retained for later reuse, orphan directories renamed | **one** Pod; no ordinal, no scale-up or scale-down |
| Placement rule, ceilings (`maxCitiesPerReplica`, `maxSessionsPerReplica`, `sessionWeight`), `NoCapacity`, sticky placement, `status.placement` | none; the `City` *is* the place |
| Moving a city: transfer protocol between two replicas, a transfer token, `moveRetention`, `Moving` phase | none; moving means restoring the volume elsewhere (a snapshot, stage 5) |
| V1 / V2 / V3 comparison of volumes (a Pod's volume list cannot change; a shared RWX volume) | one claim per `City`; the list is known when the StatefulSet is created |
| A per-replica `-cities` ConfigMap with a generation, "unregister only on a newer non-empty list", orphan directories | the desired state is one city; no unregister logic at all |
| A per-replica Dolt Secret with a key per city, refreshed into running Pods | the city's own Secret, mounted from the start |
| A SIGTERM grace that grows with the number of cities; a rolling update that restarts all of a replica's cities | grace for one city; an update restarts one city |
| `maxCitiesPerReplica` as a blast-radius knob; one supervisor bug or OOM takes down every city on it | the blast radius is one city by construction |
| Placement-aware `StoreReachable`, per-replica `rotateOnTakeover` accounting | the same condition on the one `City` |
| G20 (per-city k8s settings) | not needed: the environment is the city's |
| G22 (unregister that keeps sessions) | not needed: nothing is moved |

What does **not** get simpler: the managed Dolt, the lease and the recovery after a node
loss, the seed, the credentials file, the sweep of dead agent Pods, and — new — the
discovery of the mayors and the volumes that follow them ([§9](#9-the-mayors)).

### 8.5 Updating and stopping

- **Update.** A change of `supervisor.image` or of the `supervisor` section rolls the one
  Pod (the StatefulSet's rolling update with one ordinal). The Pod receives SIGTERM, `gc`
  stops the city keeping its sessions (`cmd_supervisor.go:454-458`), the agent releases the
  lease, the new Pod takes it at once ([§12.3](#123-version-updates)). The mayors' Pods and
  the agent Pods are not touched. The city restarts, and so every session adopts again (4–7
  min in P2).
- **Stop.** `City.spec.suspend` ([§6.3](#63-city)) scales the StatefulSet to zero with
  SIGTERM in preserve mode: sessions, including the mayors' Pods, keep running until their
  own lifecycle ends them. It is not an unregister (which would stop the sessions,
  [§8.1](#81-what-gc-does-for-one-city)); the table in [§6.3](#63-city) says which does what.
## 9. The mayors

A city has **several mayors**. This section says what a mayor is for the operator, where
the list comes from, what each one gets, how it is switched on and off, and what a mayor
in a Pod of its own can reach. It replaces revision 2's placement section: with one city
per supervisor there is nothing to place, and the new unit of variety is the mayor.

### 9.1 What a mayor is, and what the operator does for it

In `gc` a mayor is nothing special: it is a **`[[named_session]]`**
(`internal/config/config.go:459-490`) whose template happens to be a coordinating agent.
Three kinds appear in the trial (P14), and the operator treats them alike:

| Kind | Declared as | Identity | Born |
|---|---|---|---|
| **City mayor** | a named session of city scope, the default `mayor` | `mayor` | with the city |
| **Mayors by subject** | several named sessions of one template, each with its own `name` (`mayor-research`, `mayor-infra`) | the `name` | when the entry is added to the pack; 17 s in the trial, no restart |
| **Mayor by rig** | one entry with `scope = "rig"`, expanded once per rig (`ExpandGenericRigNamedSessions`, `config.go:546-563`; `Dir = rig.Name`) | `<rig>/<name>` (`QualifiedName`, `config.go:495-504`) | when `gc rig add` runs; 20–40 s after it in the trial |

Each runs in **a Pod of its own**, created by `gc`'s session provider, never by the
operator, for the reason revision 2 gave (a Pod the operator created would sit beside a
session the controller also wants, and the controller would very likely start a second
one) and one more: for a mayor by rig the session does not exist until a rig does, and
the list changes while the city runs, which only `gc` sees first. What the operator does
for the mayors is therefore four small things:

1. **Discover** them ([§9.2](#92-where-the-list-comes-from)).
2. **Prepare a home** for each: one volume per mayor ([§9.3](#93-one-pod-and-one-home-per-mayor)).
3. **Switch** each on or off when the `City` says so ([§9.4](#94-switching-mayors-on-and-off)).
4. **Report** each one's state in `City.status.mayors`.

One constraint of the pack, not of the operator: `mode = "always"` named sessions of one template
cannot exceed the template's `max_active_sessions` (`internal/config/config.go:4833-4843`), so several
mayors by subject on one template need that value unset or at least their number.

A mayor is a named session; **so is every other named session** of the city (a refinery, a
witness). The operator cannot tell which template is a coordinator and does not try: it
treats every named session alike (a home, a status line, a switch). The field is called
`mayors` because that is the case the owner asked for.

### 9.2 Where the list comes from

The pack of the city already declares them. Two ways to give the operator the list:

| | **Declare** — `City.spec.mayors[]` lists them and the operator writes the `[[named_session]]` blocks | **Discover** — the operator reads the list from `gc` |
|---|---|---|
| Source of truth | Two: the object and the pack, which the mayor edits too (in the trial the mayor added sessions to `pack.toml` itself) | One: the city directory, as for every other piece of configuration ([§3](#3-goals-and-non-goals)) |
| Writes into the city directory after the seed | **Yes**: a third exception to "the operator seeds once and never rewrites" | None |
| A mayor by rig | Cannot be declared by name: it is born by `gc rig add`, which the user or the mayor runs; the object would have to guess rig names | Seen as soon as the rig exists |
| Consistency risk | An object and a pack that disagree; a mayor removed from one and not the other | None; the operator is a reader |
| Cost | Little code | A poll, and a gap in what `gc` reports (below) |

**Choice: discover.** It is the only one that keeps the city a directory ([§4](#4-prior-art-in-the-repository)),
and it is the answer the `City` object needs to keep "no configuration of the city". What the
operator reads, from the **city agent** inside the supervisor Pod on the loopback
([§10.4](#104-the-city-agent)):

- `GET /v0/city/<name>/status` → `named_session_details[]`, one `{identity, status, mode}` per
  **configured** named session, **including those never started** (`status` is
  `reserved-unmaterialized`), built from the resolved configuration
  (`internal/api/supervisor_city_routes.go:38`, `internal/api/handler_status.go:537-546,640-672`,
  `internal/api/huma_types_patches.go:248-253`). `status` is the bead's state
  (`asleep`, `suspended`, `creating`, `active`…) once it exists, and `degraded blocked` for an
  `always` session of a suspended rig or template.
- `GET /v0/city/<name>/rigs` → `{name, path, suspended, …}` (`internal/api/handler_rigs.go:20-41`),
  to know the rigs a rig-scoped entry will expand over before its sessions exist.
  There is **no `rig.added` event** (the only `rig.*` constant is `rig.provision.progress`,
  `internal/events/events.go:473`), so the agent polls.
- A change of the pack or of `city.toml` is picked up **without a restart**: the controller
  watches the configuration directories with fsnotify (debounced 200 ms) and reloads on its
  next tick (`cmd/gc/controller.go:650-662`, `internal/config/revision.go:274-330`,
  `cmd/gc/city_runtime.go:3267-3305`).
- **Not usable:** `gc status --json` leaves the named sessions out (`cmd/gc/cmd_citystatus.go:26-44`);
  `GET /config` has none (`internal/api/handler_config.go:11-18`); `gc config show --json` has
  them but is not read-only for a reader — it may write pack caches under the city
  (`cmd/gc/cmd_config.go:28,103`; whether it writes when they are warm is **not established**),
  which the operator must not do.

**The gap.** `named_session_details` carries no template, no scope, no rig and nothing else; the
agent derives the kind from the identity (`/` in it means a rig; otherwise the city mayor if it
equals `mayors.citySession`, default `mayor`, else a subject). That is right for the sessions
`ExpandGenericRigNamedSessions` expands; a named session imported from a pack can carry a qualified
prefix (`SessionNameFor` cites `gastown.mayor`, `internal/agent/session_name.go:55-57`), which the
rule would class as a subject, or as a rig if the prefix were a `/`: **a display error only, which G26
settles**, and nothing in the operator's behaviour depends on the kind. G26 asks for those fields.
`gc rig remove` **bypasses the API** (it edits `city.toml` and the site file, then asks for a
reload, `cmd/gc/cmd_rig.go:1419-1486`), so a removal is seen only as an identity that
disappears from the list.

### 9.3 One Pod and one home per mayor

**The home.** Today the provider gives a session Pod no volume for its home: `~/.claude`,
where the conversation lives, is on the container's writable layer, and a Pod that is deleted
(by `gc session suspend`, by a stale-Pod recreation, by a node loss) takes the conversation
with it (`internal/runtime/k8s/pod.go:869`, `hostenv.go:68-73`; `provider.go:288-334,628-648`).
There is no claim knob anywhere (`internal/config/config.go:2030-2067`, `provider.go:47-72,88-161`).
With several mayors the loss is multiplied, and the fix is the same as for one: **a persistent
home per named session** (G13, below).

| Item | Value |
|---|---|
| Claim name | `gc-home-<s>-<h>`, computed from **one input only: the session's qualified identity**, exactly as `named_session_details` reports it (`mayor`, `mayor-research`, `alpha/rig-mayor`): `<s>` = `SanitizeName(identity)` (`internal/runtime/k8s/name.go:28-56`) cut to 40 characters, `<h>` = the first 6 hex digits of the SHA-256 of the identity string. The **runtime session name** the provider otherwise sees is *not* an input: it is `SessionNameFor(city, identity, session_template)` (`internal/config/named_sessions.go:183-185`, `internal/agent/session_name.go:16-19,58-94`), which encodes `/` as `--` and `.` as `__` and then applies the template, and the operator's own seed overlay sets `session_template = "{{.City}}-{{.Agent}}"` ([§10.4](#104-the-city-agent)) — so the Pod of `alpha/rig-mayor` in city `example-city` is `example-city-alpha--rig-mayor`, and the operator never has to compute that. The hash keeps identities that sanitize alike apart (`a_b` and `a-b` both give `a-b`). **G13 must hand the provider the identity** (below), not ask it to recover it from the Pod name |
| Size, class | `mayors.storage` (default `2Gi`, the cluster's default class): the home holds the Claude configuration directory, not a working copy — the working directory stays an `emptyDir` (a claim on `/workspace` would keep its ready marker across starts, `provider.go:415-416`, `pod.go:513`) |
| Access | `ReadWriteOnce`; one Pod at a time. A mayor Pod that starts while the previous one is still being deleted waits for the volume, and fails its start if it waits too long (see G13 below) |
| Created by | the operator, from the discovered list, **before or just after** the session starts (below) |
| Labels | `gascity.com/city=<city>`, and the identity as an annotation (a label cannot hold a `/`) |
| Deleted by | the operator, **never by default** ([§12.6](#126-deletion)) |

**Born after the fact.** The list changes while the city runs: a rig added at 10:00 creates a
mayor at 10:00:40. The operator learns of it on its next poll, so the claim may not exist when
`gc` starts the session. What happens then is read, not guessed: `Start` builds the Pod, waits for
the staging init container (60 s) and for the main container (120 s), and **on any failure after the
Pod was created it deletes the Pod** and returns the error (`provider.go:340-372`,
`internal/runtime/k8s/name.go:20-24`, `staging.go:29-31`); the reconciler retries on its backoff. So a
Pod that references a claim that does not exist yet **fails that attempt and starts at the next one**
once the claim is there — correct but noisy, and the first start of an `always` rig mayor can fail
once. Two things make it rare: sessions of `on_demand` mode are listed as `reserved-unmaterialized`
before they ever start, so their claim is ready in time; and the agent polls every 5 s while the
configuration changes. **G13 also asks** that `Start` tolerate a claim that is not there yet for a
bounded time instead of failing (a typed "claim absent" error the controller retries without growing
its backoff). The alternative — the provider creating the claim itself, like a StatefulSet's
`volumeClaimTemplates` — removes the race but gives the supervisor's ServiceAccount the right to
create claims and puts the size and class in `gc`'s environment; it is kept as the fallback if
tolerance proves impossible ([§16](#16-alternatives-rejected)).

**When a rig is removed, or a session disappears.** The identity vanishes from
`named_session_details`; what `gc` does with the session's bead meanwhile (stop the runtime, archive
the bead, clear its alias) is read, but its end state on the controller path is **not established**
(`cmd/gc/session_beads.go:2613-2643,953-980`, `cmd/gc/city_runtime.go:4634-4639`). The claim, by
contrast, is the operator's, and its lifecycle is a policy:

- `mayors.orphanPolicy: Retain` (default): the claim stays, `status.mayors[]` lists it as `Orphaned`
  after `mayors.orphanGrace` (default 24 h, to ride over a rig that is removed and re-added). A rig
  re-added under the same name finds its claim again and, with G21, its conversation. The owner deletes
  it by hand, or by `kubectl delete pvc` (the volume protection finalizer holds it while a Pod uses it).
- `Delete`: after the grace **and** with no Pod using it, the operator deletes the claim. Never the
  claim of a mayor that is merely suspended or asleep (it is still in the list).

A claim is never deleted because a poll came back short: the agent reports a list only from a **successful
`/status` read of a running, fully loaded city**, and an empty or failed read changes nothing.

**What G13 and G21 must allow for N sessions, not one.**

- **G13** (a persistent home): the provider mounts, for **every named session** (they are the canonical
  persistent sessions, `config.go:456-458`; pooled (unnamed) sessions stay on an `emptyDir`), the claim whose name is
  the rule above, at the Claude configuration directory, with `fs_group` set (`config.go:2047-2049`);
  RBAC is unchanged because the operator, not `gc`, creates the claim. **The provider must be given the
  qualified identity**, the rule's only input: `Start` receives the runtime session name, not the identity
  (`provider.go:284`), and the Pod environment carries `GC_ALIAS`/`GC_AGENT` (`pod.go:440-448`), but **whether
  `GC_ALIAS` is the identity of a named session is not established (U25)**; if it is not, G13 adds an explicit
  value to the session's environment. The alternative, the runtime name, would make the operator apply
  `SessionNameFor` with the city's name and the city's *current* `session_template` (which the owner may
  change in the pack after the seed) — a coupling to an internal rule of `gc` that we do not take. The provider copies the credential
  Secret into that directory at every start (`pod.go:255-262`); that overwrites the credentials and leaves
  the conversation files alone (to be confirmed in the stage-1 test). It also tolerates the missing claim.
  Nothing in it is specific to one session: the rule is a function of the identity.
  **It also covers a start that begins while the previous Pod of the session is still being deleted:** the
  claim is still attached, the new Pod waits up to the 60 s and 120 s of `Start`, is then deleted and the
  start fails (`provider.go:353-363`) — the same noisy failure as a late claim, retried by the reconciler.
- **G21** (resume probe): before each start the supervisor looks for the transcript **on its own disk**
  for the session's key and work directory; for a Pod it reads "absent", clears the key and starts a new
  conversation (`cmd/gc/session_lifecycle_parallel.go:1496-1531`). The probe is per session (its key, its
  work directory, its provider family) and never looks at the runtime kind, so **N sessions change nothing
  except that the failure is multiplied**; without G21 every mayor of the city starts fresh at every Pod
  death, however good its home. G21 makes the probe say "cannot tell" for a runtime whose transcripts are
  not on the supervisor's disk, and lets the start use `--resume` with the key it already has.

**Memory.** A mayor session held about 300 MB in the trial, five mayors and one helper session 1.8 GB
(P14, local sessions); in a Pod the footprint is a Pod's: **one CPU and memory request and limit serves
every Pod of the city**, whatever it runs (`GC_K8S_{CPU,MEM}_{REQUEST,LIMIT}`, defaults `500m`/`1Gi` and
`2`/`4Gi`, `provider.go:156-159`, `pod.go:959-996`; the TOML keys are read by nothing, `config.go:2050-2057`).
The default request is three times what a mayor used, and a coder agent needs more than a mayor: `agents.resources`
is one number for both until `gc` reads a per-agent value (G25). The cluster's requested memory is
therefore `(mayors + agents) × agents.resources.requests.memory`, which the owner sizes; the operator
reports the count (`status.mayors`) and does not cap it.

### 9.4 Switching mayors on and off

**What `gc` offers today**, read in the code (`a34ec5761`). The trial of 2026-12-04 (P14) tried the
parts marked ◆; the rest is read only.

| Mechanism | What it does | Evidence |
|---|---|---|
| `mode = "always"` | The controller adds the session to its desired set on every reconcile (`named-always`). It **cannot sleep by itself**: `sleep_after_idle` other than `off` is a validation error, and `idle_timeout` and `max_session_age` are not applied to it | `cmd/gc/compute_awake_set.go:326-339`; `internal/config/config.go:4833-4856,3951-3961` |
| `mode = "on_demand"` (the **default**) | The identity is reserved, the session is **not started** until there is demand: a bead **assigned to it** (in progress, or open and ready: `named-demand`), work **routed** to its template (`routed-demand`), or a `work_query` hit. **Mail is not a demand.** | `internal/config/config.go:474-480,537-542`; `cmd/gc/compute_awake_set.go:340-386`; `cmd/gc/build_desired_state.go:1181-1226` |
| Staying awake once started | An `on_demand` session that is running stays desired (`on-demand:running`) until it sleeps by idle | `cmd/gc/compute_awake_set.go:629-642` |
| **Idle sleep** (`sleep_after_idle` on the agent, or `[session_sleep]` per class; default **off**) | For an `on_demand` session without an explicit value the awake engine uses 5 minutes (`defaultOnDemandIdleTimeout`) — **but only if the session has an idle anchor**, `detached_at`, which is written only when the sleep policy is enabled for it **and** the runtime's sleep capability is `full` for an interactive agent. Otherwise the policy is forced off (`interactive_capability_insufficient`). **The k8s provider reports `timed_only`** | `cmd/gc/compute_awake_set.go:12-17,654-701`; `cmd/gc/session_sleep.go:66-93,259-308`; `internal/config/session_sleep.go:104-171`; `internal/runtime/k8s/provider.go:1048-1051` |
| `idle_timeout` on the agent ◆ | A separate mechanism, "the controller kills and restarts it": the idle stop is `SleepPatch(idle-timeout)`, never a close; an `on_demand` session stopped that way is **not** kept by `on-demand:running` (the reason is excluded), so it stays asleep until demand. It needs a trigger: the **content clock** (a pane scan, which exists for tmux, ACP, `auto` and `hybrid` — **not for the k8s provider**: no `SnapshotIdle` there) or a last-activity time older than the timeout. The code says itself that the Claude TUI repaints its status line so that last activity "stays perpetually fresh" | `cmd/gc/reconcile_arms_idle.go:44-60,161-170`; `cmd/gc/compute_awake_set.go:636-638`; `cmd/gc/idle_tracker.go:142-188,232-241`; `internal/config/config.go:3951-3955`; `SnapshotIdle` implementers: `internal/runtime/{tmux/tmux.go:5893,acp/turns.go:437,auto/auto.go:496,hybrid/hybrid.go:220}` |
| `[chat_sessions] idle_timeout` | Applies to *manual* chat sessions (`ManualSession`), **not** to named sessions | `cmd/gc/compute_awake_set.go:690-691`; `internal/config/config.go:2710-2712` |
| `gc session suspend` ◆ | With a controller: an **operator hold**, `state = suspended`, `held_until = now + 100 years`; the controller drains the runtime later. The hold "overrides everything", including `named-always`; on k8s the Pod is deleted (`RestartPolicy: Never`), so with no persistent home the conversation is lost | `cmd/gc/cmd_session.go:2148-2240`; `internal/session/lifecycle_transition.go:203-204`; `cmd/gc/compute_awake_set.go:703-707`; `internal/runtime/k8s/provider.go:628-648`, `pod.go:646` |
| `gc session wake` ◆ | Clears the hold and lets the controller start the session on its next tick (`--resume` or fresh, per G21). A wake before the drain cancels the suspend | `cmd/gc/cmd_session_wake.go:25-30,157`; `cmd/gc/cmd_session.go:2154-2160` |
| `gc rig suspend` | The named sessions of a suspended rig drop out of named demand (a per-rig switch, through the API) | `cmd/gc/build_desired_state.go:1137-1147`; `cmd/gc/cmd_rig.go:1145-1173` |

**What wakes a session that is not running.**

| Case | Woken by |
|---|---|
| asleep by idle (`sleep_reason = idle`) | a user attached; a pending interaction; **assigned work**; an **explicit wake** (`gc session wake`, the wake API, `gc mail send --notify`); routed demand to the alias holder. **Unread mail alone does nothing** (the help of `gc mail send` says so) |
| `on_demand`, never started | the same demand; `gc mail send --notify` **materializes** it (a pending create the controller starts) |
| **suspended** by `gc session suspend` ◆ | **only `gc session wake`.** By the code, a mail with `--notify` is queued as a nudge and **does not wake it** (`WakeHeld`), and nor does an assigned bead (the hold overrides it); **the trial saw a mail not wake a suspended mayor (3 min) but does not say whether it was sent with `--notify`** — without the flag the code agrees too |

(`cmd/gc/cmd_mail.go:1878-1885`, `cmd/gc/cmd_nudge.go:1831,1887,2285-2366`, `internal/session/resume.go:86-104`,
`cmd/gc/session_reconciler.go:1850-1900`, `cmd/gc/compute_awake_set.go:312-325,703-707`.)

**Why the trial saw what it saw.**

- *Mail to a suspended mayor did not wake it:* by design, with or without `--notify` (the trial's notes do not say which). A suspend is a hold for a hundred years and only
  `wake` lifts it. The trial agrees with the code.
- *`on_demand` plus `idle_timeout = "1m"` never slept (5 and 18 minutes):* **not established.** Two causes
  fit the code and neither was tested: (1) the content clock needs a ready prompt on screen and an idle
  snapshot of the pane, and a Claude session that never reads as idle falls through to a last-activity
  clock that the code itself says a repainting TUI keeps fresh (`idle_tracker.go:158-175`); (2) a mayor
  whose template's work query finds something is held by `work-query`/`routed-demand`, which the idle-sleep branch exempts
  (`compute_awake_set.go:681-686`) — a different route from `idle_timeout`'s, so only a candidate.
  Neither has to do with `sleep_after_idle`, a *different* knob (the one the awake engine's default of
  5 minutes hangs on), which the trial did not set and which is off by default.
- *For a mayor **in a Pod** the picture is worse, from the code alone:* `sleep_after_idle` is **forced
  off** for an interactive agent on a `timed_only` runtime (`cmd/gc/session_sleep.go:76-87`), and the k8s provider
  has neither `SnapshotIdle` nor a last-activity clock that a repainting TUI leaves quiet (inferred). The one
  class the capability rule lets sleep on a `timed_only` runtime is a non-interactive one, `attach = false`
  (`internal/config/session_sleep.go:163-171`), which means a lighter runtime without an attachable pane
  (`internal/config/config.go:4102-4105`): not a mayor a person talks to. (Its sleep goes through another
  path than the `detached_at` anchor, which `reconcileDetachedAtInfo` clears for that class,
  `cmd/gc/session_sleep.go:270`; that path is not traced here, and does not change the conclusion.) **Nothing here has been run on a Pod.**

> **"Sleeps by itself, wakes when needed": not available today for a mayor in a Pod.** What exists is half
> of it: waking *for work* (`mode = "on_demand"` and a bead assigned or routed to it) and, for a session that
> went to sleep by idle, waking *for a message* (`gc mail send --notify`). Going to sleep by itself has no
> working trigger for an interactive Claude session on the k8s provider: `sleep_after_idle` is forced off by
> the capability, and `idle_timeout` has no idle clock to fire on there, and did not fire in the local trial
> either (cause not established). **What it would take:** (G27) an idle signal for Pods — `SnapshotIdle` on the
> k8s provider (a pane scan by `exec`, as tmux's), and `sleep_after_idle` honoured for an interactive session
> on a `timed_only` runtime when the owner sets it explicitly; (G28) a way to wake **without** `--notify`, or
> a documented rule that coordinators always send with it. With both, `mode = "on_demand"` plus
> `sleep_after_idle` gives exactly the behaviour asked for, with nothing built in the operator.

**What the operator exposes.** One field per mayor, a three-way switch, plus a reserved fourth value:

| `mayors.sessions[].state` | The city agent does | Meaning |
|---|---|---|
| `Auto` (default; or the session is not listed) | **nothing** | `gc`'s own lifecycle decides (`mode`, demand, idle) |
| `On` | `gc session wake <identity>` whenever the state is `suspended`, `asleep` or absent, and the wake is not refused | "keep it awake": a standing wish. It lifts a hold and **fights an idle sleep** the pack asked for; the agent retries at most once per minute and reports `MayorAwake=False` with the reason when `gc` refuses (`supervisor_city_routes.go:466-471`) |
| `Off` | `gc session suspend <identity>` whenever the state is not `suspended` | "keep it off": a hold, which nothing wakes but `On` or a manual `gc session wake`; `Auto`, or deleting the entry, leaves the hold in place and the agent does nothing |
| `OnDemand` | **not accepted in v1alpha1** (CRD validation) | reserved for when `gc` sleeps by itself on a Pod (G27, G28): it would be `Auto` with the right `mode` and sleep policy, written **by the owner in the pack**, not by the operator |

`state: Off` then `state: Auto` leaves the hold in place; **only an explicit `On` (or a
manual `gc session wake`) lifts it**, and the status says so. Both commands run on the
loopback from the city agent, which is where `gc session wake` already runs for the note
([§11.3](#113-waking-the-mayors-and-the-resume-note)); a change of `state` takes effect within
one agent period (30 s).

**Who can use the switch.** The owner, through the `City` object. A *mayor* cannot yet, from its
own Pod: `gc session suspend` and `wake` from a staged Pod would take the fallback "no controller reachable"
path, stopping or waking through a provider built in the Pod rather than the supervisor's
(`cmd/gc/cmd_session.go:2225-2264`; **inferred, not traced**; [§9.5](#95-what-a-mayors-pod-sees)). That is part of G11
(remote `session` commands), already on the list for the mayor smoke test; until then a
city mayor that wants a rig mayor off writes a bead or a mail for the owner.

### 9.5 What a mayor's Pod sees

**Talking to each other.** There is nothing to build: it is `gc mail`, and mail is beads in the
city's store. The trial had the city mayor write to `alpha/rig-mayor`, which was awake and idle, be
nudged, work 20 s and answer, in 2 min 20 s (sessions local). Separating the mayors into Pods changes
what the *transport* needs, and the answers are in the code:

- A Pod is a **remote stage**: it receives the environment `GC_REMOTE_STAGE_*` and a copy of the city
  (`internal/runtime/k8s/pod.go:547-555,1000-1003`, `internal/runtime/k8s/cutover.go:82-85`, `cmd/gc/remote_stage.go:56-98`).
  `gc mail send/inbox/read`, `gc bd`, `gc sling` and `gc session list` there use the store the Pod
  resolves from its projected Dolt target (`pod.go:343-395`) and **work on unified storage**. On
  **split storage** the gate refuses mail, nudges, sessions, orders and workflows "until worker-site
  transport (CN-2) exists" and lets work-class commands (`gc bd`) run
  (`cmd/gc/storage_boot.go:451-458,486-510`, `cmd/gc/remote_stage.go:128-155`,
  `cmd/gc/cli_storage_routes.go:394-410`). Whether a unified city can still be created is **U18**.
- **Mail without `--notify` wakes nothing**; with it, a **running** recipient gets a live nudge, an idle-asleep one
  an explicit wake, a suspended one a queued nudge ([§9.4](#94-switching-mayors-on-and-off)).
  **From an ordinary staged Pod there is no controller to ask** (no supervisor API URL reaches the Pod,
  `cmd/gc/cmd_commands.go:500-518`; no controller alive and no registry entry there): the wake is skipped
  and the nudge queued locally (`cmd/gc/cmd_nudge.go:1902-1903,2357-2364`), and a `--notify` to a
  **never-started** named session is started **by the calling process, inside the sender's Pod**, because
  nothing owns the start (`cmd/gc/session_template_start.go:224-238`, `cmd/gc/cmd_supervisor_city.go:186-198`).
  A Pod that is a **worker site** — a city directory holding `.gc/control-plane.toml`, written by `gc connect`
  — behaves otherwise by design: it records the change in the ledger and "the remote controller acts on the
  recorded change at its next reconcile" (`cmd/gc/control_plane.go:27-35,98-101`; it refuses what needs the
  controller's runtime, with a message that names the alternative, `:107-131`). That is `gc`'s own answer for
  a box that is not the controller, it is what the maintainers call CN-2, **and its sidecar is not written yet**
  (`internal/worker/AGENTS.md:389`, `internal/connect/doc.go`). Whether a Pod the provider stages is a worker
  site is **not established (U21)** — the descriptor is not something the provider writes today. The case goes
  into the mayor smoke test ([§17](#17-delivery-plan)), and it is why G11 includes `gc mail send --notify`,
  `gc session wake/suspend` and `gc nudge` against the supervisor, or CN-2.
- **Reading the beads of other rigs** works through `bd`, with the city's account, for the databases the
  account was granted (`City.spec.dolt.databases`, [§7.2](#72-databases-and-accounts-per-city)); whether a
  Pod's staged copy knows the *other* rigs' scope files, which the provider stages per work directory
  (`internal/runtime/k8s/staging.go:57,362-372`), is **not established (U20)**.

**A mayor by rig, and its working directory.** The agent template of the trial sets
`work_dir = "{{.RigRoot}}"`. `Start` streams the **whole work directory** as a tar through `pods/exec` into
the Pod's `emptyDir` **at every start** and copies nothing back
(`internal/runtime/k8s/staging.go:28-91`; a work directory that cannot be read is skipped silently). So:
(a) the cost of a start is the size of the rig's checkout, which is on the supervisor's volume
([§8.2](#82-the-volume)); (b) **what a rig mayor writes in its work directory is lost with its Pod** — a
mayor that coordinates (beads, mail, `sling`) is not hurt, one that edits the rig's code is. This is `gc`'s
behaviour for every agent Pod, not a rule of the operator, and it is why the home (the conversation) is the
only thing G13 makes persistent.

### 9.6 What this asks of `gc`

The list is in [§15](#15-what-this-asks-of-gc): G13 and G21 (the home, for N sessions), G11 (remote
commands including `session wake/suspend` and `mail send --notify`), G25 (per-agent Pod resources), G26
(template, scope and rig in `named_session_details`), G27 and G28 (sleep by itself on a Pod; wake by mail).
## 10. What reconciliation creates and watches

### 10.1 The supervisor Pod

A StatefulSet `<city>` of **one** replica (not a Deployment: stable identity and a claim
that follows it; the controller never starts `<city>-0` elsewhere until the old Pod is
confirmed gone, and the lease adds a second guard, [§12.4](#124-node-loss-and-the-lease)).
The Pod:

| Part | Content |
|---|---|
| init container `install` | Copies the `city-agent` binary from the operator's agent image into an emptyDir (`/opt/gascity`), so the owner's `gc` image needs no rebuild |
| container `gc` | `tini` as PID 1 (it reaps the `bd`/`dolt`/`git` children that reparent to `gc`; rationale in `Dockerfile.controller:52-61`) → **`city-agent run -- gc supervisor run`**. The agent is the supervisor's parent: it takes the lease first, starts `gc`, renews, and **kills `gc` if the lease is lost** ([§12.4](#124-node-loss-and-the-lease)); if `gc` exits, the agent exits and the kubelet restarts the container (this replaces the 10 s shell wrapper of P10) |
| volumes | the claim `data` (§8.2), the `<city>-desired` ConfigMap, the city's `<city>-dolt` Secret, `supervisor.secretMounts`, emptyDirs for `/gc-user` and `/run/gc` |
| probes | §10.2 |

`gc supervisor run`, **not** `gc start --foreground`: the latter is the legacy
standalone controller (`cmd_start.go:459,562`) and serves **no API**, as the trial
confirmed (trial, point 6; `Dockerfile.controller:67-75` still ends in it, G15).
Environment set by the operator:

| Variable | Value | Why |
|---|---|---|
| `HOME` | `/gc-user` (emptyDir), with the volume's `gc-home/` mounted at `/gc-user/.gc` | the default `GC_HOME` is `$HOME/.gc` (registry, `supervisor.toml`, `secrets.env`: `internal/supervisor/config.go:216-253`, `cmd_supervisor_lifecycle.go:1923`) |
| `GC_HOME` | **not set** | setting it to a volume moves the supervisor lock and socket onto that volume and makes `XDG_RUNTIME_DIR` void (`config.go:264-287`, [§8.2](#82-the-volume)) |
| `XDG_RUNTIME_DIR` | `/run/gc` (emptyDir) | the supervisor lock and control socket stay local |
| `GC_SUPERVISOR_PRESERVE_SESSIONS_ON_SIGNAL` | `1` | SIGTERM stops the supervisor and keeps sessions and the bead provider (`cmd_supervisor.go:325,449-458`); the next supervisor adopts them |
| `GC_K8S_NAMESPACE`, `GC_K8S_IMAGE`, `GC_K8S_SERVICE_ACCOUNT`, `GC_K8S_PREBAKED`, `GC_K8S_{CPU,MEM}_{REQUEST,LIMIT}`, `GC_K8S_PRIORITY_CLASS_NAME`, `GC_K8S_NODE_SELECTOR`, `GC_K8S_TOLERATIONS`, `GC_K8S_AFFINITY`, `GC_K8S_RUN_AS_*`, `GC_K8S_FS_GROUP` | from `spec.agents` | provider settings (`provider.go:62-65,90-161,223-241`; `config.go:2026-2065`). The environment overrides TOML, so the `City` is authoritative for where and how its agent and mayor Pods run. **One value of CPU and memory serves every Pod of the city** (`provider.go:156-159`, `pod.go:959-996`): a 300 MB mayor and a 2 GiB coder get the same request and limit until `gc` reads a per-agent value (G25) |
| `GC_DOLT_USER`, `GC_DOLT_PASSWORD`, `GC_DOLT_HOST`, `GC_DOLT_PORT` | **never set** | they would override every city's own endpoint and account ([§7.2](#72-databases-and-accounts-per-city)); each city carries its own in `.beads/` |
| `GC_SESSION` | *not set* | it would override the city's provider (`cmd_supervisor.go:3181-3190`) |
| `GC_DISABLE_USAGE_METRICS` | pass-through only if the owner sets it | |

### 10.2 Probes — and what they are wired to

Everything below uses the stock binary and the city agent. `curl` is in the base
image (`Dockerfile.base:62,162`). The API listens on the loopback by default
(`internal/supervisor/config.go:147-150`), so probes that need it are `exec`
probes; a non-loopback bind turns the API read-only unless `allow_mutations` is
set (`cmd_supervisor.go:1665-1672`) and the operator does not need one ([§10.5](#105-control-path)).

| Probe | Against | Meaning | Why this signal |
|---|---|---|---|
| **startup** | `exec curl -f 127.0.0.1:8372/health` | The supervisor's HTTP listener is up | `/health` is registered at supervisor scope (`huma_handlers_supervisor.go:210`) and answers `"ok"` unconditionally (`:285`), long before any city opens; its job is only to hold liveness back until the process listens |
| **readiness** | `httpGet` the city agent `/ready` (pod port) | **The city has reached a final state: `running`, or `init_failed`** | The agent reads `GET /v0/cities` (`internal/api/supervisor.go:22-29`; `running`, `status`) on the loopback. `/health`'s `startup` block describes one city only (`huma_handlers_supervisor.go:50,267`) and the per-city `/v0/city/<name>/health` is a constant `"ok"` once it exists (`handler_status.go:1457-1465`), so neither is used. A city that failed to open does **not** hold the Pod unready, otherwise a broken city could never be rolled to a fixed image; it is reported on the `City` (`CityOpen=False`) |
| **liveness** | `exec curl -f 127.0.0.1:8372/health`, `failureThreshold` × period ≈ 3 min | The supervisor process still answers | Independent of Dolt and of every city's state: a closed city must not restart the supervisor, because a start-up legitimately takes 12 min and because, with Dolt down, the supervisor retries by itself. Losing the lease is handled by the agent, not by a probe |

**Start-up budget.** `supervisor.startupBudget` is an operator-side timer
(default 30 min; P2 measured 3.5–12 min **for one city**). While a `City` is not
`CityOpen` once the budget has elapsed since the Pod start, the
operator sets `Degraded` reason `StartupTimeout` on the **City** and emits an
Event. Nothing is restarted: a city stuck in `adopting_sessions` needs a
decision, and restarting would repeat the 4–7 min adoption. The agent can say *which* phase a city is in from `/v0/cities`
(`phases_completed`, names only until G16).

**Dolt.** The operator opens a plain **TCP connection** to the Dolt Service every
30 s and sets `StoreReachable` on the `DoltCluster` and on each `City` that uses it.
It does not authenticate: a login needs a password and the operator never reads
one. A TCP connect proves the port answers (the P1 case) and nothing more. The
**city agent adds what the operator cannot**: it logs in with the city's own
account (it holds the file) and reports `credentialsOK` in `/state`;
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
| `<city>-supervisor` | `pods`: `get, list, create, delete`; `pods/exec`: `create`; `leases`: `get, update` in the namespace; `configmaps`: `get, list, watch` in the namespace (its own desired-state map and seed `configMap` sources); nothing on Secrets (the kubelet mounts them); **nothing on `persistentvolumeclaims`** (the operator creates the mayors' claims; the provider only names them in a Pod spec) | the supervisor Pod |
| `<city>-agent` | **none**, and `automountServiceAccountToken: false` **set on the ServiceAccount itself**, so the Pods the provider builds do not mount a token (the provider never disables it, `pod.go:645`) | agent Pods and the mayors' Pods |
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
says agents need none). **G13 as designed adds no right**: the claim exists before
the Pod, and a Pod that names it needs nothing from its ServiceAccount.

**The operator's own ClusterRole.** Kubernetes RBAC cannot express some of what a
first draft wants, so the real rules are:

- The two CRDs and their `status`/`finalizers`: all verbs.
- StatefulSets, Services, **PersistentVolumeClaims (the mayors' homes)**, ServiceAccounts,
  RoleBindings, NetworkPolicies, ConfigMaps, Jobs, CronJobs, Leases:
  create/get/list/watch/update/patch/delete. VolumeSnapshots when backups are on.
- **No `Role` verbs for pod or secret permissions, no `pods/exec`.** RBAC's
  escalation rule would force the operator to hold every permission of any
  Role it creates. Instead the **chart ships ClusterRoles**
  (`gascity-supervisor`, `gascity-provisioner`) and the operator is granted
  **`bind`** on `clusterroles`, restricted by `resourceNames` to exactly those, and
  creates namespaced **RoleBindings**. The operator holds `leases` itself.
- **Secrets: no verb for the operator, and that is a commitment, not a boundary.**
  The operator's ClusterRole has no `secrets` rule, its code creates no Secret and
  reads none: the bootstrap Job generates the admin Secret, the provisioner Job writes
  the city's Secret. **But the operator can create a Job or a StatefulSet that runs
  under `<dolt>-provisioner`, and it holds `bind` on `gascity-provisioner`; in
  Kubernetes the right to create a Pod with a ServiceAccount is that ServiceAccount's
  rights.** A compromised operator can therefore read every Secret of the namespaces it
  manages. What we guarantee is that *the operator's own code* never reads a Secret value,
  so no Secret can leak through its logs, Events or `status`; what bounds the damage of a
  compromise is the deployment choice of [§14](#14-owners-and-security)
  (`--watch-namespace`, one operator per tenant), not RBAC.
- **Pods.** `get/list/watch/delete` on Pods (agent-Pod sweep, [§12.5](#125-cleaning-up-terminated-agent-pods);
  force deletion of a supervisor Pod, [§12.4](#124-node-loss-and-the-lease)); `get/list/watch` on
  Nodes (node loss) and on PersistentVolumes and StorageClasses (**to refuse
  node-local volumes**, [§12.4](#124-node-loss-and-the-lease)). *That is the target
  of the later stages. Implemented so far, the operator reads **no Pod** (a Pod
  carries the environment of its containers, written in clear by other people): it
  has `get` on Nodes and `list` on EndpointSlices, which is how it finds the node of
  the supervisor ([§12.4](#124-node-loss-and-the-lease)), and a test refuses any
  right on Pods in the shipped role. A stage that needs to read or delete a Pod
  adds the right then, with its reason.*
- **Scope.** A ClusterRole bound by a ClusterRoleBinding applies to **every
  namespace**; RBAC cannot say "namespaces that hold a `City`". Choose per
  deployment: (i) cluster-wide (default, widest blast radius), or (ii)
  `--watch-namespace` with a namespaced RoleBinding per watched namespace,
  created by the cluster administrator. Multi-owner clusters use (ii) ([§14](#14-owners-and-security)).

### 10.4 The city agent

A small Go binary, built and released with the operator (not part of `gc`),
running inside the supervisor Pod as the parent of `gc supervisor run`. It is
**workload-side**: it may hold what the workload holds (the city's Dolt Secret, the
`gc` CLI); the operator never enters the Pod. Its duties:

1. **Lease** — [§12.4](#124-node-loss-and-the-lease).
2. **Desired state.** It reads a ConfigMap `<city>-desired` (a volume, live) that the
   operator writes: the city's name, seed source, Dolt endpoint (host, port, database,
   user, extra databases), the settings of the seed overlay, `mayors.citySession`,
   `mayors.wake`, `mayors.sessions` (the `state` of each) and a generation. **No secret in it.**
3. **Seed**, once, when `/cities/<cityName>/city.toml` is absent:
   `git` (shallow clone, credentials from a file under `/secrets/<name>`, which
   must be in `supervisor.secretMounts`), `configMap` (read by `get` through the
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
   (the contrib example's second line of defence, [§8.1](#81-what-gc-does-for-one-city));
   the city's `agents.secretEnv`/`secretMounts` into `[session.k8s]`; a named
   session for the city mayor with `mode = "always"` if the city has none;
   the Dolt endpoint and **user** into `.beads/config.yaml`, and the database
   into `.beads/metadata.json`. The overlay **declares no other mayor**: the mayors
   by subject and by rig are the city's to add ([§9.2](#92-where-the-list-comes-from)).
   Which `gc`/`bd` sequence produces that on a seeded directory without interaction
   (`gc init --dolt-host … --dolt-user …` for a new city, `gc beads city use-external`
   or `bd init --server --external` plus `gc rig add --adopt` for an existing one)
   **is not established (U1, G14)**; stage 1 must prove one and the kind test names it.
5. **Credentials.** It copies the key `password` of the city's `<city>-dolt` Secret into
   `<city>/.beads/.env` (`BEADS_DOLT_PASSWORD=…`, mode 0600, atomic rename) whenever it
   changes. The two files it writes after the seed (`.beads/.env` and, on a rebind,
   the endpoint) are **the only edits to a city directory the operator's code makes after
   seeding**; neither is configuration the mayors or agents own.
6. **Register**, once. If the city is not registered: `gc register /cities/<cityName> --name <cityName>`,
   which writes the registry, asks the **running** supervisor to reload and waits for the
   city to run (`cmd_supervisor_city.go:465-508`). It always starts `gc supervisor run`
   **first, with whatever registry is on the volume**: the registry file format is `gc`'s and
   the agent does not write it. It **never unregisters**: removing the city is a step of the
   finalizer ([§12.6](#126-deletion)), the only caller of `gc unregister`. A registration the
   supervisor dropped after a missing directory (G23) is re-made at the next period.
7. **Discover** the mayors: `GET /v0/city/<cityName>/status` (`named_session_details`) and
   `GET /v0/city/<cityName>/rigs` on the loopback, every 5 s while the list changes and every
   30 s otherwise, publishing the result only from a **successful read of a running, loaded
   city** ([§9.2](#92-where-the-list-comes-from)).
8. **Switch** the mayors the owner listed: `gc session suspend` or `gc session wake` for `Off`
   and `On` ([§9.4](#94-switching-mayors-on-and-off)).
9. **Wake and note** — [§11.3](#113-waking-the-mayors-and-the-resume-note).
10. **Report** — [§10.5](#105-control-path).
11. **Never:** create or stop agent Pods or mayors' Pods, call the supervisor's API from
    outside the Pod, write anywhere but `/cities`, the registry under `$HOME/.gc` (through
    `gc`), its own state under `$HOME/.gc/city-agent`, and the two files above; run
    `gc rig remove`, edit the pack, or declare a session.

### 10.5 Control path

**No non-loopback API, no write-auth, no operator credentials for `gc`.** In
revision 1 the operator woke the mayor and delivered the note through the
supervisor's API, which needed a non-loopback bind, `allow_mutations`, a
write-auth verify key and signed grants, and which turned the in-Pod `gc` client
away with a 401 (`internal/api/writeauth.go:16-27`, G17). Neither need survives:
the mayors are no longer in the Pod, and the city agent's calls are loopback
calls, which need no grant on a loopback bind. So **G17 falls** and the API plane
stays closed in stages 1–3.

The operator learns what it needs from the agent's `GET /state` and
`GET /ready` (HTTP on the Pod IP, a fixed port, read-only, admitted by the
city's `NetworkPolicy` from the operator's namespace only):

```json
{ "podUID": "…", "gcVersion": "v1.6.0",
  "lease": {"holder": "…", "renewedAt": "…"},
  "memory": {"current": 3221225472, "limit": 8589934592, "lastOOM": null},
  "city": {"name": "example-city", "registered": true, "status": "running",
           "phasesCompleted": ["loading_config", "…"],
           "credentialsOK": true, "credentialsGeneration": 2,
           "noteDeliveredAt": "…"},
  "mayors": {"listedAt": "…", "ok": true,
             "sessions": [ {"identity": "mayor", "mode": "always", "state": "active"},
                           {"identity": "alpha/rig-mayor", "mode": "always", "state": "asleep"} ],
             "rigs": ["alpha", "beta"],
             "switches": [ {"identity": "alpha/rig-mayor", "wanted": "Off", "applied": true} ] } }
```

It carries names, counts, timestamps and booleans — **no secret, no response
body from `gc`, Dolt or git, no transcript.** It exists so the operator needs no
credential for `gc` at all. The operator creates a home volume for each `sessions[]` entry
that has none and copies the rest to `City.status.mayors`. The one remaining piece of the old path
is *a mayor reaching the city*, which is [§11.2](#112-how-the-mayors-talk-to-the-city) and is the part
that does need `gc` changes.

---

## 11. Mayor Pods: what `gc` does and what it needs

The model — a mayor is a named session in a Pod of its own, created by `gc`'s provider, with a home
volume the operator prepared — is in [§9](#9-the-mayors). This section is what the provider
does today, how a mayor in a Pod reaches the city, how the mayors are woken, and which `gc` changes
come first.

### 11.1 What the provider does today

Read from `internal/runtime/k8s` at `a34ec5761`; nothing was run.

| Question | Today |
|---|---|
| Volumes of a session Pod | `ws`, an emptyDir at `/workspace` (not for prebaked images); read-only Secret volumes (default `claude-credentials`); a `city` emptyDir when the city path differs from the work dir; an init container `stage` (`pod.go:579-620,680-698`). `RestartPolicy: Never`, image always pulled (`:646-650`) |
| Home and conversation | `CLAUDE_CONFIG_DIR=/home/gcagent/.claude`, on **no volume** (`pod.go:869`, `hostenv.go:68-73`). Transcripts are `$CLAUDE_CONFIG_DIR/projects/<slug>/<id>.jsonl` (`internal/worker/transcript/discovery.go:199-209`, `internal/sessionlog/reader.go:657-675`) |
| Is there a knob for a PVC? | **No.** No PVC, existing claim, per-session volume or home mount; the only extra mount is the read-only Secrets (`secret_mounts`) (`internal/config/config.go:2030-2067`, `provider.go:88-161`) |
| Staging | The supervisor streams the city as tar through `pods/exec` into every **new** Pod and runs `gc init --from` there; nothing is copied back (`staging.go:28-91`, `provider.go:1314-1360`) |
| Pod restart | `Start` on an existing session deletes and recreates a Pod that is not alive (`provider.go:288-334`): **always a new Pod**; `/home/gcagent/.claude`, `/workspace` and tmux scrollback are lost. `Stop` deletes every Pod whose `gc-session` label matches (`provider.go:628-648`) and `gc session suspend` ends there: **a suspended mayor has no Pod** |
| Resume | The key is `session_key` on the session bead (in Dolt); Claude runs with `--session-id`, then `--resume <key>` (`internal/worker/builtin/profiles.go:268-276`). **Before each start the supervisor looks for the transcript on its own disk**, using its own work dir; for a Pod session it reads "absent", **clears `session_key`** and starts a fresh conversation (`cmd/gc/session_lifecycle_parallel.go:1499-1527`, `reconcile_effect_launch.go:157-159`). A persistent home in the Pod would not fix this (G21) |
| Routing | `provider = "k8s"` for the whole city, or `"hybrid"` with a single substring `remote_match` (`providers.go:1409-1424`) |
| Several sessions | The provider is handed the **runtime session name**, not the identity: `SessionNameFor` encodes `/` as `--` and `.` as `__`, then applies `session_template` (`internal/config/named_sessions.go:183-185`, `internal/agent/session_name.go:16-19,58-94`). The Pod name is `SanitizeName` of it (lower case, `[a-z0-9-]`, which **keeps the dashes**, 63 characters) and the label `SanitizeLabel` (`internal/runtime/k8s/name.go:28-93`, `provider.go:284`). So `a/b` is `a--b` and `a-b` is `a-b`: **distinct**. The real collisions are `a/b`, `a.b` and `a--b` (all `a--b`), and `a_b` with `a-b`; two long names that share their first 63 characters share a label too, and stopping one deletes both (`provider.go:288,640-644`). A collision gives `ErrSessionExists` or a second `createPod` that fails (`provider.go:284-296,335-338`). Nothing is keyed on the *template*: N sessions of one template do not clash in the provider (`pod.go:445-452`). The operator raises `MayorNameCollision` when two sessions that `gc` reports in `GET /v0/city/<name>/sessions` (the field `session_name`, `internal/api/handler_sessions.go`) sanitize to one Pod name — for the materialized ones only, until G26 adds `session_name` to `named_session_details`; it applies the provider's sanitizer, a published rule, and nothing else of `gc`'s naming |
| Resources | One request and limit for every Pod (`GC_K8S_{CPU,MEM}_{REQUEST,LIMIT}`, `provider.go:156-159`, `pod.go:959-996`); no per-agent override: the TOML keys are read by nothing (`config.go:2050-2057`) |
| Adoption | After a supervisor restart: list running Pods, make sure each has a session bead, stamp identity values into the Pod's tmux environment (`adoption_barrier.go:42-120,330-350`) |

So the mayors' Pods need, **in `gc`**: a persistent home for a session (**G13**: for
every named session, the claim whose name is a function of the session name, mounted at the
Claude configuration directory — [§9.3](#93-one-pod-and-one-home-per-mayor) says how it is
created and what happens when it is late) and the resume probe made aware of remote runtimes
(**G21**: a runtime whose transcripts are not on the supervisor's disk is "cannot tell", not
"absent"). Without them the mayors still run in Pods of their own, but each starts a **fresh
conversation at every Pod death** — a degraded mode the kind test records and the report names,
not a silent one.

### 11.2 How the mayors talk to the city

This is where a separate mayor stops being free, and where several of them multiply the
question. Two paths exist, and the first stage must find out which one holds. ([§9.5](#95-what-a-mayors-pod-sees)
says what each mayor's Pod can reach once the transport works.)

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
| `gc session wake/suspend/submit/new/kill/attach`, `gc nudge`, `gc mail send --notify` (its wake and nudge, [§9.5](#95-what-a-mayors-pod-sees)) | **no** (`cmd_session.go:193,1851,3015,3359,3627`, `cmd_session_wake.go:97`) |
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
  `writeauth.go:319-347`) and **binding a key to one city is not established**: holding it
  means being able to write to every city of that supervisor, which is one — but **every mayor's
  Pod would hold the same key**, so the mayors are as trusted as the supervisor itself (§14);
- read-auth stays **off**: `gc` mints no read grant, so enabling it breaks the
  mayor's remote reads (`internal/api/readauth.go:35-38`);
- the mayor's process must set **no `GC_CITY*`** variable: a remote selector with
  a local one is a hard error (`remote_target.go:223-226`).

Because `gc prime` and `gc hook` are refused remotely, Path B is in practice **A
plus B**: the staged copy renders the prompt and runs `bd`, the remote context
carries the mutations the supervisor must own.

**Choice for stage 1.** Start with **A on unified storage if it can be created
(U18)** and have the *mayor smoke test* run every command of the table above
from a mayor Pod — the city mayor's and a mayor by rig's — one by one, recording pass or fail,
and the **mail between the two** (with and without `--notify`, to a running, an asleep, a
suspended and a never-started recipient). That test decides:
everything that fails on A is a command G11 must make remote (and Path B's
transport then enters stage 1), or a fix upstream (CN-2). The doc does not
pretend to know the result. Path B's TLS, write-auth and `Service` are designed
here and **cost a stage of their own** (§17, stage 4) if A is enough for the
mayors. With several mayors Path B's write-auth key has one more consequence: it is a
supervisor-wide key (`writeauth.go:319-347`), and **every mayor's Pod would hold it**.

### 11.3 Waking the mayors and the resume note

1. The **controller** wakes and keeps every `mode = "always"` session, including after
   a restart (each of the city's mayors that is `always`, **not** the `on_demand` ones, which wait for demand, [§9.4](#94-switching-mayors-on-and-off)); the trial of `main` with local sessions had the mayor open and woken
   within 22 s of the supervisor starting (trial, point 5). **That is the P4
   fix; whether it holds with sessions in Pods is not established (U6, G7)** and
   is the first thing stage 1 tests.
2. The **fallback**, in the city agent, for the **city mayor** (`mayors.citySession`) when
   `mayors.wake` is true: if, once the city is open and after two
   patrol intervals, the session is not awake, the agent runs
   `gc --city /cities/<cityName> session wake <session>` on the loopback, **once
   per supervisor start**. Every other mayor is woken by `gc` (`always`), by demand (`on_demand`) or
   by the owner's `state: On` ([§9.4](#94-switching-mayors-on-and-off)), never by this fallback. The route refuses "wake-will-not-start" cases
   (`supervisor_city_routes.go:466-471`: "the API never starts the runtime
   itself"); the agent reports the refusal as `MayorAwake=False` with a reason,
   never retries in a loop.
3. The **note** (`resumeNote`) is delivered by `gc session submit` on the loopback,
   **once per supervisor start, to each mayor that is awake then and whose desired `state`
   is not `Off`** (a mayor woken later by demand does not receive the note of a start it did
   not live through). The CLI error of P7 is fixed on `main`; the
   agent treats "delivered, busy state not observed" as delivered. It keeps a
   marker under `$HOME/.gc/city-agent/` with the supervisor's start time, so a
   crash of the *agent* between delivery and marker can deliver twice
   (at-least-once, stated to the mayor's author in the default note).
4. It reports each mayor's state and `noteDeliveredAt`; the operator copies them to
   `City.status.mayors`.

### 11.4 What must live first in our copy of `gc`

The operator can be built without any of these; **the stages that need them wait
for them.** Each is carried in our copy first (a branch of `gc` we build the image
from) and proposed upstream **at the same time** as its own issue.

| Item | Needed by | Carry first? |
|---|---|---|
| **G9** per-scope Dolt user and password in the direct-SQL helpers | stage 1 (per-city account) | Yes: no operator without it |
| **G13** a persistent home for **every named session** (the claim named by a function of the qualified identity, which the provider is handed; mounted at the Claude configuration directory; `Start` tolerant of a claim that is late or still attached to the previous Pod) | stage 1 (the mayors' conversations) | Yes |
| **G21** resume probe aware of remote runtimes | stage 1 (the mayors' conversations) | Yes |
| **G11** remote commands for the mayors, now including `session wake/suspend` and `mail send --notify` | stage 1 **if** the mayor smoke fails on Path A; Path B (stage 4) | Yes, minimal set from the smoke's failures |
| **G14** non-interactive seeding/registration sequence | stage 1 if the stock sequence of U1 fails | Yes if needed |
| **G26** `named_session_details` with template, scope, rig and the runtime `session_name` | not a prerequisite; makes the kind of a mayor exact (stage 1 derives it from the identity) | Optional |
| **G25** a per-agent CPU and memory for the Pods the provider creates | not a prerequisite; sizes a 300 MB mayor apart from a 2 GiB coder | Optional |
| **G27**, **G28** sleep by itself on a Pod; wake by mail without a flag | stage 4 (a mayor that sleeps by itself and wakes when needed) | Yes, when that stage is taken |
| **G3** city label and scoped list/stop/adopt | stage 3 (a second `City` in one namespace, hence a second city on the managed Dolt) — **no longer a prerequisite of any city or any number of mayors** | Yes, when that stage is taken |
| **G19** database naming namespace for rigs | stage 3 (several cities with rigs on one Dolt) | Yes, with G3 |
| **G5** client rate limit | before many sessions per supervisor | Yes: a patch exists on an unmerged upstream branch (`9dc715b87`) |

---
## 12. Lifecycle

### 12.1 First start

1. `City` created → finalizer → the controller checks that it is the only `City` of its namespace
   (`OnlyOneCityPerNamespace`, [§8.1](#81-what-gc-does-for-one-city)) and that the `DoltCluster` is Ready.
2. **Provisioning.** Provisioner Job: database, account, grants, password into the city's Secret
   `<city>-dolt` ([§7.2](#72-databases-and-accounts-per-city)). `phase = Provisioning`.
3. The operator creates the `<city>-desired` ConfigMap, the RBAC, the `NetworkPolicy`s and then the
   **StatefulSet** (the Secret exists, so the Pod's volume list is complete). The city agent takes the
   lease, seeds, writes `.beads/.env`, starts `gc supervisor run` and registers the city once.
   `phase = Seeding`, then `Starting`.
4. The supervisor starts the city: `/v0/cities` shows it not `running` until it
   opens (P2); the operator times the window itself (`startupBudget`, §10.2) and
   restarts nothing.
5. `CityOpen` → `Ready`; then the mayors: the city agent reads the list
   ([§9.2](#92-where-the-list-comes-from)), the operator creates one home volume for each, `gc` starts the
   `always` ones ([§11.3](#113-waking-the-mayors-and-the-resume-note)).

For the first `City` of a namespace the sequence starts one step earlier: the `DoltCluster`
(bootstrap Job, StatefulSet, `AdminProvisioned`) must be Ready.

### 12.2 Supervisor Pod restart (crash, OOM, eviction, node drain)

Kubernetes recreates `<city>-0` on the same claim. The new Pod's agent takes the lease (immediately if the
old one released it, [§12.4](#124-node-loss-and-the-lease)) and starts `gc supervisor run` with the registry that
is on the volume — so **the city comes back without the operator doing anything**. It restarts and adopts its
sessions (`adopting_sessions`, 4–7 min in P2). Agent Pods, **the mayors' included, are not touched**: with
`…PRESERVE_SESSIONS_ON_SIGNAL=1` a graceful stop leaves them running. After a hard kill (OOM) they still exist
as Pods; whether adoption treats them like the graceful case is **(unverified, U5)** and part of the stage-1
test. The wake and the note happen once per supervisor start ([§11.3](#113-waking-the-mayors-and-the-resume-note)).

### 12.3 Version updates

**`City.spec.supervisor.image`** → the StatefulSet's rolling update of its one Pod:
SIGTERM, `gc` stops without killing sessions (`cmd_supervisor.go:454-458`) within
`terminationGracePeriodSeconds` (≥ `shutdown_timeout` + 15 s; the default config
gives 20 s, `config.go:2988-2990`; operator default 60 s), the agent (which relayed the SIGTERM and waited for `gc` to exit) **releases the
lease**, the old Pod is gone before the new one starts (StatefulSet semantics),
the new agent takes the lease at once. The update restarts one city and nothing else. The operator
never changes an image on its own (a changed operator default does not roll existing cities,
[§6.1](#61-two-crds-and-why-each-earns-its-place)); `versions.gc` only detects drift. Rollback is
changing `spec.supervisor.image` back — **but** a StatefulSet whose new revision never becomes Ready does not
roll back by itself: after restoring the image the stuck Pod must be deleted by hand (the operator never does it on
the update path). A schema or on-disk migration done by a newer `gc` is not undone; `suspend` plus a volume
snapshot is the safe precaution.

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

*Implemented so far (stage 1): the signal only.* The `City` carries the condition `SupervisorNodeLost` (the node
under the supervisor Pod `NotReady` or `Unknown` for `--node-lost-after`, 2 min by default), the phase is
`Degraded`, one `Warning` event is written per episode, and the message names
`kubectl delete pod <city>-0 --namespace <ns> --force --grace-period=0` with the warning that it is only for a node
that is really off. The operator **reads no Pod**: the node comes from the `EndpointSlice` of the city's headless
Service (which publishes the Pod's address ready or not; `targetRef` names the Pod, `nodeName` its node), listed by
the Service's label (`list` on `endpointslices`, the names being generated), then the Node is read by name (`get`).
No watch: the periodic pass finds them. It deletes nothing. `ForceDeleteAfter`, the lease and the `out-of-service`
taint remain below, not yet.

**`recovery.nodeLoss: Wait`** (default): the operator does nothing. The supervisor
is `Degraded` (`NodeUnreachable`) and so is the `City`, until the node
returns or an administrator deletes the node or the Pod. The safe procedure it
names in the message is the Kubernetes mechanism made for this case, the
*non-graceful node shutdown*: an administrator who has **confirmed the node is off**
adds the taint `node.kubernetes.io/out-of-service` (`NoExecute`), which deletes
the Pods and detaches the volumes at once. The operator never applies it (a human
or a fencing system decides the node is dead).

**`recovery.nodeLoss: ForceDeleteAfter`** — the owner's choice of automatic
recovery. The mechanism is **a lease, and the operator refuses it where the lease
is not enough.**

**The lease.** One `coordination.k8s.io/v1` Lease per city, `<city>`,
created by the operator. The **city agent** is the only holder. It uses the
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

1. **The holder protects the directory.** A city agent must hold the lease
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
3. **The operator's delete is conditional.** It force-deletes the supervisor
   Pod only when **all** hold: the node (or the Pod) has been unreachable for
   `forceDeleteAfter`; **its own observation** of the Lease record shows no
   renewal for more than `duration`; and **the volume is not node-local**.

**Refused, with a message.** Once a claim is bound the operator reads its
PersistentVolume. If the volume is local to a node (`spec.local`, `spec.hostPath`,
or a required `nodeAffinity` term) the `City` gets `NodeLossSafe=False`, reason
`NodeLocalVolume`, with the message "the volume of the supervisor lives on node X;
force-deleting the Pod would start a supervisor with no directory (or never);
use network storage or `nodeLoss: Wait`", and **behaves as `Wait`**. This matters in practice: the default
StorageClass of k3s is node-local. When the volume is network storage the
condition says which fence is left: `fencing: LeaseAndAttach` (a block volume with
attach exclusion) or `LeaseOnly` (an NFS-like volume where nothing but the lease
and `flock` stops two writers).

**What the lease protects** — the city directory and the registry,
which are single-writer files. **What it does not**, said plainly (the owner accepted NFS-like
storage **protected by the lease alone**, and this is what that costs):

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
   an option (`recovery.rotateOnTakeover`, default **off** — **the owner's decision: no change of the
   password at a takeover unless asked**, stage 2) because rotation is disruptive
   ([§7.2](#72-databases-and-accounts-per-city)). With it off, a thawed old supervisor can still talk to
   the database during the window above.
3. **A control-plane outage longer than `renewDeadline` stops every supervisor
   of the cluster** — one per city now, so every city — even on healthy nodes: they cannot renew, so they kill `gc`.
   Cities stop being orchestrated; agent Pods, being separate Pods, keep running
   and the supervisors adopt them on return. The long defaults (90 s deadline)
   trade recovery latency, already dominated by `forceDeleteAfter`, for fewer
   stops on a brief outage.
4. **`flock` on network storage** is not established (U2): the city's
   `controller.lock` is the second line only where it works. **On NFS the lease is the only guard**
   — the owner's choice — so the stage-2 test that pauses the node's container is the evidence, not an
   extra.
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
6. **The mayors' Pods are not recovered by `ForceDeleteAfter`, although each now has
   a volume.** Each is one of those bare Pods, and its home is a `ReadWriteOnce` claim
   ([§9.3](#93-one-pod-and-one-home-per-mayor)). If their node is lost, the Pods stay `Running`
   and then `Terminating` in the API, so the provider does not see them as gone
   (point 5) and **does not start another mayor**; and a new Pod could not attach
   `gc-home-…` while the old Pod object exists anyway (on a block volume;
   on an NFS-like volume nothing would stop two Pods writing one conversation,
   which is a reason not to force it). The operator's sweep never deletes a
   `Running` or `Terminating` Pod, and `ForceDeleteAfter` applies to the
   **supervisor** Pod only. So after a node loss **the supervisor comes
   back by itself; the mayors do not, until an administrator adds the
   `out-of-service` taint (or deletes the `Node`, or the Pods)**, which makes the
   control plane delete the Pods and detach the volumes at once. What it would take
   to cover it: (a) an operator that also force-deletes the mayors' Pods under the
   same three conditions — but nothing then fences a *partitioned, alive* mayor
   writing to its home, since the lease protects the city's directory, not
   these volumes; (b) a lease kept by a wrapper in each mayor's Pod, which belongs in
   the provider (an extension of G13), not in the operator; (c) a request to `gc`
   to treat a Pod on an unreachable node as gone after a delay (U10). None is in
   v1alpha1; the condition `MayorAwake=False` reason `NodeUnreachable` and its
   message name the taint. With N mayors the same node usually holds several of them,
   so the one taint brings them all back.

### 12.5 Cleaning up terminated agent Pods

Why they stay: nothing in the provider sweeps by phase. `Stop` deletes the Pods of
a *named session* in any phase (`provider.go:628-650`), and the periodic listing
sees only `status.phase=Running` (`:980`), so a `Failed`/`Error` Pod of a session
replaced under another Pod name is never revisited. (We read `provider.go`,
`pod.go`, `seams.go`; a search for sweep/reap/orphan finds no sweeper; the stage-2
kind test confirms it.) The operator's sweep, per city:

- Select Pods in the **agent namespace** with label `app=gc-agent` in phase
  `Failed` (or `Succeeded`) whose age exceeds `agents.cleanup.failedPodTTL`
  (default 1 h; `Succeeded` 10 min). Age is the newest container
  `state.terminated.finishedAt`, falling back to `status.startTime`, then
  `creationTimestamp`.
- Delete with a UID precondition. Never touch `Pending`, `Running` or
  `Terminating`. This includes the mayors' Pods: a `Failed` mayor Pod is swept like any
  other **after the TTL**, and the controller recreates it (its home volume is a claim, not a Pod, and stays).
- Record the count in `City.status.agents.sweptTotal`; emit an Event with names only. The
  agent namespace holds one city ([§8.1](#81-what-gc-does-for-one-city)), so every dead Pod there is
  the city's and the attribution needs no label.


### 12.6 Deletion

**`City`** with the default `deletionPolicy: Retain`: the finalizer (1) runs `gc unregister` for the
city through the city agent, which stops its sessions (destructive, [§8.1](#81-what-gc-does-for-one-city);
the mayors' Pods go with them) — the one and only unregister the operator ever asks for; (2) removes the
city's agent Pods and mayors' Pods from the agent namespace — they belong to the city being deleted, and the
namespace holds one city, so every Pod with `app=gc-agent` there is its own ([§8.1](#81-what-gc-does-for-one-city);
**by exact name, not by prefix, once G3 lets a namespace hold several**); (3) runs the provisioner Job in
*drop* mode: the account is dropped, the city's Secret removed; (4) **keeps** the directory (renamed
`<cityName>.retired-<date>`), the database and **every mayor's home volume**; then releases the object.
`Delete` also drops the database (listed ones included), removes the directory and deletes the mayors'
claims. The finalizer never waits on a supervisor beyond the termination grace period.

**`DoltCluster`** deletion is refused while a `City` references it, and keeps its claims by default.

---
## 13. State and backup

| Path | Content | Survives | Notes |
|---|---|---|---|
| `/cities/<cityName>` | `city.toml`, `pack.toml`, `.gc/` (runtime, cache, services), prompts, formulas, orders, hooks, and the rigs' working copies if the city keeps them there — `internal/citylayout/layout.go:13-32`, `runtime.go:14-20` | the city's claim `data` | mutable by the mayors and agents |
| `$HOME/.gc` (`/gc-user/.gc`) | the registry, `supervisor.toml`, `secrets.env` | the city's claim `data` | `secrets.env` is credential material: never copied into any `status`, log or backup that leaves the namespace |
| each mayor's home | its `~/.claude`, **including its conversation** (not its working directory, which stays an `emptyDir`) | its claim `gc-home-<s>-<h>` ([§9.3](#93-one-pod-and-one-home-per-mayor)) | what makes "resume" possible; lost if it is an emptyDir (today, [§11.1](#111-what-the-provider-does-today)) |
| Dolt data | beads, one database per city, and Dolt's privilege file | the Dolt server's claim | `External`: not ours |
| Credentials | the city's Secret `<city>-dolt`, and `.beads/.env` in the city | Secret; the file is regenerated | the file is in the city directory: **a snapshot of the city's claim contains the password** |
| Agent Pod workspaces | per-session, `emptyDir` or prebaked | no | by design (`AGENTS.md` of the runtime) |

Backup in v1alpha1 is by **VolumeSnapshot**: one for the city's claim, one for each mayor's claim,
one per Dolt server claim (`spec.backup` on the `DoltCluster`, and a `supervisor.storage` snapshot hook on
the `City`, create a CronJob that creates the snapshot objects — nothing else). Consistency: a
snapshot of a live directory or of a live Dolt data directory is crash-consistent;
whether `gc` and Dolt recover cleanly from it is **unverified (U8)**. `dolt backup`
exists in the binary and is the safer path for the database; stage 5 chooses.
A quiescent snapshot of the city's claim needs `suspend: true` first, which stops the supervisor (the sessions keep running). Restore objects are stage 5. A city restored from a snapshot of the
directory finds a Dolt password that may no longer match the database's: the
provisioner Job runs again and the file is rewritten. **Moving a city to other storage or another node is a
restore** of its volumes, not a protocol of the operator.

---

## 14. Owners and security

**One owner = one namespace.** A `DoltCluster` (one by default) and the `City` objects of
one owner live in one namespace; `Secret` references resolve **only within it**; a `City` may reference
only a `DoltCluster` of its own namespace (a name-only reference). **Until G3 a namespace holds one
`City`** ([§8.1](#81-what-gc-does-for-one-city): two supervisors in one agent namespace adopt and stop each
other's Pods), so two cities, whoever owns them, need two namespaces and two `DoltCluster`s; **after G3**,
several cities of one owner share a namespace and one Dolt, and the unit of trust is the namespace. Inside
one city the trust is that of `gc` itself: **every mayor and every agent of a city shares the city's
database account, its Secrets and its supervisor's environment**; a mayor by rig can read and write the beads
of the other rigs (the account is per city, not per rig), and the Pods it creates hold the same credentials
(next-but-one bullet). **Two parties who do not trust each other need two namespaces.** The operator is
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
  the owner's supervisor Pods, agent and mayors' Pods, the Jobs and the operator.
- **Dolt credentials and agent Pods.** The provider copies the controller's
  environment into the agent container: "Auth creds (GC_DOLT_USER, GC_DOLT_PASSWORD,
  BEADS_DOLT_*_USER/PASSWORD) intentionally pass through" (`pod.go:796`). A value
  resolved from a scope's `.beads/.env` (§7.2) is therefore very likely written as a
  **literal env value of the Pod object**, readable by anyone with `pods get` in the
  namespace; and it is not in the restart fingerprint (§7.2). We did not trace
  `cfgEnv` end to end to the Pod, so this is **(unverified)**, but with several mayors it matters more — **every mayor's Pod
  would carry the literal value** — and the design does not depend on it: the account is per city and reaches only that city's
  databases, `pods get` is granted only to the owner's people, and the leak, if
  confirmed, is `gc` copying a Secret-sourced value as a literal (G18).
- **Secrets by reference only.** `credentialsSecretRef`, `envFrom`, `secretMounts`
  point at Secrets in the owner's namespace. The provider already validates that
  Secret projections cannot replace `GC_*`/`BEADS_*` controller variables
  (`internal/config/k8s_secret_projection.go:17-27`); the operator applies the same
  rule to `supervisor.envFrom`.
- **Never in `status`, Events or logs:** Secret data; response bodies from the
  supervisor, Dolt or git (they can echo credentials); transcripts. Events carry
  object names and reasons only. The city agent's `/state` is held to the same
  rule.
- **Pod security.** Supervisor, mayors' and agent Pods meet the restricted Pod Security
  Standard where the images allow it: non-root, `allowPrivilegeEscalation: false`,
  drop ALL, `RuntimeDefault` seccomp (what the provider already does for agent
  Pods, `internal/runtime/k8s/AGENTS.md`). `Dockerfile.controller` keeps a *named*
  user, which `runAsNonRoot` refuses without a numeric `runAsUser`: the operator sets
  one **(unverified for our image)**. The legacy `LINUX_USERNAME` path needs UID 0
  and is **not** supported. Whether the `dolthub/dolt` image runs as non-root is
  **unverified**.
- **Supply chain.** Images by digest where possible; `versions.gc` drift is a
  condition, not an auto-update. The city agent and provisioner images are released
  with the operator and pinned by digest in the chart.
- **The API plane.** Loopback only in stages 1–3. If Path B is needed ([§11.2](#112-how-the-mayors-talk-to-the-city)):
  write-auth required with a verify key list (one key, held by every mayor's Pod), a `NetworkPolicy` admitting only the
  mayors' Pods, TLS on a sidecar, `allowed_hosts` set to the Service name,
  `write_auth_allow_unverified` **never** set, read-auth off (it breaks `gc`'s own
  remote reads).
- **Admission.** An operator-level allow-list (`allowedImages`, `allowedGitHosts`,
  `allowedStorageClasses`) so a tenant cannot point a city at an arbitrary image
  with the operator's identity; **a second `City` in a namespace is refused until G3**
  ([§8.1](#81-what-gc-does-for-one-city): by a controller condition in stage 1, by this webhook from stage 2).

---

## 15. What this asks of `gc`

Each item is a separate upstream issue. **▲** = a prerequisite of the stage named
in "Needed by"; the rest improve the operator. "Carry first" = built into our copy
of `gc` before it is proposed upstream ([§11.4](#114-what-must-live-first-in-our-copy-of-gc)),
**the owner's decision of 2026-12-04**: what stage 1 needs is carried in our copy and proposed upstream
at the same time. G1–G24 keep their numbers from revisions 1 and 2; G25–G28 are new in revision 3;
**what changed in revision 3** is the last column.

| ID | Change | Evidence | Revision 3 |
|---|---|---|---|
| **G1** | City `/health` (and/or a new `/readyz`) reflects store reachability and returns non-2xx when the bead store cannot be read | per-city handler is constant `"ok"` (`handler_status.go:1457-1465`); store failure is only `partial_errors` in a 200 `/status` (`:562-571`) | **No longer a prerequisite**: the operator's TCP check and the agent's login check cover it (§10.2); still worth having |
| **G2** | Supervisor `/health` correct per city | `huma_handlers_supervisor.go:258-293`: constant `"ok"`, `startup` of one city | **Met for one city**: `/v0/cities` has `running` (`internal/api/supervisor.go:22-29`) and the city agent uses it. Left: a non-2xx supervisor readiness; `init_failed` shown under the directory base name, not the registered name (`city_registry.go:539-557`) |
| ▲ **G3** | **Label agent Pods with the city and scope listing, stop and adoption by it** | labels `pod.go:628-641`; namespace-wide listing says so in a comment, `provider.go:1002-1011`; adoption `adoption_barrier.go:75`; shutdown `city_runtime.go:5410,5465`, `session_lifecycle_parallel.go:6351-6420` | **Falls as a prerequisite of a city or of several mayors; stays for one thing**: a second `City` in a namespace. Revision 3 has one supervisor per city, but two supervisors in one agent namespace adopt and stop each other's Pods — **established by reading the code** (§8.1), no longer inferred. Until G3 the operator admits one `City` per namespace. **Prerequisite of stage 3.** Carry first when that stage is taken. Touches the selectors at `provider.go:288,632,677,762,885,980,1183,1196`, `ListRunningShared` and existing unlabeled Pods |
| **G4** | Optional Pod-level TTL for terminated agent Pods in the provider | no sweeper found (§12.5) | Unchanged |
| **G5** | Configurable k8s client rate limit | `buildRESTConfig` sets none (`provider.go:1757-1768`); unmerged upstream branch (`9dc715b87`, "raise the provider's client-go QPS/Burst") | **Carry first, before many sessions per supervisor** (the mayors' Pods add to the agents') |
| ~~G6~~ | `GetLastActivity` semantics | `1cec55a31` (#8570): "ssh/k8s read the window output clock for last activity" | **Falls**: fixed on `main` |
| **G7** | After a supervisor restart, resume sessions that were awake | `named-always` desired on every reconcile (`compute_awake_set.go:326-339`); not tmux-specific (`session_lifecycle_parallel.go:1878-1882`); the trial woke a tmux mayor at +22 s | **A test (U6)**, now for every `always` mayor; the agent's single `wake` of the city mayor is the fallback |
| ~~G8~~ | `gc session submit` treats "delivered, busy state not observed" as success | `08ec7f0bc` (#5977) on `main` | **Falls**: fixed on `main` |
| ▲ **G9** | **A non-`root` Dolt account must work everywhere**, per scope: (a) the direct-SQL helpers resolve user and password through `internal/doltauth` instead of falling back to `root` and reading only `GC_DOLT_PASSWORD`; (b) the same for `gc rig set-endpoint` / `use-external`; (c) the newer `gc init` transport path writes the user; and the supervisor needs `GC_DOLT_*` *unset* to be safe | §7.5 table: `dolt_project_id.go:580-588`, `dolt_sql_health.go:499-503,727-729`, `cmd_rig_endpoint.go:707-711`, `init_hosted_dolt.go:277-286`; the trial reproduced it with `gc start` | **Prerequisite of stage 1.** Carry first. The exact failing call of the trial is not traced (U7) |
| ~~G10~~ | Credential matching on `host:port/path` | our reading found the port ignored on both sides, by design | **Falls**: no operator need |
| **G11** | Remote support in the CLI for what the mayors use: `gc bd`, `gc status`, `gc mail` (all, **including `send --notify`**), `gc handoff`, `gc agent add`, `gc session wake/suspend/submit/nudge`, `gc prime`, `gc hook` | table in §11.2 (`remote_target.go:135-137`; the routes exist, `supervisor_city_routes.go:223-266,364,408-471`); `--notify` from an ordinary staged Pod finds no controller and **starts a never-started recipient in the sender's Pod** (`cmd_nudge.go:1902-1903`, `session_template_start.go:224-238`), unless the Pod is a worker site (`control_plane.go:27-35`; CN-2, whose sidecar is not written, `internal/worker/AGENTS.md:389`) | **Prerequisite of stage 1 only if the mayor smoke fails on Path A**, and of Path B (stage 4); now also what lets one mayor switch another. Minimal set from the failures. Carry first |
| **G12** | Document, or expose a metric for, supervisor memory as a function of sessions; and a per-city session count | P5 anecdotal | Useful for sizing `supervisor.resources`; no placement now |
| ▲ **G13** | **A persistent home for every named session**: the provider mounts, at the Claude configuration directory, the claim whose name is a function of the **qualified identity**, which the provider is handed (§9.3: `Start` receives the runtime name, not the identity); `Start` tolerates a claim that is late, or still attached to the previous Pod, for a bounded time instead of failing; the operator, not `gc`, creates the claim | agent Pods have no PVC knob (§11.1: `pod.go:579-620`, `provider.go:47-72,88-161`); a Pod that cannot start is deleted and `Start` errs (`provider.go:340-372`, `staging.go:29-31`) | **Prerequisite of stage 1**, **for N sessions, not one** (revision 2: the mayor). Carry first. Alternative if the tolerance fails: the provider creates the claim (§16) |
| **G14** | A supported non-interactive way to register a city and seed `.beads` on a seeded directory | `cmd_register.go:22-33` "starts the supervisor if needed"; `POST /v0/city` scaffolds a *new* city (`cmd/gc/cmd_supervisor_city.go:537-571`) | **Hot registration works today** (`cmd_supervisor_city.go:465-508`); what is left is the sequence that makes a *seeded* directory point at a given Dolt user and database (U1), proven by the stage-1 kind test; carry if the stock sequence fails |
| **G15** | `contrib/k8s/Dockerfile.controller` runs the supported entrypoint | `CMD` is `gc start --foreground` (`:67-75`); the trial confirmed it serves no API | **Informational**: the operator ships its own image and city agent |
| **G16** | Per-phase timestamps in `/v0/cities` | `supervisor.go:21-29`, `city_registry.go:472-479` | Unchanged (tunes `startupBudget`) |
| ~~G17~~ | The in-city client keeps working when write-auth is on | `internal/api/writeauth.go:16-27` | **Falls**: the API stays loopback and the mayors are not in the Pod (§10.5) |
| **G18** | Do not copy a Secret-sourced variable as a literal into the agent Pod spec | `pod.go:796`; `bd_env.go:1229-1239`; full path not traced | Unchanged; **more relevant with several mayors** (every mayor's Pod would carry it, §14) |
| **G19** | **A database naming namespace for rigs**: `gc rig add --database` or a configurable prefix | `defaultScopeDoltDatabase` names a rig's database after its prefix (`beads_provider_lifecycle.go:931-939`); no `--database` on `rig add` (`cmd_rig.go:239-248`) | **Falls as a prerequisite of a city; stays with G3**: two cities with a rig of the same prefix collide on one Dolt, and a Dolt is shared only by cities of one namespace, which exists only after G3. Prerequisite of stage 3; until then `City.spec.dolt.databases` |
| ~~G20~~ | Per-city k8s settings from `[session.k8s]` | read by no non-test code (`provider.go:121-161`, `providers.go:1426-1428`) | **Falls**: the supervisor is the city's, so its environment is too (`City.spec.agents`) |
| ▲ **G21** | **The resume probe must not read "transcript absent" for a runtime whose transcripts are not on the supervisor's disk** | `session_lifecycle_parallel.go:1496-1531`; `reader.go:657-680` | **Prerequisite of stage 1**; per session already, so N sessions change nothing but the multiplication of the failure (§9.3). Carry first |
| ~~G22~~ | Unregister (or a `move`) that keeps sessions | removal is always destructive (`cmd_supervisor.go:1385-1457`, `city_runtime.go:5410-5496`) | **Falls**: nothing is moved |
| **G23** | An opt-out, or a longer threshold, for auto-unregistering a city whose directory is absent | `staleCityDirAbsentThreshold = 3` (`cmd_supervisor.go:1972,2232-2265`) | A nuisance, not a blocker: the city agent re-registers at its next period |
| **G24** | A way for an in-cluster client to reach the supervisor without a TLS front end: documented trust option, or a TLS listener | the client refuses `http` off loopback with no override (`clientcontext.go:227-230`); the supervisor serves plain HTTP only (`cmd_supervisor.go:1751`) | Only for Path B. A security decision for the maintainers |
| **G25** *(new)* | A per-agent CPU and memory for the Pods the provider creates (a mayor of 300 MB beside a coder of 2 GiB) | one value for every Pod (`provider.go:156-159`, `pod.go:959-996`); the TOML keys are read by nothing (`config.go:2050-2057`) | **New**, optional: the owner sizes for the largest until then |
| **G26** *(new)* | `named_session_details` with `template`, `scope`/`dir`, the rig and the runtime `session_name`, so a reader can tell a city mayor from a mayor by subject or by rig, and detect two sessions that share a Pod name before they start | `{identity, status, mode}` only (`huma_types_patches.go:248-253`) | **New**, optional: the kind is derived from the identity in stage 1 |
| **G27** *(new)* | **An idle signal for a session in a Pod**: `SnapshotIdle` on the k8s provider (a pane scan by `exec`, as tmux's), and `sleep_after_idle` honoured for an interactive session on a `timed_only` runtime when the owner sets it | `interactive_capability_insufficient` forces it off (`cmd/gc/session_sleep.go:76-87`); k8s is `timed_only` (`provider.go:1048-1051`); `SnapshotIdle` exists for tmux, ACP, `auto`, `hybrid` only | **New. Prerequisite of the on-demand mayors (stage 4)**; also to understand why `idle_timeout` did not fire in the local trial (U19) |
| **G28** *(new)* | **Wake a recipient by mail without a flag**, or a documented rule that a coordinator always sends with `--notify`; and the same from a Pod (G11) | unread mail alone requests no wake (`cmd_mail.go:1878-1885`); a suspended recipient is held (`resume.go:86-104`) | **New. Prerequisite of the on-demand mayors (stage 4)** |

Constraints on a pack that are not changes to `gc`: `mode = "always"` named sessions of one template
cannot exceed the template's `max_active_sessions` (`internal/config/config.go:4833-4843`), so N mayors
by subject on one template need that value unset or at least N; and `sleep_after_idle` is a validation
error on an `always` session (`:4845-4853`).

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
**This extends to the mayors**: a Pod created by the operator would sit beside a
session the controller also wants ([§9.1](#91-what-a-mayor-is-and-what-the-operator-does-for-it)).

**A pool of supervisors with a placement** (revision 2). Rejected by the owner on 2026-12-04
("one city per supervisor"): it needed a placement rule, ceilings, a volume per ordinal, a transfer protocol
to move a city, a per-replica Secret and a city list that the agent had to apply without unregistering by
mistake, and it **still could not run two cities in one namespace**, because the provider's listing, adoption
and stop are namespace-wide ([§8.1](#81-what-gc-does-for-one-city)). Revision 3 pays for a supervisor per city
(130–144 MB idle, a volume, a lease, an RBAC set — now free of manual work) and gets rid of all of it; what is
left of the pool idea is [§8.4](#84-what-gets-simpler-than-the-pool).

**Several cities in one supervisor, without a pool.** Possible in `gc` (it registers and starts several), and
blocked on a cluster for the same namespace-wide reason; it would also bring back "one supervisor bug takes
down all cities" (`machine-wide-supervisor-v0.md:443-452`). Not offered.

**Declaring the mayors in the `City` object**, with the operator writing the `[[named_session]]` blocks into the
pack. Rejected in [§9.2](#92-where-the-list-comes-from): a second source of truth for configuration and a third
write into the city directory after the seed.

**The provider creating each mayor's claim** (a StatefulSet's `volumeClaimTemplates` done by `gc`), instead of
the operator creating it from the discovered list. It removes the race of [§9.3](#93-one-pod-and-one-home-per-mayor)
(a claim that is late makes the first `Start` fail once), but gives the supervisor's ServiceAccount the right to
create claims, puts the size and class in `gc`'s environment, and asks upstream for a bigger feature than "mount a
claim by name". Kept as the **fallback** if `Start` cannot be made to tolerate a late claim.

**A scheduler for mayors in the operator** ("sleep after N minutes without activity, wake on mail"), built from
outside `gc`: the operator would have to read an activity clock it cannot read truthfully (a TUI that repaints
looks busy) and race `gc`'s own lifecycle (a wake the controller then undoes). The right place is `gc`
(G27, G28); the operator exposes a switch meanwhile ([§9.4](#94-switching-mayors-on-and-off)).

**A `DoltCluster` of another namespace.** A city in a namespace of its own, sharing a Dolt with other
namespaces, would give several cities on one Dolt **without** G3 (one city per namespace). It needs the
provisioner Job to write a city's Secret into *another* namespace and a way for a `DoltCluster` to say which
namespaces may ask it for a database. Not designed here; the owner can ask for it if the wait for G3 is too
long.

**External Dolt only.** Possible (`mode: External`), but it leaves every owner to
provision databases and accounts by hand and to deal with P11. Managed by default
is the owner's choice. **A Dolt per city** is also possible and needs no new
object: one `DoltCluster` per `City`; it gives total isolation at the price of a
server (memory, a volume) per city.

**Fencing by storage alone**, or **`Wait` plus the `out-of-service` taint only**.
The first is not available on NFS-like storage and not under our control; the
second is the safe default and stays so (§12.4). The lease is the addition that
makes automatic recovery possible where the storage allows it, with its limits
written down.

**A cluster-wide leader election** (one holder for every supervisor). It would stop
every city when the API server hiccups for one of them and does nothing for
the directories, which are per city.

---

## 17. Delivery plan

Each stage is shippable and passes on a `kind` cluster. **Stage 1 cannot run on the stock binary**: a non-`root`
Dolt account is the point of the first stage and `gc` does not support it yet (G9, reproduced), and the mayors'
homes need G13 and G21. The kind images pin Dolt 2.6.0 and `bd` 1.3.4 ([§7.6](#76-versions)). **The shape of
stage 1 — one supervisor, one city, several mayors — is now the final shape, not a step towards a pool**
(the owner's decision): what the later stages add is around it.

| Stage | Delivers | Needs from `gc` (our copy first) | Test on kind |
|---|---|---|---|
| **1 — One city, its mayors** | The two CRDs (`servers: 1`, `replication: None`; `OnlyOneCityPerNamespace` by condition); **install manifests (kustomize) with the `default` `DoltCluster`** and the operator defaults; bootstrap and provisioner Jobs; managed Dolt with `gc_admin` and no `root@%`; per-city database, account and literal grants; the city's Secret and `.beads/.env`; the supervisor StatefulSet of one, the city agent (lease, seed, overlay, register once, **discover the mayors**, wake and note, `/state`); probes (§10.2); `StoreReachable` and `credentialsOK`; **a home volume per discovered named session; the `state` switch (`Auto`/`On`/`Off`)**; `NetworkPolicy`s; narrowed RBAC; `City.status` | **G9, G13, G21** (▲); **G11 and G14** if the smoke or U1 fail | Apply the `City` → Dolt Ready; the city's account sees **only** its databases (a second database made by hand is invisible and `USE` is denied); the Pod is Ready only when the city is `running`; **the seed sequence of U1 works non-interactively and is named**; block Dolt → `StoreReachable=False`, nothing restarted; delete the supervisor Pod → back on the same claim, registry intact, city re-registered, city mayor woken and noted **once**; **add a mayor by subject to the pack → within one agent period it is in `status.mayors`, its claim exists, its Pod starts; add a rig → the mayor by rig appears, with its claim (record whether the first `Start` failed once on the late claim, U22); remove the rig → the claim is `Orphaned` after the grace and kept; add it back → the same claim is found; two mayors whose names sanitize to one Pod name → `MayorNameCollision`; delete a mayor Pod → back with the same home (and, with G21, the same conversation); `state: Off` → suspended and the Pod gone, a `mail send --notify` to it does not wake it, `state: On` wakes it**; **the mayor smoke: every command of §11.2's table run from the city mayor's Pod and from a mayor by rig's, pass/fail recorded, and the mail between them with and without `--notify` to a running, an asleep, a suspended and a never-started recipient (U21)**; set `idle_timeout` and `sleep_after_idle` on an `on_demand` mayor in a Pod and record what happens (U19); rotate the credentials once and record what breaks (U14); `migrations` as the city account (U16); no outbound usage statistics; the narrowed RBAC runs the whole city; delete the `City` → account dropped, database, directory and every mayor volume kept |
| **2 — Sweep, update, lease, admission** | Dead-Pod sweep (§12.5); rolling update with preserved sessions (§12.3); `git` seed with credentials from `supervisor.secretMounts`; admission webhook (one `City` per namespace at admission time, allow-lists); the Helm chart (the kustomize bundle of stage 1 stays supported); **the lease and `ForceDeleteAfter`** with refusal on node-local volumes, **NFS accepted with the lease alone** (§12.4); `rotateOnTakeover` option (off by default) | G5 | Failed agent Pods swept after the TTL, Running untouched; stop the kind node under a running agent Pod and record what `gc` does (U10); update `spec.supervisor.image` → one supervisor at all times, lease released and taken at once, sessions adopted; **pause the node's container: the old agent kills `gc` within `renewDeadline` + 1 s of its last sent renewal, the newcomer starts no earlier than `duration` after its first sight of the last record, never two writers; measure both gaps and read client-go's renewal loop to settle the `RetryPeriod + RenewDeadline` question; run the same on an NFS-like volume and record what `flock` does (U2)**; a `local-path` volume → `NodeLossSafe=False`, `Wait`; an API-server outage longer than `renewDeadline` stops the supervisors and they come back |
| **3 — Several cities per namespace** | Lift `OnlyOneCityPerNamespace`; several `City` objects on one `DoltCluster`; `deletionPolicy` per city; sweep and deletion by exact name | **G3** (▲), **G19**, G5 | Two cities in one namespace: stopping A leaves B's mayors' Pods and agent Pods untouched, adoption does not cross; a third city added while the others run; two cities with a rig of the same prefix on one Dolt: refused or isolated; delete A → B unaffected |
| **4 — Mayors that sleep by themselves; remote mayors** | The `OnDemand` value of `mayors.sessions[].state` (a documentation and validation change: it means `Auto` with the pack's `mode = "on_demand"` and sleep policy); **Path B transport** (TLS sidecar, write-auth, mayors' context) if the stage-1 smoke demanded it | **G27, G28** (▲ for the first); G11 in full (if B), G24 | A mayor in a Pod with `mode = "on_demand"` and `sleep_after_idle` goes to sleep by itself and a mail wakes it; a bead assigned to it wakes it; a mayor's CLI mutation works through the context; wrong key refused |
| **5 — Dolt partitions and replication, backup, restore** | `servers > 1` and the migration of a city between servers; `replication: Standby` with operator-assisted promotion; snapshot schedules; `CityRestore` if needed (and with it, moving a city to other storage) | none known | Two servers: cities spread, one city migrated; a standby takes over after a manual promotion; snapshot → delete → restore; Dolt snapshot restore (U8) |

**What fell from revision 2:** the stage "several cities per supervisor and per pool" (placement, `autoscale`,
`replicas > 1`, `sessionWeight`), the stage "move, scale-down" (the transfer protocol, replica removal), and
the pool's admission rules. **Where the new things enter:** several mayors and the switch on order are in
**stage 1** (nothing there needs more than G13 and G21); "sleeps by itself, wakes when needed" is **stage 4**,
the day `gc` can do it on a Pod (G27, G28) — the operator's part of it is already the `Auto` value.

**Order with `gc` changes.** G9, G13 and G21 are on stage 1's critical path: the
operator can be written in parallel, but stage 1 does not close until our copy
carries them, and each is proposed upstream **in the same week** as its own small
issue, with the kind test as evidence. The upstream design ticket is published
first and stage 1 is coded without waiting for the maintainers' answer (the
owner's choice), knowing the code may move.

---
## 18. Tooling

**kubebuilder + controller-runtime, in Go.** The same language and module
conventions as `gc`, the standard scaffolding for CRDs, webhooks, envtest and RBAC
generation. `internal/runtime/k8s` uses `client-go` directly; controller-runtime
sits on it and shares the types (`corev1`, `appsv1`), so Pod and StatefulSet
builders could eventually be shared with `internal/runtime/k8s` if the maintainers
want one module. **Three binaries and images** come out of the repository: the
**operator**, the **city agent** (uses client-go's Lease lock and acquisition rule; the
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
- Q5. A persistent home for every named session (G13) and a resume probe that knows about
  remote runtimes (G21): is there a plan, or a shape they prefer? Mounting a claim **by name**
  (the operator creates it) rather than having the provider create it?
- Q6. G24: a documented in-cluster trust option, or TLS on the supervisor?
- Q7. Sleeping by itself and waking by mail for an interactive session on a Pod (G27, G28): is
  an idle snapshot on the k8s provider acceptable, and should `sleep_after_idle` be honoured on a
  `timed_only` runtime when set explicitly?

**For the owner of the deployment** (defaults in the report). *Decided on 2026-12-04 and no longer
open:* one supervisor per city; several mayors per city, switched on and off; NFS-like storage protected by
the lease alone; the `gc` changes of stage 1 carried in our copy and proposed upstream at the same time; one
replica and one city as the final form of stage 1; no change of the Dolt password at a takeover by default.
Still open:

- Q8. A re-seed of the city directory by the operator (§10.4) stays out: the directory is the city's, not ours.
- Q9. **One `City` per namespace until G3**, and with it one Dolt per namespace: carry G3 and G19 in our copy
  at stage 3 (default), accept one namespace per city for good, or have the operator design a `City` that
  uses the `DoltCluster` of another namespace ([§16](#16-alternatives-rejected))?
- Q10. **Which named sessions get a home volume?** Every one (default: they are the canonical persistent
  sessions) or only a listed few? Default size `2Gi`, `orphanPolicy: Retain`, `orphanGrace: 24h`.
- Q11. `state: On` is a standing wish and fights an idle sleep the pack asked for (§9.4): acceptable, or should
  `On` mean "wake once"?
- Q12. G27 and G28 touch `gc`'s idle policy and the provider and are a larger change than G9, G13 and G21:
  carry them in our copy at stage 4, or wait for upstream?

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
- U6. Whether `mode="always"` wakes and resumes a mayor whose session is a Pod, for each of
  several mayors (§11.3, G7).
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
- ~~U17~~ Retired with the move of a city.
- U18. Whether the mayors' commands work from a staged Pod on unified storage, and
  whether a unified city can still be created (§11.2).
- U19. Why `idle_timeout = "1m"` on an `on_demand` mayor did not put it to sleep in the local
  trial (5 and 18 minutes), and whether `idle_timeout` or `sleep_after_idle` can fire for an interactive
  Claude session on the k8s provider at all (§9.4). Two causes fit the code; neither was tested.
- U20. Whether a mayor's Pod can read the beads of the other rigs: which scope files the provider
  stages for a work directory outside the store root (§9.5, `staging.go:362-372`).
- U21. What `gc mail send --notify` and `gc session wake/suspend` do from a staged Pod when no controller is
  reachable, to a running, an asleep, a suspended and a never-started recipient; the code says a never-started
  one would be started **in the sender's Pod** unless the Pod is a worker site (`.gc/control-plane.toml`,
  CN-2), which the provider does not make today (§9.5).
- U22. Whether the first `Start` of a mayor whose home claim is created a few seconds late fails once and
  succeeds at the retry, and how long the reconciler's backoff takes to bring it back (§9.3).
- U23. The end state of the bead of a named session whose rig was removed, on the controller path
  (§9.3, `city_runtime.go:4634-4639`), and what `gc session wake` does with it.
- U24. The size of a rig's working copy, which `Start` streams into the Pod at every start, and the time
  it takes (§9.5).
- U25. Whether `GC_ALIAS`, which the provider already reads for the Pod's `gc-agent` label, is the qualified identity of a named session, or whether G13 must add one (§9.3, `pod.go:440-448`).

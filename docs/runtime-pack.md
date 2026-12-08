# Session Pods through a runtime pack — a study

Status: **study, no code.** This document asks one question: should the
Kubernetes session Pods of a city that this operator runs keep coming from the
Kubernetes provider built into `gc`, or from a **runtime shipped by a pack** that
speaks `gc`'s exec protocol? It does not change the design in
[`design.md`](design.md); it informs the choice that
[§15 of that document](design.md#15-what-this-asks-of-gc) leaves open for the
session provider.

## 0. Sources and how to read the references

Three trees of the `gc` repository are read, always **read-only**:

| Label | What | Commit |
|---|---|---|
| **A** | upstream `main` | `772a47ff5` (2026-12-08) |
| **F** | the integration branch of our fork: upstream plus the fixes we carry (a Dolt account fix, the `volume_mounts` fix, the Pod store-identity fix) | `e3fcb0f99` |
| **F+** | the fork branch that adds the owner-reference and Secret-reference fixes on top of F. It was not in F when the study began; the fork's integration branch has since merged it (`0d3671262`). It is read here as a separate tree | `17fbd5084` |

A reference reads `label:path:line`. Documents of `gc` quoted below
(`docs/reference/exec-session-provider.md`, `engdocs/design/runtime-provider-packs.md`,
`internal/runtime/REQUIREMENTS.md`) are identical in A and F. A statement with no
reference is general Kubernetes behaviour or something not established here; the
latter is marked **(unverified)** or **(inferred)** and collected in
[§8](#8-what-is-missing-and-the-shortest-test). Nothing here was run: the study
was made without a cluster and without compiling anything.

## 1. Summary

- **A runtime pack is an executable that `gc` runs once per operation**
  (`<executable> <op> <session-name>`, JSON on stdin, exit code 0, 1 or 2) and a
  line of `pack.toml`, `[runtimes.<name>]`, that binds it to a name a city can
  select. `session = "exec:<path>"` does the same without a pack
  (A:docs/reference/exec-session-provider.md:27-65; A:cmd/gc/runtime_registry.go,
  `exec:` prefix).
- **The contract is mostly landed**, not a proposal: selection, `[runtimes.<name>]`,
  the handshake, `gc runtime check` and `conformance`, and a first pack-delivered
  runtime are all in A
  (A:engdocs/design/runtime-provider-packs.md:229-236;
  A:internal/runtime/REQUIREMENTS.md:107). What is still a project is the
  long-lived "sidecar" mode (A:engdocs/design/runtime-provider-packs.md:157-160,
  :307-308): no code for it exists in A.
- **`gc` already drives a Pod's tmux the same way for both providers.** The
  built-in Kubernetes provider and the exec provider both use the same
  `runtime.NewTmuxCarrier` over an "exec in the box" connection
  (A:internal/runtime/k8s/provider.go:1158-1159; A:internal/runtime/exec/exec.go:1020-1025).
  A runtime that serves only `exec` gets nudge, peek, send-keys, interrupt and
  startup-dialog handling for free. It does **not** get the agent launch: with
  a welded `start` (no `proc.provision`) the runtime's own `start` creates the
  box and starts tmux and the agent in it (§3.1, §4.1).
- **What it would remove from our four carried fixes**: the pod-spec half of
  each — the volume mount, the owner reference, the Secret reference — moves
  into a template that the operator writes. **What it would not remove**: the
  behaviour behind each pod-spec fix (what "the city is already in the Pod"
  implies), which the new executable must re-implement and we would own, and
  **upstream's own name test**: `cmd/gc` gives a session the store identity a Pod
  verifies only when the provider is named `k8s` or `hybrid`, so it gives it to no
  runtime by pack. Our fix #5 only widens that test for agents with
  `session = "tmux"`; with a runtime by pack it becomes moot, not wrong.
- **What it costs**: one operation is one process and one trip to the cluster's
  API, where the built-in provider keeps connections and a shared informer. The
  protocol's own design notes call this out and name the sidecar mode as the
  escape hatch (A:engdocs/design/runtime-provider-packs.md:287-291). **Nothing here
  measures it.**
- **A blocker for a mixed city**: the hybrid provider (local tmux for some
  sessions, Pods for others) builds its remote half from the built-in
  Kubernetes provider only (F:cmd/gc/providers.go:1409-1425). A runtime pack
  cannot be the remote half of `hybrid` today.
- **Recommendation**: both, in steps — keep and upstream our fixes to the built-in
  provider now; prototype a runtime by pack in parallel behind `exec:`, and decide
  on a measurement and on two small upstream changes ([§7](#7-recommendation)).

## 2. The contract

### 2.1 How a runtime is selected

- The selection name is `GC_SESSION`, then `[session] provider` in `city.toml`,
  then empty, which falls back to tmux
  (A:internal/runtime/REQUIREMENTS.md:94, RUNTIME-SEL-001). Resolution is exact
  name, then longest registered prefix, then the fallback
  (RUNTIME-SEL-003).
- Built-in names: `fake`, `fail`, `subprocess`, `acp`, `t3bridge`, `k8s`, `hybrid`,
  `herdr`, `tmux` (F:cmd/gc/runtime_registry.go:60-140). Prefixes: `exec:` and
  `ssh:`.
- A pack declares a runtime in `pack.toml` (A:docs/reference/exec-session-provider.md:27-65):

  ```toml
  [runtimes.<name>]
  command  = "scripts/gc-runtime-<name>"   # pack-relative if it has a path separator, else PATH
  protocol = 0
  ```

  City composition registers the name on a per-city clone of the registry. A name
  that collides with a built-in or another pack is an error, never a shadow
  (RUNTIME-SEL-007, RUNTIME-SEL-011; F:cmd/gc/runtime_registry.go:189-212). A
  `pack-runtimes` doctor check runs the handshake.
- **A selected name that no pack declares falls back to tmux, silently**
  (RUNTIME-SEL-006). A city that selects a pack runtime and loses the pack runs
  its sessions locally until `gc doctor` is read.
- Per-agent `session = "<name>"` is **not** a runtime selector: it accepts only
  `acp` and `tmux` (F:internal/config/provider.go:302-309, `IsValidSessionTransport`;
  A:docs/reference/herdr-provider.md:86-96). One runtime per city (or per
  process), plus the ACP router (F:cmd/gc/providers.go:321-361), plus the
  hybrid provider.
- `[session.k8s]` settings (`volume_mounts`, `secret_env`, `secret_mounts`, pod
  identity) are handed **only** to the `k8s` and `hybrid` factories. The
  factory of a pack runtime receives the same `SessionConfig` and uses it only
  for the setup timeouts (F:cmd/gc/runtime_registry.go:200-203); the reload
  checks for those settings are keyed on the names `k8s` and `hybrid`
  (F:cmd/gc/runtime_registry.go:234, :245, :255). A pack runtime reads its own
  configuration from its environment or its own files.

### 2.2 The operations

`<executable> <op> <session-name> [args]`, no shell, one process group per call.
Exit `0` is success, `1` failure (stderr is the message), `2` "unknown operation,
treated as success" for forward compatibility, with named exceptions (`start`,
and any operation the handshake declares, cannot be unknown). Exit `66` is "no
screen" for `peek` on a v2-ready runtime, `75` a retryable capacity refusal from
`start`, `80` a typed input refusal. Each call has a deadline: 120 s for `start`,
`provision` and `launch`, none for `attach`, 30 s for the others
(A:docs/reference/exec-session-provider.md:77-139).

| Group | Operations | Needed for |
|---|---|---|
| Lifecycle | `start`, `stop`, `is-running`, `list-running` | the minimum (A:docs/reference/exec-session-provider.md:1451-1464) |
| Connection | `exec` (the command on stdin as POSIX-quoted argv; exit code = the command's) | the default tmux carrier |
| Dedicated driving | `nudge`, `peek`, `send-keys`, `interrupt`, `clear-scrollback`, `attach` | `carrier.ops`, or the fallback when `exec` is unknown |
| Bookkeeping | `set-meta`, `get-meta`, `remove-meta`, `process-alive`, `get-last-activity`, `is-attached`, `copy-to` | identity, liveness, activity |
| Un-welded start | `provision`, `launch` | relaunch in a warm box without recreating it |
| Observation (v2) | `observe`, `inventory`, `kill-object`, `server-stop` | reconciler v2, server teardown |
| Handshake | `protocol` → `{"version":0,"capabilities":[…],"locality":"local"}` | declares everything optional |

Capabilities that matter here (A:docs/reference/exec-session-provider.md:320-371):
`proc.exec` (the `exec` op's exit is the command's), `carrier.ops` (drive with the
dedicated ops, no tmux), `report-attachment`, `report-activity`, `idle-boundary`
(full idle sleep), `input-fence` (input reaches only the incarnation it names),
`proc.provision` + `proc.launch` (un-welded start), `observe.v1` (+
`report-attachment` = "v2-ready"), `server-lifecycle`, `city-scoped`, `fs.host` with
`"locality":"local"` (the boxes share `gc`'s filesystem). A script with no
`protocol` op is "version 0, no capabilities".

### 2.3 What a start carries

`start`, `provision` and `launch` get one JSON object on stdin: `work_dir`,
`command`, `env`, `process_names`, `nudge`, `ready_prompt_prefix`, `pre_start`,
`session_setup`, `session_setup_script`, `session_live`, `pack_overlay_dirs`,
`overlay_dir`, `copy_files`, `work_dir_exclude`
(A:docs/reference/exec-session-provider.md:687-732). Paths in it name files **on the
orchestrator's host**: the runtime must carry them to the box. `env` holds the
session's variables **with their values**: gc's own `PATH`, `HOME`, `USER`, the
locale and XDG variables; every non-empty `GC_*` but `GC_CONTROLLER_TOKEN`; every
provider credential from gc's environment (`ANTHROPIC_*`, `OPENAI_*`, `AWS_*` from
a fixed list, …); and the session's own identity (`GC_SESSION_ID`,
`GC_INSTANCE_TOKEN`, `GC_RUNTIME_EPOCH`) (:734-769). An empty value means "unset
this". On every operation `gc` sets `GC_EXEC_CITY_NAME` and `GC_EXEC_CITY_PATH`,
and `GC_EXEC_DEADLINE_MS` under a deadline (:1480-1500).

### 2.4 What is done and what is a project

| Done in A | Still a project |
|---|---|
| registry, `exec:` and `ssh:` prefixes (RUNTIME-SEL-003/004/013) | the sidecar protocol: JSON-RPC over stdio, supervised by `[[service]] kind = "proxy_process"` (A:engdocs/design/runtime-provider-packs.md:157-160, :274-278, :307-308); no code in `internal/runtime/exec` or `internal/runtime/registry` mentions it |
| `[runtimes.<name>]`, collision rules, doctor handshake (SEL-011) | checksummed release-artifact distribution for compiled runtimes (:192-195, :309) — packs "must not carry per-platform compiled binaries" (:186-187) |
| the handshake and its capabilities, `gc runtime check` / `conformance` | moving `staging.go` out of the contract package (RUNTIME-PLAN-005, A:internal/runtime/REQUIREMENTS.md:207) |
| host capabilities by registration instead of by name (SEL-014) | "revisit `k8s`/`hybrid` extraction against the proven protocol" (A:engdocs/design/runtime-provider-packs.md:312) |
| one pack-delivered runtime, replacing a built-in (SEL-012), shipped as **source plus a pinned install step** (`go install module@version`): a compiled Go program the pack installs (A:engdocs/design/runtime-provider-packs.md:186-192, :196-198) | |
| observe.v1, input fencing, typed input outcomes, un-welded start | |

The distribution rows bear on us. A pack must not carry per-platform compiled
binaries (A:engdocs/design/runtime-provider-packs.md:186-187), but a Go runtime
**can** travel in a pack today as source with a pinned install step, the form the
one shipped runtime pack uses. Its price is a Go toolchain where the pack is
installed (the design's own "distribution friction", :292-295); what is still a
project is only the checksummed download of a compiled artifact. A runtime can
also travel in the **city image**, which this operator already ships a reference
of (`images/city/Dockerfile`), with no toolchain at install time, and be named with
a PATH `command` or with `exec:/path`.

## 3. Way one: the runtime serves `exec`, `gc` does the rest

### 3.1 What `gc` does itself

With no `carrier.ops`, `gc` drives the Pod's tmux over the `exec` operation:

- **Launch, only for an un-welded start**: when the handshake declares
  `proc.provision` and a way to launch (`proc.launch`, or `proc.exec` with the
  default carrier), `gc` runs `provision` and then `tmux new-session -d -s main
  <command>` or `respawn-pane -k` over `exec` itself
  (A:internal/runtime/exec/exec.go:617-640, :658-700). Without that declaration
  `provisionBox` falls back to the welded `start` (:620-625) and `launchAgent`
  returns at once (:660-662): the runtime's `start` provisions the box **and**
  launches the agent, and a launch-only change costs a `stop` and a `start`
  instead of a warm respawn (the `Relaunch` comment, :711-714).
- **Input**: `Nudge` is two `exec` calls — `send-keys -l <text>`, then `Enter`;
  `SendKeys`, `Interrupt` (`C-c`), `ClearScrollback` (`clear-history`) and `Peek`
  (`capture-pane`) are one each (A:internal/runtime/carrier.go:97-145). Text is
  byte-exact (`TmuxLiteralArgs`, RUNTIME-CONTRACT-011).
- **Fenced input**: with `input-fence`, `gc` stores the incarnation in a tmux
  option inside the box and checks it before each send
  (A:internal/runtime/exec/fence.go:131-196).
- **Ready prompt** kept in the box's tmux environment
  (A:internal/runtime/exec/idle.go:108, :180); **startup dialogs** answered with
  `Peek` and `SendKeys`; **idle waiting** through the same carrier.
- **Host work**, only for a runtime that declares `locality: local` and `fs.host`:
  staging the work directory, `pre_start` and `session_setup` on the host
  (A:docs/reference/exec-session-provider.md:864-1043). A Pod does not share
  `gc`'s filesystem, so it must **not** declare `fs.host`, and then `gc` sends all
  of that to the runtime (:868-870, :883-886, :915-919).
- **Identity**: `gc` puts the session's identity in `env` and reads it back with
  `get-meta` (:1177-1197); it adopts a session whose start was cut short.
- **Teardown after a failed start**: `gc` calls `stop` on a box a failed start
  may have created (A:internal/runtime/exec/exec.go:580, `cleanupAfterStartFailure`).

### 3.2 What stays with the runtime

Creating the box, stopping it, listing the boxes of this city, running a command in
it (`exec`), reporting whether it exists, **starting tmux `main` and the agent in
it when `start` is welded** (the Pod's entrypoint does it in the built-in
provider; the runtime's is the same contract), and — because the Pod is not on
`gc`'s host — **putting everything in `start`'s JSON into the Pod**: the work directory,
overlays, `copy_files`, `pre_start`, `session_setup`, the environment.
`attach` (the terminal is inherited: A:internal/runtime/exec/exec.go:1197-1199) is
the runtime's too, or the runtime leaves it unimplemented.

### 3.3 What the built-in provider does that a runtime would redo

The built-in provider's `Start` (A:internal/runtime/k8s/provider.go:265-545) is
much more than "create a Pod and start tmux". Against the list in the task:

| The built-in provider does | Where | A runtime by pack |
|---|---|---|
| Builds the Pod: restricted security context, image, resources, service account, scheduling, labels `app`, `gc-session`, annotation `gc-session-name` | A:internal/runtime/k8s/pod.go (`buildPod`) | **from the template** the operator writes, plus per-session fields it fills (name, labels, env, command) |
| Drops host-context variables from the forwarded environment (`HOME`, `PATH`, XDG…): their values name host paths | A:internal/runtime/k8s/hostenv.go:5-62 | **must redo**: the runtime receives them in `env` (§2.3) |
| Staging through an init container and a tar stream, then `gc init --from` inside the Pod | A:internal/runtime/k8s/staging.go; provider.go:355-382 | **must redo**, unless the city is already in the Pod (below) |
| `prebaked`: the image holds the city, nothing is staged | A:internal/runtime/k8s/provider.go (`prebaked`) | a template whose image holds the city; the runtime derives the same decision |
| A volume mounted at `/workspace` holds the city: no staging, wait on a store-ready marker; no `.gc/remote-stage.toml` record written onto the controller's own city | F+:internal/runtime/k8s/AGENTS.md:24-52; provider.go (`cityInPlace`, `cityVolume`) | **must redo**: this is behaviour, not pod-spec |
| Marks the Pod a remote stage of the controller's city (a record in the Pod, plus environment) | A:internal/runtime/k8s/provider.go:384-398 | **must redo** |
| Projects rig state and refreshes the rig suspension snapshot | A:provider.go:322-329, :400-409 | **must redo** (reads the controller's city) |
| Initialises and verifies the scoped bead store inside the Pod (`initBeadsInPod` / `checkBeadsInPod`) before tmux runs | A:provider.go:410-416 | **must redo** |
| Entrypoint synchronisation: `touch` of a ready or store-ready marker the entrypoint waits for | A:provider.go:417-440 | **must redo** — the Pod's entrypoint and the provider are one contract |
| Waits for tmux, runs pane logging, `session_setup`, `session_setup_script`; post-start liveness check; initial nudge | A:provider.go:442-486 | partly done by `gc` (§3.1); the rest **must redo** |
| Adopts existing Pods, reports an uncertain probe as unavailable instead of absent, refuses to delete a young Pod | A:provider.go:291-321 | **must redo**; the contract asks for it under observe.v1 (items 6-7) |
| Reads five Pod facts from one shared, namespaced informer: one LIST and WATCH per process instead of a call per operation | F+:internal/runtime/k8s/AGENTS.md:90-127 | **cannot be redone** in a process-per-operation model; that is the sidecar mode (§5) |
| Projects Secrets by reference (`secret_env`, `secret_mounts`) | A:internal/config/k8s_secret_projection.go; pod.go:794-905 | from the template |

### 3.4 `gc` already ships a runtime of this kind

`contrib/session-scripts/gc-session-k8s` (A, 901 lines of `bash` + `kubectl` + `jq`)
is the "exec only" runtime for Kubernetes that the protocol's own documents name
as the older reference (A:internal/runtime/exec/exec.go:1033-1035). The built-in
provider was written to replace it: its package comment says it "provides the same
semantics as the exec-based gc-session-k8s script but eliminates subprocess
overhead by making direct API calls over reused connections"
(A:internal/runtime/k8s/name.go:3-7). What the script does and does not do:

- It speaks no `protocol` handshake (the only occurrences of the word are
  comments), so it is "version 0, no capabilities": no un-welded start, no
  observe.v1, no input fence.
- Its Pod manifest is built in `bash` from `GC_K8S_*` variables, with a staging
  init container and `kubectl cp`
  (A:contrib/session-scripts/gc-session-k8s:148-530). It knows none of
  `volume_mounts`, an owner reference, `secret_env`; it copies `env` into the Pod
  as literal values, and the protocol document says so
  (A:docs/reference/exec-session-provider.md:765-769).
- It is useful to us as a map of what a runtime must do, not as a base: the
  fixes we carry would be rewritten in `bash`.

## 4. What a Kubernetes runtime by pack would be for the operator

### 4.1 Shape

An executable, `gc-runtime-k8s` (name ours to choose), built with the operator
and installed in the **city image** next to `gc`, `bd` and `tmux`. It runs in the
supervisor's Pod with the supervisor's service account — **the same identity and
the same RBAC as the built-in provider today**, so the operator's RBAC does not
change. It creates the Pod of a session from a **template that the operator
writes** and the city refers to by name; selected with
`[session] provider = "exec:/path/gc-runtime-k8s"` (no pack needed) or
`[runtimes.k8s]` in a pack of ours (delivery independence, §2.4). It declares
`proc.exec`, `report-attachment`, `report-activity`, `city-scoped`, and not
`fs.host`. With that set `start` is **welded**: the runtime creates the Pod
whose entrypoint waits for the readiness markers and then starts tmux `main` with
the agent command — what the built-in provider's Pod does — and `gc` answers the
startup dialogs afterwards (A:internal/runtime/exec/exec.go:537-547). The cost is
the warm relaunch: a launch-only change becomes `stop` + `start`, where the
built-in provider respawns the pane (A:internal/runtime/k8s/provider.go:547).
Adding `proc.provision` (with `proc.exec`, default carrier) brings it back:
`gc` then launches over `exec`, and the runtime owes the `provision` operation
and a `start`-less Pod. That is a second step, not the first prototype.

The template is a Kubernetes object the operator owns and updates with the `City`:
a `PodTemplate` (core/v1) or a `ConfigMap` holding a Pod spec. The runtime reads
it, merges the per-session fields, and creates the Pod. **(unverified)**: a
`PodTemplate` is only a stored `PodTemplateSpec`; the runtime would copy its
metadata and spec, and no controller would act on it. The test for that is in
[§8](#8-what-is-missing-and-the-shortest-test).

### 4.2 What it does to the four carried fixes

| Fix | In the built-in provider | With a runtime by pack |
|---|---|---|
| **Volume mount** (`volume_mounts` / `GC_K8S_VOLUME_MOUNTS`, F:internal/config/k8s_volume_mounts.go; F+:internal/runtime/k8s/AGENTS.md:24-52) | config key + env, a validator, "city in place" behaviour, the `/workspace` guards | **the mount itself leaves the code**: `volumes` and `volumeMounts` in the template. **The behaviour stays and moves**: skip staging, wait on the store-ready marker, write nothing onto the controller's city, refuse `LINUX_USERNAME` on a city volume. The runtime derives it from "a claim is mounted at `/workspace`" — same rule, re-implemented, and ours |
| **Owner reference** (`GC_K8S_OWNER_REFERENCE`, F+:internal/runtime/k8s/provider.go:321; pod.go:681) | JSON in the environment, parsed once, set on every Pod | **leaves the code**: `ownerReferences` in the template's metadata, written by the operator, which knows the `City`'s `uid`. The hazard of AGENTS.md:63-77 stays — a wrong owner makes Kubernetes delete the Pods — and stays the operator's. **(unverified)**: that a Pod created from a template's metadata keeps the reference |
| **Secrets by reference** (F+:internal/runtime/k8s/pod.go:877, :973 `isSecretEnvName`, :993 `warnLiteralSecretEnv`) | the forwarded environment is copied as literals, then references are appended; the fix skips names declared as references and warns about credential-looking literals | **partly leaves, partly moves**: the Secret references go in the template. The *rule* — a name the template references is dropped from `env` — has to be written again, in the runtime, because `gc` sends every credential it holds as a literal value in `env` by contract (§2.3) |
| **Store identity for a Pod-bound session** — upstream's mechanism: the name test and the `GC_K8S_CITY_*` environment (A:cmd/gc/template_resolve.go:392-394, :408-441; `k8sSessionStoreIdentityEnv`, A:cmd/gc/bd_env.go:561), read by the provider (A:internal/runtime/k8s/provider.go:282). **Our fix #5** (`7b7a82ecd`, 24 lines in `template_resolve.go`) adds only `agentSessionCanLandInPod` (F:cmd/gc/template_resolve.go:1172-1182), so an agent with `session = "tmux"` under `k8s` or `hybrid` receives the identity too | `cmd/gc` adds `GC_K8S_CITY_*`, store root and scope to the environment of a session whose provider is named `k8s` or `hybrid` (and, with our fix, of a `tmux`-transport agent routed to a Pod) | **nothing left to fix**: for `exec:…` or a pack runtime the upstream name test answers false, with or without #5. What blocks is upstream's name test, not a fix of ours; see §4.3 |

### 4.3 What is decided in `cmd/gc` and not in a provider

`podSession` — whether a session needs the store identity a Pod verifies — is decided
from a provider name:

```go
func sessionProviderUsesK8sPods(provider string) bool {
	return provider == "k8s" || provider == "hybrid"
}
```

(A:cmd/gc/template_resolve.go:1164-1166, used at :392-394; the same code is in F at
:1186-1188). For a runtime named anything else, **`gc` does not put the identity in the start config**, and no
executable can add what `gc` did not compute (the helper that computes it is in
`cmd/gc`: A:cmd/gc/bd_env.go:561). The same names gate the reload of the Secret,
volume and pod-identity settings (A:cmd/gc/runtime_registry.go:234, :245; F:255). So a runtime by pack needs one
upstream change before it can replace the built-in provider for a city: a **capability**
("sessions of this runtime land in a Pod") in place of the name test. There is a
precedent in the same file's neighbourhood: the skill and MCP gates were moved from
runtime names to registered capabilities, with the old name sets frozen for the
migration (A:internal/runtime/REQUIREMENTS.md:102, RUNTIME-SEL-014).

### 4.4 The hybrid provider

`hybrid` is two providers and a predicate: local tmux and the built-in Kubernetes
provider, with sessions whose name contains `remote_match` (or
`GC_HYBRID_REMOTE_MATCH`) sent to the Pods (F:cmd/gc/providers.go:1409-1425). The
operator's design uses it for the mayors (design.md:204-208).
`sessionhybrid.New` takes two `runtime.Provider`s, so the package does not care; the
**construction** in `cmd/gc` hard-wires the remote half. A runtime by pack cannot be
that half today, so a city that mixes local and Pod sessions cannot move to a pack
runtime without a second upstream change: a way to name the remote half by registry
name. Without it, the only mixed form left is two cities.

### 4.5 What it costs

- **Per operation**: a process start, an API client built (in-cluster: the token
  and CA files), a TLS connection to the API server, then the call. The built-in
  provider reuses its connections. **Not measured**; the protocol's own notes say
  the health patrol polls `IsRunning`/`Peek`, each a spawn, that `exec` "already
  lives this life", and that the sidecar mode is the escape hatch
  (A:engdocs/design/runtime-provider-packs.md:287-291).
- **Per nudge**: two `exec` operations, so two processes and two Pod execs
  (§3.1). `ObserveLiveness`-style reads are an `observe` per session, or one
  `inventory` per patrol for the whole city on a v2-ready runtime: the contract
  asks for "one backend query … no per-box round trip", and `gc` runs it every
  15-30 seconds (A:docs/reference/exec-session-provider.md:1365-1372).
- **No shared informer**: the five reads that the built-in provider serves from a
  cache (F+:internal/runtime/k8s/AGENTS.md:90-127) would each be a LIST or a GET.
  The budgets are hard: `observe` and `is-attached` must answer within 4 seconds,
  or `gc` kills the call and reads it as unknown (:1253-1254).
- **Memory in the supervisor Pod**: one more short-lived process per operation; the
  size of a Go client process is **(unverified)**. The Pod's limits are the
  operator's to set (design.md §8).
- **A process-model alternative**: the sidecar mode would give back the shared
  connection and an informer. It is documented and **has no code** (§2.4).

### 4.6 Standalone Gas City

A runtime is selected by name; a city that does not select ours is unaffected. Our
fixes in the built-in provider are inert without their environment variables or configuration keys. So the
operator's runtime would change nothing for a standalone city, and neither would the
fixes. **(unverified)**: what a standalone `gc` does when a city selects
`exec:/path` and the file is missing (it should refuse to start; the silent
fallback of §2.1 concerns an unregistered *name*, not an `exec:` path).

### 4.7 What a runtime we own could do beyond the fixes (inferred)

- **A city label on every Pod, and a city-scoped list, stop and adopt.** `gc` sets
  `GC_EXEC_CITY_NAME` and `GC_EXEC_CITY_PATH` on every operation and has a
  `city-scoped` capability for it (A:docs/reference/exec-session-provider.md:1479-1486).
  The built-in provider's Pods carry no label naming a city, which is why the design
  admits one `City` per namespace (design.md §8.1, G3).
- **A per-agent CPU and memory** (design.md G25): the runtime sees `GC_AGENT` in
  `env` and could choose a size from the template. This is policy by agent name in
  our code; it is the operator's, not `gc`'s.
- **Full idle sleep for a Pod** (G27): the exec provider reports full idle sleep when
  the handshake declares `idle-boundary`, `report-activity`, `report-attachment` and
  `proc.exec` (A:internal/runtime/exec/exec.go:1354-1360); the built-in provider
  reports timed-only (A:internal/runtime/k8s/provider.go:1068-1070). Whether that
  makes a mayor sleep by itself needs more than the capability and was not traced.

## 5. herdr

herdr is a **built-in runtime of `gc`**, not a pack: a terminal workspace manager
(`herdr` binary on `PATH`) that `gc` drives through its CLI and a local Unix socket,
one shared session-server per city, one workspace per rig, one tab per agent
(A:docs/reference/herdr-provider.md:5-10, :20; A:internal/runtime/herdr-provider-design.md:209-214).

- **Not in Pods.** It registers with host filesystem and host `pre_start`
  capabilities (F:cmd/gc/runtime_registry.go:98-104): the agents run on `gc`'s
  host. The documents say nothing about containers or remote servers; its socket is
  local and unauthenticated (design notes :210-211). Whether one herdr could drive
  panes in Pods is **not established**.
- **City-wide only**, like every runtime: `session = "herdr"` on an agent is
  rejected as not a transport (A:docs/reference/herdr-provider.md:68, :86-96).
- **What it adds over tmux**: agent-status events and `agent wait --until idle`
  from herdr itself instead of pane polling, and a workspace and tab layout. It
  does not implement relaunch or dialog handling in its first cut
  (A:internal/runtime/herdr/capabilities.go:14-17; Relaunch "deliberately unimplemented", A:internal/runtime/herdr/provider.go:1014).
- **Its cost is a pinned external binary** whose CLI changed twice in minor releases
  (A:docs/reference/herdr-provider.md:22-39).
- **For us**: no gain. Pods have tmux in the image, and the second way — a runtime that
  implements the dedicated driving operations with `carrier.ops` — is a way for a
  runtime that *has* a better screen than tmux. A Pod runtime has none.

## 6. The two ways, compared for Pods

| | Way one: serve `exec`, keep tmux in the Pod | Way two: serve the driving operations (`carrier.ops`) |
|---|---|---|
| What `gc` does | all of §3.1 | the five driving operations are the runtime's; startup-dialog handling and the first turn go through them too, and `watch-startup` stays a dedicated streaming operation (A:docs/reference/exec-session-provider.md:309-318; A:internal/runtime/exec/exec.go:1027-1037) |
| What the runtime does | box lifecycle + `exec` | the same + five operations, + the ready-prompt store for idle sleep |
| Needs tmux in the Pod | yes (already in our image) | no |
| Fits Pods | yes: it is what the built-in provider does | only with a screen model other than tmux: not ours |

## 7. Recommendation

**Both, in steps.** The fixes are small, merged or ready, and the runtime is a project
with two upstream prerequisites and an unmeasured cost. Choosing one now would either
discard carried work or bet on numbers nobody has.

1. **Now: keep the fixes and send them to upstream** (the owner reference, the
   Secret rule, the volume mount, the store identity), as already planned. Nothing in
   this study makes them wrong; the runtime would re-implement the behaviour behind
   them, not retire it.
2. **In parallel, prototype `gc-runtime-k8s` behind `exec:`** in a throwaway namespace,
   on the stock `gc` — no change upstream needed for a prototype of one non-hybrid
   city: the store identity (§4.3) is the first thing it will miss, and that is what
   the prototype is for.
3. **Two upstream changes before any switch** (ask first: the design document says design changes start with an
   issue): a capability in place of `sessionProviderUsesK8sPods`, and a way to name
   the remote half of `hybrid` by registry name. If upstream declines either, the
   answer is "keep the built-in provider" for any city that needs them.
4. **Criterion to switch a city** (all three): (a) per-operation latency and process
   memory measured on the cluster stay inside the supervisor Pod's limits at the
   session count we run, with the budgets of §4.5; (b) `gc runtime conformance` passes
   for the runtime; (c) the four behaviours of §4.2 each have a test in the runtime
   that fails without them.

What would change the recommendation: a measured per-operation cost that does not fit
(then the sidecar mode, or stay), or upstream folding our fixes into the built-in
provider with the capability change (then the runtime's remaining value is the
template and the city label).

## 8. What is missing and the shortest test

Not established, and the shortest test that would establish it, all in a **throwaway
namespace** and by the owner of the cluster:

1. **Per-operation cost.** With `gc` at A and the shipped `gc-session-k8s` script (it
   needs only `kubectl`, `jq` and a service account with Pod and Pod-exec rights),
   run `gc runtime check` against a namespace with ten sessions, and time one
   `is-running`, `peek` and `nudge` as `gc` runs them (an operation is a process, so
   `time` on the same command line is the figure), against the same calls through the
   built-in provider. The script is slower than a Go client by construction: it gives
   an **upper bound**. One hour.
2. **A `PodTemplate` carries what we need.** `kubectl apply` a `PodTemplate` with
   `ownerReferences` in its template metadata, a PVC volume and a Secret reference;
   extract the template with `kubectl get podtemplate <name> -o jsonpath='{.template}'`
   (`kubectl create` cannot take it as it is), add `apiVersion: v1` and `kind: Pod`,
   create the Pod with `kubectl create -f`; read the Pod back. Ten minutes.
3. **The missing-file case** of §4.6, on a standalone city.
4. **The store identity** (§4.3): with `exec:` selected, print the start config a
   runtime receives for a rig session, and diff its `env` against the built-in
   provider's for the same session. This is `cmd/gc`'s output and needs no cluster.
5. **Reconciler.** Whether a runtime that does not declare `observe.v1` leaves the
   city on the legacy reconciler, and what the built-in provider runs (not traced).

## 9. Open decisions

Each with the default this study proposes.

1. Take the staged path of §7 (fixes now, prototype in parallel). **Default: yes.**
2. Who runs the measurement of §8.1 and §8.2 on the cluster. **Default: the owner, with
   the commands written out.**
3. Whether to ask upstream for the capability and hybrid changes before the prototype
   or after its first result. **Default: after: the prototype states them with
   evidence.**
4. Where the runtime lives if it goes ahead: in this repository (built with the
   operator and installed in the city image) or in a pack of its own (source plus a
   `go install` step). **Default: this repository, in the city image**: the version
   moves with the operator and no Go toolchain is needed where the city is
   installed. A pack of ours when we want the runtime to update without a new image;
   it then costs a Go toolchain at install time, or a checksummed-download step
   upstream does not ship yet.
5. Whether the template is a `PodTemplate` or a `ConfigMap`. **Default: `PodTemplate`,
   unless §8.2 shows it does not carry the owner reference.**

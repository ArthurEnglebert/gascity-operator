# Installing and using the operator (stage 1)

This guide was first written from the code and the manifests of this repository, without a cluster and without
docker. Stage 1 has since been played once on a real k3s cluster (an operator, a `DoltCluster` and a `City` that
opened in about two minutes, the Pod deleted, `gc` killed, Dolt stopped, a second `City` refused); what that trial
taught is folded in below, and what it did not cover still says so. Neither Dockerfile has been built by its
author. [`hack/e2e.sh`](../hack/e2e.sh) is the scenario that replays it; run it first on a cluster you can break.

## 1. What you need

- A Kubernetes cluster, 1.29 or newer (the CRDs use CEL validation rules). The tests ran against 1.35.
- `kubectl`, and the right to install CRDs and a ClusterRole.
- A storage class that gives ReadWriteOnce volumes (two: one for Dolt, one for the city).
- A **city image**: any image that holds `gc`, `bd`, `dolt` (2.6.0 or newer for `gc` `main`), `git` (2.31 or
  newer if you pass the forge credentials by variables), `tmux`, and the small tools `gc` refuses to start
  without (`jq`, `lsof`, `pgrep`, `flock`: a city whose image misses one stays in `Seeding`, and the Pod's log
  names it), **and the program of your model provider**
  (the `copilot` command for the `copilot` provider, for example): the city opens without it but its mayor and
  agents then fail to start. [`images/city/Dockerfile`](../images/city/Dockerfile) is a reference, and installs
  such a program with `npm` when you give it `HARNESS_NPM_PACKAGE` (section 2). **The image's user must be
  numeric** (`USER 10001:10001`, not `USER name`): see section 2.
- A **city directory in a git repository** reachable over https (plain http is refused): a `city.toml` at the root, or in a directory
  that you give as `path`.

## 2. Build the images

```sh
# The operator image. It carries two binaries: the manager, and the city agent that an init container
# copies into every city Pod.
docker build -t registry.example.com/gascity-operator:0.1.0 .

# The reference city image. GC_REF is a tag or a branch of gc: see "What stage 1 asks of gc" for what each can do.
docker build -f images/city/Dockerfile --build-arg GC_REF=main -t registry.example.com/gascity-city:main .

# gc with the fixes this operator was tried with, until they are upstream: a Dolt account that is not root,
# session Pods for harnesses whose default transport is ACP, a store-health route, and one day of
# order-tracking history instead of seven. The branch follows upstream main.
#   --build-arg GC_REPO=https://github.com/kkuette/gascity.git --build-arg GC_REF=ville/main

# The same, with the command line of a coding agent installed by npm. The package and its version are yours:
#   --build-arg HARNESS_NPM_PACKAGE=@github/copilot@<version>
#   --build-arg HARNESS_NPM_PACKAGE=opencode-ai@<version>
# Empty by default, and then the image has neither node nor npm. When set, Ubuntu's own nodejs and npm are
# installed for it; a program that needs a newer node needs an image of your own.
```

Both images were built once with kaniko (amd64): the operator, and the city image with `GC_REF=main` and the
Copilot CLI. The city image has not been built from the `ville/main` branch yet; `gc` itself was, and ran.

The static binaries (`CGO_ENABLED=0`) run on the operator's distroless image and in any city image, whatever its
libc. The base images are pinned by tag: pin them by digest for a release.

**The image's user is a number.** The reference image ends with `USER 10001:10001`, and that is on purpose. The
Pod runs with `runAsNonRoot: true`, and the kubelet can only check that a user is not root when it is a number:
with `USER gascity` (a name) the container is refused, with `container has runAsNonRoot and image has non-numeric
user`. The operator's default Pod security context (`supervisor.podSecurityContext`) uses 10001 as user, group and
`fsGroup`, which is the reference image's. An image with another number needs a `podSecurityContext` that says it
(for instance 1000 for all three), and so do the sessions' Pods: see `[session.k8s] run_as_user`, `run_as_group`
and `fs_group` in the city's `city.toml`.

**Your own city image.** The agent is copied into the Pod; the image only needs the programs above, and a
`/etc/passwd` entry for the user the Pod runs as (10001 by default) **whose home directory is `/gc/home`**. `gc`
refuses to start its own supervisor, and `gc register` exits in error, when `HOME` differs from the home directory
of that entry. The agent tolerates the second (the city is registered all the same, and the agent decides by what
the supervisor lists), and starts the supervisor itself, which avoids the first; the reference image avoids both.
If your image cannot have that entry, see `USE_GC_HOME` in section 8.

## 3. Install the operator

```sh
sed 's#gascity-operator:dev#registry.example.com/gascity-operator:0.1.0#g' dist/install.yaml | kubectl apply -f -
kubectl -n gascity-system rollout status deployment/gascity-operator
```

The image appears twice in the Deployment (the container, and `CITY_AGENT_IMAGE`, which tells the operator which
image to take the agent from); the `sed` replaces both. With kustomize instead: `kubectl apply -k config/default`
after editing both.

The installation creates: the namespace `gascity-system`, the two CRDs, the operator's ServiceAccount and
ClusterRole, a leader-election Role, and the ClusterRole `gascity-supervisor`. **The operator's role has no right
on Secrets, Pods or Roles**; it has `bind` on `gascity-supervisor` only, and binds that role to each city's
supervisor ServiceAccount with a RoleBinding (it cannot create a Role that carries `pods/exec`: RBAC would refuse
unless it held `pods/exec` itself). The operator's client does not cache Secrets or Pods.

A city Pod starts with an init container that runs **the operator's image** (it copies the city agent out of
it). If that image is in a private registry, the namespace of every city needs a pull Secret, listed in the
City's `supervisor.imagePullSecrets`: the init container uses the same list as the supervisor.

The Pods that `gc` creates for sessions are a different case: `gc` sets no `imagePullSecrets` on them. The operator
therefore puts them on the ServiceAccount those Pods run as (`<city>-agent`), from
`sessions.k8s.imagePullSecrets`, and Kubernetes adds them to each Pod. When that field is empty, the supervisor's
`imagePullSecrets` are used (the session image defaults to the supervisor's, hence the same registry). The
operator keeps what somebody added to that account by hand: it records the names it added itself in the annotation
`gascity.com/managed-image-pull-secrets` and removes only those when they leave the list; a name that was already
on the account is never taken over. The Secrets themselves are yours, in the city's namespace.

## 4. A Dolt and a city

One of each per namespace.

```sh
kubectl create namespace example
kubectl -n example apply -f config/samples/doltcluster.yaml
kubectl -n example wait --for=condition=Ready doltcluster/main --timeout=5m
```

`DoltCluster.spec` (all optional): `version` (default `2.6.0`), `image` (default `dolthub/dolt`), `storage.size`
(default `20Gi`) and `storage.storageClassName` (**immutable**), `resources`, `maxConnections` (default 500).

> **Limit of stage 1.** The Dolt server is the reference manifest of Gas City: the `root@%` account **without a
> password**, which is the account the `gc` of v1.5.1 and `main` can use. A NetworkPolicy lets only the Pods of the
> namespace (and the operator, for its probe) reach port 3307, **if your cluster enforces NetworkPolicies**. A Dolt
> account per city comes later.

```yaml
apiVersion: gascity.com/v1alpha1
kind: City
metadata: {name: example-city, namespace: example}
spec:
  source:
    git: {url: https://git.example.com/team/example-city.git}
  supervisor:
    image: registry.example.com/gascity-city:1.5.1
```

| Field | Meaning |
|---|---|
| `cityName` | the name `gc` knows the city by; default `metadata.name`; immutable |
| `dolt.clusterRef.name` | a `DoltCluster` of the namespace; empty means the namespace's one |
| `dolt.database` | the city's database; default the city name with every character a database name cannot hold turned into `_` |
| `source.git` | `url` (https only, no credentials in it), `ref` (a branch or a tag; default `main`), `path`, `credentialsSecretRef` |
| `source.existing: {}` | adopt a city directory already on the volume (`/gc/cities/<cityName>`, with `city.toml` and `.gc/`); never touched |
| `supervisor.image` | required |
| `supervisor.env`, `envFrom` | copied as they are |
| `supervisor.resources`, `nodeSelector`, `tolerations`, `imagePullSecrets`, `imagePullPolicy` | for the Pod |
| `supervisor.storage` | `size` (default `20Gi`), `storageClassName`; immutable |
| `supervisor.podSecurityContext` | replaces the default (user and group 10001, fsGroup 10001, RuntimeDefault seccomp) |
| `supervisor.terminationGracePeriodSeconds` | default 60; the agent gives `gc` 10 s less to stop before it kills it |
| `supervisor.identity` | `name` and `email` for git and Dolt commits (default `Gas City`, `gascity@localhost`) |
| `sessions.provider` | `Hybrid` (default) or `K8s`; `remoteMatch`; `k8s.image`, `resources`, `prebaked`, `priorityClassName`, `imagePullSecrets` (see section 3; default the supervisor's) |

`source` and `cityName` cannot change after creation: the directory is seeded once.

**Names.** Everything the operator creates is named after the object (`<city>`, `<city>-0`, `<dolt>-dolt`), so
the API refuses a `City` whose name is not a DNS label starting with a letter (no dot, no capital, no leading digit)
or is longer than 52 characters, and a `DoltCluster` longer than 47. A longer name would pass the API but leave a
StatefulSet that can never create its Pod, with nothing to read in the status.

**What the seed does.** On the first start, the agent clones the repository (`git clone --depth 1 --branch <ref>`),
and `gc init --from <clone>/<path> /gc/cities/<name> --no-start --skip-provider-readiness --beads-target external
--beads-transport direct --dolt-host <the Dolt Service> --dolt-port 3307 --dolt-database <db>` builds the city
directory. It then writes a marker (`/gc/state/city-agent/seeded`) and never seeds again, whatever happens to the
Pod. If it dies in the middle, the next start removes what the interrupted seed left and starts over; with
`source.existing` it never removes anything. A clone that cannot be made, or `gc init` that fails, is retried
every minute, and the message appears in `status.lastError`. Limits: 5 minutes for the clone, 10 for `gc init`,
5 for `gc register`: the defaults of the agent's flags, not yet settable from the `City`.

## 5. Pass secrets

By reference, never by value.

- **To the supervisor and to the local sessions**: `supervisor.env[].valueFrom.secretKeyRef` and
  `supervisor.envFrom[].secretRef`.
- **For the seed's clone** of a private repository: `source.git.credentialsSecretRef`, a Secret of type
  `kubernetes.io/basic-auth` (keys `username` and `password`). The kubelet mounts it read-only; the agent reads the
  two files through a git credential helper that exists for that one `git clone`.
- **To the Pods of sessions** (`K8s` provider): in the city's own `city.toml`, `[session.k8s] secret_env` and
  `secret_mounts`. That is configuration the operator does not write. These keys exist in `gc` `main` only.

**Rotating a secret changes nothing in a running Pod.** An environment variable that comes from a Secret is read
when the container starts. Change the Secret, then delete the Pod (`kubectl delete pod example-city-0`): the city
comes back on the same volume, without a new seed, with the new value. (The trial covered the supervisor's Pod. A
session Pod that `gc` created keeps the references it was created with; renewing one was not tried.)

**Copilot's token.** The `copilot` program reads `COPILOT_GITHUB_TOKEN`, then `GH_TOKEN`, then `GITHUB_TOKEN`, and
uses the first one set. Always set the first. Never put a token that is not GitHub's in either of the other two:
since they are read in that order, `copilot` would use it as soon as the first is missing, and be refused. A
classic personal access token is refused; use a fine-grained token with the permission "Copilot Requests".

> **Known limit.** When `gc` creates a session Pod, it copies into the Pod's definition, **as a literal value**,
> the resolved key of an `[upstreams.x] api_key = "$VAR"` of the `city.toml` (in addition to the reference to the
> Secret, when there is one). Whoever can read Pods in the namespace therefore reads the key. There is no
> workaround known today, and none is suggested here: that is `gc`'s behavior, not the operator's, which never
> sees the key.

Names the operator owns cannot be set in `supervisor.env`: `HOME`, `GC_HOME`, `XDG_RUNTIME_DIR`,
`GC_SUPERVISOR_PRESERVE_SESSIONS_ON_SIGNAL`, `GC_HYBRID_REMOTE_MATCH`, and anything that starts with `GC_K8S_`,
`GC_SESSION` or `GC_DOLT_` (the last would override the city's own configuration, which says where its database
is). A `City` that does that is `Failed` with reason `ReservedEnv`, and nothing is created. The operator cannot
check what an `envFrom` brings: a Secret with a `GC_DOLT_HOST` key would go through.

A complete example, for a third party: [`examples/copilot-city.md`](examples/copilot-city.md).

## 6. Read the status

```sh
kubectl -n example get city
kubectl -n example get city example-city -o yaml
kubectl -n example logs example-city-0 -c gc
```

- **Phase**: `Pending` (no Dolt, or the Pod is not there yet), `Seeding`, `Starting`, `Ready`, `Degraded` (the
  city answers but the agent has an error to report, or it does not answer but has one), `Failed` (the spec is
  refused).
- **Conditions**: `Ready`: the supervisor's route for the city answers 200 (it answers 404 until the city is
  open). `SupervisorRunning`: `True`/`False` as the agent reports, `Unknown` when the agent cannot be read.
  `StoreReachable`: a bare TCP connection from the operator to the Dolt Service; **informational: nothing is ever
  restarted because of it**.
- **`status.lastError`**: a sentence the agent composed ("seed failed: git clone exited with code 128"). The
  command's own output, which may quote a URL, is in the container's log, with the user and password of URLs
  removed. There is one exception: when `gc` lists the city but cannot open it (a configuration it refuses, a
  provider that the `city.toml` does not declare), the agent publishes the reason `gc` gives, as one line of at
  most 400 characters, without the credentials of URLs, after `the city does not open:`. The same text ends the
  message of the `Ready` condition (reason `CityNotOpen`), which `kubectl describe city` shows, and it goes as
  soon as the city opens. The full text is in the container's log.
- The Pod has three routes on port 8080: `/healthz` (liveness: 200 unless a live `gc` has not answered `/health`
  for 60 s; **it never looks at the database and stays 200 during the seed**; the kubelet restarts the container
  after 3 minutes of failure), `/readyz` (readiness) and `/state` (what the operator reads).
- At each start the agent waits for the Dolt port to accept a connection before it starts `gc`. If Dolt is down, a
  restarted Pod stays not-ready without a supervisor until it is back.

## 7. Operate

- **Delete the Pod**: it comes back on the same volume and the city opens again without being seeded again.
- **Scale Dolt to zero** (`kubectl scale statefulset main-dolt --replicas=0`): `StoreReachable` goes `False`; the
  city's Pod is left alone; the operator does not scale it back.
- **Change the image** of a `City` (or any field that reaches the Pod template): the StatefulSet's Pod is
  replaced. Nothing else of the StatefulSet is ever updated by the operator.
- **Rotate a Secret**: change it, then delete the Pod (section 5).
- **A city that never opens blocks the rollout** to a fixed image (a StatefulSet waits for the previous Pod to be
  ready): fix the cause, then `kubectl delete pod example-city-0`.
- **Delete a `City`**: the StatefulSet and its Pod go; **the volume stays** (`data-example-city-0`; the Dolt's is
  `dolt-data-main-dolt-0`). To start a city from scratch, delete the claim too. Whatever is in the Dolt database
  stays too: the next seed of a city of the same name meets a database that exists.
- **Layout of the volume**, which stage 2 must keep or migrate: `/gc/home` (`HOME`), `/gc/cities/<cityName>`
  (the city directory), `/gc/state/city-agent/seeded` (the marker), `/gc/seed-tmp` (scratch).

## 8. When it does not open

| You see | Look at |
|---|---|
| `Pending`, reason `NoDoltCluster` | there is no `DoltCluster` in the namespace: the operator never creates one |
| `Pending`, reason `OnlyOneCityPerNamespace` | another `City` of the namespace holds the place; the oldest running one keeps it |
| `Failed`, reason `ReservedEnv` | `supervisor.env` sets a name the operator owns (the message lists them, never their values) |
| `Seeding` for a long time, `lastError` set | `kubectl logs example-city-0 -c gc`: the clone or `gc init` output is there. Private repository: `credentialsSecretRef`. `gc init --from` refuses some sources (a `city.toml` that reserves a bead prefix, for instance) |
| `Degraded`, `lastError` "register failed" | `gc register` did not succeed and the supervisor does not list the city. The agent tries again every minute. Look at the log |
| `Starting`, `SupervisorRunning` flips | `gc supervisor run` keeps exiting: the log has its reason (`gc` of `main` wants Dolt 2.6.0 or newer on the `PATH`, and a Dolt identity, which the agent sets) |
| `Degraded`, `lastError` "another gc supervisor run holds the place: stopping it" | a `gc supervisor run` that is not the agent's child was found in the Pod (`gc register`, or any `gc` command, starts a detached one when it finds none, for instance while the supervisor is being stopped). The agent stops it (SIGTERM, then SIGKILL after `--stop-timeout`) and starts its own: the message goes by itself, `supervisorRestarts` does not count that. If it stays with "does not stop", the process is stuck: delete the Pod. In a healthy Pod there is one `gc supervisor run`, and its PID is `supervisorPid` on `/state` |
| `Starting`, the Pod is not ready, `lastError` "waiting for the Dolt server" | the Dolt Service does not answer from the city Pod: a NetworkPolicy, or Dolt is down |
| `Degraded`, `Ready=False`, `lastError` "the city does not open: provider catalog is missing referenced providers…" | the `city.toml` uses a provider it does not declare: add it (section 8, "Declare the provider") |
| the container is refused with `runAsNonRoot and image has non-numeric user` | the image's `USER` is a name: make it a number (section 2) |
| `SupervisorRunning` stays `Unknown` | the operator cannot read the agent: outside the cluster, or a NetworkPolicy between namespaces |

**Declare the provider.** An agent that uses a provider the `city.toml` does not declare stops the whole city from
launching sessions, not only that agent: `gc` refuses the configuration (`gc-fatal: provider catalog is missing
referenced providers`) and the city stays closed: phase `Degraded` (the city is seeded, is not open and the agent has an error to report), `Ready=False`, with the cause in `status.lastError`. For a
built-in provider, declare it:

```toml
[providers.copilot]
base = "builtin:copilot"
```

(`gc doctor --fix` adds the missing built-in aliases.) Fix it in the city's repository; the seed is applied once, so
a city that was already seeded needs the file changed on its volume as well.

**A named session that keeps failing is held back.** After a few failures to start, `gc` holds the starts of that
session for up to 30 minutes, without a line in the log: the session shows as start-pending. A session with a new
name starts at once, which is the quick way to tell a hold from a fault.

**Agents as Pods, by provider.** With the `copilot` provider the agent's Pod starts when
`sessions.provider` and `remoteMatch` send it there (seen: running 33 seconds after the request). With `opencode`,
the agents start under ACP, as local processes of the supervisor's Pod; to have them in Pods they need
`session = "tmux"` **and** a `gc` that carries the fix "pod-bound tmux-transport sessions get the
store identity", which is **not upstream yet** (it is on the `ville/main` branch above). Without that fix `gc` refuses with `no resolved store root`; with
it, the Pod was active in 31 seconds. `copilot` is not concerned.

**`USE_GC_HOME`.** Stage 1 puts `HOME` on the volume and leaves `GC_HOME` unset (it defaults to `$HOME/.gc`, so
the registry persists, and the supervisor's lock and socket stay in an `emptyDir`). That choice, rather than the
usual `GC_HOME` on the volume with the image's own `HOME`, held through the whole of `hack/e2e.sh` with `gc`
`main`. The fallback, should another `gc` fail on `HOME`: `hack/e2e.sh` with `USE_GC_HOME=1` removes `HOME` from the StatefulSet and sets
`GC_HOME=/gc/home/.gc`, by editing an object the operator owns (the operator leaves the template alone as long as
the `City` spec does not change). It puts the supervisor's lock and socket on the volume, which is what the design
avoids. If it is the one that works, a field of the `City` is the right answer, and that is a decision for the
maintainers.

## What stage 1 asks of `gc`

Read from the code of `gc` v1.5.1 and `main` (`a34ec5761`). The run of `hack/e2e.sh` used `gc` built from
`main` in December 2026; nothing was run against v1.5.1.

| What the operator or the agent relies on | v1.5.1 | `main` |
|---|---|---|
| `gc supervisor run`, API on `127.0.0.1:8372`: `GET /health` with `version`, `GET /v0/cities`, `GET /v0/city/<name>/health` (404 until open) | yes | yes |
| `gc init --from DIR TARGET --name --skip-provider-readiness --no-start --beads-target external --beads-transport direct --dolt-host/port/database` (`--no-start` skips registration and supervisor start) | flags present | yes |
| `gc register DIR --name N`: registers before its final `HOME` check | may exit non-zero when `HOME` differs from the passwd home; tolerated | same check |
| `GC_SUPERVISOR_PRESERVE_SESSIONS_ON_SIGNAL`: SIGTERM keeps the sessions | present | present |
| `GC_SESSION=hybrid\|k8s`, `GC_HYBRID_REMOTE_MATCH`, `GC_K8S_IMAGE`, `_NAMESPACE`, `_SERVICE_ACCOUNT`, `_CPU/MEM_REQUEST/LIMIT`, `_PREBAKED`, `_PRIORITY_CLASS_NAME` | present | present |
| `[session.k8s] secret_env`, `secret_mounts` in `city.toml` | **absent** | present |
| Dolt on the `PATH` of the city image | 2.1.0 or newer | **2.6.0 or newer** |
| Dolt account other than `root` | not needed in stage 1 | not needed in stage 1 |
| `[daemon] session_reconciler = "v2"` | n/a | refuses `k8s` and `hybrid`: leave it unset |

With `v1.5.1`, a city whose sessions need Secrets in their Pods has no `city.toml` way to say so; local sessions
(`Hybrid` without `remoteMatch`) inherit the supervisor's environment and do not need it.
Established by that run, with `gc` `main` only: `gc init --from ... --beads-target external` on a directory that
comes from git, the `HOME` choice above, and the reference image's `dolt`, copied from the official image, on
Ubuntu 24.04.

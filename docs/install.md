# Installing and using the operator (stage 1)

This guide was written without a cluster and without docker: every command below follows from the code and the
manifests of this repository, and none has been run against a real cluster. [`hack/e2e.sh`](../hack/e2e.sh) is
the scenario that does it; run it first on a cluster you can break.

## 1. What you need

- A Kubernetes cluster, 1.29 or newer (the CRDs use CEL validation rules). The tests ran against 1.35.
- `kubectl`, and the right to install CRDs and a ClusterRole.
- A storage class that gives ReadWriteOnce volumes (two: one for Dolt, one for the city).
- A **city image**: any image that holds `gc`, `bd`, `dolt` (2.6.0 or newer for `gc` `main`), `git` (2.31 or
  newer if you pass the forge credentials by variables) and `tmux`, **and the program of your model provider**
  (the `copilot` command for the `copilot` provider, for example): the reference image does not carry it, and
  the city opens without it but its mayor and agents then fail to start. [`images/city/Dockerfile`](../images/city/Dockerfile)
  is a reference.
- A **city directory in a git repository** reachable over https (plain http is refused): a `city.toml` at the root, or in a directory
  that you give as `path`.

## 2. Build the images

Neither Dockerfile has been built by its author (no docker where they were written).

```sh
# The operator image. It carries two binaries: the manager, and the city agent that an init container
# copies into every city Pod.
docker build -t registry.example.com/gascity-operator:0.1.0 .

# The reference city image. GC_REF is a tag or a branch of gc: see section 9 for what each can do.
docker build -f images/city/Dockerfile --build-arg GC_REF=v1.5.1 -t registry.example.com/gascity-city:1.5.1 .
```

The static binaries (`CGO_ENABLED=0`) run on the operator's distroless image and in any city image, whatever its
libc. The base images are pinned by tag: pin them by digest for a release.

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
| `sessions.provider` | `Hybrid` (default) or `K8s`; `remoteMatch`; `k8s.image`, `resources`, `prebaked`, `priorityClassName` |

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
  removed.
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
| `Starting`, `lastError` "register failed" | `gc register` did not succeed and the supervisor does not list the city. The agent tries again every minute. Look at the log |
| `Starting`, `SupervisorRunning` flips | `gc supervisor run` keeps exiting: the log has its reason (`gc` of `main` wants Dolt 2.6.0 or newer on the `PATH`, and a Dolt identity, which the agent sets) |
| `Starting`, the Pod is not ready, `lastError` "waiting for the Dolt server" | the Dolt Service does not answer from the city Pod: a NetworkPolicy, or Dolt is down |
| `SupervisorRunning` stays `Unknown` | the operator cannot read the agent: outside the cluster, or a NetworkPolicy between namespaces |

**`USE_GC_HOME`.** Stage 1 puts `HOME` on the volume and leaves `GC_HOME` unset (it defaults to `$HOME/.gc`, so
the registry persists, and the supervisor's lock and socket stay in an `emptyDir`). That choice, rather than the
usual `GC_HOME` on the volume with the image's own `HOME`, has not been played on a cluster. The known fallback,
if it fails on `HOME`: `hack/e2e.sh` with `USE_GC_HOME=1` removes `HOME` from the StatefulSet and sets
`GC_HOME=/gc/home/.gc`, by editing an object the operator owns (the operator leaves the template alone as long as
the `City` spec does not change). It puts the supervisor's lock and socket on the volume, which is what the design
avoids. If it is the one that works, a field of the `City` is the right answer, and that is a decision for the
maintainers.

## What stage 1 asks of `gc`

Read from the code of `gc` v1.5.1 and `main` (`a34ec5761`); nothing was run against either.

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
Not established without a cluster: `gc init --from ... --beads-target external` on a directory that comes from
git (the trial this was built from used `--template`), the `HOME` choice above, and whether the reference image's
`dolt` copied from the official image runs on Ubuntu 24.04.

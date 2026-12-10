# Installing and using the operator (stage 1)

This guide was first written from the code and the manifests of this repository, without a cluster and without
docker. Stage 1 has since been played once on a real k3s cluster (an operator, a `DoltCluster` and a `City` that
opened in about two minutes, the Pod deleted, `gc` killed, Dolt stopped, a second `City` refused); what that trial
taught is folded in below, and what it did not cover still says so. Neither Dockerfile has been built by its
author. [`hack/e2e.sh`](../hack/e2e.sh) is the scenario that replays it; run it first on a cluster you can break.

## 1. What you need

- A Kubernetes cluster, 1.29 or newer (the CRDs use CEL validation rules). The tests ran against 1.35.
- `kubectl`, and the right to install CRDs and a ClusterRole.
- A storage class that gives ReadWriteOnce volumes (two: one for Dolt, one for the city). Sessions on several
  nodes need a ReadWriteMany class for the city volume: see "The city volume: access mode" in section 4.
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

# The reference city image. GC_REF is a tag or a branch of gc: see "What the operator asks of gc" for what each can do.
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
`/etc/passwd` entry for the user the Pod runs as (10001 by default) **whose home directory exists in the image and
is writable by that user** (the reference image uses `/home/gascity`). Session Pods do not have the supervisor's
volume, and `gc` leaves `HOME` to the image there: it writes its launch script under `$HOME`, and prepares a Claude
configuration under `/home/gcagent` whatever the user (the reference image links it to the home). A home that only
exists on the supervisor's volume, such as `/gc/home`, makes every session Pod fail at start (seen on the first run
with a shared volume). In the supervisor Pod the operator sets `HOME=/gc/home`, which then differs from the passwd
home: `gc register` exits in error for that, the agent tolerates it (the city is registered all the same, and the
agent decides by what the supervisor lists), and the agent starts the supervisor itself. A city opened this way on
the test cluster with no error in its status. If your image cannot have such an entry, see `USE_GC_HOME` in
section 8.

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
on Secrets or Roles**; it has `bind` on `gascity-supervisor` only, and binds that role to each city's
supervisor ServiceAccount with a RoleBinding (it cannot create a Role that carries `pods/exec`: RBAC would refuse
unless it held `pods/exec` itself). **It has no right on Pods either**: it reads no Pod, so it cannot read the
definition of a Pod, and the values written in clear in it. The operator's client does not cache Secrets, Pods,
Nodes or EndpointSlices.

**Two rights added for the `SupervisorNodeLost` condition** (section 6): `get` on `nodes`, and `list` on
`endpointslices` (`discovery.k8s.io`), nothing else. The Service of the city (`<city>`, headless) publishes the
address of the supervisor Pod whether it is ready or not, and Kubernetes writes in its `EndpointSlice` the name of
the Pod and the name of its node: the operator reads the node there, and then that node by name, to know whether it
is Ready. The names of slices are generated, so there is no `get` by name: `list` is the one verb that works, with
the label of the Service, and the role is a ClusterRole, so the operator can list the slices of every namespace
it is bound in. A slice holds the names and the addresses of Pods and of their nodes, and nothing of what a Pod
runs: no environment, no command, no Secret. The operator cannot watch them, cannot write one, cannot read a Node
list, and cannot delete a Pod: the force deletion that the condition names is yours to make. There is no watch
on Nodes or on slices: the operator looks again every 15 seconds anyway, and the condition waits for a delay of
minutes, so a watch would only save a few seconds. The delay is the operator's flag `--node-lost-after`
(default `2m`; add it to `args` of the Deployment in `config/manager/manager.yaml`). It is a property of the
cluster, not of a city, so it is not a field of the `City`.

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
(default `20Gi`) and `storage.storageClassName` (**immutable**), `resources`, `maxConnections` (default 500),
`nodeSelector` and `tolerations` (for the Dolt Pod).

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
| `supervisor.storage` | `size` (default `20Gi`), `storageClassName`, `accessModes` (default `[ReadWriteOnce]`; `ReadWriteMany` allowed); immutable |
| `supervisor.cityMountPath` | a second path, in the supervisor's container, where the city directory is mounted as well (see "The city directory at the sessions' path"); empty means none |
| `supervisor.podSecurityContext` | replaces the default (user and group 10001, fsGroup 10001, RuntimeDefault seccomp) |
| `supervisor.terminationGracePeriodSeconds` | default 60; the agent gives `gc` 10 s less to stop before it kills it |
| `supervisor.identity` | `name` and `email` for git and Dolt commits (default `Gas City`, `gascity@localhost`) |
| `sessions.provider` | `Hybrid` (default) or `K8s`; `remoteMatch`; `k8s.image`, `resources`, `prebaked`, `priorityClassName`, `imagePullSecrets` (see section 3; default the supervisor's) |
| `sessions.k8s.mountCityVolume` | default `true`: the sessions' Pods mount the city's volume on `/workspace` (see "The sessions' Pods") |
| `sessions.k8s.volumeMounts` | more claims for the sessions' Pods: `claimName`, `mountPath`, `subPath`, `readOnly` |
| `sessions.k8s.nodeSelector`, `tolerations` | where the sessions' Pods run; empty means the supervisor's (see "The sessions' Pods") |
| `supervisor.api` | absent by default: the supervisor's API stays on the Pod's loopback. Set, it is opened to the listed peers (see "Letting another workload reach the city's API"): `allowMutations`, `verifyKeySecretRef`, `allowUnverified`, `peers` |
| `network.networkPolicy` | default `true`: the operator makes the city's NetworkPolicies (see "NetworkPolicies") |
| `network.egressAllowedCIDRs` | when set, limits what the city's Pods may connect to |

`source` and `cityName` cannot change after creation: the directory is seeded once. A spec that the schema cannot
refuse but the operator will not apply (a `cityMountPath` that covers a path of the operator, two session mounts on
one path, a range that is not a CIDR) leaves the `City` `Failed`, with reason `InvalidSpec` and the cause in the
message of `Ready`; nothing is created or changed.

The operator describes; Kubernetes does. The operator starts the supervisor and nothing else: it never creates or
stops the sessions' Pods, reads no Secret, writes in the city directory only to seed it, and adds no container to
the supervisor's Pod. What the sessions' Pods need to know goes to `gc` by environment variables (all of them
`GC_K8S_*`, which `supervisor.env` may not set), and what Kubernetes can do by itself is left to it.

### The sessions' Pods: volume, user, placement, owner

This applies when sessions run as Pods (`sessions.provider: K8s`, or `Hybrid` with a `remoteMatch`). With `Hybrid`
and no `remoteMatch`, `gc` creates no Pod and the operator passes nothing of what follows.

- **The city's volume** (`GC_K8S_VOLUME_MOUNTS`). With `sessions.k8s.mountCityVolume: true` (the default) the
  operator tells `gc` to mount the city's own claim (`data-<city>-0`) in every session Pod, on `/workspace`, at the
  sub-directory of the city (`cities/<cityName>`). A volume mounted exactly on `/workspace` *holds the city* for
  `gc`: it copies nothing into the Pod, and what a session writes under `/workspace` is what the supervisor reads
  at `/gc/cities/<cityName>`. That is why it is the default: a session sees the city that the supervisor runs, and
  not a copy that drifts. `false` keeps the copy that `gc` makes into an `emptyDir` of each Pod. Further claims
  of your own go in `sessions.k8s.volumeMounts` (`claimName` of a claim that exists in the namespace, `mountPath`,
  `subPath`, `readOnly`: the names of a Kubernetes volume mount); `gc` refuses a read-only volume on `/workspace`,
  and so does the operator. `gc` also refuses a mount **below** `/workspace` when no volume holds the city there
  (`mountCityVolume: false`) and the image is not `prebaked`: it would copy the city over the mount. The operator
  refuses that too (`InvalidSpec`): mount the city volume, or set `sessions.k8s.prebaked`. `gc` checks the list again
  when its provider starts, and refuses what the operator did not see (a mount on `/city-stage`, or on the default
  Secret path `/tmp/claude-secret`): the cause is then in the supervisor's log, not in the status.
- **The user** (`GC_K8S_RUN_AS_USER`, `GC_K8S_RUN_AS_GROUP`, `GC_K8S_FS_GROUP`). When the operator mounts a volume
  in the sessions' Pods, they run as the user, group and `fsGroup` of the supervisor's Pod (from
  `supervisor.podSecurityContext`, or the default 10001, of which the fields that are set are passed). Without
  that, a volume that the two Pods share would not be writable on both sides. Do not set `LINUX_USERNAME` in
  `supervisor.env` with it: `gc` refuses it next to an explicit user. With an `fsGroup`, the operator also passes
  `GC_K8S_FS_GROUP_CHANGE_POLICY=OnRootMismatch` (the policy of the supervisor's Pod), for the reason given under
  "The city volume: access mode" below.
- **The placement** (`GC_K8S_NODE_SELECTOR`, `GC_K8S_TOLERATIONS`). `sessions.k8s.nodeSelector` and
  `sessions.k8s.tolerations`, or, when they are empty, the supervisor's: with a `ReadWriteOnce` city volume, the
  sessions' Pods must run where the supervisor is. Nothing is passed when neither is set.
- **The owner** (`GC_K8S_OWNER_REFERENCE`). The operator passes the `City` as the owner of every session Pod (its
  `apiVersion`, `kind`, `name` and `uid`; the reference is not a controller and does not block deletion). The owner
  is the `City` and not the supervisor's Pod, which is replaced at every restart and whose sessions must outlive it.
  Consequence: **deleting the `City` removes its sessions' Pods**, by Kubernetes' garbage collector, which the
  operator does not help. A Pod that finishes (`Succeeded`, `Failed`) is not collected by this: its owner is alive,
  and clearing finished Pods is `gc`'s own cleanup. A session Pod made before the owner was passed keeps none.

### The city directory at the sessions' path

A city's configuration may hold absolute paths (`/workspace/rigs/...`), and the sessions' Pods see the city under
`/workspace`. `supervisor.cityMountPath: /workspace` mounts the same volume at the same sub-directory **also** at
that path in the supervisor's container, so that the paths mean the same thing in both. It must be absolute and
clean, and may not be, hold or lie inside `/`, `/gc`, `/run/gc`, `/opt/gascity` or `/secrets/git`. The city agent
does not need to know: it keeps working on `/gc/cities/<cityName>`, which is the same directory. A city whose
configuration has no such path needs nothing. Two things to know. The first start makes the sub-directory in
the init container, as the Pod's user, because the kubelet would make a missing one as root and the seed could not
write in it. And the directory is a mount point in the supervisor's container: the agent only empties it (never
removes it), but a `gc init` that replaced the directory itself instead of filling it would fail on it. The mount
has not been tried on a cluster.

### The city volume: access mode

`supervisor.storage.accessModes` is the access mode of the city's claim: `ReadWriteOnce` (the default) or
`ReadWriteMany`. It is immutable, like the rest of the storage: changing it means a new `City` (and a new claim).

- **`ReadWriteOnce`**: the volume is attached to one node. The supervisor's Pod and every session Pod that mounts
  the city volume must run **on that node**; a session Pod that the scheduler places elsewhere stays in `ContainerCreating`
  (`Multi-Attach error` or `FailedAttachVolume` in its events; with a volume that is bound to a node, such as a
  local-path one, the Pod follows the volume instead). Fine for a single-node cluster (k3s on one machine) or when the
  sessions run on the supervisor's node: they take the supervisor's `nodeSelector` and `tolerations` unless
  `sessions.k8s` sets its own.
- **`ReadWriteMany`**: Pods on any node may mount it. You need it as soon as sessions run on other nodes than the
  supervisor, and a `storageClassName` that provides it (NFS, CephFS and the like).

`mountCityVolume: false` removes the constraint, at the price of the copy.

**`fsGroup` and the size of the volume.** With a storage driver that applies the group to the files itself
(`fsGroupPolicy: File`, as the NFS CSI driver does), the kubelet walks the whole volume each time a Pod that declares
an `fsGroup` mounts it, and adds the group's write bit to every file (a file in mode 644 becomes 664). That costs time
in proportion to the number of files, before the container starts, for the supervisor's Pod and for every session
Pod; it also changes modes that a program may check (`gc` refuses the files of its pack cache once they are 664).
The operator therefore sets `fsGroupChangePolicy: OnRootMismatch` next to the `fsGroup` of the supervisor's Pod and of
Dolt's, and passes it to the sessions' Pods: the kubelet then walks the volume only when its root does not already
have the group and the permissions it wants. A `supervisor.podSecurityContext` that sets an `fsGroup` gets the
same policy unless it sets one itself; the sessions follow it. There is no field in the `City` for it. The volume of a
city is the city's own, so it has no reason to be walked again.

### The pack cache

`gc` keeps the packs a city imports in a cache, `<HOME>/.gc/cache/repos`. The operator does **not** keep it on the
city volume: it mounts an `emptyDir` (the node's disk, as large as the node allows) over `/gc/home/.gc/cache` in the
supervisor's container, and the rest of `/gc/home/.gc` (the registry, the journal) stays on the volume. The reason
is seen on a network file system (NFS): after every session creation `gc` deletes the caches of the built-in packs
and writes them again, while the scripts of the orders that run from that cache hold their files open. On NFS an
open file that is deleted becomes a `.nfsXXXX` file that cannot be removed (`device or resource busy`), the rewrite
fails, and the cache has no marker for 20 to 80 seconds. During that time every `gc` command fails
(`synthetic cache is invalid ... missing bundled pack cache marker`), orders fail or vanish, and sessions take 40 to
66 seconds to start. On the node's disk there is no rewrite failure.

The init container makes `/gc/home/.gc` on the volume before the cache is mounted under it, as the Pod's user: the
kubelet would make it as root, and `gc` could not write its registry there. A city that exists already is updated
at the next reconciliation (its other volumes are kept). What an old cache left on the volume is hidden under the
mount and takes space until someone removes it, from a Pod that mounts the claim.

The cache is empty after every restart of the Pod. The built-in packs are rebuilt from the binary the first time
`gc` needs them, offline, as long as the city pins them at the canonical version of the `gc` in the image. An
import from a real remote is **not** fetched again: the city fails to load with `remote import <source> is locked
but not cached at <dir>; run "gc import install"`. `gc register` does not expand imports, so the agent registers
the city all the same; the supervisor then retries the load by itself, after 10 s and then twice as long up to five
minutes, and starts over when `city.toml` changes. Nothing fetches the import for it. Keep a city on this operator
free of remote imports, or run `gc import install` in the Pod (network needed) after each restart.

The sessions' Pods need no shared cache either, and the city must be written so that they need none:

- pin the built-in imports on the canonical version of the `gc` of the image. `gc doctor` reports an older pin as
  "superseded"; `gc doctor --fix` re-pins it offline, but it rewrites the whole `city.toml` and drops its comments;
- import the city's own packs by path, not by a `file://` source with a pin: a pinned source is looked up in the
  cache, and a path is not.

`GC_HOME` is not passed to the sessions' Pods by the `gc` of `main`: they use the `HOME` of their image, and their
cache is in the Pod, built from the binary there, which is why the two rules above are enough.

### NetworkPolicies

By default the operator makes two NetworkPolicies for the city, owned by the `City` (`network.networkPolicy:
false` removes them, and only them): `<city>-supervisor` for the supervisor's Pod and `<city>-sessions` for the
sessions' Pods (the label `app=gc-agent`, which `gc` puts on them). They accept connections from the Pods of the
city's namespace and, for the supervisor, from the operator's namespace on the agent's port (how it reads
`/state`). The kubelet's probes come from the node, which a NetworkPolicy does not stop on the CNIs that enforce
them. There are two, not one, because one policy has one selector and the two kinds of Pod share no label; neither
touches the other Pods of the namespace, nor the `DoltCluster`, which has its own. **They have no effect if your
cluster does not enforce NetworkPolicies** (k3s does, through its embedded controller, unless it was started
without it).

With `supervisor.api` set, the supervisor's policy is narrower: the namespace is admitted on the agent's port (8080)
only, and the API's port (8372) only to the `peers` (see "Letting another workload reach the city's API").

The egress is left free. `network.egressAllowedCIDRs` limits it: the Pods may then connect to those ranges, to DNS
(port 53, any address: the resolver's address is not one the operator knows), to the Pods of the namespace (so to
Dolt), and to the address of the cluster's API Service as the operator sees it. List what is outside the cluster:
the git host, the model provider's API, the registry if the Pods pull at start. Two things to know:

- A CNI that applies the policy **after** it has translated the API Service to its real address (most do) wants
  that address too: add the control plane's, which `kubectl get endpoints kubernetes` prints (as `/32`), to the list.
  The Service address that the operator adds is then useless but harmless.
- A provider whose addresses change (a CDN) cannot be listed as ranges. If you need more than ranges (a name, a port
  per range), do not set the field: add a policy of your own next to these, since policies add up.

An existing `City` gets the policies when the operator is upgraded, since `networkPolicy` defaults to `true`;
so does its Pod, which is replaced because the variables above are new in its template.

**Names.** Everything the operator creates is named after the object (`<city>`, `<city>-0`, `<dolt>-dolt`), so
the API refuses a `City` whose name is not a DNS label starting with a letter (no dot, no capital, no leading digit)
or is longer than 52 characters, and a `DoltCluster` longer than 47. A longer name would pass the API but leave a
StatefulSet that can never create its Pod, with nothing to read in the status. With `supervisor.api` the operator
also makes the Service `<city>-api` and the ConfigMap `<city>-supervisor`; like the others, an object of that name
that has no owner is taken over, so do not give those names to your own.

**What the seed does.** On the first start, the agent clones the repository (`git clone --depth 1 --branch <ref>`),
and `gc init --from <clone>/<path> /gc/cities/<name> --no-start --skip-provider-readiness --beads-target external
--beads-transport direct --dolt-host <the Dolt Service> --dolt-port 3307 --dolt-database <db>` builds the city
directory. It then writes a marker (`/gc/state/city-agent/seeded`) and never seeds again, whatever happens to the
Pod. If it dies in the middle, the next start removes what the interrupted seed left and starts over; with
`source.existing` it never removes anything. A clone that cannot be made, or `gc init` that fails, is retried
every minute, and the message appears in `status.lastError`. Limits: 5 minutes for the clone, 10 for `gc init`,
5 for `gc register`: the defaults of the agent's flags, not yet settable from the `City`.

### Letting another workload reach the city's API

The supervisor serves an HTTP API on port 8372 (`GET /v0/cities`, `GET /v0/city/<name>/health`, and, when it
allows writes, the routes that change a city). Out of the box it listens on the Pod's loopback: nothing outside the
Pod reaches it, and the operator's own agent and the `gc` commands of the Pod use it from inside. A separate
workload, such as a dashboard or a controller of your own, can be let in by `spec.supervisor.api`. The field is
absent by default, and a `City` that does not set it is not changed by it: no object, no port, no file, and the
supervisor's NetworkPolicy is the one described above.

A complete example: a read-only API, one peer.

```yaml
apiVersion: gascity.com/v1alpha1
kind: City
metadata: {name: example-city}
spec:
  source:
    git: {url: https://git.example.com/team/example-city.git}
  supervisor:
    image: registry.example.com/gascity-city:1.5.1
    api:
      peers:
      - podSelector: {matchLabels: {app: viewer}}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: viewer}
spec:
  replicas: 1
  selector: {matchLabels: {app: viewer}}
  template:
    metadata:
      labels: {app: viewer}          # the label the City's peer names
    spec:
      containers:
      - name: viewer
        image: registry.example.com/viewer:1
        env:
        - {name: CITY_API_URL, value: "http://example-city-api:8372"}
```

The `viewer` Pod can now `GET http://example-city-api:8372/v0/cities`. A Pod of the namespace without the label
cannot connect (the connection times out where the cluster enforces NetworkPolicies).

| Setting | What it opens |
|---|---|
| `api: {}` (no peer) | The API is served on the Pod's address and the Service `<city>-api` exists, but **no Pod** may connect to its port: the policy admits no one. Useful to prepare a rollout. |
| `peers[]` | The Pods that may connect to port 8372, and only them. `podSelector` alone selects Pods of the City's namespace; `namespaceSelector` alone selects **every** Pod of the namespaces it matches; both together select the Pods that match `podSelector` in the namespaces that match `namespaceSelector`. An empty selector (`{}`) matches everything it can: `podSelector: {}` admits every Pod of the namespace, the sessions' Pods included. At most 16 peers. A peer that sets neither selector is refused. |
| `allowMutations: true` | The API accepts writes (it is read-only otherwise). It needs one of the two settings below, or the `City` is refused. |
| `verifyKeySecretRef: {name, key}` | Writes must carry a signed grant that this key verifies. See below. |
| `allowUnverified: true` | Writes carry **no** grant. **Every peer you list can then change the supervisor**, and so can anything else that reaches the port: a Pod your policies admit by another rule, a node, a process that can use the Service. Use it only for peers you would give the supervisor's own rights to. Exclusive with `verifyKeySecretRef`. |

**Writes with a key.** `verifyKeySecretRef` names a key of a Secret of the same namespace that holds the verifying
keys, in the format of `gc`'s `write_auth_verify_key`: `<kid>:<base64 of a 32-byte ed25519 public key>`, several
separated by commas. `gc-write-mint keygen --kid k1 --out <file>` (in the `gc` source tree, `cmd/gc-write-mint`)
makes a key pair and prints that entry.

```yaml
    api:
      allowMutations: true
      verifyKeySecretRef: {name: city-write-keys, key: verify}
      peers:
      - podSelector: {matchLabels: {app: controller}}
```

The kubelet hands the key to the supervisor as `GC_CITY_WRITE_PUBKEY`; the operator copies the reference and never
reads the Secret. A Secret or a key that does not exist keeps the Pod from starting (`CreateContainerConfigError`,
which `kubectl describe pod` names): the reference is not optional on purpose, since a Pod that started without
the key would be refused by the supervisor over and over. The operator also sets `write_auth_required`, so a key
that is empty or malformed makes the supervisor refuse to start instead of serving writes without a grant. The
operator cannot tell you that first, since it does not read the Secret: a bad key shows as `SupervisorRunning`
`False` with `supervisorRestarts` going up and a `write-auth:` line in the log of the `gc` container
(`kubectl logs example-city-0 -c gc`), not as a refused `City`. The peer mints one grant per request; the key pair
is yours, the private half stays with the peer.

Two things the signature does **not** cover, read from `gc` (`internal/api/writeauth.go`): it gates the routes of a
city that is already registered (`/v0/city/<name>/…`, `unregister` included), not `POST /v0/city`, which creates
and registers a city and which `gc` leaves to its own guards (a request header that any client can set, and
read-only mode). And **reads are not gated**: every peer reads everything the API serves, including the cities'
state. Admit as peers only the workloads that may do both.

**What the operator makes.**

- `supervisor.toml`, in the ConfigMap `<city>-supervisor`, mounted read-only on `/gc/home/.gc/supervisor.toml`,
  the path `gc` reads (`$HOME/.gc/supervisor.toml`, `HOME=/gc/home`). It sets `bind = "0.0.0.0"`, `port = 8372`,
  `allowed_hosts` (below), and, as asked, `allow_mutations`, `write_auth_required` or
  `write_auth_allow_unverified`. `gc` reads it, never writes it. A `supervisor.toml` that you put on the volume by
  hand is hidden while the field is set, and is back (as it was) when the field is removed; the kubelet may leave
  an empty `supervisor.toml` file there as the mount point, which `gc` reads as "all defaults".
- The Service `<city>-api` (ClusterIP, port 8372) on the supervisor's Pod. It publishes the Pod's address before the
  Pod is ready: the API answers from the start of the supervisor, long before the city is open.
- The port 8372 on the container, and the policy below.

`gc` answers a request whose `Host` is neither a loopback name nor in `allowed_hosts` with `421`, even a `GET`. The
operator lists the Service's names, so a client that uses them just works: `example-city-api`,
`example-city-api.<namespace>`, `example-city-api.<namespace>.svc` and
`example-city-api.<namespace>.svc.cluster.local`. Another workload that reaches the Service from a different
namespace uses the `.svc` form; a cluster whose domain is not `cluster.local` must use the first three. A client that
connects by the Pod's IP, or through an Ingress or a name of your own, gets `421`: there is no field to add a name
yet.

**The NetworkPolicy.** Without the field, the supervisor's policy admits every Pod of the namespace on every port, as
it always did. That is harmless while nothing listens on the Pod's address but the agent's port, and it is not once
the API does: policies add up, so no other policy could take that admission back, and every session Pod would reach
an API that may accept writes. With the field, the policy admits the namespace on **8080 only**, the operator's
namespace on 8080 as before, and the peers on **8372 only**. What the sessions' Pods reach in the supervisor's Pod,
from the code of `gc` (`origin/ville/main`; nothing was run in a cluster for this):

- `gc` opens no listener on the Pod's address other than the supervisor's API (and the agent's port, which is the
  operator's own). The `[api]` table of a city's `city.toml`, which would start another, is ignored under the
  supervisor (`gc` logs that). Its other listeners are on the loopback (the callback of `gc registry login`), unix
  sockets (the ACP and the control socket), and the managed local Dolt, which binds to the loopback unless told
  otherwise and which a city under the operator does not use (its Dolt is the `DoltCluster`).
- Nothing in the environment `gc` builds for a session's Pod (`buildPod`, `buildPodEnv`) names the supervisor's
  address: it carries the session's own variables and the store's address (the Dolt Service), and
  `GC_SUPERVISOR_URL` is set only for the commands the supervisor itself runs, and only for a loopback URL. A `gc`
  command run in a session's Pod looks for `supervisor.toml` under its own `HOME`, which is not the supervisor's.
- The supervisor reaches a session by the Kubernetes API (`exec`), which is outgoing from the supervisor's Pod and
  not subject to this policy.

So the sessions' Pods are not expected to need anything of the supervisor's Pod; the agent's port stays open to the
namespace because an operator that runs in the City's own namespace is admitted by that rule. If your own
workloads connect to the supervisor's Pod on another port, add a policy of your own: policies add up. With
`network.networkPolicy: false` the operator makes none, the `peers` are **not enforced**, and the Service is open to
whatever your cluster lets through.

**A change restarts the Pod.** `gc` reads `supervisor.toml` once, at start, and `bind`, `allow_mutations` and
`allowed_hosts` are not re-read by `gc supervisor reload` (it only re-reads a verify key given in the file, and not
one given by `GC_CITY_WRITE_PUBKEY`, which is the operator's way). The operator therefore puts a hash of the file on
the Pod template: setting the field, removing it, or changing `allowMutations`, `verifyKeySecretRef` or
`allowUnverified` replaces the Pod, on the same volume, without a new seed, like a change of image. Changing the
`peers` changes the NetworkPolicy only and restarts nothing. Rotating the key *in* its Secret changes nothing in a
running Pod (see "Rotating a secret"): delete the Pod. The ConfigMap is checked on the operator's periodic pass, not
by a watch.

**When the settings cannot work, the `City` says so.** `allowMutations` with neither `verifyKeySecretRef` nor
`allowUnverified` would make the supervisor refuse to start. The operator refuses it first: `Failed`, reason
`InvalidSpec`, the cause in the message of `Ready`, nothing created or changed, and a Pod already running keeps
running with the settings it has. The same for both a key and the acknowledgement, a peer with no selector, a
selector that is not valid, and `GC_CITY_WRITE_PUBKEY`, `GC_CITY_WRITE_REQUIRED` or
`GC_CITY_WRITE_ALLOW_UNVERIFIED` in `supervisor.env` while the field is present (the field owns them).

**Limits.**

- The bind is IPv4 (`0.0.0.0`). An IPv6-only cluster is not covered.
- The `gc` that the operator expects knows these settings in v1.5.1 and in `main` (read in the code of both; not
  run). The route `POST /v0/city` and the grant scope are as described above for `ville/main`.
- This was not run in a cluster. `hack/e2e.sh` has an optional step for it (`API_PEER=1`, below).

To check by hand, from a Pod with the peer's label and from one without:

```sh
kubectl run peer --rm -it --restart=Never --labels app=viewer --image=curlimages/curl -- \
  curl -sS -m 5 http://example-city-api:8372/v0/cities
kubectl run other --rm -it --restart=Never --image=curlimages/curl -- \
  curl -sS -m 5 http://example-city-api:8372/v0/cities    # times out
kubectl logs example-city-0 -c gc | grep -i unverified    # the supervisor names its posture
```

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
  city answers but the agent has an error to report, or it does not answer but has one, or the node of the
  supervisor Pod is lost: see `SupervisorNodeLost`), `Failed` (the spec is refused).
- **Conditions**: `Ready`: the supervisor's route for the city answers 200 (it answers 404 until the city is
  open). `SupervisorRunning`: `True`/`False` as the agent reports, `Unknown` when the agent cannot be read.
  `StoreReachable`: a bare TCP connection from the operator to the Dolt Service; **informational: nothing is ever
  restarted because of it**. `SupervisorNodeLost`: `True` when the node under the supervisor Pod has not been
  `Ready` for the delay (`--node-lost-after`, 2 minutes by default); `False` otherwise (reason `NodeNotLost`:
  also while the Pod has no endpoint or no node yet) and `Unknown` when the operator cannot read the
  `EndpointSlice`s or the node (reason `NodeUnknown`, with the error). It falls by itself when the Pod is on a
  `Ready` node again, or gone. While it is `True` the phase is `Degraded` and `Ready` says
  `NodeLost`. See "A lost node" below.
- **`status.lastError`**: a sentence the agent composed ("seed failed: git clone exited with code 128"). The
  command's own output, which may quote a URL, is in the container's log, with the user and password of URLs
  removed. There are two exceptions, each one line of at most 400 characters, without the credentials of URLs:
  when `gc` lists the city but cannot open it (a configuration it refuses, a provider that the `city.toml` does not
  declare), the reason `gc` gives, after `the city does not open:`; and when `gc register` fails, the last useful
  line of its output, after the exit code (`register failed: gc register exited with code 1: loading city.toml:
  parsing config: toml: line 334 ...`). The first text also ends the message of the `Ready` condition (reason
  `CityNotOpen`), which `kubectl describe city` shows, and goes as soon as the city opens. The full text is in the
  container's log.
- **Events** on the `City` (`kubectl describe city`, `kubectl get events`), for what the Pod's log alone used to
  say, each written when it changes and not at every pass: `SeedFailed` (the identities or the seed fail),
  `RegisterFailed` (`gc register` fails, with the cause above), `CityNotOpen` (`gc` lists the city and cannot open
  it) and `SupervisorRestarted` (the agent started `gc` again; the count is `status.supervisorRestarts`; a supervisor Pod that Kubernetes replaces is an event of the Pod, not of the `City`). All are
  `Warning`s. Waiting for Dolt and a foreign supervisor are not events: they go by themselves. Events are kept by
  the cluster for about an hour. A fifth, `SupervisorNodeLost`, is written once when the condition of that name
  turns `True` (a second episode is a second event), and carries the same text.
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
- **Delete a `City`**: the StatefulSet, its Pod, the NetworkPolicies **and the sessions' Pods** go (with a `gc`
  that knows `GC_K8S_OWNER_REFERENCE`: see "What the operator asks of `gc`"); **the volume stays**
  (`data-example-city-0`; the Dolt's is `dolt-data-main-dolt-0`). To start a city from scratch, delete the claim too. Whatever is in the Dolt database
  stays too: the next seed of a city of the same name meets a database that exists.
- **Layout of the volume**, which stage 2 must keep or migrate: `/gc/home` (`HOME`), `/gc/cities/<cityName>`
  (the city directory), `/gc/state/city-agent/seeded` (the marker), `/gc/seed-tmp` (scratch).

## 8. When it does not open

| You see | Look at |
|---|---|
| `Pending`, reason `NoDoltCluster` | there is no `DoltCluster` in the namespace: the operator never creates one |
| `Pending`, reason `OnlyOneCityPerNamespace` | another `City` of the namespace holds the place; the oldest running one keeps it |
| `Failed`, reason `InvalidSpec` | the message says which field: `cityMountPath` on a path of the operator, two `sessions.k8s.volumeMounts` on one path, a mount below `/workspace` without the city volume or a prebaked image, `egressAllowedCIDRs` that is not a CIDR |
| a session Pod stays in `ContainerCreating`, `Multi-Attach error` in its events | the city volume is `ReadWriteOnce` and the Pod was placed on another node than the supervisor's: use `ReadWriteMany`, or keep the Pods on one node (section 4) |
| session Pods stay a long time in `ContainerCreating` on a large city volume, with no `Multi-Attach` or `FailedAttachVolume` event | the kubelet walks the volume to apply the `fsGroup` before it starts the Pod: `kubectl describe pod` shows the wait at the volume mount. The supervisor's Pod must carry `fsGroupChangePolicy: OnRootMismatch` (`kubectl get pod <pod> -o jsonpath='{.spec.securityContext}'`), and the session Pods too, with a `gc` that knows `GC_K8S_FS_GROUP_CHANGE_POLICY` (see "What the operator asks of `gc`"). A Pod made by an older operator keeps the old behaviour until it is replaced |
| a session cannot write on `/workspace` | the Pod's user and `fsGroup` differ from the volume's: they follow `supervisor.podSecurityContext` (section 4), with a `gc` that knows `GC_K8S_RUN_AS_USER`, `GC_K8S_RUN_AS_GROUP` and `GC_K8S_FS_GROUP` |
| what a session writes on `/workspace` is not in the supervisor's city | the session Pod copied the city instead of mounting it: the `gc` of the image does not know `GC_K8S_VOLUME_MOUNTS`, or `mountCityVolume` is `false` (`kubectl get pod <pod> -o yaml`, volumes) |
| deleting the `City` leaves session Pods | the `gc` of the image does not know `GC_K8S_OWNER_REFERENCE` (a Pod made by an older `gc` has no owner): delete them by label, `kubectl delete pods -l app=gc-agent` |
| orders that fail in waves after each session creation, sessions slow to start, `missing bundled pack cache marker` or `synthetic cache is invalid` in the log | the pack cache is on a network file system: a Pod made by an older operator keeps it on the city volume. Compare `df /gc/home/.gc/cache` with `df /gc` in the Pod: they must not be the same file system. See "The pack cache" in section 4 |
| the city does not open after a restart, `remote import ... is locked but not cached` in the log | the city imports from a real remote, and the cache (an `emptyDir`) is empty after the restart: run `gc import install` in the Pod, or import the pack by path (section 4, "The pack cache") |
| `Failed`, reason `ReservedEnv` | `supervisor.env` sets a name the operator owns (the message lists them, never their values) |
| `Seeding` for a long time, `lastError` set | `kubectl logs example-city-0 -c gc`: the clone or `gc init` output is there. Private repository: `credentialsSecretRef`. `gc init --from` refuses some sources (a `city.toml` that reserves a bead prefix, for instance) |
| `Degraded`, `lastError` "register failed" | `gc register` did not succeed and the supervisor does not list the city. The agent tries again every minute. Look at the log |
| `Starting`, `SupervisorRunning` flips | `gc supervisor run` keeps exiting: the log has its reason (`gc` of `main` wants Dolt 2.6.0 or newer on the `PATH`, and a Dolt identity, which the agent sets) |
| `Degraded`, `lastError` "another gc supervisor run holds the place: stopping it" | a `gc supervisor run` that is not the agent's child was found in the Pod (`gc register`, or any `gc` command, starts a detached one when it finds none, for instance while the supervisor is being stopped). The agent stops it (SIGTERM, then SIGKILL after `--stop-timeout`) and starts its own: the message goes by itself, `supervisorRestarts` does not count that. If it stays with "does not stop", the process is stuck: delete the Pod. In a healthy Pod there is one `gc supervisor run`, and its PID is `supervisorPid` on `/state` |
| `Starting`, the Pod is not ready, `lastError` "waiting for the Dolt server" | the Dolt Service does not answer from the city Pod: a NetworkPolicy, or Dolt is down |
| `Degraded`, `Ready=False`, `lastError` "the city does not open: provider catalog is missing referenced providers…" | the `city.toml` uses a provider it does not declare: add it (section 8, "Declare the provider") |
| the container is refused with `runAsNonRoot and image has non-numeric user` | the image's `USER` is a name: make it a number (section 2) |
| `Failed`, `InvalidSpec`, the message names `supervisor.api` | `allowMutations` without `verifyKeySecretRef` or `allowUnverified`, both of them, a peer with no selector, or a variable the field owns in `supervisor.env`: fix the `City`; a Pod already running is not touched |
| the Pod is `CreateContainerConfigError` after `verifyKeySecretRef` | the Secret or the key does not exist in the namespace |
| `supervisorRestarts` keeps going up after `verifyKeySecretRef`, with `write-auth:` in the log of the `gc` container | the key in the Secret is empty or is not `<kid>:<base64 of 32 bytes>`: the operator does not read the Secret and cannot check it |
| a peer gets `421` from the API | it used a name that is not the Service's (an IP, an Ingress): use `<city>-api[.<namespace>[.svc]]` |
| a peer's connection to the API times out | it matches no `peers` selector (check the labels of its Pod, and the namespace labels for a `namespaceSelector`), or `network.networkPolicy` is `false` and a policy of yours refuses it |
| `Degraded`, `SupervisorNodeLost` is `True`, the Pod is `Terminating` or `Running` on a node that is `NotReady` | the node is gone and Kubernetes will not replace the Pod by itself: see "A lost node" below |
| `SupervisorNodeLost` is `Unknown`, reason `NodeUnknown` | the operator cannot read the `EndpointSlice`s or the node: its role is older than the check (`list` on `endpointslices` and `get` on `nodes`, section 3), or the API server refused. The city is managed as before |
| `SupervisorRunning` stays `Unknown` | the operator cannot read the agent: outside the cluster, or a NetworkPolicy between namespaces (the city's own lets the operator's namespace reach the agent's port; another policy of yours may not) |

**A lost node.** A node that is switched off, or cut off from the cluster, takes the supervisor's Pod with it. A
StatefulSet never runs two copies of a Pod: until the node is back, or the Pod is deleted, Kubernetes keeps the
Pod it can no longer see and starts nothing (seen on a cluster: the node `NotReady` after about a minute, the Pod
marked for deletion after five, and then nothing). The city stays down, and until now the `City` only said
`Starting`. Now, once the node has been `NotReady` or `Unknown` for `--node-lost-after`, the `City` says it: the
condition `SupervisorNodeLost` is `True`, the phase is `Degraded`, one `Warning` event is written, and the message of
both gives the gesture, with the real names:

```
kubectl delete pod example-city-0 --namespace example --force --grace-period=0
```

**Make it only if the node is really off** (powered down, or gone for good). A forced deletion does not wait for
the kubelet: if the node is only cut off from the cluster and the Pod is still running there, the StatefulSet
starts a second supervisor while the first still writes into the same city volume (`ReadWriteMany`, and
Dolt and the sessions elsewhere). With the node confirmed off, the new Pod started 98 seconds after the gesture
in the exercise that led to this section, on the same volume. Kubernetes has a second way for a node known to be
off, the taint `node.kubernetes.io/out-of-service` (`NoExecute`), which also detaches the volumes; the operator
does not name it in the message.

A Pod that is already being deleted on that node changes nothing to the rule: its endpoint stays in the
`EndpointSlice` with the condition `terminating`, the node is the same, and the delay is the node's. A node whose
object is gone is not called lost (Kubernetes deletes the Pods bound to a Node that no longer exists), nor is one
that does not say since when it is not `Ready`.

**What the operator does not do, yet.** It deletes nothing: no forced deletion of the Pod by itself, no recovery
by itself, no lease. That is stage 2, behind a guard, and **not yet**. The same signal does not exist for the
`DoltCluster`, nor for the sessions' Pods (a Pod on the lost node stays `Error` or `Terminating`
until the node is back).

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

## What the operator asks of `gc`

Read from the code of `gc` v1.5.1 and `main` (`a34ec5761`). The run of `hack/e2e.sh` used `gc` built from
`main` in December 2026; nothing was run against v1.5.1.

| What the operator or the agent relies on | v1.5.1 | `main` |
|---|---|---|
| `gc supervisor run`, API on `127.0.0.1:8372`: `GET /health` with `version`, `GET /v0/cities`, `GET /v0/city/<name>/health` (404 until open) | yes | yes |
| `gc init --from DIR TARGET --name --skip-provider-readiness --no-start --beads-target external --beads-transport direct --dolt-host/port/database` (`--no-start` skips registration and supervisor start) | flags present | yes |
| `gc register DIR --name N`: registers before its final `HOME` check | may exit non-zero when `HOME` differs from the passwd home; tolerated | same check |
| `$HOME/.gc/supervisor.toml` (`bind`, `port`, `allow_mutations`, `allowed_hosts`, `write_auth_required`, `write_auth_allow_unverified`) and `GC_CITY_WRITE_PUBKEY`, read once at start; a non-loopback bind with `allow_mutations` and neither a key nor the acknowledgement is refused at boot; a request whose `Host` is not listed gets 421. Used only with `spec.supervisor.api` | keys present (read in the code, not run) | present, and the same on `ville/main` |
| `GC_SUPERVISOR_PRESERVE_SESSIONS_ON_SIGNAL`: SIGTERM keeps the sessions | present | present |
| `GC_SESSION=hybrid\|k8s`, `GC_HYBRID_REMOTE_MATCH`, `GC_K8S_IMAGE`, `_NAMESPACE`, `_SERVICE_ACCOUNT`, `_CPU/MEM_REQUEST/LIMIT`, `_PREBAKED`, `_PRIORITY_CLASS_NAME` | present | present |
| `[session.k8s] secret_env`, `secret_mounts` in `city.toml` | **absent** | present |
| Dolt on the `PATH` of the city image | 2.1.0 or newer | **2.6.0 or newer** |
| Dolt account other than `root` | not needed in stage 1 | not needed in stage 1 |
| `[daemon] session_reconciler = "v2"` | n/a | refuses `k8s` and `hybrid`: leave it unset |
| `GC_K8S_RUN_AS_USER`, `GC_K8S_RUN_AS_GROUP`, `GC_K8S_FS_GROUP`: the user of the sessions' Pods (passed with the city volume) | **absent** | present |
| `GC_K8S_FS_GROUP_CHANGE_POLICY`: `OnRootMismatch` (or `Always`), the `fsGroupChangePolicy` of the sessions' Pods, passed with `GC_K8S_FS_GROUP` | **absent** | **absent** (not upstream yet) |
| `GC_K8S_VOLUME_MOUNTS`: JSON `[{"claim", "mount_path", "sub_path", "read_only"}]`; a volume on exactly `/workspace` holds the city | **absent** | **absent** (not upstream yet); **present in the `ville/main` branch of the fork** of section 2 |
| `GC_K8S_OWNER_REFERENCE`: JSON `{"apiVersion", "kind", "name", "uid"}`, put in `metadata.ownerReferences` of each session Pod | **absent** | **absent** (not upstream yet); **present in the `ville/main` branch of the fork** of section 2 |

**The last two variables are not in `gc` v1.5.1 nor in upstream `main`.** Both are in the `ville/main` branch of the
fork of section 2 (look for `internal/config/k8s_volume_mounts.go` and for `GC_K8S_OWNER_REFERENCE` in
`internal/runtime/k8s/provider.go`). A `gc` that does not know a variable ignores it, so with such a `gc` the sessions' Pods are made as
before (a copy of the city in an `emptyDir`, no owner, the user of the image). The operator, the NetworkPolicies, the
access mode and `cityMountPath` work all the same; what needs the variables is the shared city volume
(`mountCityVolume`, `volumeMounts`) and the removal of the sessions' Pods with the `City`. `hack/e2e.sh` with
`AGENT_POD` checks both and fails, naming the variable, on a `gc` that lacks one.

`GC_K8S_FS_GROUP_CHANGE_POLICY` is not upstream yet either. With a `gc` that ignores it, the sessions' Pods are made
without `fsGroupChangePolicy` and the kubelet walks the volume for each of them; `hack/e2e.sh` with `AGENT_POD` only
warns about it.

With `v1.5.1`, a city whose sessions need Secrets in their Pods has no `city.toml` way to say so; local sessions
(`Hybrid` without `remoteMatch`) inherit the supervisor's environment and do not need it.
Established by that run, with `gc` `main` only: `gc init --from ... --beads-target external` on a directory that
comes from git, the `HOME` choice above, and the reference image's `dolt`, copied from the official image, on
Ubuntu 24.04.

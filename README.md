# gascity-operator

A Kubernetes operator for [Gas City](https://github.com/gastownhall/gascity). You give it a Kubernetes
cluster, an image that holds `gc`, and a city directory in a git repository. You apply two small objects
and you get a city that is open, that comes back by itself, and whose secrets are passed by reference.

**Status: stage 1, minimal.** This is the smallest complete thing that works, not the whole design.
[`docs/design.md`](docs/design.md) (revision 3) stays the target; this page says what stage 1 takes of it and
what it leaves for later. Nothing here is stable: the API group `gascity.com` and the version `v1alpha1` are
placeholders chosen for a proposal to the maintainers of Gas City.

**Run end to end on one cluster.** `hack/e2e.sh` ran to the end on a k3s 1.36 cluster (two nodes, a private
registry, a private git repository), with the operator image built from this repository and a city image that
carries `gc` built from the fork's `ville/main` and the Copilot CLI. The last run had the city's volume on a shared
class (`ReadWriteMany`, NFS): a session Pod wrote a file on `/workspace` and the supervisor read it; the Pod was
owned by the `City`, and deleting the `City` removed it. The unit tests, the `envtest` suites (a real
`kube-apiserver` and `etcd`) and the tests of the city agent against a fake `gc` pass. That is one cluster, amd64
only, and a harness without a token: its session starts and stops at the first screen. A session that talks to its
model was seen in an earlier trial, with another harness. Treat your first run as a test too.

## Two objects

```yaml
apiVersion: gascity.com/v1alpha1
kind: DoltCluster
metadata: {name: main}
spec: {}
---
apiVersion: gascity.com/v1alpha1
kind: City
metadata: {name: example-city}
spec:
  source:
    git: {url: https://git.example.com/team/example-city.git}
  supervisor:
    image: registry.example.com/gascity-city:latest
```

- **`DoltCluster`** runs one Dolt 2.6 server (a StatefulSet, its volume, a Service and a NetworkPolicy) for
  the namespace.
- **`City`** runs one city: a StatefulSet of one Pod with one volume. The Pod starts the **city agent**, a small
  program of this repository, which seeds the city directory from git **once**, runs `gc supervisor run`,
  registers the city, restarts `gc` if it dies, and serves `/healthz`, `/readyz` and `/state`.

One `City` and one `DoltCluster` per namespace. A second one is refused, with a condition that says so.

The operator describes and Kubernetes does: it starts the supervisor only, and tells `gc` by environment
variables what the sessions' Pods need (the city's volume on `/workspace`, the user of the supervisor, the `City`
as their owner, so that deleting it removes them). It also makes the city's NetworkPolicies (two, on by default),
writes events on the `City`, and lets you choose the volume's access mode. The sessions' volume and owner need a
`gc` that knows `GC_K8S_VOLUME_MOUNTS` and `GC_K8S_OWNER_REFERENCE`: neither is upstream yet, both are in the
`ville/main` branch of the fork. See
[docs/install.md](docs/install.md).

## Quick start

```sh
# 1. the operator (replace the image, twice: the Deployment and CITY_AGENT_IMAGE)
sed 's#gascity-operator:dev#registry.example.com/gascity-operator:0.1.0#g' dist/install.yaml | kubectl apply -f -

# 2. a namespace, a Dolt and a city
kubectl create namespace example
kubectl -n example apply -f config/samples/doltcluster.yaml
kubectl -n example apply -f config/samples/city.yaml      # edit the repository and the image first

# 3. wait for it
kubectl -n example wait --for=condition=Ready city/example-city --timeout=10m
kubectl -n example get city
```

[`docs/install.md`](docs/install.md) has the whole story: building the images, a private repository,
secrets, reading the status, and what to do when it does not open.
[`docs/examples/copilot-city.md`](docs/examples/copilot-city.md) is a complete example for a team that uses the
`copilot` provider and an internal git forge over https, with two different tokens.

## Secrets: by reference, never by value

`spec.supervisor.env` and `spec.supervisor.envFrom` are copied into the container as they are, with the same
syntax as in a Pod: `valueFrom.secretKeyRef`, `secretRef`, `configMapRef`. **The operator reads no Secret**, and
its role has no right to (a test proves it, with negative witnesses). The seed's git credentials are a
`kubernetes.io/basic-auth` Secret that the kubelet mounts into the Pod; the city agent reads the two files.
Nothing assumes a model provider: no provider is hard-wired, no Secret has a required name.

## What `status` says

```
$ kubectl -n example get city
NAME           PHASE   READY   GC       AGE
example-city   Ready   True    v1.5.1   12m
```

`phase` is `Pending`, `Seeding`, `Starting`, `Ready`, `Degraded` or `Failed`. Conditions: `Ready` (the city
answers on the supervisor's route), `SupervisorRunning` (the agent says `gc supervisor run` is alive),
`StoreReachable` (the operator opened a TCP connection to the Dolt Service; **it never restarts anything**),
`SupervisorNodeLost` (the node under the supervisor Pod has not been `Ready` for 2 minutes: the phase is then
`Degraded`, one `Warning` event is written, and both give the command that deletes the Pod by force, **to be run
only if the node is really off**, since a second supervisor could otherwise write into the same volume. The
operator finds the node in the `EndpointSlice` of the city's Service and reads **no Pod**; `docs/install.md`,
"A lost node").
`status.gcVersion` is what `gc` reports, `status.lastError` is the last message the agent composed itself (for a city that does not open, or a `gc register` that fails, a bounded excerpt of the reason `gc` gives; the first also ends the message of `Ready`), and
`status.supervisorRestarts` counts the restarts of `gc` by the agent (a start that fails only because another `gc supervisor run` held the place is not one). Command output (a failed `git clone`, for
example) goes to the container's log, never to the status: `kubectl logs example-city-0 -c gc`.

## Not yet

These are left out of stage 1 on purpose; they depend on changes in `gc` or on stage 2.

- A Dolt account per city and the provisioning Job. **Stage 1 uses the `root@%` account without a password of
  Gas City's own reference manifest** (`contrib/k8s/dolt-statefulset.yaml`); the NetworkPolicy keeps the port
  inside the namespace, if your cluster enforces NetworkPolicies. Do not put anything on this Dolt that you
  would not put on a root account without a password.
- The lease, and recovery by itself after a lost node (`NodeLossSafe`); the Pod stays where it is until
  Kubernetes moves it, or until you delete it by force as `SupervisorNodeLost` tells you (the operator deletes
  nothing: **not yet**). The same signal for the Dolt Pod is not there either.
- A mayor in a Pod of its own, a volume per mayor, a switch per mayor, mayor discovery. Under `Hybrid` (the
  default) the mayor is a local session of the city Pod, which is what works with `gc` today.
- Sweeping terminated session Pods.
- An orchestrated version update, `versions.gc`, drift detection.
- Several cities per namespace, a `DoltCluster` of another namespace, an external Dolt.
- An admission webhook, a Helm chart, backups.
- `source.configMap`, `suspend`, `deletionPolicy`, finalizers. **Deleting a `City` keeps its volume** (the
  retention of a StatefulSet's claims): delete it by hand if you want it gone.
- ssh git sources, pinning the seed to a commit (only a branch or a tag).

## Known limits

- **`gc` version.** Stage 1 was read against `gc` v1.5.1 and `gc` `main`; the table in
  [`docs/install.md`](docs/install.md#what-stage-1-asks-of-gc) says, point by point, what each does.
  In short: the Pod, the probes and the seed work with both; the `[session.k8s] secret_env` and `secret_mounts`
  keys of `city.toml`, which pass Secrets to the Pods of sessions, exist only in `main`; `gc` of `main` wants
  Dolt 2.6.0 or more on the `PATH` of the city image.
- **The reference city image has no model provider's program** (no `copilot`, no `claude`): add yours on top of it,
  or the city opens and its mayor and agents fail to start. See `docs/examples/copilot-city.md`.
- **A Pod that never becomes ready can block a rollout.** A StatefulSet replaces its Pod only when the previous
  one is ready. If a city does not open, fix the cause and delete the Pod by hand.
- **Scaling the Dolt to zero is an operating gesture, and the operator leaves it alone**: `replicas`, the volume
  claims, the selector and the service name of a StatefulSet are set when it is created and never again. Only the
  Pod template follows later changes of the spec.
- **`HOME` is on the volume** (`/gc/home`). `gc` refuses to start a supervisor of its own when `HOME` differs
  from the home directory of the user's `/etc/passwd` entry; the agent starts the supervisor itself, so this
  does not fire for it, but `gc register` can exit with an error in that case, which the agent tolerates. The
  reference image's user has `/gc/home` as home directory. See `docs/install.md`.
- **`/state` is not authenticated.** It carries names, booleans, a version and one message the agent composed. It
  is reachable inside the cluster only.
- **Out of the cluster**, the operator cannot reach the agent (the Pod's DNS name does not resolve), and
  `SupervisorRunning` stays `Unknown`.

## Repository

| Path | What |
|---|---|
| `api/v1alpha1` | the `City` and `DoltCluster` types |
| `cmd/manager`, `internal/controller` | the operator |
| `cmd/city-agent`, `internal/cityagent`, `internal/agentstate` | the city agent and the document it serves |
| `config/` | CRDs (generated), RBAC, the Deployment, samples; `kubectl apply -k config/default` |
| `dist/install.yaml` | the same, rendered, for `kubectl apply -f` |
| `Dockerfile`, `images/city/Dockerfile` | the operator image (it also carries the agent), a reference city image |
| `hack/e2e.sh` | the scenario to play on a real cluster |
| `docs/design.md` | the design, revision 3: the target |

## Development

Go 1.27. The `make` targets are plain commands (`make test`, `make manifests`, `make generate`,
`make install-yaml`). The `envtest` suites need the binaries of `kube-apiserver` and `etcd`:

```sh
export KUBEBUILDER_ASSETS="$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.23 use 1.35.x -p path)"
go test ./...
```

Without `KUBEBUILDER_ASSETS` the `envtest` suites are skipped, and a skip is not a pass. After a change to a type
or a `+kubebuilder` marker: `make generate manifests install-yaml`; a test fails when `dist/install.yaml` is stale.
No secret, address or machine name belongs in this repository.

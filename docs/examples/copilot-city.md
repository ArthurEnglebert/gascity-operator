# A complete example: the `copilot` provider and an internal git forge

A team has a cluster, a city directory in a repository on an internal git forge (https), and the `copilot`
provider. Two credentials are involved and they are different:

- **the model token**, read by the provider's program;
- **the forge token**, read by `git`: to clone the city once (the seed), and later by the city's own tools
  (`gc` fetching packs, the agents pushing and pulling).

All names below are examples: `git.example.com`, `model-token`, `forge-basic-auth`. Nothing in the operator
fixes a name. This example was written from the code of `gc` and of the operator, and corrected after a first
trial on a real cluster, which covered the city, its secrets and a `copilot` session Pod up to the point where it
needs a token; the rest has not been run.

## 0. The image must carry the provider's program

`provider = "copilot"` makes `gc` start the command `copilot` for the mayor and every agent
(`internal/worker/builtin/profiles.go`, the `copilot` profile: `Command: "copilot"`). The reference image
(`images/city/Dockerfile`) holds `gc`, `bd`, `dolt`, `git`, `tmux` and `kubectl`, and **that program only if you
ask for it**. The seed passes `--skip-provider-readiness`, so a city whose image lacks it opens and reports `Ready`,
and then its mayor and agents fail to start. The reference image installs it with `npm` when it is built with
`HARNESS_NPM_PACKAGE` (the version is yours to choose):

```sh
docker build -f images/city/Dockerfile --build-arg GC_REF=<tag or branch of gc> \
  --build-arg HARNESS_NPM_PACKAGE=@github/copilot@<version> \
  -t registry.example.com/gascity-city:dev .
```

Not built by its author. The program needs a Node.js: the image installs Ubuntu's own, and whether that one is
recent enough for the version you chose is for you to check (`docker run --rm <image> copilot --version`). If it
is not, derive an image of your own from the reference one and keep its numeric `USER 10001:10001` (a named user
is refused by `runAsNonRoot`; see `docs/install.md`, section 2).

Use that image as `supervisor.image` below. With `sessions.provider: K8s`, the session Pods use
`sessions.k8s.image`, which defaults to `supervisor.image`: it needs the program too.

## 1. The Secrets, created by you

The operator never creates or reads them.

```sh
# The model token. COPILOT_GITHUB_TOKEN is the variable the copilot provider of gc reads for the
# GitHub-account bearer (internal/worker/builtin/profiles.go, UpstreamAuthTokenEnv).
# The copilot program reads COPILOT_GITHUB_TOKEN, then GH_TOKEN, then GITHUB_TOKEN: always set the first,
# and never put a token that is not GitHub's in the other two. A classic personal access token is
# refused; use a fine-grained token with the permission "Copilot Requests".
kubectl -n example create secret generic model-token --from-literal=token='<the model token>'

# The forge token, as a basic-auth Secret: the kubelet mounts it into the Pod for the seed, and the
# same Secret serves the city's own git commands (see the City below).
kubectl -n example create secret generic forge-basic-auth \
  --type=kubernetes.io/basic-auth \
  --from-literal=username=oauth2 --from-literal=password='<the forge token>'
```

If the model is served by a custom endpoint instead of GitHub's, the provider reads
`COPILOT_PROVIDER_BASE_URL` and `COPILOT_PROVIDER_API_KEY`; put those in a Secret and pass it the same way
(`envFrom`). Which one applies to your endpoint is a matter of the `copilot` program, not of the operator.

**Rotating a Secret** changes nothing in a Pod that runs: change it, then `kubectl -n example delete pod
example-city-0`.

**A limit of `gc`.** If the `city.toml` has an `[upstreams.x] api_key = "$VAR"`, `gc` copies the resolved key, as a
literal value, into the definition of every session Pod it creates. Whoever can read Pods in the namespace reads
the key. No workaround is known.

## 2. The city's repository

`city.toml` selects the provider, **declares it**, and, if sessions will run as Pods, says which Secrets to project
into them (see section 4):

```toml
[workspace]
provider = "copilot"

# Without this table the whole city stops launching sessions: gc refuses the configuration with
# "provider catalog is missing referenced providers", and the City stays Degraded (not open, with an error
# to report), Ready=False, with that sentence in status.lastError.
[providers.copilot]
base = "builtin:copilot"
```

## 3. The objects

```yaml
apiVersion: gascity.com/v1alpha1
kind: DoltCluster
metadata: {name: main, namespace: example}
spec: {}
---
apiVersion: gascity.com/v1alpha1
kind: City
metadata: {name: example-city, namespace: example}
spec:
  source:
    git:
      url: https://git.example.com/team/example-city.git
      ref: main
      credentialsSecretRef: {name: forge-basic-auth}      # the seed's clone
  supervisor:
    image: registry.example.com/gascity-city:dev           # the image of section 0
    env:
      # The model token, from the Secret, never from the operator.
      - name: COPILOT_GITHUB_TOKEN
        valueFrom: {secretKeyRef: {name: model-token, key: token}}
      # The forge token, from the same Secret the seed uses.
      - name: FORGE_TOKEN
        valueFrom: {secretKeyRef: {name: forge-basic-auth, key: password}}
      # git, configured by variables only (git 2.31 or newer): for this host, ask a helper that
      # prints the token. Every process of the supervisor, and every local session, inherits it.
      - {name: GIT_CONFIG_COUNT, value: "1"}
      - {name: GIT_CONFIG_KEY_0, value: "credential.https://git.example.com.helper"}
      - name: GIT_CONFIG_VALUE_0
        value: '!f() { echo username=oauth2; echo "password=$FORGE_TOKEN"; }; f'
```

`$FORGE_TOKEN` is not Kubernetes syntax (that is `$(VAR)`), so it reaches the variable unchanged and the shell
that git starts for the helper expands it from the environment.

With the default `sessions.provider: Hybrid` and no `remoteMatch`, every session, including the mayor, runs
inside the city Pod, with this environment. Nothing more is needed.

## 4. If sessions run as Pods (`sessions.provider: K8s`, or `Hybrid` with `remoteMatch`)

The Pods that `gc` creates for sessions do not inherit the supervisor's environment. The city's own
configuration says which Secrets to project into them: `[session.k8s] secret_env` and `secret_mounts`. **These
keys exist in `gc` `main` and not in v1.5.1.** Add to the repository's `city.toml`:

```toml
[session.k8s]
secret_env = [
  { name = "COPILOT_GITHUB_TOKEN", secret = "model-token",       key = "token"    },
  { name = "FORGE_TOKEN",          secret = "forge-basic-auth",  key = "password" },
  # git's own variables cannot be literals here: put them in a Secret you create (one key each).
  { name = "GIT_CONFIG_COUNT",     secret = "forge-git-config",  key = "count"    },
  { name = "GIT_CONFIG_KEY_0",     secret = "forge-git-config",  key = "key0"     },
  { name = "GIT_CONFIG_VALUE_0",   secret = "forge-git-config",  key = "value0"   },
]
```

Two traps, both in `gc`: a non-empty list **replaces** the defaults (a `GITHUB_TOKEN` taken from a Secret named
`git-credentials`, and a mount of a Secret named `claude-credentials`), and names that start with `GC_` or
`BEADS_` are refused. The operator does not write this file and does not check it: the city directory is the
source of truth for its own configuration.

Set the Pods' settings on the `City`:

```yaml
  sessions:
    provider: K8s
    k8s:
      image: registry.example.com/gascity-city:dev    # defaults to supervisor.image
      imagePullSecrets: [{name: registry-pull}]       # private registry; defaults to supervisor.imagePullSecrets
      resources:
        requests: {cpu: 250m, memory: 512Mi}
        limits:   {cpu: "2",  memory: 2Gi}
```

The operator also passes, by default, what Kubernetes does for these Pods: the city's volume on `/workspace` (what
a session writes there, the supervisor reads), the user of the supervisor's Pod, and the `City` as their owner (deleting
it removes them). Those need a `gc` that knows `GC_K8S_VOLUME_MOUNTS` and `GC_K8S_OWNER_REFERENCE`, which the `ville/main` branch of the fork knows for the first and nothing yet for
the second; with a `gc` that does not know them, they are ignored. The volume is `ReadWriteOnce` unless you say otherwise, so the Pods
must run on the supervisor's node (see "The city volume: access mode" in `docs/install.md`).

A session Pod that `copilot` starts without a token was seen to stop on the question "Do you trust the files in
this folder?" (running at 33 s, active at 56 s). Whether the question goes away with a token was not tried. After a few failed starts,
`gc` holds the starts of a named session for up to 30 minutes, without a log line; a session with a new name
starts at once. (With the `opencode` provider the agents are local processes of the supervisor's Pod unless they
use `session = "tmux"` and a `gc` that carries a fix not yet upstream: `docs/install.md`, section 8.)

## 5. Open it, and look

```sh
kubectl apply -f this-file.yaml
kubectl -n example wait --for=condition=Ready city/example-city --timeout=10m
kubectl -n example get city example-city -o yaml        # status: phase, conditions, gcVersion, lastError
                                                        # (a city that does not open says why, there and in Ready)
kubectl -n example logs example-city-0 -c gc            # the agent's and gc's log: where command output goes
```

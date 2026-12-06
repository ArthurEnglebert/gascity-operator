# A complete example: the `copilot` provider and an internal git forge

A team has a cluster, a city directory in a repository on an internal git forge (https), and the `copilot`
provider. Two credentials are involved and they are different:

- **the model token**, read by the provider's program;
- **the forge token**, read by `git`: to clone the city once (the seed), and later by the city's own tools
  (`gc` fetching packs, the agents pushing and pulling).

All names below are examples: `git.example.com`, `model-token`, `forge-basic-auth`. Nothing in the operator
fixes a name. This example was written from the code of `gc` and of the operator; it has not been run.

## 1. The Secrets, created by you

The operator never creates or reads them.

```sh
# The model token. COPILOT_GITHUB_TOKEN is the variable the copilot provider of gc reads for the
# GitHub-account bearer (internal/worker/builtin/profiles.go, UpstreamAuthTokenEnv).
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

## 2. The city's repository

`city.toml` selects the provider and, if sessions will run as Pods, says which Secrets to project into them
(see section 4):

```toml
[workspace]
provider = "copilot"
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
    image: registry.example.com/gascity-city:dev           # built from images/city/Dockerfile, see install.md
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
      resources:
        requests: {cpu: 250m, memory: 512Mi}
        limits:   {cpu: "2",  memory: 2Gi}
```

## 5. Open it, and look

```sh
kubectl apply -f this-file.yaml
kubectl -n example wait --for=condition=Ready city/example-city --timeout=10m
kubectl -n example get city example-city -o yaml        # status: phase, conditions, gcVersion, lastError
kubectl -n example logs example-city-0 -c gc            # the agent's and gc's log: where command output goes
```

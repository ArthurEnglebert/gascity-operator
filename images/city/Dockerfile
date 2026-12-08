# Reference image of a city: gc, bd, dolt, git, tmux and the small tools gc
# refuses to start without (jq, lsof, pgrep, flock), for the Pod that the
# operator creates for a City. Any image with the same programs will do; this
# one is the one the end-to-end script uses.
#
#   docker build -f images/city/Dockerfile --build-arg GC_REF=main \
#     -t registry.example.com/gascity-city:dev .
#
# GC_REF is the version of gc: a tag or a branch of the gc repository. There is
# no default on purpose: the version is the user's decision (see
# docs/install.md for what each version can and cannot do with this operator).
#
# HARNESS_NPM_PACKAGE (empty by default) installs a coding agent's command line
# with npm, so that the sessions of the city have a model provider to launch.
# It is a package with its version, for instance (the versions are yours):
#
#   --build-arg HARNESS_NPM_PACKAGE=@github/copilot@<version>
#   --build-arg HARNESS_NPM_PACKAGE=opencode-ai@<version>
#
# Left empty, nothing of node or npm is in the image: a city with no such
# program in its image starts and opens, and then cannot run a session (see
# docs/install.md). The nodejs and npm of the distribution are installed only
# when the argument is set; a harness that needs a newer node than Ubuntu's
# needs an image of your own.
#
# Built once with kaniko (amd64), with HARNESS_NPM_PACKAGE set, for the run of
# hack/e2e.sh; not with docker itself, and not without the argument. The versions and checksums of bd below
# are those pinned by gc's own CI (.github/scripts/install-bd-archive.sh); the
# Dolt binary is taken from the official image of the Dolt version that
# DoltCluster runs.

ARG GO_VERSION=1.27.4
ARG DOLT_VERSION=2.6.0

FROM golang:${GO_VERSION}-bookworm AS gc-builder
ARG GC_REF
ARG GC_REPO=https://github.com/gastownhall/gascity.git
RUN test -n "${GC_REF}" || { echo "set --build-arg GC_REF=<tag or branch of gc>" >&2; exit 1; }
ENV CGO_ENABLED=0
RUN git clone --depth 1 --branch "${GC_REF}" "${GC_REPO}" /src/gascity
WORKDIR /src/gascity
RUN go build -trimpath -ldflags="-s -w" -o /out/gc ./cmd/gc

FROM dolthub/dolt:${DOLT_VERSION} AS dolt

FROM ubuntu:24.04
ARG TARGETARCH=amd64
ARG BD_VERSION=v1.3.4
ARG BD_SHA256_AMD64=175c26904bde3ff9168d2282ff6b56f17b17f60c22fa5acb3dacc9fb3465303a
ARG BD_SHA256_ARM64=f4ee6eb3ec79bb2d7eb9d717c73efbcb6fa763cc70f726b4d055b72afdd68ad5
ARG KUBECTL_VERSION=v1.35.2
ARG HARNESS_NPM_PACKAGE=

RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl git tmux jq lsof procps util-linux \
 && rm -rf /var/lib/apt/lists/*

# bd, from the release archive, checked against the pinned checksum.
RUN set -eu; \
    case "${TARGETARCH}" in amd64) sha="${BD_SHA256_AMD64}" ;; arm64) sha="${BD_SHA256_ARM64}" ;; *) echo "unsupported arch ${TARGETARCH}" >&2; exit 1 ;; esac; \
    archive="beads_${BD_VERSION#v}_linux_${TARGETARCH}.tar.gz"; \
    curl -fsSL --retry 3 -o "/tmp/${archive}" "https://github.com/gastownhall/beads/releases/download/${BD_VERSION}/${archive}"; \
    echo "${sha}  /tmp/${archive}" | sha256sum --check --strict; \
    tar -xzf "/tmp/${archive}" -C /usr/local/bin bd; \
    rm -f "/tmp/${archive}"; \
    BD_DISABLE_METRICS=1 bd --version

# kubectl: `gc attach` uses it when sessions run as Pods.
RUN set -eu; \
    curl -fsSL -o /usr/local/bin/kubectl "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${TARGETARCH}/kubectl"; \
    echo "$(curl -fsSL "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${TARGETARCH}/kubectl.sha256")  /usr/local/bin/kubectl" | sha256sum --check --strict; \
    chmod 0755 /usr/local/bin/kubectl

COPY --from=dolt /usr/local/bin/dolt /usr/local/bin/dolt
COPY --from=gc-builder /out/gc /usr/local/bin/gc
RUN gc version && dolt version && git --version && tmux -V && jq --version && command -v lsof pgrep flock

# The harness, only when asked for. npm installs it under /usr/local, as root,
# before the image switches to its unprivileged user.
RUN set -eu; \
    if [ -n "${HARNESS_NPM_PACKAGE}" ]; then \
      apt-get update; \
      apt-get install -y --no-install-recommends nodejs npm; \
      rm -rf /var/lib/apt/lists/*; \
      npm install --global --no-fund --no-audit "${HARNESS_NPM_PACKAGE}"; \
      npm cache clean --force; \
    fi

# The user's home directory is /gc/home, which is where the operator puts HOME
# (on the city volume). gc refuses to start its own supervisor when HOME differs
# from the home directory of the passwd entry; with this entry the check never
# fires. An image of your own needs the same: see docs/install.md.
# The home of the image's user must exist in the image: the supervisor Pod gets
# HOME=/gc/home from the operator (its volume), but session Pods do not have that
# volume and gc leaves HOME to the image there. gc writes its launch script under
# $HOME, and prepares a Claude configuration under /home/gcagent whatever the user.
RUN groupadd --gid 10001 gascity \
 && useradd --uid 10001 --gid 10001 --home-dir /home/gascity --create-home --shell /bin/bash gascity \
 && ln -s /home/gascity /home/gcagent
# The user is numeric, on purpose: with runAsNonRoot (the operator's default
# Pod security context) the kubelet cannot tell that a named user is not root,
# and refuses the container ("image has non-numeric user"). Keep the number
# when you derive an image, and see podSecurityContext if you change it.
USER 10001:10001
WORKDIR /gc

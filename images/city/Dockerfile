# Reference image of a city: gc, bd, dolt, git and tmux, for the Pod that the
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
# This file was written without access to docker: it has not been built by its
# author. The versions and checksums of bd below are those pinned by gc's own
# CI (.github/scripts/install-bd-archive.sh); the Dolt binary is taken from the
# official image of the Dolt version that DoltCluster runs.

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

RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl git tmux \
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
RUN gc version && dolt version && git --version && tmux -V

# The user's home directory is /gc/home, which is where the operator puts HOME
# (on the city volume). gc refuses to start its own supervisor when HOME differs
# from the home directory of the passwd entry; with this entry the check never
# fires. An image of your own needs the same: see docs/install.md.
RUN groupadd --gid 10001 gascity \
 && useradd --uid 10001 --gid 10001 --home-dir /gc/home --no-create-home --shell /bin/bash gascity
USER 10001:10001
WORKDIR /gc

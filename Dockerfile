# The operator image: the manager, and the city agent that an init container
# copies into every city Pod. Both are static binaries (CGO_ENABLED=0), so they
# run on distroless here and in any city image whatever its libc.
#
#   docker build -t registry.example.com/gascity-operator:dev .
#
# This file was written without access to docker: it has not been built by its
# author. The base images are pinned by tag; pin them by digest for a release.

ARG GO_VERSION=1.27.4
FROM golang:${GO_VERSION}-bookworm AS build
ENV CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/manager ./cmd/manager \
 && go build -trimpath -ldflags="-s -w" -o /out/city-agent ./cmd/city-agent

FROM gcr.io/distroless/static:nonroot
COPY --from=build /out/manager /manager
# The init container of a city Pod runs `/city-agent install <dest>`.
COPY --from=build /out/city-agent /city-agent
USER 65532:65532
ENTRYPOINT ["/manager"]

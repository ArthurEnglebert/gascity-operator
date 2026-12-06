# Every target is a plain shell command. The reference build host used to write
# this repository has no `make`, so each command was run by hand; nothing here
# depends on make features beyond variables and phony targets.

CONTROLLER_RUNTIME_VERSION ?= v0.23.3
CONTROLLER_GEN_VERSION     ?= v0.20.0
ENVTEST_BRANCH             ?= release-0.23
ENVTEST_K8S_VERSION        ?= 1.35.x

CONTROLLER_GEN = go run sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)
SETUP_ENVTEST  = go run sigs.k8s.io/controller-runtime/tools/setup-envtest@$(ENVTEST_BRANCH)

.PHONY: build generate manifests fmt vet test envtest-path install-yaml

build:
	go build ./...

generate:
	$(CONTROLLER_GEN) object:headerFile=hack/boilerplate.go.txt paths=./api/...

manifests:
	$(CONTROLLER_GEN) crd rbac:roleName=gascity-operator-role paths=./api/... paths=./internal/controller/... output:crd:artifacts:config=config/crd/bases output:rbac:artifacts:config=config/rbac

fmt:
	gofmt -l .

vet:
	go vet ./...

envtest-path:
	@$(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) -p path

test:
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" go test ./...

# One renderer only: the same program renders the file and is used by the test
# that checks it is up to date.
install-yaml:
	go run ./hack/render config/default > dist/install.yaml

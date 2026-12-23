# Setting SHELL to bash allows bash commands to be executed by recipes. 
# This is a requirement for 'setup-envtest.sh' in the test target. 
# Options are set to exit when a recipe line exits non-zero or a piped command fails. 
SHELL = /usr/bin/env bash -o pipefail 
.SHELLFLAGS = -ec 
CURPATH=$(PWD)
TARGET_DIR=$(CURPATH)/build/_output
BIN_DIR=$(CURPATH)/bin
KUBECONFIG?=$(HOME)/.kube/config
export OPERATOR_EXEC?=kubectl

BUILD_GOPATH=$(TARGET_DIR):$(TARGET_DIR)/vendor:$(CURPATH)/cmd
IMAGE_BUILDER?=docker
IMAGE_BUILD_OPTS?=
DOCKERFILE?=Dockerfile
DOCKERFILE_CONFIG_DAEMON?=Dockerfile.sriov-network-config-daemon
DOCKERFILE_WEBHOOK?=Dockerfile.webhook

CRD_BASES=./config/crd/bases
# External DRA CRDs are copied from the module version selected by go.mod.
DRA_MODULE=github.com/k8snetworkplumbingwg/dra-driver-sriov
DRA_CRDS=./deployment/sriov-network-operator-chart/crds/sriovnetwork.k8snetworkplumbingwg.io_deviceattributes.yaml \
	./deployment/sriov-network-operator-chart/crds/sriovnetwork.k8snetworkplumbingwg.io_sriovresourcepolicies.yaml
DRA_TEST_CRDS=$(addprefix ./test/util/crds/,$(notdir $(DRA_CRDS)))

MODULE_NAME          ?= $(shell head -n1 go.mod | sed 's|module.*/||')
GIT_HEAD_COMMIT      ?= $(shell git rev-parse --short HEAD)
VERSION              ?= $(or $(shell git describe --abbrev=0 --tags 2>/dev/null),$(GIT_HEAD_COMMIT))
GIT_REMOTE           ?= origin

# The config daemon and webhook images append -config-daemon and -webhook to this name.
CONTAINER_REPOSITORY ?= ghcr.io/clastix/$(MODULE_NAME)
CHART_REPOSITORY     ?= oci://ghcr.io/clastix/charts
CHART_NAME           = $(MODULE_NAME)-chart
CHART_OUTPUT_DIR     = $(TARGET_DIR)/chart
export NAMESPACE?=sriov-network-operator
export WATCH_NAMESPACE?=sriov-network-operator
export HOME?=$(PWD)
export GOPATH?=$(shell go env GOPATH)
export GO111MODULE=on
PKGS=$(shell go list ./... | grep -v -E '/vendor/|/test|/examples')
TESTPKGS?=./...

# go source files, ignore vendor directory
SRC = $(shell find . -type f -name '*.go' -not -path "./vendor/*")

ifneq ($(origin CHANNELS), undefined)
BUNDLE_CHANNELS := --channels=$(CHANNELS)
endif
ifneq ($(origin DEFAULT_CHANNEL), undefined)
BUNDLE_DEFAULT_CHANNEL := --default-channel=$(DEFAULT_CHANNEL)
endif
BUNDLE_METADATA_OPTS ?= $(BUNDLE_CHANNELS) $(BUNDLE_DEFAULT_CHANNEL)

# Produce CRDs that work back to Kubernetes 1.11 (no version conversion)
CRD_OPTIONS ?= "crd:crdVersions={v1}"

HELM = $(BIN_DIR)/helm
HELM_VERSION ?= v4.1.1
YQ = $(BIN_DIR)/yq
GOLANGCI_LINT = $(BIN_DIR)/golangci-lint
# golangci-lint version should be updated periodically
# we keep it fixed to avoid it from unexpectedly failing on the project
# in case of a version bump
GOLANGCI_LINT_VER = v2.7.2

.PHONY: all build clean gendeepcopy test test-e2e test-e2e-k8s run fmt sync-manifests test-e2e-conformance manifests update-codegen

all: generate lint build

build: manager _build-sriov-network-config-daemon _build-webhook _build-sriov-network-operator-config-cleanup

_build-%:
	WHAT=$* hack/build-go.sh

clean:
	@rm -rf $(TARGET_DIR)
	@rm -rf $(BIN_DIR)

##@ Release

.PHONY: image
image: ## Build the three container images for VERSION without pushing.
	$(IMAGE_BUILDER) build --build-arg VERSION_OVERRIDE=$(VERSION) -f $(DOCKERFILE) -t $(CONTAINER_REPOSITORY):$(VERSION) $(IMAGE_BUILD_OPTS) $(CURPATH)
	$(IMAGE_BUILDER) build --build-arg VERSION_OVERRIDE=$(VERSION) -f $(DOCKERFILE_CONFIG_DAEMON) -t $(CONTAINER_REPOSITORY)-config-daemon:$(VERSION) $(IMAGE_BUILD_OPTS) $(CURPATH)
	$(IMAGE_BUILDER) build --build-arg VERSION_OVERRIDE=$(VERSION) -f $(DOCKERFILE_WEBHOOK) -t $(CONTAINER_REPOSITORY)-webhook:$(VERSION) $(IMAGE_BUILD_OPTS) $(CURPATH)

.PHONY: push
push: image ## Build and push the three container images for VERSION.
	$(IMAGE_BUILDER) push $(CONTAINER_REPOSITORY):$(VERSION)
	$(IMAGE_BUILDER) push $(CONTAINER_REPOSITORY)-config-daemon:$(VERSION)
	$(IMAGE_BUILDER) push $(CONTAINER_REPOSITORY)-webhook:$(VERSION)

.PHONY: chart-package
chart-package: $(HELM) $(YQ) ## Package the Helm Chart for VERSION from a temporary copy of its sources.
	mkdir -p $(CHART_OUTPUT_DIR)
	staging=$$(mktemp -d) && \
	cp -r deployment/$(CHART_NAME) $$staging/ && \
	YQ=$(YQ) VERSION=$(VERSION) CONTAINER_REPOSITORY=$(CONTAINER_REPOSITORY) hack/release/chart-update.sh $$staging/$(CHART_NAME) && \
	$(HELM) package $$staging/$(CHART_NAME) --destination $(CHART_OUTPUT_DIR)

.PHONY: chart
chart: chart-package ## Package and push the Helm Chart for VERSION.
	$(HELM) push $(CHART_OUTPUT_DIR)/$(CHART_NAME)-$(patsubst v%,%,$(VERSION)).tgz $(CHART_REPOSITORY)

.PHONY: release
release: release-check ## Lint, test, push images and chart for VERSION, then push the VERSION tag (make release VERSION=v0.1.0-rc1).
	$(MAKE) lint test-pkg test-cmd test-api test-controllers
	$(MAKE) release-check
	$(MAKE) push
	$(MAKE) chart
	$(MAKE) release-tag

.PHONY: release-check
release-check: ## Check VERSION is set and valid, the tree is clean and the tag is not on the remote.
	@if [[ "$(origin VERSION)" != "command line" && "$(origin VERSION)" != "environment" ]]; then echo "Set VERSION, e.g. make release VERSION=v0.1.0-rc1" >&2; exit 1; fi
	@if [[ ! "$(VERSION)" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.]+)?$$ ]]; then echo "Invalid VERSION: $(VERSION)" >&2; exit 1; fi
	@if [[ -n "$$(git status --porcelain)" ]]; then echo "Working tree is not clean" >&2; exit 1; fi
	@remote_tag=$$(git ls-remote --tags $(GIT_REMOTE) refs/tags/$(VERSION)) || { echo "Cannot read tags from $(GIT_REMOTE)" >&2; exit 1; }; \
	if [[ -n "$$remote_tag" ]]; then echo "Tag $(VERSION) already exists on $(GIT_REMOTE)" >&2; exit 1; fi
	@if git rev-parse -q --verify "refs/tags/$(VERSION)" >/dev/null && [[ "$$(git rev-parse "$(VERSION)^{commit}")" != "$$(git rev-parse HEAD)" ]]; then echo "Local tag $(VERSION) does not point at HEAD" >&2; exit 1; fi

.PHONY: release-tag
release-tag: release-check ## Create the VERSION tag on HEAD if missing and push it.
	git rev-parse -q --verify "refs/tags/$(VERSION)" >/dev/null || git tag -a $(VERSION) -m "Release $(VERSION)"
	git push $(GIT_REMOTE) $(VERSION)

# Run tests
test: generate lint manifests envtest
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use --bin-dir=/tmp -p path)" HOME="$(shell pwd)" go test -coverprofile cover.out -v ${TESTPKGS}

# Build manager binary
manager: generate _build-manager

# Run against the configured Kubernetes cluster in ~/.kube/config
run: skopeo install
	hack/run-locally.sh

# Install CRDs into a cluster
install: manifests
	kubectl apply -f $(CRD_BASES) $(addprefix -f ,$(DRA_CRDS))

# Uninstall CRDs from a cluster
uninstall: manifests
	kubectl delete --ignore-not-found -f $(CRD_BASES) $(addprefix -f ,$(DRA_CRDS))

# Generate manifests e.g. CRD, RBAC etc.
manifests: controller-gen sync-dra-crds
	$(CONTROLLER_GEN) $(CRD_OPTIONS) webhook paths="./..." output:crd:artifacts:config=$(CRD_BASES)
	cp ./config/crd/bases/* ./deployment/sriov-network-operator-chart/crds/

.PHONY: sync-dra-crds
sync-dra-crds:
	go mod download $(DRA_MODULE)
	dra_module_dir=$$(go list -m -f '{{.Dir}}' $(DRA_MODULE)); \
	for crd in $(notdir $(DRA_CRDS)); do \
		cp "$$dra_module_dir/deployments/helm/dra-driver-sriov/templates/$$crd" "./deployment/sriov-network-operator-chart/crds/$$crd"; \
		cp "$$dra_module_dir/deployments/helm/dra-driver-sriov/templates/$$crd" "./test/util/crds/$$crd"; \
	done

check-manifests: manifests
	@git diff --exit-code -- config deployment/sriov-network-operator-chart/crds $(DRA_TEST_CRDS) || { \
		echo "Manifests are out of date. Please run 'make manifests' and commit your changes"; \
		exit 1; \
	}

sync-manifests-%: manifests
	@mkdir -p manifests/$*
	sed '2{/---/d}' $(CRD_BASES)/sriovnetwork.clastix.io_sriovibnetworks.yaml | awk 'NF' > manifests/$*/sriov-network-operator-sriovibnetworks_crd.yaml
	sed '2{/---/d}' $(CRD_BASES)/sriovnetwork.clastix.io_sriovnetworknodepolicies.yaml | awk 'NF' > manifests/$*/sriov-network-operator-sriovnetworknodepolicy.crd.yaml
	sed '2{/---/d}' $(CRD_BASES)/sriovnetwork.clastix.io_sriovnetworknodestates.yaml | awk 'NF' > manifests/$*/sriov-network-operator-sriovnetworknodestate.crd.yaml
	sed '2{/---/d}' $(CRD_BASES)/sriovnetwork.clastix.io_sriovoperatorconfigs.yaml | awk 'NF' > manifests/$*/sriov-network-operator-sriovoperatorconfig.crd.yaml
	sed '2{/---/d}' $(CRD_BASES)/sriovnetwork.clastix.io_sriovnetworks.yaml | awk 'NF' > manifests/$*/sriov-network-operator-sriovnetwork.crd.yaml
	sed '2{/---/d}' $(CRD_BASES)/sriovnetwork.clastix.io_ovsnetworks.yaml | awk 'NF' > manifests/$*/sriov-network-operator-ovsnetwork.yaml
	@echo ""
	@echo "*************************************************************************************************************************************************"
	@echo "* Please manually update the sriov-network-operator.v4.7.0.clusterserviceversion.yaml and image-references files in the manifests/$* directory *"
	@echo "*************************************************************************************************************************************************"
	@echo ""


# Run go fmt against code

fmt: ## Go fmt your code
	CONTAINER_CMD=$(IMAGE_BUILDER) hack/go-fmt.sh .

# Run go fmt against code
fmt-code:
	go fmt ./...

# Generate code
generate: controller-gen
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" applyconfiguration:headerFile="hack/boilerplate.go.txt" paths="./..."

mock-generate: gomock
	go generate ./...

CONTROLLER_GEN = $(BIN_DIR)/controller-gen
controller-gen: ## Download controller-gen locally if necessary.
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen@v0.22.0)

ENVTEST = $(BIN_DIR)/setup-envtest
envtest: ## Download envtest-setup locally if necessary.
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25)

GOMOCK = $(shell pwd)/bin/mockgen
gomock:
	$(call go-install-tool,$(GOMOCK),go.uber.org/mock/mockgen@v0.6.0)

GINKGO = $(BIN_DIR)/ginkgo
ginkgo:
	$(call go-install-tool,$(GINKGO),github.com/onsi/ginkgo/v2/ginkgo)

# go-install-tool will 'go install' any package $2 and install it to $1.
define go-install-tool
@[ -f $(1) ] || { \
set -e ;\
echo "Downloading $(2)" ;\
GOBIN=$(BIN_DIR) go install $(2) ;\
}
endef

skopeo:
	if ! which skopeo; then if [ -z ${SKIP_VAR_SET} ]; then if [ -f /etc/redhat-release ]; then dnf -y install skopeo; elif [ -f /etc/lsb-release ]; then sudo apt-get -y update; sudo apt-get -y install skopeo; fi; fi; fi

fakechroot:
	if ! which fakechroot; then if [ -f /etc/redhat-release ]; then dnf -y install fakechroot; elif [ -f /etc/lsb-release ]; then sudo apt-get -y update; sudo apt-get -y install fakechroot; fi; fi

.PHONY: helm
helm: $(HELM) ## Download helm locally if necessary.
$(HELM):
	$(call go-install-tool,$(HELM),helm.sh/helm/v4/cmd/helm@$(HELM_VERSION))

deploy-setup: export ADMISSION_CONTROLLERS_ENABLED?=false
deploy-setup: skopeo install
	hack/deploy-setup.sh $(NAMESPACE)

deploy-setup-k8s: export NAMESPACE=sriov-network-operator
deploy-setup-k8s: export CNI_BIN_PATH=/opt/cni/bin
deploy-setup-k8s: export OPERATOR_EXEC=kubectl
deploy-setup-k8s: deploy-setup

test-e2e-conformance: ginkgo
	SUITE=./test/conformance ./hack/run-e2e-conformance.sh

test-e2e-conformance-virtual-k8s-cluster-ci: ginkgo
	./hack/run-e2e-conformance-virtual-cluster.sh

test-e2e-conformance-virtual-k8s-cluster: ginkgo
	SKIP_DELETE=TRUE ./hack/run-e2e-conformance-virtual-cluster.sh

redeploy-operator-virtual-cluster:
	./hack/virtual-cluster-redeploy.sh

test-e2e-validation-only: ginkgo
	SUITE=./test/validation ./hack/run-e2e-conformance.sh	

test-e2e: generate manifests skopeo envtest
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use --bin-dir=/tmp -p path)"; source hack/env.sh; HOME="$(shell pwd)" go test ./test/e2e/... -timeout 60m -coverprofile cover.out -v

test-e2e-k8s: export NAMESPACE=sriov-network-operator
test-e2e-k8s: test-e2e

test-bindata-scripts: fakechroot
	fakechroot ./test/scripts/kargs_test.sh

test-%: generate manifests envtest
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use --bin-dir=/tmp -p path)" HOME="$(shell pwd)" go test `go list ./$*/... | grep -v "/mock" | grep -v "/pkg/client"` -coverprofile cover-$*.out -coverpkg ./... -v

GOCOVMERGE = $(BIN_DIR)/gocovmerge
gocovmerge: ## Download gocovmerge locally if necessary.
	$(call go-install-tool,$(GOCOVMERGE),github.com/shabbyrobe/gocovmerge/cmd/gocovmerge@latest)

GCOV2LCOV = $(BIN_DIR)/gcov2lcov
gcov2lcov:
	$(call go-install-tool,$(GCOV2LCOV),github.com/jandelgado/gcov2lcov@v1.0.5)

merge-test-coverage: gocovmerge gcov2lcov
	$(GOCOVMERGE) cover-*.out > cover.out
	$(GCOV2LCOV) -infile cover.out -outfile lcov.out

deploy-wait:
	hack/deploy-wait.sh

undeploy: uninstall
	@hack/undeploy.sh $(NAMESPACE)

undeploy-k8s: export NAMESPACE=sriov-network-operator
undeploy-k8s: export OPERATOR_EXEC=kubectl
undeploy-k8s: undeploy

deps-update:
	go mod tidy

check-deps: deps-update
	@set +e; git diff --quiet HEAD go.sum go.mod; \
	if [ $$? -eq 1 ]; \
	then echo -e "\ngo modules are out of date. Please commit after running 'make deps-update' command\n"; \
	exit 1; fi

$(GOLANGCI_LINT): ; $(info installing golangci-lint...)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VER))

.PHONY: lint
lint: | $(GOLANGCI_LINT) ; $(info  running golangci-lint...) @ ## Run golangci-lint
	$(GOLANGCI_LINT) run --timeout=10m

$(BIN_DIR):
	@mkdir -p $(BIN_DIR)

YQ_VERSION=v4.50.1
$(YQ): | $(BIN_DIR); $(info installing yq)
	@curl -fsSL -o $(YQ) https://github.com/mikefarah/yq/releases/download/$(YQ_VERSION)/yq_linux_amd64 && chmod +x $(YQ)

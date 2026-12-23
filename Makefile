# VERSION defines the project version for the bundle.
# Update this value when you upgrade the version of your project.
# To re-generate a bundle for another specific version without changing the standard setup, you can:
# - use the VERSION as arg of the bundle target (e.g make bundle VERSION=0.0.2)
# - use environment variables to overwrite this value (e.g export VERSION=0.0.2)
VERSION ?= 0.0.1

# PREV_VERSION defines the previous version that this release replaces
# Leave empty for first releases to avoid invalid upgrade edges
PREV_VERSION ?=

# NAMESPACE defines the namespace for the operator
NAMESPACE ?= file-restore

# CHANNELS define the bundle channels used in the bundle.
# Add a new line here if you would like to change its default config. (E.g CHANNELS = "candidate,fast,stable")
# To re-generate a bundle for other specific channels without changing the standard setup, you can:
# - use the CHANNELS as arg of the bundle target (e.g make bundle CHANNELS=candidate,fast,stable)
# - use environment variables to overwrite this value (e.g export CHANNELS="candidate,fast,stable")
ifneq ($(origin CHANNELS), undefined)
BUNDLE_CHANNELS := --channels=$(CHANNELS)
endif

# DEFAULT_CHANNEL defines the default channel used in the bundle.
# Add a new line here if you would like to change its default config. (E.g DEFAULT_CHANNEL = "stable")
# To re-generate a bundle for any other default channel without changing the default setup, you can:
# - use the DEFAULT_CHANNEL as arg of the bundle target (e.g make bundle DEFAULT_CHANNEL=stable)
# - use environment variables to overwrite this value (e.g export DEFAULT_CHANNEL="stable")
ifneq ($(origin DEFAULT_CHANNEL), undefined)
BUNDLE_DEFAULT_CHANNEL := --default-channel=$(DEFAULT_CHANNEL)
endif
BUNDLE_METADATA_OPTS ?= $(BUNDLE_CHANNELS) $(BUNDLE_DEFAULT_CHANNEL)

# IMAGE_TAG_BASE defines the docker.io namespace and part of the image name for remote images.
# This variable is used to construct full image tags for bundle and catalog images.
#
# For example, running 'make bundle-build bundle-push catalog-build catalog-push' will build and push both
# kubevirt.io/vm-file-restore-operator-bundle:$VERSION and kubevirt.io/vm-file-restore-operator-catalog:$VERSION.
IMAGE_TAG_BASE ?= kubevirt.io/vm-file-restore-operator

# BUNDLE_IMG defines the image:tag used for the bundle.
# You can use it as an arg. (E.g make bundle-build BUNDLE_IMG=<some-registry>/<project-name-bundle>:<tag>)
BUNDLE_IMG ?= $(IMAGE_TAG_BASE)-bundle:v$(VERSION)

# BUNDLE_GEN_FLAGS are the flags passed to the operator-sdk generate bundle command
BUNDLE_GEN_FLAGS ?= -q --overwrite --version $(VERSION) $(BUNDLE_METADATA_OPTS)

# USE_IMAGE_DIGESTS defines if images are resolved via tags or digests
# You can enable this value if you would like to use SHA Based Digests
# To enable set flag to true
USE_IMAGE_DIGESTS ?= false
ifeq ($(USE_IMAGE_DIGESTS), true)
	BUNDLE_GEN_FLAGS += --use-image-digests
endif

# Set the Operator SDK version to use. By default, what is installed on the system is used.
# This is useful for CI or a project to utilize a specific version of the operator-sdk toolkit.
OPERATOR_SDK_VERSION ?= v1.42.2

# Image URL to use all building/pushing image targets
# Default to KubeVirt registry; override with IMG= for local development
IMAGE_REGISTRY ?= quay.io
REGISTRY_NAMESPACE ?= kubevirt
TAG ?= latest
IMG ?= $(IMAGE_REGISTRY)/$(REGISTRY_NAMESPACE)/vm-file-restore-operator:$(TAG)

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker
# Extra flags for $(CONTAINER_TOOL) push (e.g. --tls-verify=false for kubevirtci localhost registry when using podman).
CONTAINER_PUSH_FLAGS ?=

# GOOS and GOARCH define the target OS and architecture for builds.
# Can be overridden via environment variables (e.g., GOARCH=arm64 make docker-build)
GOOS ?= linux
GOARCH ?= amd64

# Buildah-specific variables for multi-arch builds
BUILDAH_PLATFORM_FLAG ?= --platform $(GOOS)/$(GOARCH)
BUILDAH_TLS_VERIFY ?= true
# Extract base image name without tag from IMG
BUILDAH_IMG_BASE := $(shell echo $(IMG) | sed 's/:[^:/]*$$//')
# Architecture-specific image tag to avoid overwriting images with different archs
BUILDAH_ARCH_IMAGE ?= $(BUILDAH_IMG_BASE):$(GOARCH)
# Local manifest name
BUILDAH_MANIFEST_LOCAL ?= $(BUILDAH_IMG_BASE):local

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./api/...;./cmd/...;./internal/..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./api/...;./cmd/...;./internal/..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest test-scripts ## Run unit and guest-helper tests (requires a container engine).
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test $$(go list ./... | grep -v /e2e | grep -v /cmd | grep -v /api/v1alpha1 | grep -v /test/utils) -coverprofile cover.out

# E2E tests use kubevirtci for ephemeral KubeVirt clusters
# See: https://github.com/kubevirt/kubevirtci

.PHONY: cluster-up
cluster-up: ## Bring up kubevirtci development cluster
	./hack/cluster-up.sh

.PHONY: cluster-down
cluster-down: ## Tear down kubevirtci development cluster
	./hack/cluster-down.sh

.PHONY: cluster-kubeconfig
cluster-kubeconfig: ## Print kubeconfig export command for kubevirtci cluster
	@test -d ./kubevirtci || { echo "Error: kubevirtci not found. Run 'make cluster-up' first." >&2; exit 1; }
	@echo "export KUBECONFIG=$$(source ./hack/config.sh && ./kubevirtci/cluster-up/kubeconfig.sh)"

.PHONY: cluster-image-env
cluster-image-env: ## Print PUSH_IMG/IMG exports from kubevirtci registry ports
	@bash -c 'source ./hack/kubevirtci-image-env.sh && echo "export PUSH_IMG=$$PUSH_IMG" && echo "export IMG=$$IMG"'

.PHONY: cluster-sync
cluster-sync: ## Deploy the operator to kubevirtci cluster
	./cluster/sync.sh

.PHONY: cluster-functest
cluster-functest: ## Bring up kubevirtci, deploy operator, and run e2e tests
	./hack/test-e2e.sh

.PHONY: test-e2e
test-e2e: manifests generate fmt vet ## Run e2e tests (requires kubevirtci cluster running)
	@echo "Running e2e tests against kubevirtci cluster..."
	@echo "NOTE: Ensure kubevirtci cluster is running with 'make cluster-up'"
	@test -n '$(E2E_TEST_CMD)' || { echo "Error: E2E_TEST_CMD is empty. Unset it to use the default or set it to the e2e test command." >&2; exit 1; }
	$(E2E_TEST_CMD)

E2E_TIMEOUT ?= 90m
E2E_TEST_CMD ?= go test ./test/e2e/ -v -ginkgo.v -timeout=$(E2E_TIMEOUT)

##@ Script Tests

CONTAINER_ENGINE ?= $(CONTAINER_TOOL)
# mcr.microsoft.com/powershell is deprecated; the .NET SDK image is the
# recommended replacement and includes pwsh.
# https://learn.microsoft.com/en-us/powershell/scripting/install/powershell-in-docker
PWSH_IMAGE ?= mcr.microsoft.com/dotnet/sdk:9.0
PESTER_VERSION ?= 5.7.1
BATS_IMAGE ?= docker.io/bats/bats:1.13.0
# :Z relabels for SELinux; use empty value on Docker Desktop (macOS/Windows)
VOLUME_OPTS ?= :Z

.PHONY: test-scripts
test-scripts: test-scripts-windows test-scripts-linux ## Run guest-helper script tests

.PHONY: test-scripts-windows
test-scripts-windows: ## Run Pester tests for Windows guest helper (containerized)
	$(CONTAINER_ENGINE) run --rm \
		-v $(shell pwd):/workspace$(VOLUME_OPTS) \
		-w /workspace \
		$(PWSH_IMAGE) \
		pwsh -NoProfile -Command " \
			Install-Module Pester -RequiredVersion $(PESTER_VERSION) -Force -SkipPublisherCheck -Scope CurrentUser; \
			Invoke-Pester -Path 'guest-helpers/windows/test/' -Output Detailed -CI"

.PHONY: test-scripts-linux
test-scripts-linux: ## Run BATS tests for Linux guest helper (containerized)
	$(CONTAINER_ENGINE) run --rm \
		-v $(shell pwd):/workspace$(VOLUME_OPTS) \
		-w /workspace \
		$(BATS_IMAGE) \
		guest-helpers/linux/test/filerestore.bats

.PHONY: shellcheck
shellcheck: ## Run shellcheck on guest helper scripts
	shellcheck guest-helpers/linux/filerestore.sh guest-helpers/linux/setup.sh

##@ Linting

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	$(GOLANGCI_LINT) run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	$(GOLANGCI_LINT) run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
	$(GOLANGCI_LINT) config verify

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build --platform=$(GOOS)/$(GOARCH) -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push $(CONTAINER_PUSH_FLAGS) ${IMG}

.PHONY: buildah-image
buildah-image: ## Build the image with the manager using buildah.
	buildah build $(BUILDAH_PLATFORM_FLAG) -t $(BUILDAH_ARCH_IMAGE) -f Dockerfile .

.PHONY: buildah-manifest
buildah-manifest: buildah-image ## Create a manifest for multi-arch image using buildah.
	@buildah manifest exists $(BUILDAH_MANIFEST_LOCAL) || \
		buildah manifest create $(BUILDAH_MANIFEST_LOCAL)
	buildah manifest add --arch $(GOARCH) $(BUILDAH_MANIFEST_LOCAL) containers-storage:$(BUILDAH_ARCH_IMAGE)

.PHONY: buildah-manifest-push
buildah-manifest-push: ## Push the manifest for the image using buildah.
	buildah manifest push --tls-verify=$(BUILDAH_TLS_VERIFY) --all $(BUILDAH_MANIFEST_LOCAL) docker://$(IMG)

.PHONY: buildah-manifest-clean
buildah-manifest-clean: ## Clean the manifest for the image using buildah.
	-buildah manifest rm $(BUILDAH_MANIFEST_LOCAL)

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# Dockerfile already includes --platform=$BUILDPLATFORM, so just copy it
	cp Dockerfile Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name vm-file-restore-operator-builder
	$(CONTAINER_TOOL) buildx use vm-file-restore-operator-builder
	- $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} -f Dockerfile.cross .
	- $(CONTAINER_TOOL) buildx rm vm-file-restore-operator-builder
	rm Dockerfile.cross

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default > dist/install.yaml

.PHONY: csv-generator
csv-generator: csv-assets ## Build csv-generator binary locally (assets are go:embedded, so must be fresh first)
	go build -o bin/csv-generator ./tools/csv-generator/

.PHONY: csv-assets
csv-assets: manifests ## Prepare CRD assets for csv-generator
	mkdir -p tools/csv-generator/assets
	cp config/crd/bases/filerestore.kubevirt.io_filerestoreoperators.yaml \
	   tools/csv-generator/assets/filerestore.kubevirt.io_filerestoreoperators.yaml
	cp config/crd/bases/filerestore.kubevirt.io_virtualmachinefilerestores.yaml \
	   tools/csv-generator/assets/filerestore.kubevirt.io_virtualmachinefilerestores.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && $(KUSTOMIZE) edit set image controller=${IMG}
	$(KUSTOMIZE) build config/default | $(KUBECTL) apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	$(KUSTOMIZE) build config/default | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)/golangci-lint

## Tool Versions
KUSTOMIZE_VERSION ?= v5.6.0
CONTROLLER_TOOLS_VERSION ?= v0.18.0
#ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell go list -m -f "{{ .Version }}" sigs.k8s.io/controller-runtime | awk -F'[v.]' '{printf "release-%d.%d", $$2, $$3}')
#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell go list -m -f "{{ .Version }}" k8s.io/api | awk -F'[v.]' '{printf "1.%d", $$3}')
GOLANGCI_LINT_VERSION ?= v2.16.0

.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@$(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path || { \
		echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION)."; \
		exit 1; \
	}

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT):
	mkdir -p "$(dir $@)"
	GOTOOLCHAIN=$$(go env GOVERSION) GOBIN="$(abspath $(dir $@))" go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f $(1) || true ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
} ;\
ln -sf $(1)-$(3) $(1)
endef

.PHONY: operator-sdk
OPERATOR_SDK ?= $(LOCALBIN)/operator-sdk
operator-sdk: ## Download operator-sdk locally if necessary.
ifeq (,$(wildcard $(OPERATOR_SDK)))
ifeq (, $(shell which operator-sdk 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPERATOR_SDK)) ;\
	curl -sSLo $(OPERATOR_SDK) https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION)/operator-sdk_$(GOOS)_$(GOARCH) ;\
	chmod +x $(OPERATOR_SDK) ;\
	}
else
OPERATOR_SDK = $(shell which operator-sdk)
endif
endif

.PHONY: bundle
bundle: manifests kustomize csv-generator csv-assets ## Generate bundle manifests using csv-generator
	mkdir -p bundle/manifests
	./bin/csv-generator \
		--csv-version=$(VERSION) \
		--replaces-csv-version=$(PREV_VERSION) \
		--namespace=$(NAMESPACE) \
		--operator-image=$(IMG) \
		--operator-version=$(VERSION) \
		--dump-crds \
		--dump-network-policies > bundle/manifests/vm-file-restore-operator.v$(VERSION).yaml

.PHONY: bundle-build
bundle-build: ## Build the bundle image.
	$(CONTAINER_TOOL) build -f bundle.Dockerfile -t $(BUNDLE_IMG) .

.PHONY: bundle-push
bundle-push: ## Push the bundle image.
	$(MAKE) docker-push IMG=$(BUNDLE_IMG)

.PHONY: opm
OPM = $(LOCALBIN)/opm
opm: ## Download opm locally if necessary.
ifeq (,$(wildcard $(OPM)))
ifeq (,$(shell which opm 2>/dev/null))
	@{ \
	set -e ;\
	mkdir -p $(dir $(OPM)) ;\
	curl -sSLo $(OPM) https://github.com/operator-framework/operator-registry/releases/download/v1.55.0/$(GOOS)-$(GOARCH)-opm ;\
	chmod +x $(OPM) ;\
	}
else
OPM = $(shell which opm)
endif
endif

# A comma-separated list of bundle images (e.g. make catalog-build BUNDLE_IMGS=example.com/operator-bundle:v0.1.0,example.com/operator-bundle:v0.2.0).
# These images MUST exist in a registry and be pull-able.
BUNDLE_IMGS ?= $(BUNDLE_IMG)

# The image tag given to the resulting catalog image (e.g. make catalog-build CATALOG_IMG=example.com/operator-catalog:v0.2.0).
CATALOG_IMG ?= $(IMAGE_TAG_BASE)-catalog:v$(VERSION)

# Set CATALOG_BASE_IMG to an existing catalog image tag to add $BUNDLE_IMGS to that image.
ifneq ($(origin CATALOG_BASE_IMG), undefined)
FROM_INDEX_OPT := --from-index $(CATALOG_BASE_IMG)
endif

# Build a catalog image by adding bundle images to an empty catalog using the operator package manager tool, 'opm'.
# This recipe invokes 'opm' in 'semver' bundle add mode. For more information on add modes, see:
# https://github.com/operator-framework/community-operators/blob/7f1438c/docs/packaging-operator.md#updating-your-existing-operator
.PHONY: catalog-build
catalog-build: opm ## Build a catalog image.
	$(OPM) index add --container-tool $(CONTAINER_TOOL) --mode semver --tag $(CATALOG_IMG) --bundles $(BUNDLE_IMGS) $(FROM_INDEX_OPT)

# Push the catalog image.
.PHONY: catalog-push
catalog-push: ## Push a catalog image.
	$(MAKE) docker-push IMG=$(CATALOG_IMG)

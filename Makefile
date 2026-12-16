# EKS Node Monitoring Agent - Open Source Build System
# This Makefile provides a one-stop shop for building, testing, and deploying
# the EKS Node Monitoring Agent without internal dependencies.
#
# Usage:
#   make help              - Show available targets
#   make build             - Build Go code
#   make docker-build      - Build Docker image
#   make helm-lint         - Lint Helm chart
#   make deploy            - Deploy to current cluster

# =============================================================================
# Configuration Variables
# =============================================================================

# Docker registry configuration
# Set IMAGE_REGISTRY to push to a custom registry (e.g., ghcr.io/aws, your-account.dkr.ecr.region.amazonaws.com)
IMAGE_REGISTRY ?=
IMAGE_REPOSITORY ?= eks-node-monitoring-agent
IMAGE_TAG ?= latest

# Docker build arguments
GOBUILDARGS ?=

# Build identity (stamped into the binary via -ldflags -X).
# VERSION resolves from the first available source:
#   1. the chart's nodeAgent.image.tag (the canonical released version, and the
#      same value the release pipeline uses to tag the image) — works in build
#      environments without git metadata (e.g. Brazil),
#   2. git describe for local/OSS checkouts,
#   3. "build" as a final fallback.
CHART_VALUES    := charts/eks-node-monitoring-agent/values.yaml
CHART_IMAGE_TAG := $(shell yq '.nodeAgent.image.tag' $(CHART_VALUES) 2>/dev/null)
VERSION    ?= $(if $(CHART_IMAGE_TAG),$(CHART_IMAGE_TAG),$(shell git describe --tags --always --dirty 2>/dev/null || echo build))
GIT_COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)

# Multi-arch build platforms
DOCKER_PLATFORMS ?= linux/amd64,linux/arm64

# Container-based testing configuration.
# CONTAINER_TOOL selects the container runtime (docker, finch, podman, nerdctl).
# GO_VERSION is read from go.mod so the test container matches the module's Go
# version. TEST_BASE_IMAGE is what the test image builds FROM; TEST_IMAGE is the
# locally built image the unit tests run in, tagged by Go version so a go.mod
# bump naturally triggers a rebuild.
CONTAINER_TOOL  ?= docker
GO_VERSION      ?= $(shell awk '/^go [0-9]/{print $$2; exit}' go.mod)
TEST_BASE_IMAGE ?= golang:$(GO_VERSION)
TEST_IMAGE      ?= eks-node-monitoring-agent-test:go$(GO_VERSION)

# Go module-download settings forwarded from the host into the test container,
# so the container resolves modules the same way the host does (for example
# GOPROXY=direct on networks where proxy.golang.org is unreachable). Each value
# is taken from the environment or make command line if set, otherwise from the
# host's `go env` (when Go is installed); unset or empty values are not passed.
TEST_GO_ENV_VARS ?= GOPROXY GOSUMDB GONOSUMDB GOPRIVATE GONOPROXY GOFLAGS
host_go_env       = $(or $($(1)),$(shell go env $(1) 2>/dev/null))
TEST_GO_ENV_ARGS  = $(foreach v,$(TEST_GO_ENV_VARS),$(if $(call host_go_env,$(v)),-e '$(v)=$(call host_go_env,$(v))'))

# Compute IMAGE_URI based on whether registry is set
ifdef IMAGE_REGISTRY
    IMAGE_URI ?= $(IMAGE_REGISTRY)/$(IMAGE_REPOSITORY):$(IMAGE_TAG)
else
    IMAGE_URI ?= $(IMAGE_REPOSITORY):$(IMAGE_TAG)
endif

# Helm chart configuration
CHART_DIR ?= charts/eks-node-monitoring-agent
CHART_OUTPUT_DIR ?= build/charts
NAMESPACE ?= kube-system

# Additional helm flags (user can override)
HELM_EXTRA_FLAGS ?=

# Helm flags for template rendering and deployment
HELM_FLAGS := --namespace $(NAMESPACE) \
              --include-crds \
              $(HELM_EXTRA_FLAGS)

# Build output directory for compiled binaries.
# Respects GOBIN if set (e.g., by a CI/CD build system), otherwise defaults
# to the local bin/ directory.
ifdef GOBIN
OUTPUT_BIN := $(GOBIN)
else
OUTPUT_BIN := bin
endif

# Tool versions
CONTROLLER_GEN_VERSION ?= v0.16.5
HELM_VERSION ?= v3.17.2

# Go environment
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

CONTROLLER_GEN ?= $(GOBIN)/controller-gen
HELM ?= $(GOBIN)/helm

# =============================================================================
# Help Target
# =============================================================================

.PHONY: help
help: ## Show this help message
	@echo "EKS Node Monitoring Agent - Available Targets"
	@echo ""
	@echo "Development:"
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | grep -E '(build|test|generate|fmt|vet|lint|clean)' | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-20s %s\n", $$1, $$2}'
	@echo ""
	@echo "Helm Operations:"
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | grep -E '(helm-)' | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-20s %s\n", $$1, $$2}'
	@echo ""
	@echo "Docker Operations:"
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | grep -E '(docker-)' | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-20s %s\n", $$1, $$2}'
	@echo ""
	@echo "Deployment:"
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | grep -E '(deploy|install-crds|render-chart)' | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-20s %s\n", $$1, $$2}'
	@echo ""
	@echo "Configuration Variables:"
	@echo "  IMAGE_REGISTRY      Docker registry URL (default: empty, local only)"
	@echo "  IMAGE_REPOSITORY    Image repository name (default: eks-node-monitoring-agent)"
	@echo "  IMAGE_TAG           Image tag (default: latest)"
	@echo "  GOBUILDARGS         Additional Go build arguments for Docker build"
	@echo "  DOCKER_PLATFORMS    Platforms for multi-arch build (default: linux/amd64,linux/arm64)"
	@echo "  CONTAINER_TOOL      Container runtime for test-in-container (default: docker; e.g. finch)"
	@echo "  GOPROXY, GOFLAGS    Go module settings forwarded into test-in-container (default: host go env)"
	@echo "  NAMESPACE           Kubernetes namespace (default: kube-system)"
	@echo "  HELM_EXTRA_FLAGS    Additional flags for helm commands"
	@echo ""
	@echo "Examples:"
	@echo "  make docker-build IMAGE_REGISTRY=your-account.dkr.ecr.us-west-2.amazonaws.com"
	@echo "  make docker-build IMAGE_REGISTRY=your-account.dkr.ecr.us-west-2.amazonaws.com IMAGE_TAG=v1.0.0"
	@echo "  make docker-build IMAGE_REGISTRY=your-account.dkr.ecr.us-west-2.amazonaws.com GOBUILDARGS='-race'"
	@echo "  make deploy HELM_EXTRA_FLAGS='--set nodeAgent.image.tag=v1.0.0'"
	@echo "  make test-in-container CONTAINER_TOOL=finch"
	@echo "  make test-image FORCE=1"

# =============================================================================
# Development Targets
# =============================================================================

_version_pkg := github.com/aws/eks-node-monitoring-agent/internal/version
LDFLAGS := -X $(_version_pkg).Version=$(VERSION) -X $(_version_pkg).GitCommit=$(GIT_COMMIT)

.PHONY: build
build: generate fmt vet ## Build Go code
	go build -ldflags "$(LDFLAGS)" -o $(OUTPUT_BIN)/eks-node-monitoring-agent ./cmd/eks-node-monitoring-agent
	go build -o $(OUTPUT_BIN)/chroot ./cmd/chroot

.PHONY: test
test: generate fmt vet covignore unit-test ## Run tests
	@echo "Running Helm chart validation..."
	$(MAKE) helm-lint

.PHONY: unit-test
unit-test: ## Run Go unit tests only (no codegen or helm lint; used by test-in-container)
	@echo "Running Go tests..."
	@# Only test packages that contain test files to avoid 'go: no such tool covdata'
	@# errors from coverage instrumentation on packages without tests.
	go test $$(go list ./... | while read pkg; do dir=$$(go list -f '{{.Dir}}' "$$pkg"); if ls "$$dir"/*_test.go >/dev/null 2>&1; then echo "$$pkg"; fi; done) -cover -covermode=atomic

.PHONY: test-image
test-image: ## Build the Linux unit-test image if missing (FORCE=1 to rebuild)
	@if [ "$(FORCE)" = "1" ] || ! $(CONTAINER_TOOL) image inspect $(TEST_IMAGE) >/dev/null 2>&1; then \
		echo "Building test image $(TEST_IMAGE) (from $(TEST_BASE_IMAGE))..."; \
		$(CONTAINER_TOOL) build $(if $(filter 1,$(FORCE)),--no-cache,) \
			--build-arg GO_VERSION=$(GO_VERSION) \
			-f hack/test.Dockerfile -t $(TEST_IMAGE) hack; \
	else \
		echo "Test image $(TEST_IMAGE) already present (run with FORCE=1 to rebuild)."; \
	fi

.PHONY: test-in-container
test-in-container: test-image ## Run lint (gofmt + go vet) and unit tests inside the Linux test image (CONTAINER_TOOL=docker|finch|podman)
	@# Runs lint and the unit tests on Linux so contributors on macOS (or any
	@# non-Linux host) can exercise the cgo/Linux-only build paths -- e.g. the
	@# NVIDIA DCGM monitor -- which neither compile nor vet on the host. The
	@# system build deps are baked into the test image (built once by test-image,
	@# reused thereafter). Named volumes cache the Go module and build caches.
	@echo "Running lint + unit tests in $(TEST_IMAGE) via $(CONTAINER_TOOL)..."
	$(CONTAINER_TOOL) run --rm \
		-v "$(CURDIR)":/workspace \
		-v nma-go-mod-cache:/go/pkg/mod \
		-v nma-go-build-cache:/root/.cache/go-build \
		$(TEST_GO_ENV_ARGS) \
		-w /workspace \
		$(TEST_IMAGE) \
		make lint unit-test

.PHONY: generate
generate: mod-tidy controller-gen generate-crds generate-reasons generate-docs helm-docs update-e2e-manifests ## Run all code generation

.PHONY: mod-tidy
mod-tidy: ## Tidy Go modules
	go mod tidy

.PHONY: generate-crds
generate-crds: controller-gen ## Generate CRD manifests
	$(CONTROLLER_GEN) crd object paths="./api/..." output:crd:artifacts:config=api/crds
	@# Copy CRD to Helm chart if it exists
	@if [ -d "$(CHART_DIR)/crds" ]; then \
		cp api/crds/eks.amazonaws.com_nodediagnostics.yaml $(CHART_DIR)/crds/; \
		echo "CRD copied to $(CHART_DIR)/crds/"; \
	fi

.PHONY: generate-reasons
generate-reasons: ## Generate reasons.go from YAML config
	go generate ./pkg/reasons/...

.PHONY: generate-docs
generate-docs: ## Generate AsciiDoc documentation from reasons YAML
	@mkdir -p docs
	go run ./tools/codegen-docs/... --config-path pkg/reasons/reasons.yaml > docs/node-health-issues.adoc
	@echo "Documentation generated to docs/node-health-issues.adoc"

.PHONY: fmt
fmt: ## Format Go code
	go fmt ./...

.PHONY: vet
vet: ## Run go vet
	go vet ./...

.PHONY: fmt-check
fmt-check: ## Check Go formatting without modifying files (fails if gofmt would change any)
	@out=$$(gofmt -l .); \
	if [ -n "$$out" ]; then \
		echo "The following files are not gofmt-ed:"; echo "$$out"; \
		echo "Run 'make fmt' to fix."; \
		exit 1; \
	fi
	@echo "gofmt: clean"

.PHONY: lint
lint: fmt-check vet ## Run non-mutating checks (gofmt check + go vet)

.PHONY: covignore
covignore: ## Regenerate .covignore from source annotations
	hack/gen-covignore.sh > .covignore

.PHONY: clean
clean: ## Clean build artifacts
	go clean ./...
	rm -rf build/
	rm -rf bin/

.PHONY: controller-gen
controller-gen: ## Install controller-gen if needed
	@if ! command -v $(CONTROLLER_GEN) >/dev/null 2>&1 || ! $(CONTROLLER_GEN) --version | grep -q "$(CONTROLLER_GEN_VERSION)"; then \
		echo "Installing controller-gen $(CONTROLLER_GEN_VERSION)..."; \
		go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION); \
	fi

.PHONY: helm-install
helm-install: ## Install helm if needed
	@if ! command -v $(HELM) >/dev/null 2>&1 || ! $(HELM) version --short | grep -q "$(HELM_VERSION)"; then \
		echo "Installing helm $(HELM_VERSION)..."; \
		go install helm.sh/helm/v3/cmd/helm@$(HELM_VERSION); \
	fi

# =============================================================================
# Helm Targets
# =============================================================================

.PHONY: helm-lint
helm-lint: helm-install ## Lint Helm chart for errors
	$(HELM) lint $(CHART_DIR)

.PHONY: helm-template
helm-template: helm-install ## Render Helm chart templates to stdout
	$(HELM) template eks-node-monitoring-agent $(CHART_DIR) $(HELM_FLAGS)

.PHONY: render-chart
render-chart: helm-template ## Alias for helm-template (backward compatibility)

.PHONY: helm-package
helm-package: helm-install ## Package Helm chart into .tgz archive
	$(MAKE) helm-lint
	mkdir -p $(CHART_OUTPUT_DIR)
	$(HELM) package $(CHART_DIR) --destination $(CHART_OUTPUT_DIR)
	@echo "Chart packaged to $(CHART_OUTPUT_DIR)/"

.PHONY: helm-docs
helm-docs: ## Generate Helm chart documentation (requires Docker)
	@if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then \
		hack/helm-docs.sh; \
	else \
		echo "Docker not available, skipping helm-docs generation"; \
	fi

# Legacy alias for helm-docs
.PHONY: generate-helm-docs
generate-helm-docs: helm-docs

# =============================================================================
# Docker Targets
# =============================================================================

.PHONY: docker-build
docker-build: ## Build and push multi-arch Docker image (requires IMAGE_REGISTRY)
	@if [ ! -f Dockerfile ]; then \
		echo "Error: Dockerfile not found in repository root"; \
		echo "Please ensure Dockerfile exists before building"; \
		exit 1; \
	fi
	@if [ -z "$(IMAGE_REGISTRY)" ]; then \
		echo "Error: IMAGE_REGISTRY is required (multi-arch images must be pushed to a registry)"; \
		echo "Usage: make docker-build IMAGE_REGISTRY=your-registry.com"; \
		exit 1; \
	fi
	@# Handle ECR authentication if registry looks like ECR
	@if echo "$(IMAGE_REGISTRY)" | grep -q "\.ecr\."; then \
		echo "Detected ECR registry, attempting authentication..."; \
		REGION=$$(echo "$(IMAGE_REGISTRY)" | sed -n 's/.*\.ecr\.\([^.]*\)\.amazonaws\.com.*/\1/p'); \
		aws ecr get-login-password --region $$REGION | docker login --username AWS --password-stdin $(IMAGE_REGISTRY) || \
			(echo "ECR login failed. Ensure AWS credentials are configured." && exit 1); \
		aws ecr describe-repositories --repository-names $(IMAGE_REPOSITORY) --region $$REGION >/dev/null 2>&1 || \
			aws ecr create-repository --repository-name $(IMAGE_REPOSITORY) --region $$REGION; \
	fi
	@echo "Building multi-arch Docker image: $(IMAGE_URI) ($(DOCKER_PLATFORMS))"
	docker buildx build \
		--platform $(DOCKER_PLATFORMS) \
		--push \
		--build-arg VERSION=$(VERSION) \
		--build-arg GIT_COMMIT=$(GIT_COMMIT) \
		$(if $(GOBUILDARGS),--build-arg GOBUILDARGS="$(GOBUILDARGS)") \
		-t $(IMAGE_URI) .


.PHONY: deploy
deploy: helm-install ## Deploy to current Kubernetes cluster
	@if ! command -v kubectl >/dev/null 2>&1; then \
		echo "Error: kubectl is not installed."; \
		echo "Install kubectl: https://kubernetes.io/docs/tasks/tools/"; \
		exit 1; \
	fi
	@echo "Deploying to namespace: $(NAMESPACE)"
	$(HELM) template eks-node-monitoring-agent $(CHART_DIR) $(HELM_FLAGS) | kubectl apply -f -
	@echo "Restarting daemonset to pick up changes..."
	kubectl rollout restart daemonset -n $(NAMESPACE) eks-node-monitoring-agent || true
	@echo "Deployment complete"

.PHONY: install-crds
install-crds: ## Install CRDs to current cluster
	@if ! command -v kubectl >/dev/null 2>&1; then \
		echo "Error: kubectl is not installed."; \
		echo "Install kubectl: https://kubernetes.io/docs/tasks/tools/"; \
		exit 1; \
	fi
	kubectl apply -f $(CHART_DIR)/crds/
	@echo "CRDs installed"

.PHONY: uninstall
uninstall: helm-install ## Remove deployment from current cluster
	@if ! command -v kubectl >/dev/null 2>&1; then \
		echo "Error: kubectl is not installed."; \
		exit 1; \
	fi
	$(HELM) template eks-node-monitoring-agent $(CHART_DIR) $(HELM_FLAGS) | kubectl delete -f - || true
	@echo "Deployment removed"

# =============================================================================
# E2E Test Targets
# =============================================================================

.PHONY: update-e2e-manifests
update-e2e-manifests: helm-install ## Generate e2e agent manifest template from Helm chart
	@echo "Generating e2e agent manifest template..."
	@# DCGM 4.8+ rejects `dcgmi test --inject` unless nv-hostengine runs with
	@# DCGM_ENABLE_INJECTION_APIS=1. The e2e NvidiaMonitor tests inject GPU faults,
	@# so enable it here only; the chart default leaves injection off.
	@$(HELM) template eks-node-monitoring-agent charts/eks-node-monitoring-agent \
		--namespace kube-system \
		--include-crds \
		--set 'dcgmAgent.env[0].name=DCGM_ENABLE_INJECTION_APIS' \
		--set-string 'dcgmAgent.env[0].value=1' | \
		sed 's|image: .*/eks/eks-node-monitoring-agent.*|image: {{ .Image }}|' > e2e/setup/manifests/agent.tpl.yaml
	@echo "Generated e2e/setup/manifests/agent.tpl.yaml"

.PHONY: build-e2e
build-e2e: ## Build e2e test binary
	@echo "Building e2e test binary..."
	@mkdir -p $(OUTPUT_BIN)
	go test -c -tags=e2e -o $(OUTPUT_BIN)/eks-node-monitoring-agent.test ./e2e/
	@echo "Built $(OUTPUT_BIN)/eks-node-monitoring-agent.test"

.PHONY: build-soak-controller
build-soak-controller: ## Build the soak test controller (see e2e/soak/README.md)
	go build -o $(OUTPUT_BIN)/soak-controller ./e2e/soak/cmd/soak-controller

.PHONY: e2e
e2e: update-e2e-manifests build-e2e ## Build and run e2e tests against the current cluster context
	$(OUTPUT_BIN)/eks-node-monitoring-agent.test --test.v --test.timeout 120m --install=true --image=$(IMAGE_URI) $(ARGS)

# =============================================================================
# Release Target
# =============================================================================

.PHONY: release
release: build test build-e2e helm-package ## Build, test, and package for release
	@echo "Release build completed successfully"
	@echo "Artifacts:"
	@echo "  - Helm chart: $(CHART_OUTPUT_DIR)/"
	@# Copy source charts to build for artifact publishing
	@mkdir -p build/charts-src
	@cp -R charts/ build/charts-src/

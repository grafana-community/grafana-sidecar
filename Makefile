include Toolchain.mk

.DEFAULT_GOAL := all

# Have bash builtins be available in recipes.
SHELL = /usr/bin/env bash -o pipefail
# Bash exits when a recipe line returns non-zero or a piped command fails.
.SHELLFLAGS = -ec

# Current version
VERSION ?= 0.1.0

# URLs for building/pushing image
REGISTRY ?= ghcr.io
REPOSITORY ?= grafana-community/grafana-sidecar
IMAGE ?= $(REGISTRY)/$(ORG)/$(IMAGE):v$(VERSION)

# Info logs
M = $(shell printf "\033[34;1m▶\033[0m")

# == Recipes ==

##@ General

.PHONY: all
all: test ## Default target

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-25s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: run
run: $(GOLANGCI_LINT) vet ## Run a controller from your host.
	$(info $(M) running $@)
	$(GOLANGCI_LINT) fmt ./...
	go run ./main.go --zap-devel

.PHONY: tidy
tidy: ## Run go mod tidy.
	$(info $(M) running $@)
	go mod tidy

.PHONY: vet
vet: ## Run go vet against code.
	$(info $(M) running $@)
	go vet ./...

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Run golangci-lint checks.
	$(info $(M) running $@)
	$(GOLANGCI_LINT) config verify
	$(GOLANGCI_LINT) fmt ./...
	$(GOLANGCI_LINT) run --allow-parallel-runners ./...

.PHONY: test
test: $(ENVTEST) vet golangci-lint ## Run all Go tests.
	$(info $(M) running $@)
	KUBEBUILDER_ASSETS="$(shell $(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(BIN) -p path)" go test ./... -coverprofile cover.out

.PHONY: test-short
test-short: ## Skips integration tests
	$(info $(M) running $@)
	go test ./... -short -coverprofile coverage.out

export KIND_CLUSTER_NAME ?= kind-grafana
.PHONY: start-kind
start-kind: $(KIND) $(HELM) ## Start kind cluster locally
	$(info $(M) running $@)
	@KIND=$(KIND) ./hack/start-kind.sh

.PHONY: ko-run
ko-run: $(KO) $(KIND) start-kind ## Start ./main.go inside kubernetes
	$(info $(M) running $@)
	KO_DOCKER_REPO=kind.local/$(REPOSITORY) $(KO) run ./main.go

# TODO
# .PHONY: gh-actions
# gh-actions: start-kind test ## Run all Github Actions

##@ Build

.PHONY: build
build: $(GOLANGCI_LINT) vet ## Build manager binary.
	$(info $(M) running $@)
	$(GOLANGCI_LINT) fmt ./...
	go build -o bin/manager main.go

export KUBECONFIG        ?= ${HOME}/.kube/kind-grafana-sidecar
.PHONY: ko-build
ko-build: $(KO) $(GOLANGCI_LINT) vet ## Build Docker image with KO
	$(info $(M) running $@)
	KO_DOCKER_REPO=ko.local/$(REPOSITORY) build --sbom=none --bare

# TODO
# .PHONY: prep-release
# prep-release: $(YQ) ## make prep-release VERSION=1.X.X
# 	$(info $(M) running $@)
# 	sed -i.bak 's/^VERSION ?= 1.*/VERSION ?= $(VERSION)/g' Makefile

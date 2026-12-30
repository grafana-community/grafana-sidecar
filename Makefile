# GoReleaser adds the platform to the tag of a local image.
IMAGE ?= ghcr.io/grafana-community/grafana-sidecar:dev-$(shell go env GOARCH)
# Without the SBOMs, Syft is not needed.
GORELEASER_FLAGS ?= --skip=sbom

.PHONY: all
all: lint test build

.PHONY: build
build: ## Build the binary.
	CGO_ENABLED=0 go build -trimpath -o bin/grafana-sidecar ./cmd/grafana-sidecar

.PHONY: test
test: ## Run the unit tests.
	go test -race ./...

.PHONY: lint
lint: ## Run the linters.
	golangci-lint run
	cd test/e2e && golangci-lint run

.PHONY: image
image: ## Build the container image with GoReleaser.
	goreleaser release --snapshot --clean $(GORELEASER_FLAGS)

.PHONY: 3rdpartylicenses
3rdpartylicenses: ## Collect the licenses of the dependencies.
	go run github.com/google/go-licenses/v2@v2.0.1 save ./cmd/grafana-sidecar --save_path=3rdpartylicenses

.PHONY: e2e
e2e: image ## Test the image with a real Kubernetes API server and Grafana.
	cd test/e2e && IMAGE=$(IMAGE) go test -count=1 -timeout 10m ./...

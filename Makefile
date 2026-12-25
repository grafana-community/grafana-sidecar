IMAGE ?= ghcr.io/grafana-community/grafana-sidecar:dev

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
image: ## Build the container image.
	docker build -t $(IMAGE) .

.PHONY: e2e
e2e: image ## Test the image with a real Kubernetes API server and Grafana.
	cd test/e2e && IMAGE=$(IMAGE) go test -count=1 -timeout 10m ./...

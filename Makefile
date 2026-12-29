.PHONY: help
help: ## Show this help message
	@echo "LeanProxy-MCP Makefile"
	@echo ""
	@echo "Usage: make <target>"
	@echo ""
	@echo "Targets:"
	@awk 'BEGIN {FS = ":.*?## "} /^[a-zA-Z_-]+:.*?## / {printf "  %-20s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: all
all: lint test build ## Run lint, test, and build

.PHONY: lint-install
lint-install: ## Install golangci-lint
	@echo "Installing golangci-lint $(GOLANGCI_VERSION)..."
	$(GO) install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)

.PHONY: lint
lint: lint-install ## Run linter
	@echo "Running lint..."
	@$(GOPATH)/bin/golangci-lint run ./... || (echo "Error: Run 'make lint-install' first" && exit 1)

.PHONY: tidy
tidy: ## Tidy go modules
	@echo "Tidying modules..."
	$(GO) mod tidy

.PHONY: test
test: ## Run tests
	@echo "Running tests..."
	$(GO) test -v -race -coverprofile=coverage.out ./...

.PHONY: test-coverage
test-coverage: test ## Run tests with coverage report
	@echo "Generating coverage report..."
	$(GO) tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report generated: coverage.html"

.PHONY: build
build: tidy ## Build the released platforms (macOS and Linux, amd64 and arm64) to dist/
	@echo "Building for all released platforms..."
	@mkdir -p $(DIST_DIR)
	GOOS=darwin GOARCH=amd64 VERSION=$(VERSION) COMMIT=$(COMMIT) BUILD_TIME=$(BUILD_TIME) $(GO) build -ldflags="$(LDFLAGS)" -trimpath -o $(DIST_DIR)/$(BINARY_NAME)-darwin-amd64 .
	GOOS=darwin GOARCH=arm64 VERSION=$(VERSION) COMMIT=$(COMMIT) BUILD_TIME=$(BUILD_TIME) $(GO) build -ldflags="$(LDFLAGS)" -trimpath -o $(DIST_DIR)/$(BINARY_NAME)-darwin-arm64 .
	GOOS=linux GOARCH=amd64 VERSION=$(VERSION) COMMIT=$(COMMIT) BUILD_TIME=$(BUILD_TIME) $(GO) build -ldflags="$(LDFLAGS)" -trimpath -o $(DIST_DIR)/$(BINARY_NAME)-linux-amd64 .
	GOOS=linux GOARCH=arm64 VERSION=$(VERSION) COMMIT=$(COMMIT) BUILD_TIME=$(BUILD_TIME) $(GO) build -ldflags="$(LDFLAGS)" -trimpath -o $(DIST_DIR)/$(BINARY_NAME)-linux-arm64 .
	@echo "Builds available in $(DIST_DIR)/"

.PHONY: build-windows
build-windows: tidy ## Cross-compile for Windows (not supported, not released, not tested)
	@echo "Building for windows/amd64 (unsupported)..."
	@mkdir -p $(DIST_DIR)
	GOOS=windows GOARCH=amd64 VERSION=$(VERSION) COMMIT=$(COMMIT) BUILD_TIME=$(BUILD_TIME) $(GO) build -ldflags="$(LDFLAGS)" -trimpath -o $(DIST_DIR)/$(BINARY_NAME)-windows-amd64.exe .

.PHONY: build-local
build-local: tidy ## Build for current platform only
	@echo "Building for $(shell go env GOOS)/$(shell go env GOARCH)..."
	@mkdir -p $(DIST_DIR)
	VERSION=$(VERSION) COMMIT=$(COMMIT) BUILD_TIME=$(BUILD_TIME) $(GO) build -ldflags="$(LDFLAGS)" -trimpath -o $(DIST_DIR)/$(BINARY_NAME) .

.PHONY: build-version
build-version: tidy ## Build with custom version (overrides git tag)
	@echo "Building version $(VERSION)..."
	@mkdir -p $(DIST_DIR)
	GOOS=darwin GOARCH=amd64 VERSION=$(VERSION) COMMIT=$(COMMIT) BUILD_TIME=$(BUILD_TIME) $(GO) build -ldflags="$(LDFLAGS)" -trimpath -o $(DIST_DIR)/$(BINARY_NAME)-darwin-amd64 .
	GOOS=darwin GOARCH=arm64 VERSION=$(VERSION) COMMIT=$(COMMIT) BUILD_TIME=$(BUILD_TIME) $(GO) build -ldflags="$(LDFLAGS)" -trimpath -o $(DIST_DIR)/$(BINARY_NAME)-darwin-arm64 .
	GOOS=linux GOARCH=amd64 VERSION=$(VERSION) COMMIT=$(COMMIT) BUILD_TIME=$(BUILD_TIME) $(GO) build -ldflags="$(LDFLAGS)" -trimpath -o $(DIST_DIR)/$(BINARY_NAME)-linux-amd64 .
	GOOS=linux GOARCH=arm64 VERSION=$(VERSION) COMMIT=$(COMMIT) BUILD_TIME=$(BUILD_TIME) $(GO) build -ldflags="$(LDFLAGS)" -trimpath -o $(DIST_DIR)/$(BINARY_NAME)-linux-arm64 .
	@echo "Version $(VERSION) builds available in $(DIST_DIR)/"

.PHONY: clean
clean: ## Remove build artifacts
	@echo "Cleaning..."
	@rm -rf $(DIST_DIR)
	@rm -f coverage.out coverage.html

.PHONY: install
install: tidy ## Build and install to GOPATH/bin
	@echo "Installing to $(GOPATH)/bin..."
	VERSION=$(VERSION) COMMIT=$(COMMIT) BUILD_TIME=$(BUILD_TIME) $(GO) install -ldflags="$(LDFLAGS)" -trimpath .

.PHONY: run
run: ## Run the application (ARGS='server run --help')
	@echo "Running..."
	$(GO) run . $(ARGS)

.PHONY: dev
dev: tidy ## Run with file watcher (requires entr)
	@echo "Watching for changes..."
	@find . -name "*.go" -not -path "./vendor/*" | entr -r $(GO) run .

.PHONY: test-e2e
test-e2e: ## Run E2E tests (requires built binary)
	@echo "Building binary for E2E tests..."
	$(GO) build -ldflags="$(LDFLAGS)" -trimpath -o $(BINARY_NAME) .
	@echo "Running E2E tests..."
	$(GO) test -v -timeout 10m ./tests/e2e/...

.PHONY: test-e2e-short
test-e2e-short: ## Run E2E tests (short mode, requires built binary)
	@echo "Building binary for E2E tests..."
	$(GO) build -ldflags="$(LDFLAGS)" -trimpath -o $(BINARY_NAME) .
	@echo "Running E2E tests (short mode)..."
	$(GO) test -v -short -timeout 2m ./tests/e2e/...

.PHONY: bench
bench: ## Run the tests/bench micro-benchmarks, capture into bench-results/
	@echo "Running token-economy benchmarks..."
	@mkdir -p bench-results
	$(GO) test -run=^$ -bench=. -benchmem -benchtime=3s -count=1 \
		./tests/bench/... | tee bench-results/bench-$(shell date +%Y%m%d-%H%M%S).txt
	@echo ""
	@echo "Results written to bench-results/"
	@ls -la bench-results/

.PHONY: test-codemode
test-codemode: ## Unit tests of the experimental code mode spike (#325), built with -tags codemode
	$(GO) vet -tags codemode ./...
	$(GO) test -race -count=1 -timeout 5m -tags codemode ./pkg/codemode/ ./pkg/mcp/

.PHONY: harness
harness: ## End-to-end benchmark + conformance harness through the real binary; writes bench-results/harness.md
	@mkdir -p bench-results
	$(GO) test -tags harness -count=1 -timeout 5m -v ./tests/harness/

.PHONY: bench-compare
bench-compare: ## Compare two bench result files (FILES=old.txt new.txt)
ifndef FILES
	$(error FILES=path/to/old.txt,path/to/new.txt is required)
endif
	@echo "Comparing benchmark files: $(FILES)"
	@command -v benchstat >/dev/null 2>&1 || $(GO) install golang.org/x/perf/cmd/benchstat@latest
	@$(GOPATH)/bin/benchstat $(FILES)

.PHONY: bench-snapshot
bench-snapshot: ## Refresh live MCP snapshot (requires reachable MCP servers)
	@echo "Querying live MCP servers (see tests/bench/fixtures/live-snapshot.yaml)..."
	$(GO) run ./tests/bench/live_snapshot \
		-config tests/bench/fixtures/live-snapshot.yaml \
		-out   tests/bench/fixtures/live-snapshot.json

.PHONY: test-all
test-all: lint test test-e2e ## Run lint, unit tests, and E2E tests

.PHONY: vet
vet: ## Run go vet
	$(GO) vet ./...

.PHONY: fmt
fmt: ## Format code
	$(GO) fmt ./...

.PHONY: mod
mod: ## Check module status
	$(GO) mod verify

.PHONY: deps
deps: ## Download dependencies
	$(GO) mod download

.PHONY: tag
tag: ## Tag with VERSION (VERSION=v1.0.0)
	@git tag -a $(VERSION) -m "Release $(VERSION)"
	@echo "Tagged: $(VERSION)"

.sbom-install:
	@which syft >/dev/null 2>&1 || $(GO) install github.com/anchore/syft/cmd/syft@latest
	@touch .sbom-install

.PHONY: sbom
sbom: .sbom-install build-local ## Generate SBOM
	@echo "Generating SBOM..."
	@syft packages -o cyclonedx-json=$(DIST_DIR)/sbom.json $(BINARY_NAME)
	@echo "SBOM generated: $(DIST_DIR)/sbom.json"

.PHONY: release
release: tag build-version ## Create a release: tag and build
	@echo "Release $(VERSION) created with binaries in $(DIST_DIR)/"

.PHONY: changelog
changelog: ## Generate changelog from git log
	@git log --oneline --pretty=format:"%h %s" $(shell git describe --tags --abbrev=0 2>/dev/null || echo HEAD)...HEAD

BINARY_NAME := leanproxy-mcp
DIST_DIR := dist
GO := go
GOLANGCI_VERSION := v2.1.6
GOPATH := $(shell go env GOPATH)

LATEST_TAG := $(shell git describe --tags --abbrev=0 2>/dev/null || echo "")
VERSION ?= $(LATEST_TAG)
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo "")
BUILD_TIME := $(shell date -u +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || echo "unknown")
LDFLAGS := -s -w -X github.com/mmornati/leanproxy-mcp/internal/version.Version=$(VERSION) -X github.com/mmornati/leanproxy-mcp/internal/version.Commit=$(COMMIT) -X github.com/mmornati/leanproxy-mcp/internal/version.BuildTime=$(BUILD_TIME)

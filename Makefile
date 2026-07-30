SHELL := /bin/bash
GO ?= go

BIN_DIR := bin
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X github.com/PrasanBora/llm-inference-gateway/internal/ingress.Version=$(VERSION)

.PHONY: help
help: ## Show this help
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'

.PHONY: build
build: ## Build the gateway and mock provider binaries
	@mkdir -p $(BIN_DIR)
	$(GO) build -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/gateway ./cmd/gateway
	$(GO) build -o $(BIN_DIR)/mockprovider ./cmd/mockprovider

.PHONY: run
run: ## Run the gateway against the local config
	$(GO) run -ldflags "$(LDFLAGS)" ./cmd/gateway -config config/gateway.yaml

.PHONY: run-mock
run-mock: ## Run the standalone mock provider on :9090
	$(GO) run ./cmd/mockprovider -addr :9090

.PHONY: test
test: ## Run the test suite with the race detector
	$(GO) test -race -count=1 ./...

.PHONY: cover
cover: ## Run tests and report coverage
	$(GO) test -race -count=1 -coverprofile=coverage.out ./...
	$(GO) tool cover -func=coverage.out | tail -1

.PHONY: fmt
fmt: ## Format all Go source
	$(GO) fmt ./...

.PHONY: vet
vet: ## Run go vet
	$(GO) vet ./...

.PHONY: lint
lint: ## Run golangci-lint (install: https://golangci-lint.run)
	@command -v golangci-lint >/dev/null 2>&1 || { \
		echo "golangci-lint not installed; skipping. See https://golangci-lint.run"; exit 0; }
	golangci-lint run ./...

.PHONY: tidy
tidy: ## Tidy and verify module dependencies
	$(GO) mod tidy
	$(GO) mod verify

.PHONY: check
check: fmt vet lint test ## Everything CI runs

.PHONY: leak-check
leak-check: ## Run streaming tests with goroutine-leak detection
	$(GO) test -race -count=1 -run 'Stream|Cancel' ./internal/... -v

.PHONY: up
up: ## Start the local dev environment (mock provider, Redis, OTel collector)
	docker compose -f deploy/docker-compose.yaml up --build

.PHONY: down
down: ## Stop the local dev environment
	docker compose -f deploy/docker-compose.yaml down -v

.PHONY: clean
clean: ## Remove build artifacts
	rm -rf $(BIN_DIR) coverage.out

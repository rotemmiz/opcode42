GO      ?= go
BIN_DIR := bin
DAEMON  := $(BIN_DIR)/opcoded

.PHONY: all build test lint tidy conformance release-snapshot clean help

all: build

build: ## Build the opcoded daemon into bin/opcoded
	$(GO) build -o $(DAEMON) ./cmd/opcoded

release-snapshot: ## Dry-run the release build (binaries + archives, no publish) — plan 13
	goreleaser release --snapshot --clean --skip=docker

test: ## Run unit tests
	$(GO) test ./...

lint: ## Run golangci-lint
	golangci-lint run

tidy: ## Tidy go.mod / go.sum
	$(GO) mod tidy

conformance: ## Verify the pinned V2 contract and operation ledger
	python3 -B conformance/rewrite/generate.py --check
	python3 -B conformance/rewrite/generate_session_write_schema.py --check

clean: ## Remove build artifacts
	rm -rf $(BIN_DIR)

help: ## List available targets
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}'

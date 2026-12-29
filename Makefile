# kruzer-agent-runtime: every check an agent or a person runs before a PR. CI runs the same.
GOLANGCI_LINT_VERSION := v2.15.0
GOLANGCI_LINT := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
IMAGE ?= kruzer-agent-runtime:dev
SANDBOX_IMAGE ?= kruzer-sandbox:dev

.DEFAULT_GOAL := help
.PHONY: help verify risk-check fmt-check vet lint test build run image sandbox-image sandbox-check db-check kube-check

help: ## Show the available targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F ':.*## ' '{printf "  %-14s %s\n", $$1, $$2}'

verify: fmt-check vet lint test ## The single verification command: format, vet, lint and tests

risk-check: ## Self-test of the risk tiers (.github/risk-tiers): fixed cases and full coverage
	@./scripts/risk-check.sh

fmt-check: ## Fail if any file is not gofmt-formatted
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "not formatted (run: gofmt -w .):"; echo "$$out"; exit 1; fi

vet: ## go vet
	go vet ./...

lint: ## golangci-lint (pinned version, checked by Go's checksum database)
	$(GOLANGCI_LINT) run ./...

test: ## Tests with the race detector
	go test -race ./...

build: ## Build the binary into bin/server
	CGO_ENABLED=0 go build -trimpath -o bin/server ./cmd/server

db-check: ## Tests of the record of runs against a real Postgres (needs Docker)
	@./scripts/db-check.sh

kube-check: ## Tests of the launcher against a real Kubernetes, k3s in a container (needs Docker)
	@./scripts/kube-check.sh

run: ## Run locally on :8080 and :8081 (needs DATABASE_URL, API_TOKEN, SANDBOX_IMAGE and LAUNCHER_KUBECONFIG)
	go run ./cmd/server

image: ## Build the container image
	docker build -t $(IMAGE) .

sandbox-image: ## Build the sandbox image, for this machine's architecture only
	docker build -f sandbox/Dockerfile -t $(SANDBOX_IMAGE) .

sandbox-check: ## Run the sandbox image against a fake runtime, model gateway, MCP server and GitHub
	SANDBOX_E2E_IMAGE=$(SANDBOX_IMAGE) go test -count=1 -v ./sandbox/e2e

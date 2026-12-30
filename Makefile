# Development tasks. `make check` runs the CI gates locally, in CI order.
# Small dev tools are pinned in tools.mod and run with `go tool -modfile=tools.mod`,
# so they never touch the server module's go.mod. golangci-lint is a binary
# (`make tools`), as its maintainers recommend.

SHELL := /bin/bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

GOLANGCI_LINT_VERSION := v2.15.0
GOBIN := $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)
# Prefer the pinned binary installed by `make tools`, else whatever is on PATH.
GOLANGCI_LINT ?= $(firstword $(wildcard $(GOBIN)/golangci-lint) golangci-lint)
TOOL := go tool -modfile=tools.mod
COVER_PROFILE := cover.out

.PHONY: help tools fmt fmt-check lint lint-version vet tidy-check test test-race \
	cover cover-check deadcode vuln library-check yaml-fmt yaml-check changelog-new hooks check

help: ## List the targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-14s %s\n", $$1, $$2}'

tools: ## Install the pinned golangci-lint binary and download the tools.mod tools
	curl -sSfL https://golangci-lint.run/install.sh | sh -s -- -b $(GOBIN) $(GOLANGCI_LINT_VERSION)
	go mod download -modfile=tools.mod

fmt: ## Format Go code (gofumpt + goimports) in place
	$(GOLANGCI_LINT) fmt ./...

fmt-check: ## Fail if any Go file is not formatted
	$(GOLANGCI_LINT) fmt --diff ./...

lint-version: ## Warn when the local golangci-lint is not the pinned version
	@v="$$($(GOLANGCI_LINT) version --short 2>/dev/null || true)"; \
	if [ "v$$v" != "$(GOLANGCI_LINT_VERSION)" ]; then \
		echo "warning: golangci-lint is '$$v', CI uses $(GOLANGCI_LINT_VERSION); run 'make tools'" >&2; \
	fi

lint: lint-version ## Run golangci-lint
	$(GOLANGCI_LINT) run ./...

vet: ## Run go vet
	go vet ./...

tidy-check: ## Fail if go.mod/go.sum or tools.mod/tools.sum are not tidy
	go mod tidy -diff
	go mod tidy -diff -modfile=tools.mod

test: ## Run the unit tests
	go test ./...

test-race: ## Run the unit tests with the race detector, in random order
	go test -race -shuffle=on ./...

cover: ## Run the tests with coverage into cover.out (as CI does)
	go test -race -shuffle=on -covermode=atomic -coverprofile=$(COVER_PROFILE) ./...

cover-check: cover ## Enforce the coverage thresholds in .testcoverage.yml
	$(TOOL) go-test-coverage --config .testcoverage.yml

deadcode: ## Report unreachable functions (advisory, never fails)
	-$(TOOL) deadcode ./...

vuln: ## Scan dependencies and the toolchain for known vulnerabilities
	$(TOOL) govulncheck ./...

library-check: ## Fail if our copy of go-imap is not its release plus our patch
	./internal/third_party/check.sh

yaml-fmt: ## Format every YAML file in place
	$(TOOL) yamlfmt .

yaml-check: ## Fail if any YAML file is not formatted
	$(TOOL) yamlfmt -lint .

changelog-new: ## Add a changelog fragment to .changes/unreleased (interactive)
	$(TOOL) changie new

hooks: ## Install the git hooks from lefthook.yml
	$(TOOL) lefthook install

check: fmt-check lint vet tidy-check library-check cover-check yaml-check vuln deadcode ## Run every CI gate in order
	@echo "make check: all gates passed"

SHELL := bash
.SHELLFLAGS := -e -o pipefail -c
.DEFAULT_GOAL := help
.NOTPARALLEL:
.SILENT: # use set -v to print commands executed
.ONESHELL:

ifndef VERBOSE
MAKEFLAGS += --no-print-directory
endif

# Go 1.22 test binaries crash on recent macOS (missing LC_UUID); use a newer toolchain locally.
export GOTOOLCHAIN ?= go1.25.0+auto
GO := $(shell which go)

MAIN ?= ./cmd/ergasterion
EXE ?= ./build/ergasterion

##@ Build

.PHONY: build
build: ## Build the binary into ./build
	mkdir -p ./build
	$(GO) build -o $(EXE) $(MAIN)

.PHONY: install
install: ## Install ergasterion into GOBIN
	$(GO) install $(MAIN)

##@ Test

.PHONY: test
test: ## Run tests
	$(GO) test ./...

.PHONY: check
check: ## Run go vet
	$(GO) vet ./...

.PHONY: format
format: ## Format code
	gofmt -w .

.PHONY: clean
clean: ## Remove build output
	rm -rf ./build

##@ Helpers

.PHONY: help
help: ## Display this help
	awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9\/-]+:.*?##/ { printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

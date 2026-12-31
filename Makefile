SHELL := /bin/bash
GO ?= go
BIN := bin/purser
# `sed 's/^v//'` is not cosmetic (PRSR-32). `git describe` returns the tag as
# written — `v0.14.0` — and that string is what /healthz would then report,
# while the image label carries the BARE `0.14.0` that metadata-action stamps.
# Switchyard compares the two with strict equality, so a "v" here is a permanent
# `claimed_not_confirmed` row. Stripping it locally keeps the form identical
# everywhere the version is produced, which is the only way that comparison
# stays honest.
VERSION ?= $(shell (git describe --tags --always --dirty 2>/dev/null || echo dev) | sed 's/^v//')
COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null)
LDFLAGS := -s -w \
	-X github.com/Einlanzerous/purser/internal/version.Version=$(VERSION) \
	-X github.com/Einlanzerous/purser/internal/version.Commit=$(COMMIT)
IMAGE ?= ghcr.io/einlanzerous/purser

.PHONY: all build run invite test test-db vet fmt tidy lint docker-build clean help

all: build

build: ## Build the static binary into bin/purser
	CGO_ENABLED=0 $(GO) build -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/purser

run: build ## Run the HTTP server
	$(BIN) serve

invite: build ## Run an invite (pass ARGS="--name … --email … --to …")
	$(BIN) invite $(ARGS)

test: ## Run unit tests (DB-backed tests skip unless PURSER_TEST_DATABASE_URL is set)
	$(GO) test -race ./...

test-db: ## Spin a throwaway Postgres 16 and run the full suite against it
	@docker rm -fv purser-test-pg >/dev/null 2>&1 || true
	@docker run -d --name purser-test-pg -e POSTGRES_PASSWORD=test -e POSTGRES_DB=purser_test \
		--mount type=tmpfs,destination=/var/lib/postgresql/data,tmpfs-size=1g \
		-p 55432:5432 postgres:16-alpine >/dev/null
	@echo "waiting for postgres..." && sleep 3
	@PURSER_TEST_DATABASE_URL="postgres://postgres:test@localhost:55432/purser_test?sslmode=disable" \
		$(GO) test -race ./... ; rc=$$? ; docker rm -fv purser-test-pg >/dev/null 2>&1 ; exit $$rc

vet: ## go vet
	$(GO) vet ./...

fmt: ## gofmt -w
	gofmt -w .

tidy: ## go mod tidy
	$(GO) mod tidy

lint: ## golangci-lint (falls back to go vet)
	@which golangci-lint >/dev/null 2>&1 && golangci-lint run || $(GO) vet ./...

docker-build: ## Build the production image
	docker build -f deploy/Dockerfile \
		--build-arg VERSION=$(VERSION) --build-arg GIT_SHA=$(COMMIT) \
		-t $(IMAGE):latest .

clean: ## Remove build artifacts
	rm -rf bin

help: ## List targets
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'

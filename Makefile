SHELL         := /bin/bash
COMPOSE       := docker compose -f deploy/docker-compose.yml
GO_TEST_FLAGS := -race -shuffle=on -count=1

# Load .env (if present) into the environment of every recipe.
ifneq (,$(wildcard .env))
include .env
export
endif

.DEFAULT_GOAL := help

.PHONY: help
help: ## List targets
	@awk 'BEGIN {FS = ":.*##"} /^[a-zA-Z0-9_-]+:.*##/ {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: up-deps
up-deps: ## Start Postgres and Redis (the API runs on the host: make run-api)
	$(COMPOSE) up -d --wait

# Waits until every Debezium streams: a change made before its replication slot
# exists is never captured, and the cache would keep the old count.
.PHONY: up-cdc
up-cdc: ## Start Debezium for the inventory cache (after make migrate)
	$(COMPOSE) --profile cdc up -d debezium $(if $(findstring hotel_shard1,$(SHARD_URLS)),debezium-shard1)
	@for _ in $$(seq 60); do \
	  n=$$($(COMPOSE) exec -T postgres psql -U hotel -d hotel -tAc "SELECT count(*) FROM pg_replication_slots WHERE active"); \
	  [ "$$n" -ge $(if $(findstring hotel_shard1,$(SHARD_URLS)),2,1) ] && { echo "Debezium is streaming"; exit 0; }; sleep 1; done; \
	  echo "Debezium isn't streaming after 60s: $(COMPOSE) logs debezium"; exit 1

.PHONY: up
up: up-deps ## Alias of up-deps

.PHONY: demo
demo: ## Two guests, one room: exactly one wins (needs make up-deps and make run-api)
	go run ./cmd/racer --n 2 --inventory 1

.PHONY: demo-storm
demo-storm: ## 500 guests, 10 rooms: exactly 10 win (needs make up-deps and make run-api)
	go run ./cmd/racer --n 500 --inventory 10

.PHONY: down
down: ## Stop the stack (keeps volumes)
	$(COMPOSE) --profile cdc down

.PHONY: logs
logs: ## Follow the stack's logs
	$(COMPOSE) logs -f

.PHONY: migrate
migrate: ## Migrate every shard ($$SHARD_URLS, or $$DATABASE_URL) and set up their id sequences
	go run ./cmd/api migrate up
	go run ./cmd/api shards init

.PHONY: run-api
run-api: ## Run the API with .env loaded
	go run ./cmd/api

.PHONY: build
build: ## Compile every package
	go build ./...

# testcontainers looks for Docker at /var/run/docker.sock, not at the active
# docker context (Colima, Docker Desktop, ...), so pass that on. The override is
# the socket's path inside the VM, which its clean-up container mounts.
.PHONY: test
test: ## All tests, including integration tests (needs Docker)
	DOCKER_HOST="$${DOCKER_HOST:-$$(docker context inspect --format '{{.Endpoints.docker.Host}}')}" \
	TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE="$${TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE:-/var/run/docker.sock}" \
	  go test $(GO_TEST_FLAGS) ./...

.PHONY: test-unit
test-unit: ## Unit tests only (integration tests skip under -short)
	go test -short $(GO_TEST_FLAGS) ./...

.PHONY: test-cdc
test-cdc: ## End to end: a slot change reaches the cache within 2s (needs make up-deps and make up-cdc)
	go test -tags cdc -count=1 -v ./internal/cache/cdccheck/

.PHONY: lint
lint: ## golangci-lint v2
	golangci-lint run ./...

.PHONY: tidy
tidy: ## go mod tidy, then fail if go.mod or go.sum changed
	go mod tidy
	git diff --exit-code go.mod go.sum

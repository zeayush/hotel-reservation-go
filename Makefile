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

.PHONY: up
up: ## Start the full stack: migrate, 3 API replicas, nginx on :8081
	$(COMPOSE) up -d --build --wait

.PHONY: up-deps
up-deps: ## Start Postgres and Redis only (the API runs on the host: make run-api)
	$(COMPOSE) up -d --wait postgres redis

API_REPLICAS := api-1 api-2 api-3

.PHONY: demo
demo: ## Two guests, one room, three replicas: exactly one wins (needs make up)
	go run ./cmd/racer --n 2 --inventory 1

.PHONY: demo-storm
demo-storm: ## 500 guests, 10 rooms: exactly 10 win (needs make up)
	go run ./cmd/racer --n 500 --inventory 10

# Restarts the replicas with the naive strategy, races, then restores them
# whatever the racer's result. The racer exits 1 when it finds the double
# booking, so this target "fails" when the demo works.
.PHONY: demo-naive
demo-naive: ## No protection: 50 guests, 1 room -> double bookings (needs make up)
	BOOKING_STRATEGY=naive ENABLE_DEV_ENDPOINTS=true $(COMPOSE) up -d --wait $(API_REPLICAS)
	@status=0; go run ./cmd/racer --n 50 --inventory 1 || status=$$?; \
	echo "→ restoring the replicas (BOOKING_STRATEGY=$${BOOKING_STRATEGY:-lock})"; \
	$(COMPOSE) up -d --wait $(API_REPLICAS); \
	if [ $$status -ne 0 ]; then echo "racer exit $$status: expected, the naive strategy double-books"; fi; \
	exit $$status

.PHONY: down
down: ## Stop the stack (keeps volumes)
	$(COMPOSE) down

.PHONY: logs
logs: ## Follow the stack's logs
	$(COMPOSE) logs -f

.PHONY: migrate
migrate: ## Apply migrations against $$DATABASE_URL
	go run ./cmd/api migrate up

.PHONY: run-api
run-api: ## Run the API with .env loaded
	go run ./cmd/api

.PHONY: build
build: ## Compile every package
	go build ./...

.PHONY: test
test: ## All tests, including integration tests (needs Docker)
	go test $(GO_TEST_FLAGS) ./...

.PHONY: test-unit
test-unit: ## Unit tests only (integration tests skip under -short)
	go test -short $(GO_TEST_FLAGS) ./...

.PHONY: lint
lint: ## golangci-lint v2
	golangci-lint run ./...

.PHONY: tidy
tidy: ## go mod tidy, then fail if go.mod or go.sum changed
	go mod tidy
	git diff --exit-code go.mod go.sum

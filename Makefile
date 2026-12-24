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
up: ## Start Postgres and Redis (the API runs on the host: make run-api)
	$(COMPOSE) up -d --wait postgres redis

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

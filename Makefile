SHELL := /bin/bash
COMPOSE := docker compose
SIM_COMPOSE := docker compose -f docker-compose.yml -f sim/docker-compose.sim.yml
GO_IMAGE := golang:1.26-alpine
GO_RUN := docker run --rm -v "$(CURDIR)":/src -v dof-gomod:/go/pkg/mod -w /src -e GOTOOLCHAIN=local $(GO_IMAGE)
PY := python3

.PHONY: help up down reset build logs ps test vet test-integration invariants status \
        sim-up sim-down scenarios preflight scenario deploy restore lint-history

help: ## Show targets
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-18s %s\n", $$1, $$2}'

# --- core application -------------------------------------------------------

up: ## Build and start the application, traffic and observability stack
	$(COMPOSE) up -d --build

down: ## Stop the stack (keeps data)
	$(COMPOSE) down

reset: ## Stop the stack and delete all data volumes
	$(COMPOSE) down -v

build: ## Build all images
	$(COMPOSE) build

logs: ## Tail application logs
	$(COMPOSE) logs -f --tail 50 gateway orders inventory payments fulfillment

ps: ## Show container status
	$(COMPOSE) ps

vet: ## go vet all packages
	$(GO_RUN) go vet ./...

test: ## Unit tests
	$(GO_RUN) go test ./libs/... ./services/... ./infra/...

test-integration: ## Integration tests against the running stack (make up first)
	docker run --rm --network dof_default \
		-v "$(CURDIR)":/src -v dof-gomod:/go/pkg/mod -v /var/run/docker.sock:/var/run/docker.sock \
		-w /src -e GOTOOLCHAIN=local \
		-e GATEWAY_URL=http://gateway:8080 -e PAYMENTS_URL=http://payments:8080 \
		-e ADMIN_DATABASE_URL="postgres://postgres:postgres@postgres:5432/dof?sslmode=disable" \
		$(GO_IMAGE) sh -c "apk add --no-cache docker-cli >/dev/null && go test -tags integration -count=1 -v ./tests/integration/"

invariants: ## Print business invariant violations (empty tables = healthy)
	$(COMPOSE) exec -T postgres psql -U postgres -d dof -f - < scripts/check_invariants.sql

status: ## Per-service request rate, 5xx ratio, p95 latency and active alerts
	$(PY) sim/status.py

# --- optional incident simulation layer -------------------------------------

sim-up: ## Start the stack with the Toxiproxy overlay in the data path
	$(SIM_COMPOSE) up -d --build

sim-down: ## Return to the plain stack (removes Toxiproxy)
	$(COMPOSE) up -d --remove-orphans

scenarios: ## List incident scenarios
	$(PY) sim/run.py --list

preflight: ## Check for stray port-8000 listeners, leftover processes and active alerts before a scenario
	$(PY) sim/preflight.py

scenario: ## Replay an incident scenario: make scenario NAME=<scenario>
	$(PY) sim/run.py $(NAME)

deploy: ## Deploy a commit to a service: make deploy SERVICE=orders SHA=<sha> [BY=name]
	$(PY) sim/deploy.py $(SERVICE) $(SHA) --by "$(or $(BY),$(USER))"

restore: ## Redeploy main to every service and clear all simulated conditions
	$(PY) sim/run.py --restore

lint-history: ## Check commit messages and source comments for giveaway wording
	$(PY) sim/lint_history.py

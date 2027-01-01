.PHONY: test test-integration test-ingestion-integration test-openapi-fuzz run run-query-dev build-single-binary docker-build-single-binary openapi-validate migrate-up migrate-status migrate-down-one migrate-audit migrate-audit-all migrate-reset-dev cutover-local seed-query-dev-credential seed-query-dev-target query-e2e-mysql-up query-e2e-mysql-down query-e2e-mysql-status argon2id-budget release-local-gates release-docker-gates release-readiness-gates

GOOSE := $(shell go env GOPATH)/bin/goose
GOOSE_DRIVER := mysql
GOOSE_MIGRATION_DIR := migrations

DELTASCOPE ?= $(shell for candidate in "$$(command -v deltascope 2>/dev/null)" ../DeltaScope/bin/deltascope; do [ -n "$$candidate" ] && [ -x "$$candidate" ] && "$$candidate" audit --help 2>/dev/null | grep -q -- '--migration-format' && { printf '%s' "$$candidate"; break; }; done)
DELTASCOPE_DIALECT ?= mysql
DELTASCOPE_TARGET_VERSION ?= 8.0.40
DELTASCOPE_PRESET ?= safety
DELTASCOPE_FAIL_ON ?= blocker
DELTASCOPE_FORMAT ?= markdown
DELTASCOPE_GIT_DIFF ?= $(or $(GIT_DIFF),origin/main...HEAD)
BUILD_VERSION ?= $(shell v=$$(sed -n 's/^var Version = "\([^"]*\)"/\1/p' internal/version/version.go); case "$$v" in v*) printf '%s' "$$v" ;; ?*) printf 'v%s' "$$v" ;; *) printf 'dev' ;; esac)

# Load .env if present
ifneq (,$(wildcard .env))
  include .env
  export
endif

# Strip parseTime/charset params from DATABASE_DSN for goose compatibility
GOOSE_DBSTRING := $(shell echo "$(DATABASE_DSN)" | sed 's/?parseTime=true&charset=utf8mb4//' | sed 's/?parseTime=true//' | sed 's/?charset=utf8mb4//')

test:
	go test ./...

test-integration: ## Run integration tests except the dedicated OpenAPI fuzz test (requires Docker): disposable MySQL, plus the PostgreSQL connection-factory gate, the T7-S2 binding-gate acceptance, the T7-S3/S4 governed-execution acceptance, the T9-B disclosure-preflight acceptance, and the T10-B cancel/remote-state evidence acceptance
	go test -tags=integration -count=1 -timeout 50m -v -run '^Test' -skip '^(TestOpenAPIFuzz|TestInvestigationLatencyFromLivePrometheus)$$' ./internal/integration
	go test -tags=integration -count=1 -v -run '^TestInvestigationLatencyFromLivePrometheus$$' ./internal/integration
	go test -tags=integration -count=1 -v -run '^TestPostgresPool' ./internal/service
	go test -tags=integration -count=1 -v -run '^TestPGBind' ./internal/service
	go test -tags=integration -count=1 -v -run '^TestPGExecute' ./internal/service
	go test -tags=integration -count=1 -v -run '^TestPGDisclosure' ./internal/service
	go test -tags=integration -count=1 -v -run '^TestPGCancel' ./internal/service

test-ingestion-integration: ## Run issue #83 ingestion confirmation tests against disposable MySQL (requires Docker)
	go test -tags=integration -count=1 -v -run '^TestIngestionConfirmation' ./internal/integration

test-openapi-fuzz: ## Run only the OpenAPI fuzz test against disposable MySQL server (requires Docker + schemathesis)
	go test -tags=integration -count=1 -v -run '^TestOpenAPIFuzz$$' ./internal/integration

openapi-validate: ## Validate internal/openapi/openapi.yaml
	go test ./internal/openapi -v -run TestOpenAPIYAMLIsValid

run:
	go run ./cmd/server

build-single-binary: ## Build a pure-Go single ControlHub binary embedding static Console SPA assets (requires CONSOLE_DIST=/abs/path/to/dist)
	@test -n "$(CONSOLE_DIST)" || { echo "Error: set CONSOLE_DIST=/abs/path/to/ControlHub-Frontend/dist"; exit 1; }
	@test -f "$(CONSOLE_DIST)/index.html" || { echo "Error: $(CONSOLE_DIST)/index.html not found"; exit 1; }
	@rm -rf internal/consoleassets/dist
	@cp -R "$(CONSOLE_DIST)" internal/consoleassets/dist
	@mkdir -p bin
	@CGO_ENABLED=0 go build -tags console_embed -trimpath -ldflags="-s -w -X main.buildVersion=$(BUILD_VERSION) -X github.com/fan/controlhub/internal/version.Version=$(BUILD_VERSION)" -o bin/controlhub ./cmd/server && rm -rf internal/consoleassets/dist || (rm -rf internal/consoleassets/dist; exit 1)
	@echo "Built single binary: bin/controlhub"

docker-build-single-binary: ## Build a minimal scratch Docker image embedding static Console SPA assets (requires CONSOLE_DIST=/abs/path/to/dist, optional IMAGE=controlhub:local)
	@test -n "$(CONSOLE_DIST)" || { echo "Error: set CONSOLE_DIST=/abs/path/to/ControlHub-Frontend/dist"; exit 1; }
	@test -f "$(CONSOLE_DIST)/index.html" || { echo "Error: $(CONSOLE_DIST)/index.html not found"; exit 1; }
	@rm -rf internal/consoleassets/dist
	@cp -R "$(CONSOLE_DIST)" internal/consoleassets/dist
	@docker build --build-arg BUILD_TAGS=console_embed --build-arg VERSION="$(BUILD_VERSION)" -t "$${IMAGE:-controlhub:local}" . && rm -rf internal/consoleassets/dist || (rm -rf internal/consoleassets/dist; exit 1)
	@echo "Built single-binary Docker image: $${IMAGE:-controlhub:local}"

run-query-dev: ## Start the backend for local Query Workbench acceptance: ensure the Query E2E fixture, seed the Local MySQL Query Dev target (idempotent), then run the server on APP_PORT with an ephemeral JWT_SECRET (no DSNs/secrets printed)
	bash scripts/run-query-dev.sh

cutover-local: ## Preserve current controlhub as controlhub_v1, rebuild bigint controlhub, then import legacy data (DESTRUCTIVE — requires CONFIRM=yes)
	@if [ "$(CONFIRM)" != "yes" ]; then echo "Error: set CONFIRM=yes to run this target. This renames runtime tables, rebuilds the target database, and imports preserved data."; exit 1; fi
	go run ./cmd/cutover-local

seed-query-dev-credential: ## Seed local/dev query credential METADATA for one target (dev-only; DSN stays in env, never stored). Requires DATABASE_DSN, QUERY_DEV_TARGET_RESOURCE_ID, QUERY_DEV_CREDENTIAL_REF, and CONTROLHUB_QUERY_CREDENTIAL_<REF>.
	go run ./cmd/querydev

seed-query-dev-target: ## Dev-only: ENSURE a local database_instance query target + profile (host/port from the credential DSN CONTROLHUB_QUERY_CREDENTIAL_<REF>), then seed its credential metadata in one idempotent pass. Requires DATABASE_DSN (metadata DB), QUERY_DEV_CREDENTIAL_REF, CONTROLHUB_QUERY_CREDENTIAL_<REF>. DSN is never stored/printed.
	QUERY_DEV_ALLOW_TARGET_FIXTURE=true go run ./cmd/querydev

query-e2e-mysql-up: ## Start the dedicated Query E2E Docker MySQL (dev/test). Writes per-user mode-0600 fixture state with the read-only credential DSN (never printed). Does not touch the ControlHub metadata DB.
	bash scripts/query-e2e-mysql.sh up

query-e2e-mysql-down: ## Stop and remove the dedicated Query E2E Docker MySQL and its per-user fixture state.
	bash scripts/query-e2e-mysql.sh down

query-e2e-mysql-status: ## Report whether the dedicated Query E2E Docker MySQL is running.
	bash scripts/query-e2e-mysql.sh status

migrate-up: ## Apply all pending migrations
	@if [ -z "$(GOOSE_DBSTRING)" ]; then echo "Error: DATABASE_DSN not set. Export it or add to .env"; exit 1; fi
	GOOSE_DRIVER=$(GOOSE_DRIVER) GOOSE_DBSTRING="$(GOOSE_DBSTRING)" GOOSE_MIGRATION_DIR=$(GOOSE_MIGRATION_DIR) $(GOOSE) up

migrate-status: ## Show migration status
	@if [ -z "$(GOOSE_DBSTRING)" ]; then echo "Error: DATABASE_DSN not set. Export it or add to .env"; exit 1; fi
	GOOSE_DRIVER=$(GOOSE_DRIVER) GOOSE_DBSTRING="$(GOOSE_DBSTRING)" GOOSE_MIGRATION_DIR=$(GOOSE_MIGRATION_DIR) $(GOOSE) status

migrate-down-one: ## Roll back one migration
	@if [ -z "$(GOOSE_DBSTRING)" ]; then echo "Error: DATABASE_DSN not set. Export it or add to .env"; exit 1; fi
	GOOSE_DRIVER=$(GOOSE_DRIVER) GOOSE_DBSTRING="$(GOOSE_DBSTRING)" GOOSE_MIGRATION_DIR=$(GOOSE_MIGRATION_DIR) $(GOOSE) down

migrate-audit: ## Audit changed Goose Up SQL migrations with ordered predecessor baseline replay (override range via GIT_DIFF=HEAD or DELTASCOPE_GIT_DIFF=...)
	@if [ -z "$(DELTASCOPE)" ] || ! "$(DELTASCOPE)" audit --help 2>/dev/null | grep -q -- '--migration-format'; then \
		echo "Error: deltascope CLI (>= v1.2.0 with --migration-format/--sort/--git-diff) not found. Upgrade Fanduzi/DeltaScope to v1.2.0+ or set DELTASCOPE=/path/to/deltascope" >&2; \
		exit 1; \
	fi
	"$(DELTASCOPE)" audit \
		--dialect $(DELTASCOPE_DIALECT) \
		--target-version $(DELTASCOPE_TARGET_VERSION) \
		--preset $(DELTASCOPE_PRESET) \
		--migration-format goose \
		--dir $(GOOSE_MIGRATION_DIR) \
		--sort numeric \
		--order ordered \
		--git-diff "$(DELTASCOPE_GIT_DIFF)" \
		--format $(DELTASCOPE_FORMAT) \
		--fail-on $(DELTASCOPE_FAIL_ON)

migrate-audit-all: ## Audit the full ordered Goose Up SQL migration chain under migrations/ (exits 1 when historical unsupported statements or threshold findings exist)
	@if [ -z "$(DELTASCOPE)" ] || ! "$(DELTASCOPE)" audit --help 2>/dev/null | grep -q -- '--migration-format'; then \
		echo "Error: deltascope CLI (>= v1.2.0 with --migration-format/--sort/--git-diff) not found. Upgrade Fanduzi/DeltaScope to v1.2.0+ or set DELTASCOPE=/path/to/deltascope" >&2; \
		exit 1; \
	fi
	"$(DELTASCOPE)" audit \
		--dialect $(DELTASCOPE_DIALECT) \
		--target-version $(DELTASCOPE_TARGET_VERSION) \
		--preset $(DELTASCOPE_PRESET) \
		--migration-format goose \
		--dir $(GOOSE_MIGRATION_DIR) \
		--sort numeric \
		--order ordered \
		--format $(DELTASCOPE_FORMAT) \
		--fail-on $(DELTASCOPE_FAIL_ON)

argon2id-budget: ## Run the Argon2id verification-budget gate at the password-verification seam; writes raw output to .argon2id-budget/ (no Docker)
	@mkdir -p .argon2id-budget
	@go test -tags=budget ./internal/service -run '^TestArgon2idVerificationBudget$$' -count=1 -v > .argon2id-budget/raw-output.txt 2>&1
	@cat .argon2id-budget/raw-output.txt

release-local-gates: ## Run local backend release-readiness gates (no Docker)
	go test -race -count=1 ./...
	go vet ./...
	go build ./...
	$(MAKE) openapi-validate

release-docker-gates: ## Run Docker-backed backend release-readiness gates
	$(MAKE) test-integration
	$(MAKE) test-openapi-fuzz

release-readiness-gates: release-local-gates release-docker-gates ## Run all backend release-readiness gates

migrate-reset-dev: ## Drop and recreate DB, then apply all migrations (DESTRUCTIVE — requires CONFIRM=yes)
	@if [ "$(CONFIRM)" != "yes" ]; then echo "Error: set CONFIRM=yes to run this target. This drops and recreates the database."; exit 1; fi
	@if [ -z "$(GOOSE_DBSTRING)" ]; then echo "Error: DATABASE_DSN not set"; exit 1; fi
	@DB_NAME=$$(echo "$(GOOSE_DBSTRING)" | sed 's/.*\///' | sed 's/\?.*//'); \
	echo "Dropping and recreating database: $$DB_NAME"; \
	mysql -u root -e "DROP DATABASE IF EXISTS $$DB_NAME; CREATE DATABASE $$DB_NAME CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;"; \
	GOOSE_DRIVER=$(GOOSE_DRIVER) GOOSE_DBSTRING="$(GOOSE_DBSTRING)" GOOSE_MIGRATION_DIR=$(GOOSE_MIGRATION_DIR) $(GOOSE) up

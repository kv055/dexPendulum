# Local staging environment.
#
# This is the dedicated place to run the full stack on your own machine before
# opening a PR into `develop`. Unlike prod (which pulls pre-built images from
# GHCR), these targets BUILD every service from your local source, so what you
# run is exactly your working tree.
#
# Prereq: the decrypted .env files must exist locally (run `make staging-env-check`).
# The builds come from docker-compose.override.yml, which plain `docker compose`
# merges automatically here. CI/prod are unaffected: the deploy pins
# COMPOSE_FILE to docker-compose.yml (image-only), so the override never loads.

COMPOSE ?= docker compose
SONAR_COMPOSE := deploy/sonarqube/docker-compose.yml
ENV_FILES := .env dexUnifiedApi/.env dexMonitor/.env
BACKEND_TOOLS_DIR ?= /tmp/dexarb-backend-tools
# renovate: datasource=github-tags depName=dominikh/go-tools versioning=regex:^(?<major>\d{4})\.(?<minor>\d+)(\.(?<patch>\d+))?$
STATICCHECK_VERSION := 2026.2.2
# renovate: datasource=go depName=golang.org/x/tools
DEADCODE_VERSION := v0.54.0
PROTO_TOOLS_DIR ?= /tmp/dexarb-proto-tools
# Bump the protoc version and checksum together, by hand.
PROTOC_VERSION := 37.1
PROTOC_LINUX_X64_SHA256 := 46f17ec11a31c78aee697c1e588924b8a3c85d72ffbd10690f6b617a331e4bd8
# renovate: datasource=go depName=google.golang.org/grpc/cmd/protoc-gen-go-grpc
PROTOC_GEN_GO_GRPC_VERSION := v1.6.2

.DEFAULT_GOAL := help
.PHONY: help staging-up staging-wait staging-down staging-logs staging-rebuild staging-ps staging-env-check staging-migrate \
	prune docker-reclaim sonar-up sonar-scan sonar-down sonar-reset compose-validate grafana-validate backend-tools backend-check \
	api-install api-bundle api-lint api-route-check api-generate api-check api-contract-test bisqpb-generate

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) \
		| sort | awk 'BEGIN {FS = ":.*?## "} {printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2}'

staging-env-check: ## Verify the decrypted .env files needed locally are present
	@missing=0; for f in $(ENV_FILES); do \
		if [ ! -f "$$f" ]; then echo "✖ missing $$f"; missing=1; fi; \
	done; \
	if [ "$$missing" -eq 1 ]; then \
		echo "Decrypt them first, e.g.: dotenvx decrypt -f .env.enc (see deploy/README.md)"; \
		exit 1; \
	fi; \
	echo "✓ all required .env files present"

staging-migrate: staging-env-check ## Build the API and migrate the local database before app startup
	@COMPOSE="$(COMPOSE)" bash scripts/migrate-local-db.sh

staging-up: staging-migrate ## Build from source and start the full stack locally
	$(COMPOSE) up -d --build

staging-wait: staging-migrate ## Build, start, and block until every service is healthy
	$(COMPOSE) up -d --build --wait --wait-timeout 600

staging-rebuild: staging-migrate ## Force a clean rebuild + recreate of every service
	$(COMPOSE) up -d --build --force-recreate

staging-down: ## Stop and remove the local stack (keeps named volumes)
	$(COMPOSE) down

# Safe local disk reclaim. Keeps named compose volumes (e.g. dexarbtrading_postgres-data,
# bisq data). Does not remove tagged images you may still want.
docker-reclaim: ## Free Docker build cache, stopped containers, and anonymous volumes
	@ids=$$(docker ps -aq --filter label=org.testcontainers=true 2>/dev/null); \
	if [ -n "$$ids" ]; then docker rm -f $$ids; fi
	@ids=$$(docker ps -aq --filter name='^act-' 2>/dev/null); \
	if [ -n "$$ids" ]; then docker rm -f $$ids; fi
	docker container prune -f
	docker volume prune -f
	@for v in $$(docker volume ls -q | grep -E '^act'); do \
		docker volume rm "$$v" 2>/dev/null || true; \
	done
	docker builder prune -af
	docker image prune -f
	@echo "Named compose volumes were kept. Run: docker system df"

staging-ps: ## Show local stack status
	$(COMPOSE) ps

staging-logs: ## Tail logs from the local stack
	$(COMPOSE) logs -f --tail=100

compose-validate: ## Assert docker-compose topology (no host networking, DNS-based service wiring)
	@bash scripts/compose-validate.sh

grafana-validate: ## Lint provisioned Grafana dashboards (uids, datasources, LogQL escapes, uid changes vs main)
	@python3 scripts/validate-grafana-dashboards.py --base main

backend-tools: ## Install pinned backend maintainability tools under /tmp
	@mkdir -p $(BACKEND_TOOLS_DIR)
	GOBIN=$(BACKEND_TOOLS_DIR) go install honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION)
	GOBIN=$(BACKEND_TOOLS_DIR) go install golang.org/x/tools/cmd/deadcode@$(DEADCODE_VERSION)

backend-check: ## Test, vet, lint, and report dead backend Go code in every module
	@BACKEND_TOOLS_DIR=$(BACKEND_TOOLS_DIR) bash scripts/backend-check.sh

api-install: ## Install the pinned OpenAPI toolchain
	npm --prefix tools/openapi ci --strict-peer-deps
	npm --prefix dexMonitor/react-frontend ci --strict-peer-deps
	go -C tools/openapi mod download

api-bundle: ## Build self-contained OpenAPI bundles for generators and Swagger
	node tools/openapi/contracts.mjs bundle

api-lint: ## Bundle and lint every OpenAPI contract
	node tools/openapi/contracts.mjs lint

api-route-check: ## Compare registered runtime routes with source contracts
	node tools/openapi/contracts.mjs route-check

api-generate: ## Regenerate committed Go and TypeScript API artifacts
	node tools/openapi/contracts.mjs generate

api-check: ## Verify OpenAPI lint, route coverage, and committed generated artifacts
	node tools/openapi/contracts.mjs check

api-contract-test: ## Exercise registered handlers through generated OpenAPI validators
	@set -e; for module in dexUnifiedApi dexTakerController dexMonitor dexFiatController; do \
		echo "==> $$module OpenAPI contract tests"; \
		(cd $$module && go test ./... -run 'OpenAPI|ResponseValidation|LegacyStrictServer'); \
	done

# protoc-gen-go is built from the protobuf version in commons/go.mod, so it moves
# with the runtime. A module on an incompatible older runtime fails to compile.
bisqpb-generate: ## Regenerate the Bisq protobuf/gRPC stubs in commons/bisqpb (Linux x86-64)
	@mkdir -p $(PROTO_TOOLS_DIR)
	curl -fsSL -o $(PROTO_TOOLS_DIR)/protoc.zip https://github.com/protocolbuffers/protobuf/releases/download/v$(PROTOC_VERSION)/protoc-$(PROTOC_VERSION)-linux-x86_64.zip
	echo "$(PROTOC_LINUX_X64_SHA256)  $(PROTO_TOOLS_DIR)/protoc.zip" | sha256sum -c -
	cd $(PROTO_TOOLS_DIR) && python3 -m zipfile -e protoc.zip . && chmod +x bin/protoc
	GOBIN=$(PROTO_TOOLS_DIR)/bin go -C commons install google.golang.org/protobuf/cmd/protoc-gen-go
	GOBIN=$(PROTO_TOOLS_DIR)/bin go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)
	PATH="$(PROTO_TOOLS_DIR)/bin:$$PATH" protoc -I commons \
		--go_out=commons --go_opt=paths=source_relative \
		--go-grpc_out=commons --go-grpc_opt=paths=source_relative \
		bisqpb/bisq.proto

prune: ## Drop stale remote refs and delete local branches already merged into develop
	@git fetch origin --prune
	@merged=$$(git branch --merged origin/develop | grep -vE '^\*|^\+|^\s*(main|develop)$$' | xargs); \
	if [ -n "$$merged" ]; then \
		echo "$$merged" | xargs -n1 git branch -d; \
	else \
		echo "no locally-merged branches to prune"; \
	fi
	@echo "(squash-merged branches aren't detected by --merged; remove those with: git branch -D <name>)"

sonar-up: ## Start local SonarQube (Docker); first run: login admin/admin, create token in .env.sonar
	@map_count=$$(sysctl -n vm.max_map_count 2>/dev/null || echo 0); \
	if [ "$$map_count" -lt 262144 ] 2>/dev/null; then \
		echo "⚠ vm.max_map_count=$$map_count (need >= 262144). Run: sudo sysctl -w vm.max_map_count=262144"; \
	fi
	$(COMPOSE) -f $(SONAR_COMPOSE) up -d
	@bash scripts/sonar-wait.sh

sonar-scan: ## Analyze this repo against local SonarQube (requires sonar-up + .env.sonar)
	@bash scripts/sonar-scan.sh

sonar-down: ## Stop local SonarQube containers (keeps scan history in Docker volumes)
	$(COMPOSE) -f $(SONAR_COMPOSE) down

sonar-reset: ## Stop SonarQube and wipe all scan history (docker compose down -v)
	$(COMPOSE) -f $(SONAR_COMPOSE) down -v

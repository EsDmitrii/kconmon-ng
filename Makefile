PROJECT_NAME := kconmon-ng
MODULE := github.com/EsDmitrii/kconmon-ng
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo "unknown")
BUILD_DATE := $(shell date -u +"%Y-%m-%dT%H:%M:%SZ")
LDFLAGS := -s -w \
	-X $(MODULE)/internal/config.Version=$(VERSION) \
	-X $(MODULE)/internal/config.Commit=$(COMMIT) \
	-X $(MODULE)/internal/config.BuildDate=$(BUILD_DATE)

BIN_DIR := bin

.PHONY: all build build-agent build-controller build-console test test-race test-cover test-fuzz lint print-golangci-lint-version fmt proto sqlc openapi clean help \
	dashboards-check helm-deps schema-lint helm-lint helm-template helm-package docker-build \
	local-up local-down local-status local-smoke local-urls docs-serve docs-build e2e-stand e2e-chaos e2e-stand-down

all: lint test build

## Build

build: build-agent build-controller build-console

build-agent:
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/kconmon-ng-agent ./cmd/agent

build-controller:
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/kconmon-ng-controller ./cmd/controller

build-console:
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o $(BIN_DIR)/kconmon-ng-console ./cmd/console

## Test

test:
	go test ./... -v -count=1

test-race:
	go test ./... -v -race -count=1

test-cover:
	go test ./... -v -race -coverprofile=coverage.txt -covermode=atomic
	go tool cover -html=coverage.txt -o coverage.html

# go test fuzzes one target per run, so each gets its own line.
FUZZTIME ?= 30s

test-fuzz:
	go test ./internal/checker/ -run '^$$' -fuzz='^FuzzParseUDPPacket$$' -fuzztime=$(FUZZTIME)
	go test ./internal/checker/ -run '^$$' -fuzz='^FuzzAllowlist$$' -fuzztime=$(FUZZTIME)
	go test ./internal/checker/trace/ -run '^$$' -fuzz='^FuzzEpisodeReport$$' -fuzztime=$(FUZZTIME)
	go test ./internal/checker/trace/ -run '^$$' -fuzz='^FuzzMTRText$$' -fuzztime=$(FUZZTIME)
	go test ./internal/checker/trace/ -run '^$$' -fuzz='^FuzzReverseShape$$' -fuzztime=$(FUZZTIME)
	go test ./internal/console/checks/ -run '^$$' -fuzz='^FuzzMTRResult$$' -fuzztime=$(FUZZTIME)
	go test ./internal/controller/ -run '^$$' -fuzz='^FuzzTraceReportJSON$$' -fuzztime=$(FUZZTIME)
	go test ./internal/controller/ -run '^$$' -fuzz='^FuzzReverseTask$$' -fuzztime=$(FUZZTIME)
	go test ./internal/config/ -run '^$$' -fuzz='^FuzzUplinkConfig$$' -fuzztime=$(FUZZTIME)
	go test ./internal/console/httpapi/ -run '^$$' -fuzz='^FuzzRunAndTraceBody$$' -fuzztime=$(FUZZTIME)

## Lint

# Read from ci.yaml (golangci-lint-action `version:`) so local lint == CI lint and the
# two cannot drift.
GOLANGCI_LINT_VERSION ?= $(shell sed -n '/golangci-lint-action@/,/version:/s/^ *version: *//p' .github/workflows/ci.yaml)

lint:
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run ./...

print-golangci-lint-version:
	@echo $(GOLANGCI_LINT_VERSION)

fmt:
	gofmt -s -w .
	goimports -w .

## Proto

proto:
	buf generate api/proto

## sqlc

# Pinned so a locally-installed sqlc of a different version cannot silently
# regenerate different code, exactly as GOLANGCI_LINT_VERSION is pinned above.
SQLC_VERSION ?= v1.31.1

sqlc:
	go run github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION) generate

## OpenAPI

# Run npm ci --prefix web/tools/openapi first. CI checks the committed api-types.ts for drift.

openapi:
	cd web && npm run gen:api

## Helm

# The chart needs its own copy of dashboards/ to package them; this keeps the two honest.
dashboards-check:
	@diff -r dashboards charts/kconmon-ng/dashboards && echo "dashboards in sync"

# The chart has no dependencies today; the target stays so helm-lint keeps working if one is added.
helm-deps:
	helm dependency build charts/kconmon-ng

# JSON keeps the LAST of a repeated key, so a duplicate silently kills the earlier definition.
schema-lint:
	@python3 hack/schema-lint.py charts/kconmon-ng/values.schema.json

helm-lint: helm-deps dashboards-check schema-lint
	helm lint charts/kconmon-ng
	@for f in charts/kconmon-ng/ci/*.yaml; do \
		echo "--- lint $$f"; \
		helm lint charts/kconmon-ng -f "$$f" || exit 1; \
	done

# EVERY ci profile is templated as well as linted; the two are not interchangeable.
helm-template: helm-deps
	helm template kconmon-ng charts/kconmon-ng
	@for f in charts/kconmon-ng/ci/*.yaml; do \
		echo "--- template $$f"; \
		helm template kconmon-ng charts/kconmon-ng -f "$$f" >/dev/null || exit 1; \
		helm template kconmon-ng charts/kconmon-ng -f "$$f" --api-versions cilium.io/v2/CiliumNetworkPolicy >/dev/null || exit 1; \
	done
	@python3 hack/networkpolicy-check.py charts/kconmon-ng
	@python3 hack/chart-render-check.py charts/kconmon-ng

helm-package: helm-deps
	helm package charts/kconmon-ng -d dist/

## Docs

# Build outside the repo: a bare `mkdocs build` drops site/ into the repo root, and gitignored or not,
# generated HTML next to the source is noise. Toolchain, as CI installs it:
# pip install --require-hashes -r .github/requirements-docs.lock
DOCS_SITE_DIR ?= /tmp/$(PROJECT_NAME)-site

docs-serve:
	mkdocs serve

docs-build:
	mkdocs build --strict -d $(DOCS_SITE_DIR)

## Docker

docker-build:
	docker build --target agent -t $(PROJECT_NAME)-agent:$(VERSION) .
	docker build --target controller -t $(PROJECT_NAME)-controller:$(VERSION) .
	docker build -f Dockerfile.console -t $(PROJECT_NAME)-console:$(VERSION) .

## Clean

clean:
	rm -rf $(BIN_DIR) dist/ coverage.txt coverage.html

## Local testing (minikube + Prometheus + Grafana)

local-up:
	hack/local-test.sh up

local-down:
	hack/local-test.sh down

local-status:
	hack/local-test.sh status

local-smoke:
	hack/local-test.sh smoke

local-urls:
	hack/local-test.sh urls

## Rules stand on kind (e2e/stand/stand.sh): CNI=cilium|calico METRICS=prometheus|vm|both

CNI ?= cilium
METRICS ?= prometheus
SCENARIOS ?= hang-1 hang-2 hang-3 zone

e2e-stand:
	e2e/stand/stand.sh run $(CNI) $(METRICS)

e2e-chaos:
	e2e/stand/stand.sh chaos $(SCENARIOS)

e2e-stand-down:
	e2e/stand/stand.sh down

## Help

help:
	@echo "Available targets:"
	@echo "  build            - Build agent, controller and console binaries"
	@echo "  test             - Run unit tests"
	@echo "  test-race        - Run tests with race detector"
	@echo "  test-cover       - Run tests with coverage"
	@echo "  test-fuzz        - Run fuzz tests"
	@echo "  lint             - Run golangci-lint"
	@echo "  fmt              - Format code"
	@echo "  proto            - Generate protobuf code"
	@echo "  sqlc             - Generate database query code"
	@echo "  openapi          - Generate TS API types from docs/console-api.yaml (needs OpenAPI generator deps)"
	@echo "  helm-lint        - Lint Helm chart"
	@echo "  helm-template    - Render Helm templates"
	@echo "  helm-package     - Package Helm chart"
	@echo "  docs-serve       - Preview the docs site with live reload (needs the docs toolchain, see docs-build)"
	@echo "  docs-build       - Strict docs build into $(DOCS_SITE_DIR), the same gate CI runs on PRs"
	@echo "  docker-build     - Build Docker images"
	@echo "  clean            - Remove build artifacts"
	@echo "  local-up         - Start minikube + Prometheus + Grafana + kconmon-ng"
	@echo "  local-down       - Delete minikube cluster"
	@echo "  local-status     - Show cluster and pod status"
	@echo "  local-smoke      - Run smoke tests against running cluster"
	@echo "  local-urls       - Show access URLs"
	@echo "  e2e-stand        - kind rules stand: up, smoke, down (CNI=cilium|calico METRICS=prometheus|vm|both)"
	@echo "  e2e-chaos        - fault scenarios on the stand that is up (SCENARIOS=\"hang-1*3 zone\")"
	@echo "  e2e-stand-down   - Delete the rules stand's kind cluster"

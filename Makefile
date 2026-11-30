PROJECT_NAME := aegis
VERSION ?= dev
BIN_DIR := bin
COMPONENTS := aegis-operator aegis-worker aegis-metadata aegis-storage aegis-cli
DOCKER_REGISTRY ?= ghcr.io
DOCKER_ORG ?= aegis-project
DOCKER_TAG ?= $(VERSION)
GOLANGCI_LINT_VERSION := v1.61.0
BUF_VERSION := v1.47.2
GORELEASER_VERSION := v2.4.8
PROTOC_GEN_GO_VERSION := v1.35.2
PROTOC_GEN_GO_GRPC_VERSION := v1.5.1
GRPC_GATEWAY_VERSION := v2.24.0

.DEFAULT_GOAL := help
.PHONY: help build build-binaries test test-unit test-integration integration-test lint generate docker-build release release-dry-run clean install-tools install-proto-tools dev-setup run-operator run-worker run-metadata run-storage run-cli

help: ## Show available targets
	@echo AEGIS build targets:
	@echo   build             Generate protobuf bindings and build all binaries
	@echo   test              Run unit and integration tests
	@echo   test-integration  Run integration tests
	@echo   integration-test  Run Go tests tagged integration
	@echo   lint              Run Go and protobuf linters
	@echo   generate          Generate Go protobuf bindings with Buf
	@echo   docker-build      Build a Docker image for each component
	@echo   release           Publish a release with GoReleaser
	@echo   clean             Remove generated binaries and release artifacts
	@echo   dev-setup         Full development environment setup
	@echo   run-operator      Run operator locally
	@echo   run-worker        Run worker locally
	@echo   run-metadata      Run metadata node locally
	@echo   run-storage       Run storage node locally
	@echo   run-cli           Run CLI locally

build: generate build-binaries ## Generate protobuf bindings and build all binaries

build-binaries: ## Build all Go binaries into bin/
	@mkdir -p $(BIN_DIR)
	@set -eu; for component in $(COMPONENTS); do \
		echo "Building $$component"; \
		CGO_ENABLED=0 go build -trimpath -o $(BIN_DIR)/$$component ./cmd/$$component; \
	done

test: test-unit test-integration ## Run unit and integration tests

test-unit: ## Run Go unit tests with the race detector
	go test -race -count=1 ./...

test-integration: ## Run integration tests
	docker compose -f docker-compose.test.yml up -d
	@sleep 10
	AEGIS_TEST_S3_ENDPOINT=http://localhost:9000 AEGIS_TEST_S3_BUCKET=aegis-shards AEGIS_TEST_S3_REGION=us-east-1 AWS_ACCESS_KEY_ID=minioadmin AWS_SECRET_ACCESS_KEY=minioadmin go test -race -count=1 -tags=integration ./...
	docker compose -f docker-compose.test.yml down -v

integration-test: ## Run Go tests tagged integration
	go test -race -count=1 -tags=integration ./...

lint: ## Run Go and protobuf linters
	golangci-lint run --timeout=5m ./...
	buf lint

generate: ## Generate Go protobuf bindings with Buf
	buf generate

docker-build: ## Build a Docker image for each component
	@set -eu; for component in $(COMPONENTS); do \
		echo "Building image for $$component"; \
		dockerfile=cmd/$$component/Dockerfile; \
		if [ "$$component" = "aegis-storage" ]; then dockerfile=deploy/docker/Dockerfile.storage; fi; \
		docker build \
			-t $(DOCKER_REGISTRY)/$(DOCKER_ORG)/$$component:$(DOCKER_TAG) \
			-f $$dockerfile .; \
	done

release-dry-run: ## Create a local snapshot release
	goreleaser release --snapshot --clean

release: ## Publish a release (requires a valid GoReleaser token)
	goreleaser release --clean

install-tools: install-proto-tools ## Install pinned Go development tools
	go install github.com/golangci/golangci-lint/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	go install github.com/goreleaser/goreleaser/v2@$(GORELEASER_VERSION)

install-proto-tools: ## Install pinned Buf and protobuf generators
	go install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
	go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)
	go install github.com/grpc-ecosystem/grpc-gateway/v2/protoc-gen-grpc-gateway@$(GRPC_GATEWAY_VERSION)
	go install github.com/grpc-ecosystem/grpc-gateway/v2/protoc-gen-openapiv2@$(GRPC_GATEWAY_VERSION)

dev-setup: install-tools generate ## Full development environment setup
	@echo "Development environment ready!"

run-operator: build ## Run operator locally
	AEGIS_LISTEN_ADDR=:8080 go run ./cmd/aegis-operator

run-worker: build ## Run worker locally
	AEGIS_LISTEN_ADDR=:8080 go run ./cmd/aegis-worker

run-metadata: build ## Run metadata node locally
	AEGIS_LISTEN_ADDR=:8080 go run ./cmd/aegis-metadata

run-storage: build ## Run storage node locally
	AEGIS_STORAGE_MTLS=false AEGIS_STORAGE_PATH=./data/storage go run ./cmd/aegis-storage

run-cli: build ## Run CLI locally
	go run ./cmd/aegis-cli

clean: ## Remove generated binaries and release artifacts
	rm -rf $(BIN_DIR) dist

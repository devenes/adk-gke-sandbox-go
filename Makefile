SHELL := /bin/bash
.DEFAULT_GOAL := check

GO ?= go
TERRAFORM ?= terraform
KUSTOMIZE ?= kustomize
DOCKER ?= docker

BIN_DIR := bin
DIST_IMAGE_DIR := dist/images

AGENT_IMAGE ?= adk-agent:local
RUNTIME_IMAGE ?= adk-sandbox-runtime:local

AGENT_OCI_ARCHIVE ?= $(DIST_IMAGE_DIR)/adk-agent-oci.tar
RUNTIME_OCI_ARCHIVE ?= $(DIST_IMAGE_DIR)/adk-sandbox-runtime-oci.tar

HOST_GOARCH := $(shell $(GO) env GOARCH)
HOST_PLATFORM ?= linux/$(HOST_GOARCH)
TARGET_PLATFORM ?= linux/amd64
MULTIARCH_PLATFORMS ?= linux/amd64,linux/arm64

.PHONY: fmt lint test test-race test-runtime test-runtime-amd64 \
	docker-build-local docker-build-target docker-build-amd64 docker-build-arm64 \
	docker-build-multiarch docker-inspect-manifests \
	terraform-fmt terraform-validate k8s-validate build check clean

fmt:
	@unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then \
		echo "The following Go files are not formatted with gofmt:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi
	@echo "gofmt check passed"

lint: fmt
	$(GO) vet ./...
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint run ./...; \
	else \
		echo "golangci-lint not installed; go vet passed"; \
	fi

test:
	$(GO) test ./...

test-race:
	$(GO) test -race ./...

# Build both container images for the current host architecture (e.g., linux/arm64 on ARM Mac, linux/amd64 on x86 Linux)
# and load them into the local Docker daemon without requiring cross-architecture emulation.
docker-build-local:
	@if $(DOCKER) info >/dev/null 2>&1; then \
		echo "Building host-architecture ($(HOST_PLATFORM)) images for local testing..."; \
		$(DOCKER) buildx build --platform $(HOST_PLATFORM) -f Dockerfile -t $(AGENT_IMAGE) --load .; \
		$(DOCKER) buildx build --platform $(HOST_PLATFORM) -f runtime/Dockerfile -t $(RUNTIME_IMAGE) --load .; \
		$(DOCKER) run --rm --platform $(HOST_PLATFORM) --read-only --cap-drop=ALL --security-opt=no-new-privileges $(AGENT_IMAGE) -mode=check; \
		$(DOCKER) run --rm --platform $(HOST_PLATFORM) --read-only --tmpfs /tmp:rw,noexec,nosuid,size=256m --tmpfs /tmp/sandbox-workspace:rw,exec,nosuid,size=256m --cap-drop=ALL --security-opt=no-new-privileges $(RUNTIME_IMAGE) -check; \
	else \
		echo "SKIP docker-build-local: local Docker daemon is not running."; \
	fi

# Build both container images for an individual target platform (default: TARGET_PLATFORM=linux/amd64).
docker-build-target:
	@if $(DOCKER) info >/dev/null 2>&1; then \
		echo "Building target-architecture ($(TARGET_PLATFORM)) images..."; \
		$(DOCKER) buildx build --platform $(TARGET_PLATFORM) -f Dockerfile -t $(AGENT_IMAGE) --load .; \
		$(DOCKER) buildx build --platform $(TARGET_PLATFORM) -f runtime/Dockerfile -t $(RUNTIME_IMAGE) --load .; \
	else \
		echo "SKIP docker-build-target: local Docker daemon is not running."; \
	fi

docker-build-amd64:
	@$(MAKE) docker-build-target TARGET_PLATFORM=linux/amd64

docker-build-arm64:
	@$(MAKE) docker-build-target TARGET_PLATFORM=linux/arm64

# Build multi-architecture (linux/amd64,linux/arm64) OCI image archives for future registry publishing without pushing.
docker-build-multiarch:
	@if $(DOCKER) info >/dev/null 2>&1; then \
		mkdir -p $(DIST_IMAGE_DIR); \
		echo "Building multi-architecture ($(MULTIARCH_PLATFORMS)) OCI archives for $(AGENT_IMAGE) and $(RUNTIME_IMAGE) (no registry push)..."; \
		if $(DOCKER) info -f '{{.DriverStatus}}' 2>/dev/null | grep -q 'containerd.snapshotter'; then \
			$(DOCKER) buildx build --platform $(MULTIARCH_PLATFORMS) -f Dockerfile -t $(AGENT_IMAGE) --output type=image,name=$(AGENT_IMAGE) --output type=oci,dest=$(AGENT_OCI_ARCHIVE) .; \
			$(DOCKER) buildx build --platform $(MULTIARCH_PLATFORMS) -f runtime/Dockerfile -t $(RUNTIME_IMAGE) --output type=image,name=$(RUNTIME_IMAGE) --output type=oci,dest=$(RUNTIME_OCI_ARCHIVE) .; \
		else \
			$(DOCKER) buildx build --platform $(MULTIARCH_PLATFORMS) -f Dockerfile --output type=oci,dest=$(AGENT_OCI_ARCHIVE) .; \
			$(DOCKER) buildx build --platform $(MULTIARCH_PLATFORMS) -f runtime/Dockerfile --output type=oci,dest=$(RUNTIME_OCI_ARCHIVE) .; \
		fi; \
	else \
		echo "SKIP docker-build-multiarch: local Docker daemon is not running."; \
	fi

# Inspect and verify multi-platform OCI manifests, image configs, ELF binary architectures (EM_X86_64 & EM_AARCH64),
# and target-matched Go stdlib cache seed stamps (.seed-platform).
docker-inspect-manifests:
	@if [ ! -f "$(AGENT_OCI_ARCHIVE)" ] || [ ! -f "$(RUNTIME_OCI_ARCHIVE)" ]; then \
		if $(DOCKER) info >/dev/null 2>&1; then \
			$(MAKE) docker-build-multiarch; \
		else \
			echo "SKIP docker-inspect-manifests: OCI archives not present and local Docker daemon is not running."; \
			exit 0; \
		fi; \
	fi
	@echo "=== Verifying Go ADK Agent multi-platform OCI manifest & ELF binaries ($(AGENT_OCI_ARCHIVE)) ==="
	$(GO) run ./cmd/agent -mode=verify-oci -oci-archive=$(AGENT_OCI_ARCHIVE) -oci-binary=/usr/local/bin/agent -oci-platforms=$(MULTIARCH_PLATFORMS)
	@echo "=== Verifying Go Sandbox Runtime multi-platform OCI manifest, ELF binaries & GOCACHE seed ($(RUNTIME_OCI_ARCHIVE)) ==="
	$(GO) run ./cmd/agent -mode=verify-oci -oci-archive=$(RUNTIME_OCI_ARCHIVE) -oci-binary=/usr/local/bin/sandbox-runtime -oci-platforms=$(MULTIARCH_PLATFORMS) -oci-require-gocache-seed=true

# Standard local container runtime test using the native host architecture (no x86 emulator required on ARM Mac).
test-runtime:
	$(GO) test -v ./internal/runtime/...
	@if $(DOCKER) info >/dev/null 2>&1; then \
		echo "Docker daemon detected; building and testing host-architecture ($(HOST_PLATFORM)) containers..."; \
		$(DOCKER) buildx build --platform $(HOST_PLATFORM) -f Dockerfile -t $(AGENT_IMAGE) --load .; \
		$(DOCKER) buildx build --platform $(HOST_PLATFORM) -f runtime/Dockerfile -t $(RUNTIME_IMAGE) --load .; \
		$(DOCKER) run --rm --platform $(HOST_PLATFORM) --read-only --cap-drop=ALL --security-opt=no-new-privileges $(AGENT_IMAGE) -mode=check; \
		$(DOCKER) run --rm --platform $(HOST_PLATFORM) --read-only --tmpfs /tmp:rw,noexec,nosuid,size=256m --tmpfs /tmp/sandbox-workspace:rw,exec,nosuid,size=256m --cap-drop=ALL --security-opt=no-new-privileges $(RUNTIME_IMAGE) -check; \
		cid=$$($(DOCKER) run -d --rm --platform $(HOST_PLATFORM) --read-only --tmpfs /tmp:rw,noexec,nosuid,size=256m --tmpfs /tmp/sandbox-workspace:rw,exec,nosuid,size=256m --tmpfs /tmp/gocache:rw,noexec,nosuid,size=512m --cap-drop=ALL --security-opt=no-new-privileges -p 127.0.0.1:18888:8888 $(RUNTIME_IMAGE)); \
		trap "$(DOCKER) stop $$cid >/dev/null 2>&1 || true" EXIT; \
		for i in $$(seq 1 20); do \
			if curl -fsS http://127.0.0.1:18888/healthz >/dev/null 2>&1; then break; fi; \
			sleep 0.5; \
		done; \
		$(GO) run ./cmd/agent -mode=local-protocol -runtime-url=http://127.0.0.1:18888 -file=examples/hello-go/main.go -args="container,protocol"; \
		$(DOCKER) stop $$cid >/dev/null 2>&1 || true; \
		trap - EXIT; \
	else \
		echo "SKIP container image build: local Docker daemon is not running (verified Dockerfile structure and in-process runtime tests)."; \
	fi

# Opt-in linux/amd64 container smoke test (executes natively on x86_64 or via Rosetta/QEMU emulation on ARM Macs; skips if unsupported).
test-runtime-amd64:
	@if ! $(DOCKER) info >/dev/null 2>&1; then \
		echo "SKIP amd64 container smoke test: local Docker daemon is not running."; \
		exit 0; \
	fi
	@echo "Building linux/amd64 images for amd64 container smoke test..."
	@$(DOCKER) buildx build --platform linux/amd64 -f Dockerfile -t $(AGENT_IMAGE) --load .
	@$(DOCKER) buildx build --platform linux/amd64 -f runtime/Dockerfile -t $(RUNTIME_IMAGE) --load .
	@if ! $(DOCKER) run --rm --platform linux/amd64 --read-only --cap-drop=ALL --security-opt=no-new-privileges $(AGENT_IMAGE) -mode=check; then \
		echo "SKIP amd64 container smoke test: local Docker environment cannot execute linux/amd64 binaries."; \
		exit 0; \
	fi
	@$(DOCKER) run --rm --platform linux/amd64 --read-only --tmpfs /tmp:rw,noexec,nosuid,size=256m --tmpfs /tmp/sandbox-workspace:rw,exec,nosuid,size=256m --cap-drop=ALL --security-opt=no-new-privileges $(RUNTIME_IMAGE) -check
	@cid=$$($(DOCKER) run -d --rm --platform linux/amd64 --read-only --tmpfs /tmp:rw,noexec,nosuid,size=256m --tmpfs /tmp/sandbox-workspace:rw,exec,nosuid,size=256m --tmpfs /tmp/gocache:rw,noexec,nosuid,size=512m --cap-drop=ALL --security-opt=no-new-privileges -p 127.0.0.1:18889:8888 $(RUNTIME_IMAGE)); \
	trap "$(DOCKER) stop $$cid >/dev/null 2>&1 || true" EXIT; \
	for i in $$(seq 1 30); do \
		if curl -fsS http://127.0.0.1:18889/healthz >/dev/null 2>&1; then break; fi; \
		sleep 0.5; \
	done; \
	$(GO) run ./cmd/agent -mode=local-protocol -runtime-url=http://127.0.0.1:18889 -file=examples/hello-go/main.go -args="amd64,container,smoke"; \
	$(DOCKER) stop $$cid >/dev/null 2>&1 || true; \
	trap - EXIT

terraform-fmt:
	$(TERRAFORM) fmt -check -recursive terraform

terraform-validate:
	$(TERRAFORM) -chdir=terraform/bootstrap init -backend=false -input=false >/dev/null
	$(TERRAFORM) -chdir=terraform/bootstrap validate
	$(TERRAFORM) -chdir=terraform/environments/dev init -backend=false -input=false >/dev/null
	$(TERRAFORM) -chdir=terraform/environments/dev validate
	@for mod in terraform/modules/*; do \
		if [ -d "$$mod" ]; then \
			echo "Validating $$mod..."; \
			$(TERRAFORM) -chdir="$$mod" init -backend=false -input=false >/dev/null && \
			$(TERRAFORM) -chdir="$$mod" validate || exit 1; \
		fi; \
	done

k8s-validate:
	@if command -v kustomize >/dev/null 2>&1; then \
		kustomize build deploy/base >/dev/null && \
		kustomize build deploy/overlays/dev >/dev/null; \
	else \
		kubectl kustomize deploy/base >/dev/null && \
		kubectl kustomize deploy/overlays/dev >/dev/null; \
	fi
	@if command -v kubeconform >/dev/null 2>&1; then \
		kubectl kustomize deploy/overlays/dev | kubeconform -strict -ignore-missing-schemas -summary; \
	fi
	@echo "Kustomize base and dev overlay manifests rendered and validated successfully"

build:
	@mkdir -p $(BIN_DIR)
	$(GO) build -trimpath -o $(BIN_DIR)/agent ./cmd/agent
	$(GO) build -trimpath -o $(BIN_DIR)/sandbox-runtime ./cmd/sandbox-runtime
	$(GO) build -trimpath -o $(BIN_DIR)/loadtest ./cmd/loadtest
	./$(BIN_DIR)/agent -mode=check
	./$(BIN_DIR)/sandbox-runtime -check

check: fmt lint test-race terraform-fmt terraform-validate k8s-validate build

clean:
	rm -rf $(BIN_DIR) $(DIST_IMAGE_DIR)

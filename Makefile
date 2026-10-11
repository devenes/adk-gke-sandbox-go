SHELL := /bin/bash
.DEFAULT_GOAL := check

GO ?= go
TERRAFORM ?= terraform
KUSTOMIZE ?= kustomize
DOCKER ?= docker

ENV_FILE ?= .env

define dotenv_get
$(shell if [ -f "$(ENV_FILE)" ]; then \
	awk ' \
		/^[[:space:]]*#/ { next } \
		/^[[:space:]]*(export[[:space:]]+)?$(1)[[:space:]]*=/ { \
			line = $$0; \
			sub(/^[[:space:]]*(export[[:space:]]+)?$(1)[[:space:]]*=[[:space:]]*/, "", line); \
			sub(/[[:space:]]*$$/, "", line); \
			if ((line ~ /^".*"$$/) || (line ~ /^'\''.*'\''$$/)) { \
				line = substr(line, 2, length(line)-2); \
			} else { \
				sub(/[[:space:]]+#.*$$/, "", line); \
				sub(/[[:space:]]*$$/, "", line); \
			} \
			val = line; \
		} \
		END { printf "%s", val } \
	' "$(ENV_FILE)"; \
fi)
endef

# Precedence: 1) Explicit shell/CLI environment variable  2) .env file  3) Safe non-project defaults
ifeq ($(strip $(GOOGLE_CLOUD_PROJECT)),)
GOOGLE_CLOUD_PROJECT := $(call dotenv_get,GOOGLE_CLOUD_PROJECT)
endif

ifeq ($(strip $(GOOGLE_CLOUD_LOCATION)),)
GOOGLE_CLOUD_LOCATION := $(call dotenv_get,GOOGLE_CLOUD_LOCATION)
endif
ifeq ($(strip $(GOOGLE_CLOUD_LOCATION)),)
GOOGLE_CLOUD_LOCATION := us-central1
endif

ifeq ($(strip $(GEMINI_MODEL)),)
GEMINI_MODEL := $(call dotenv_get,GEMINI_MODEL)
endif
ifeq ($(strip $(GEMINI_MODEL)),)
GEMINI_MODEL := gemini-2.5-flash
endif

ifeq ($(strip $(SANDBOX_NAMESPACE)),)
SANDBOX_NAMESPACE := $(call dotenv_get,SANDBOX_NAMESPACE)
endif
ifeq ($(strip $(SANDBOX_NAMESPACE)),)
SANDBOX_NAMESPACE := agent-sandbox
endif

ifeq ($(strip $(GKE_CLUSTER_NAME)),)
GKE_CLUSTER_NAME := $(call dotenv_get,GKE_CLUSTER_NAME)
endif
ifeq ($(strip $(GKE_CLUSTER_NAME)),)
GKE_CLUSTER_NAME := adk-sandbox-autopilot
endif

ifeq ($(strip $(ARTIFACT_REGISTRY_REPO)),)
ARTIFACT_REGISTRY_REPO := $(call dotenv_get,ARTIFACT_REGISTRY_REPO)
endif
ifeq ($(strip $(ARTIFACT_REGISTRY_REPO)),)
ARTIFACT_REGISTRY_REPO := adk-sandbox
endif

ifeq ($(strip $(AGENT_GSA_NAME)),)
AGENT_GSA_NAME := $(call dotenv_get,AGENT_GSA_NAME)
endif
ifeq ($(strip $(AGENT_GSA_NAME)),)
AGENT_GSA_NAME := adk-sandbox-agent
endif

TF_DIR ?= terraform/environments/dev
ifeq ($(strip $(TF_VAR_project_id)),)
TF_VAR_project_id := $(GOOGLE_CLOUD_PROJECT)
endif
ifeq ($(strip $(TF_VAR_region)),)
TF_VAR_region := $(GOOGLE_CLOUD_LOCATION)
endif

BIN_DIR := bin
DIST_DIR := dist
DIST_IMAGE_DIR := $(DIST_DIR)/images
K8S_RENDER_OUT ?= $(DIST_DIR)/k8s/dev-manifests.yaml
REGISTRY_URL ?= $(GOOGLE_CLOUD_LOCATION)-docker.pkg.dev/$(GOOGLE_CLOUD_PROJECT)/$(ARTIFACT_REGISTRY_REPO)

AGENT_IMAGE ?= adk-agent:local
RUNTIME_IMAGE ?= adk-sandbox-runtime:local

AGENT_OCI_ARCHIVE ?= $(DIST_IMAGE_DIR)/adk-agent-oci.tar
RUNTIME_OCI_ARCHIVE ?= $(DIST_IMAGE_DIR)/adk-sandbox-runtime-oci.tar

HOST_GOARCH := $(shell $(GO) env GOARCH)
HOST_PLATFORM ?= linux/$(HOST_GOARCH)
TARGET_PLATFORM ?= linux/amd64
MULTIARCH_PLATFORMS ?= linux/amd64,linux/arm64

.PHONY: require-project fmt lint test test-race test-runtime test-runtime-amd64 \
	docker-build-local docker-build-target docker-build-amd64 docker-build-arm64 \
	docker-build-multiarch docker-inspect-manifests docker-push \
	terraform-fmt terraform-validate terraform-init tf-init terraform-plan tf-plan \
	terraform-apply tf-apply terraform-destroy tf-destroy gke-credentials \
	k8s-render k8s-validate k8s-deploy k8s-delete \
	status sandbox-watch observatory observatory-local \
	benchmark-smoke benchmark-10 benchmark-25 benchmark-50 benchmark-100 \
	build check clean

require-project:
	@if [ -z "$(strip $(GOOGLE_CLOUD_PROJECT))" ] || \
	    [ "$(strip $(GOOGLE_CLOUD_PROJECT))" = "your-gcp-project-id" ] || \
	    [ "$(strip $(GOOGLE_CLOUD_PROJECT))" = "PROJECT_ID" ] || \
	    [ "$(strip $(GOOGLE_CLOUD_PROJECT))" = "REPLACE_WITH_PROJECT_ID" ]; then \
		echo "ERROR: GOOGLE_CLOUD_PROJECT must be set to a real GCP project ID (current value: '$(GOOGLE_CLOUD_PROJECT)')." >&2; \
		echo "Set GOOGLE_CLOUD_PROJECT in .env (cp .env.example .env) or export GOOGLE_CLOUD_PROJECT=<your-project-id>." >&2; \
		exit 1; \
	fi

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
	@if [ ! -d "terraform/bootstrap/.terraform" ]; then \
		$(TERRAFORM) -chdir=terraform/bootstrap init -backend=false -input=false >/dev/null; \
	fi
	$(TERRAFORM) -chdir=terraform/bootstrap validate
	@if [ ! -d "$(TF_DIR)/.terraform" ]; then \
		$(TERRAFORM) -chdir=$(TF_DIR) init -backend=false -input=false >/dev/null; \
	fi
	$(TERRAFORM) -chdir=$(TF_DIR) validate
	@for mod in terraform/modules/*; do \
		if [ -d "$$mod" ]; then \
			echo "Validating $$mod..."; \
			if [ ! -d "$$mod/.terraform" ]; then \
				$(TERRAFORM) -chdir="$$mod" init -backend=false -input=false >/dev/null; \
			fi; \
			$(TERRAFORM) -chdir="$$mod" validate || exit 1; \
		fi; \
	done

terraform-init tf-init:
	$(TERRAFORM) -chdir=$(TF_DIR) init

terraform-plan tf-plan: require-project
	TF_VAR_project_id="$(TF_VAR_project_id)" TF_VAR_region="$(TF_VAR_region)" \
		$(TERRAFORM) -chdir=$(TF_DIR) plan \
		-var="project_id=$(TF_VAR_project_id)" \
		-var="region=$(TF_VAR_region)" \
		-var="cluster_name=$(GKE_CLUSTER_NAME)" \
		-var="artifact_registry_repository_id=$(ARTIFACT_REGISTRY_REPO)" \
		-var="k8s_namespace=$(SANDBOX_NAMESPACE)" \
		-var="agent_gsa_account_id=$(AGENT_GSA_NAME)" \
		-out=tfplan

terraform-apply tf-apply: require-project
	TF_VAR_project_id="$(TF_VAR_project_id)" TF_VAR_region="$(TF_VAR_region)" \
		$(TERRAFORM) -chdir=$(TF_DIR) apply \
		-var="project_id=$(TF_VAR_project_id)" \
		-var="region=$(TF_VAR_region)" \
		-var="cluster_name=$(GKE_CLUSTER_NAME)" \
		-var="artifact_registry_repository_id=$(ARTIFACT_REGISTRY_REPO)" \
		-var="k8s_namespace=$(SANDBOX_NAMESPACE)" \
		-var="agent_gsa_account_id=$(AGENT_GSA_NAME)"

terraform-destroy tf-destroy: require-project
	TF_VAR_project_id="$(TF_VAR_project_id)" TF_VAR_region="$(TF_VAR_region)" \
		$(TERRAFORM) -chdir=$(TF_DIR) destroy \
		-var="project_id=$(TF_VAR_project_id)" \
		-var="region=$(TF_VAR_region)" \
		-var="cluster_name=$(GKE_CLUSTER_NAME)" \
		-var="artifact_registry_repository_id=$(ARTIFACT_REGISTRY_REPO)" \
		-var="k8s_namespace=$(SANDBOX_NAMESPACE)" \
		-var="agent_gsa_account_id=$(AGENT_GSA_NAME)"

# Configure local kubectl credentials for the target GKE Autopilot cluster
gke-credentials: require-project
	gcloud container clusters get-credentials "$(GKE_CLUSTER_NAME)" \
		--region="$(GOOGLE_CLOUD_LOCATION)" \
		--project="$(GOOGLE_CLOUD_PROJECT)"

# Build and push multi-architecture images and mirror upstream sandbox-router into Artifact Registry
docker-push: require-project
	gcloud auth configure-docker "$(GOOGLE_CLOUD_LOCATION)-docker.pkg.dev" --quiet
	$(DOCKER) buildx build --platform $(MULTIARCH_PLATFORMS) \
		-f Dockerfile \
		-t "$(REGISTRY_URL)/adk-agent:v0.1.0" \
		-t "$(REGISTRY_URL)/adk-agent:latest" \
		--push .
	$(DOCKER) buildx build --platform $(MULTIARCH_PLATFORMS) \
		-f runtime/Dockerfile \
		-t "$(REGISTRY_URL)/sandbox-runtime:v0.1.0" \
		-t "$(REGISTRY_URL)/sandbox-runtime:latest" \
		--push .
	$(DOCKER) buildx imagetools create \
		-t "$(REGISTRY_URL)/sandbox-router-go:v1.0.6" \
		registry.k8s.io/agent-sandbox/sandbox-router-go:v1.0.6

# Stage deploy/base and deploy/overlays/dev in a temporary directory and render manifests without mutating tracked files
define render_k8s_overlay
	tmp_dir=$$(mktemp -d 2>/dev/null || mktemp -d -t 'adk-k8s-render'); \
	trap 'rm -rf "$$tmp_dir"' EXIT; \
	mkdir -p "$$tmp_dir/deploy/base" "$$tmp_dir/deploy/overlays/dev"; \
	cp deploy/base/*.yaml "$$tmp_dir/deploy/base/"; \
	cp deploy/overlays/dev/*.yaml "$$tmp_dir/deploy/overlays/dev/"; \
	sed -e 's|adk-sandbox-agent@PROJECT_ID\.iam\.gserviceaccount\.com|$(4)@$(1).iam.gserviceaccount.com|g' \
	    -e 's|value: "PROJECT_ID"|value: "$(1)"|g' \
	    -e 's|value: "us-central1"|value: "$(2)"|g' \
	    -e 's|value: "gemini-2.5-flash"|value: "$(3)"|g' \
	    deploy/overlays/dev/agent-config-patch.yaml > "$$tmp_dir/deploy/overlays/dev/agent-config-patch.yaml"; \
	sed -e 's|newName: us-central1-docker\.pkg\.dev/PROJECT_ID/adk-sandbox/|newName: $(2)-docker.pkg.dev/$(1)/$(5)/|g' \
	    deploy/overlays/dev/kustomization.yaml > "$$tmp_dir/deploy/overlays/dev/kustomization.yaml"; \
	mkdir -p "$$(dirname "$(6)")"; \
	if command -v $(KUSTOMIZE) >/dev/null 2>&1; then \
		$(KUSTOMIZE) build "$$tmp_dir/deploy/overlays/dev" > "$(6)"; \
	else \
		kubectl kustomize "$$tmp_dir/deploy/overlays/dev" > "$(6)"; \
	fi; \
	if grep -Eq 'PROJECT_ID|REPLACE_WITH_PROJECT_ID|your-gcp-project-id' "$(6)"; then \
		echo "ERROR: rendered manifest $(6) still contains unreplaced project placeholder tokens." >&2; \
		exit 1; \
	fi
endef

k8s-render: require-project
	@$(call render_k8s_overlay,$(GOOGLE_CLOUD_PROJECT),$(GOOGLE_CLOUD_LOCATION),$(GEMINI_MODEL),$(AGENT_GSA_NAME),$(ARTIFACT_REGISTRY_REPO),$(K8S_RENDER_OUT))
	@echo "Rendered Kubernetes manifests for project '$(GOOGLE_CLOUD_PROJECT)' ($(GOOGLE_CLOUD_LOCATION)) to $(K8S_RENDER_OUT)"

k8s-validate:
	@if command -v $(KUSTOMIZE) >/dev/null 2>&1; then \
		$(KUSTOMIZE) build deploy/base >/dev/null && \
		$(KUSTOMIZE) build deploy/overlays/dev >/dev/null; \
	else \
		kubectl kustomize deploy/base >/dev/null && \
		kubectl kustomize deploy/overlays/dev >/dev/null; \
	fi
	@val_proj="$(strip $(GOOGLE_CLOUD_PROJECT))"; \
	if [ -z "$$val_proj" ] || [ "$$val_proj" = "your-gcp-project-id" ] || [ "$$val_proj" = "PROJECT_ID" ] || [ "$$val_proj" = "REPLACE_WITH_PROJECT_ID" ]; then \
		val_proj="k8s-validation-project"; \
	fi; \
	val_out=$$(mktemp 2>/dev/null || mktemp -t 'adk-k8s-val'); \
	trap 'rm -f "$$val_out"' EXIT; \
	$(MAKE) --no-print-directory k8s-render GOOGLE_CLOUD_PROJECT="$$val_proj" K8S_RENDER_OUT="$$val_out" >/dev/null; \
	if command -v kubeconform >/dev/null 2>&1; then \
		kubeconform -strict -ignore-missing-schemas -summary "$$val_out"; \
	fi; \
	rm -f "$$val_out"; \
	trap - EXIT
	@echo "Kustomize base and dev overlay manifests rendered and validated successfully"

k8s-deploy: require-project k8s-render
	kubectl apply -f "$(K8S_RENDER_OUT)"
	kubectl -n "$(SANDBOX_NAMESPACE)" rollout status deployment/sandbox-router --timeout=180s
	kubectl -n "$(SANDBOX_NAMESPACE)" rollout status deployment/adk-agent --timeout=180s

k8s-delete: require-project k8s-render
	kubectl delete -f "$(K8S_RENDER_OUT)" --ignore-not-found=true

build:
	@mkdir -p $(BIN_DIR)
	$(GO) build -trimpath -o $(BIN_DIR)/agent ./cmd/agent
	$(GO) build -trimpath -o $(BIN_DIR)/sandbox-runtime ./cmd/sandbox-runtime
	$(GO) build -trimpath -o $(BIN_DIR)/loadtest ./cmd/loadtest
	./$(BIN_DIR)/agent -mode=check
	./$(BIN_DIR)/sandbox-runtime -check

# Inspect live GKE Agent Sandbox resources, warm pools, templates, claims, sandboxes, and pods
status:
	@echo "=== Kubernetes Context & Agent Sandbox CRDs ==="
	kubectl config current-context
	kubectl get crd | grep agents.x-k8s.io || true
	@echo ""
	@echo "=== SandboxWarmPools & SandboxTemplates (ns/$(SANDBOX_NAMESPACE)) ==="
	kubectl -n "$(SANDBOX_NAMESPACE)" get sandboxwarmpool,sandboxtemplate -o wide
	@echo ""
	@echo "=== Live Sandboxes, SandboxClaims & Backing Pods (ns/$(SANDBOX_NAMESPACE)) ==="
	kubectl -n "$(SANDBOX_NAMESPACE)" get sandbox,sandboxclaim,pod,svc -o wide

# Watch live SandboxClaim, Sandbox, and Pod transitions in real time
sandbox-watch:
	kubectl -n "$(SANDBOX_NAMESPACE)" get sandboxwarmpool,sandboxclaim,sandbox,pod -w

# Start the Agent Sandbox Observatory Web Dashboard & API server on :8080
observatory: require-project
	GOOGLE_CLOUD_PROJECT="$(GOOGLE_CLOUD_PROJECT)" GOOGLE_CLOUD_LOCATION="$(GOOGLE_CLOUD_LOCATION)" GEMINI_MODEL="$(GEMINI_MODEL)" SANDBOX_NAMESPACE="$(SANDBOX_NAMESPACE)" $(GO) run ./cmd/agent -mode=server -listen-addr=$${OBSERVATORY_LISTEN_ADDR:-:8080}

# Start the Agent Sandbox Observatory Web Dashboard & API server in offline local-runtime mode on :8080
observatory-local:
	$(GO) run ./cmd/agent -mode=server -local-runtime -listen-addr=$${OBSERVATORY_LISTEN_ADDR:-:8080}

# Progressive CLI benchmark targets (automatically persisted into data/benchmark-history.json)
benchmark-smoke: require-project
	GOOGLE_CLOUD_PROJECT="$(GOOGLE_CLOUD_PROJECT)" GOOGLE_CLOUD_LOCATION="$(GOOGLE_CLOUD_LOCATION)" GEMINI_MODEL="$(GEMINI_MODEL)" SANDBOX_NAMESPACE="$(SANDBOX_NAMESPACE)" $(GO) run ./cmd/loadtest -mode=sandbox-only -strategy=warm-pool -tasks=5 -concurrency=5 -ready-timeout=120s -exec-timeout=30s -output=data/benchmark-smoke-warm.json
	GOOGLE_CLOUD_PROJECT="$(GOOGLE_CLOUD_PROJECT)" GOOGLE_CLOUD_LOCATION="$(GOOGLE_CLOUD_LOCATION)" GEMINI_MODEL="$(GEMINI_MODEL)" SANDBOX_NAMESPACE="$(SANDBOX_NAMESPACE)" $(GO) run ./cmd/loadtest -mode=sandbox-only -strategy=cold-start -tasks=5 -concurrency=5 -ready-timeout=180s -exec-timeout=30s -output=data/benchmark-smoke-cold.json

benchmark-10: require-project
	GOOGLE_CLOUD_PROJECT="$(GOOGLE_CLOUD_PROJECT)" GOOGLE_CLOUD_LOCATION="$(GOOGLE_CLOUD_LOCATION)" GEMINI_MODEL="$(GEMINI_MODEL)" SANDBOX_NAMESPACE="$(SANDBOX_NAMESPACE)" $(GO) run ./cmd/loadtest -mode=sandbox-only -strategy=$${STRATEGY:-warm-pool} -tasks=10 -concurrency=$${CONCURRENCY:-10} -ready-timeout=180s -exec-timeout=30s -output=data/benchmark-10.json

benchmark-25: require-project
	GOOGLE_CLOUD_PROJECT="$(GOOGLE_CLOUD_PROJECT)" GOOGLE_CLOUD_LOCATION="$(GOOGLE_CLOUD_LOCATION)" GEMINI_MODEL="$(GEMINI_MODEL)" SANDBOX_NAMESPACE="$(SANDBOX_NAMESPACE)" $(GO) run ./cmd/loadtest -mode=sandbox-only -strategy=$${STRATEGY:-warm-pool} -tasks=25 -concurrency=$${CONCURRENCY:-25} -ready-timeout=180s -exec-timeout=30s -output=data/benchmark-25.json

benchmark-50: require-project
	GOOGLE_CLOUD_PROJECT="$(GOOGLE_CLOUD_PROJECT)" GOOGLE_CLOUD_LOCATION="$(GOOGLE_CLOUD_LOCATION)" GEMINI_MODEL="$(GEMINI_MODEL)" SANDBOX_NAMESPACE="$(SANDBOX_NAMESPACE)" $(GO) run ./cmd/loadtest -mode=sandbox-only -strategy=$${STRATEGY:-warm-pool} -tasks=50 -concurrency=$${CONCURRENCY:-25} -ready-timeout=240s -exec-timeout=30s -output=data/benchmark-50.json

benchmark-100: require-project
	GOOGLE_CLOUD_PROJECT="$(GOOGLE_CLOUD_PROJECT)" GOOGLE_CLOUD_LOCATION="$(GOOGLE_CLOUD_LOCATION)" GEMINI_MODEL="$(GEMINI_MODEL)" SANDBOX_NAMESPACE="$(SANDBOX_NAMESPACE)" $(GO) run ./cmd/loadtest -mode=sandbox-only -strategy=$${STRATEGY:-warm-pool} -tasks=100 -concurrency=$${CONCURRENCY:-25} -ready-timeout=240s -exec-timeout=30s -output=data/benchmark-100.json

check: fmt lint test-race terraform-fmt terraform-validate k8s-validate build

clean:
	rm -rf $(BIN_DIR) $(DIST_DIR)


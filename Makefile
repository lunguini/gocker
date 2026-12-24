BINARY := gocker
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo "0.2.0")
LDFLAGS := -ldflags "-X main.version=$(VERSION)"
DOCKER_REPO := docker.io/adyjay/gocker

.PHONY: agent acceptance resilience build build-linux install test test-integration test-all lint clean smoke benchmark e2e e2e-docker-api e2e-all compat-audit \
	template-build-claude template-push-claude \
	template-build-codex template-push-codex template-build-gemini template-push-gemini \
	template-build-base template-push-base \
	template-build template-push

# The helper that runs inside the VM, embedded in the gocker binary.
agent:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o enginevm/agent/vmagent ./vmagent
	gzip -9nf enginevm/agent/vmagent
	mv enginevm/agent/vmagent.gz enginevm/agent/vmagent-arm64.gz

build: agent
	go build $(LDFLAGS) -o $(BINARY) .

build-linux:
	GOOS=linux GOARCH=arm64 go build $(LDFLAGS) -o $(BINARY)-linux .

install: build
	sudo cp $(BINARY) /usr/local/bin/
	sudo codesign -s - /usr/local/bin/$(BINARY)

test:
	go test ./...

test-integration:  ## Run integration tests (requires real container runtime)
	go test -tags integration -timeout 5m -v ./...

test-all:  ## Run unit + integration tests
	go test ./...
	go test -tags integration -timeout 5m -v ./...

lint:
	golangci-lint run ./...

clean:
	rm -f $(BINARY) $(BINARY)-linux

compat-audit:  ## Regenerate docs/docker-compatibility-matrix.md by diffing docker vs gocker help
	@./test/compat/audit.sh

# --- Claude template ---

template-build-claude:
	container build \
		-t $(DOCKER_REPO):claude-$(VERSION) \
		templates/claude
	container image tag $(DOCKER_REPO):claude-$(VERSION) $(DOCKER_REPO):claude-latest

template-push-claude: template-build-claude
	container image push $(DOCKER_REPO):claude-$(VERSION)
	container image push $(DOCKER_REPO):claude-latest

# --- Codex and Gemini templates ---

NPM_codex  := @openai/codex
NPM_gemini := @google/gemini-cli

template-build-codex template-build-gemini: template-build-%:
	container build \
		--build-arg PACKAGE=$(NPM_$*) \
		-t $(DOCKER_REPO):$*-$(VERSION) \
		templates/npm-agent
	container image tag $(DOCKER_REPO):$*-$(VERSION) $(DOCKER_REPO):$*-latest

template-push-codex template-push-gemini: template-push-%: template-build-%
	container image push $(DOCKER_REPO):$*-$(VERSION)
	container image push $(DOCKER_REPO):$*-latest

# --- Base template (shared VM image) ---

template-build-base: build-linux
	cp $(BINARY)-linux templates/base/gocker
	container build \
		-t $(DOCKER_REPO):base-$(VERSION) \
		templates/base
	container image tag $(DOCKER_REPO):base-$(VERSION) $(DOCKER_REPO):base-latest
	rm -f templates/base/gocker

template-push-base: template-build-base
	container image push $(DOCKER_REPO):base-$(VERSION)
	container image push $(DOCKER_REPO):base-latest

# --- All templates ---

template-build: template-build-claude template-build-codex template-build-gemini template-build-base
template-push: template-push-claude template-push-codex template-push-gemini template-push-base

smoke: install
	@bash test/smoke.sh

e2e:  ## Run end-to-end compose scenarios via `gocker compose`
	@./test/e2e/run-all.sh

e2e-docker-api:  ## Run the same scenarios via `docker compose` against gocker.sock (Docker API regression coverage)
	@E2E_MODE=docker-api ./test/e2e/run-all.sh

e2e-all: e2e e2e-docker-api  ## Run both e2e passes back-to-back

# Both need macOS with Apple Container and use a separate test VM.
ENGINE_TEST_HOME ?= $(CURDIR)/.enginetest

acceptance: build  ## Docker Engine mode with the real docker CLI
	@test/engine/with-test-vm.sh "$(ENGINE_TEST_HOME)" test/engine/acceptance.sh
	@test/engine/with-test-vm.sh "$(ENGINE_TEST_HOME)" test/engine/sandbox.sh

resilience: build  ## Crash and hang recovery of Docker Engine mode
	@test/engine/with-test-vm.sh "$(ENGINE_TEST_HOME)" test/engine/resilience.sh

benchmark: install
	@bash test/benchmark.sh

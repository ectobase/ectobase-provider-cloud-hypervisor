# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0

GO ?= go
LOCALBIN := $(CURDIR)/bin
TEST_TIMEOUT ?= 30m
# The end-to-end test links provider-ceph: go-ceph for Ceph 20 (tentacle).
E2E_TAGS ?= e2e,tentacle

.PHONY: all
all: build

.PHONY: build
build: ## Build every package
	$(GO) build ./...

.PHONY: binaries
binaries: ## Build the binaries (the daemon and its relay) into bin/
	$(GO) build -o $(LOCALBIN)/ ./cmd/...

.PHONY: fmt
fmt: ## Format the sources
	$(GO) fmt ./...

.PHONY: vet
vet: ## Run go vet
	$(GO) vet ./...
	if [ -d test ]; then $(GO) vet -tags $(E2E_TAGS) ./test/...; fi

.PHONY: lint
lint: ## Run golangci-lint (the build tags come from .golangci.yml)
	golangci-lint run ./...

.PHONY: tidy
tidy: ## Tidy go.mod (never prompts for git credentials)
	GOWORK=off GIT_TERMINAL_PROMPT=0 $(GO) mod tidy

.PHONY: docs-reference
docs-reference: ## Write the help of each command to docs/reference, for the site
	hack/docs-reference.sh

.PHONY: generated
generated: docs-reference tidy vendor-hash ## Bring every generated file up to date (CI checks it)

.PHONY: ci
ci: ## Run a group of CI, GROUP=NAME, or list the groups
	hack/ci.sh $(if $(GROUP),run $(GROUP),list)

# No test here needs envtest's API server. hack/ci.sh asks each repository for its directory.
.PHONY: envtest-assets
envtest-assets:
	@:

.PHONY: image
image: ## Build the integration tests' guest image (nix/test-guest.nix)
	nix build --no-link --print-out-paths .#test-guest

.PHONY: test
test: ## Run every test; the KVM and systemd ones skip, saying why, where those are missing
	$(GO) test -timeout $(TEST_TIMEOUT) ./... $(testargs)

.PHONY: test-integration
test-integration: ## Run every test; fail where KVM or the user systemd manager is missing
	ECTOBASE_CH_REQUIRE_INTEGRATION=1 $(GO) test -timeout $(TEST_TIMEOUT) ./... $(testargs)

# The NixOS VM tests (nix/vmtest): binaries built here, in the dev shell,
# run as root in VMs that share this host's /nix/store.
VMTEST_BIN ?= $(CURDIR)/bin/vmtest
# Recursive: evaluated only by the recipes that use it.
SYSTEM = $(shell nix eval --raw --impure --expr builtins.currentSystem 2>/dev/null)
# What the hosts of these tests are: vms, or containers. A container is root on the kernel of this
# machine and leaves modules, devices and files there: only a runner that GitHub throws away may have
# them (hosts_in_containers in hack/ci-groups.sh).
VMTEST_HOSTS ?= vms
vmtest_refuse = $(error VMTEST_HOSTS=containers is for the runners of GitHub only)
vmtest_containers = $(if $(filter github-hosted,$(RUNNER_ENVIRONMENT)),.inContainers,$(vmtest_refuse))
vmtest_kind = $(if $(filter containers,$(VMTEST_HOSTS)),$(vmtest_containers))
vmtest_as = $(if $(vmtest_kind),sudo env)
# What containers leave belongs to root, and goes with the runner.
vmtest_state = $(if $(vmtest_kind),$$(mktemp -d /tmp/vmt.XXXX),$$rt)

.PHONY: test-vm
test-vm: ## Run the two-host end-to-end test with provider-ceph's krbd VolumePlugin in NixOS VMs (needs /dev/kvm, no root)
	rm -rf $(VMTEST_BIN) && mkdir -p $(VMTEST_BIN)
	$(GO) test -c -tags $(E2E_TAGS) -o $(VMTEST_BIN)/endtoend.test ./test/endtoend
	$(GO) build -o $(VMTEST_BIN)/ ./cmd/ectobase-ch-machineruntime ./cmd/ectobase-ch-relay
	$(GO) build -tags tentacle -o $(VMTEST_BIN)/ github.com/ectobase/ectobase-provider-ceph/cmd/ectobase-ceph-volumeplugin
	# A private, short XDG_RUNTIME_DIR per run: the driver puts its VDE switch
	# (vde1.ctl) there, and concurrent runs sharing one hang at "start all
	# VLans".
	rt="$$(mktemp -d /tmp/vmt.XXXX)" && trap 'rm -rf "$$rt"' EXIT && \
		driver="$$(nix build --no-link --print-out-paths .#checks.$(SYSTEM).vm-e2e$(vmtest_kind).driver)" && \
		cd $(VMTEST_BIN) && $(vmtest_as) XDG_RUNTIME_DIR="$(vmtest_state)" ECTOBASE_VMTEST_BIN=$(VMTEST_BIN) ECTOBASE_VMTEST_PATH="$$PATH" \
		"$$driver/bin/nixos-test-driver"

.PHONY: test-vm-paused-receive
test-vm-paused-receive: ## Run the paused receive across two hosts (test/pausedreceive) in NixOS VMs (needs /dev/kvm, no root)
	rm -rf $(VMTEST_BIN) && mkdir -p $(VMTEST_BIN)
	$(GO) test -c -tags e2e -o $(VMTEST_BIN)/pausedreceive.test ./test/pausedreceive
	$(GO) build -o $(VMTEST_BIN)/ ./cmd/ectobase-ch-machineruntime ./cmd/ectobase-ch-relay
	rt="$$(mktemp -d /tmp/vmt.XXXX)" && trap 'rm -rf "$$rt"' EXIT && \
		driver="$$(nix build --no-link --print-out-paths .#checks.$(SYSTEM).vm-paused-receive$(vmtest_kind).driver)" && \
		cd $(VMTEST_BIN) && $(vmtest_as) XDG_RUNTIME_DIR="$(vmtest_state)" ECTOBASE_VMTEST_BIN=$(VMTEST_BIN) ECTOBASE_VMTEST_PATH="$$PATH" \
		"$$driver/bin/nixos-test-driver"

.PHONY: spike
spike: ## Show that a vhost-user-blk disk loses a request in a live migration (expected to fail)
	hack/spike/vhost-user-blk-migration.sh

.PHONY: test-vm-durable-writes
test-vm-durable-writes: ## Run the durable writes and the drain at the pause (test/durablewrites) in NixOS VMs; RUN picks tests (needs /dev/kvm, no root)
	rm -rf $(VMTEST_BIN) && mkdir -p $(VMTEST_BIN)
	$(GO) test -c -tags e2e -o $(VMTEST_BIN)/durablewrites.test ./test/durablewrites
	$(GO) build -o $(VMTEST_BIN)/ ./cmd/ectobase-ch-machineruntime ./cmd/ectobase-ch-relay
	rt="$$(mktemp -d /tmp/vmt.XXXX)" && trap 'rm -rf "$$rt"' EXIT && \
		driver="$$(nix build --no-link --print-out-paths .#checks.$(SYSTEM).vm-durable-writes$(vmtest_kind).driver)" && \
		cd $(VMTEST_BIN) && $(vmtest_as) XDG_RUNTIME_DIR="$(vmtest_state)" ECTOBASE_VMTEST_BIN=$(VMTEST_BIN) ECTOBASE_VMTEST_RUN="$(RUN)" \
		"$$driver/bin/nixos-test-driver"

.PHONY: spike-krbd
spike-krbd: ## Migrate a VM with a krbd disk between two NixOS VM hosts, with cloud-hypervisor alone
	mkdir -p $(VMTEST_BIN)
	rt="$$(mktemp -d /tmp/vmt.XXXX)" && trap 'rm -rf "$$rt"' EXIT && \
		driver="$$(nix build --no-link --print-out-paths .#checks.$(SYSTEM).vm-spike-krbd$(vmtest_kind).driver)" && \
		cd $(VMTEST_BIN) && $(vmtest_as) XDG_RUNTIME_DIR="$(vmtest_state)" "$$driver/bin/nixos-test-driver"

# The package whose vendor directory nix/vendor-hash pins.
VENDOR_PACKAGE := ectobase-ch-relay
# The images (flake outputs image-<name>): ghcr.io/ectobase/<name>:<revision>.
IMAGES := ectobase-ch-machineruntime

.PHONY: vendor-hash
vendor-hash: ## Set nix/vendor-hash to the Go modules of go.mod and go.sum (after every change of them)
	hack/update-vendor-hash.sh $(VENDOR_PACKAGE)

.PHONY: images
images: ## Build every image with Nix and load it into Docker
	@set -e; for i in $(IMAGES); do docker load -i "$$(nix build --no-link --print-out-paths .#image-$$i)"; done

.PHONY: test-images
test-images: images ## Run each image's binary with --help, and by name (the probes), and the init container as the chart does
	@set -e; for i in $(IMAGES); do \
		ref="ghcr.io/ectobase/$$i:$$(nix eval --raw .#image-$$i.imageTag)"; \
		out="$$(docker run --rm "$$ref" --help 2>&1)" || { echo "$$ref --help failed: $$out"; exit 1; }; \
		test -n "$$out" || { echo "$$ref --help printed nothing"; exit 1; }; \
		docker run --rm --entrypoint "$$i" "$$ref" probe --help >/dev/null 2>&1; \
		docker run --rm --read-only --cap-drop ALL --tmpfs /opt/ectobase --tmpfs /var/lib/ectobase-ch \
			--entrypoint ectobase-ch-install-host "$$ref" --state-dir=/var/lib/ectobase-ch; \
		echo "ok $$ref"; \
	done

.PHONY: push-images
push-images: images ## Push every image to ghcr.io (for CI; needs a login)
	@set -e; for i in $(IMAGES); do docker push "ghcr.io/ectobase/$$i:$$(nix eval --raw .#image-$$i.imageTag)"; done

CHART := deploy/helm/ectobase-provider-cloud-hypervisor

# The defaults lack machineruntime.hosts, which the chart needs: render the ci values only.
.PHONY: test-chart
test-chart: ## Lint, render and validate the chart (kubeconform, Kubernetes 1.33) and compare its golden file
	SKIP_DEFAULTS=1 hack/test-chart.sh $(CHART) ectobase-system e2e

.PHONY: chart-golden
chart-golden: ## Rewrite the chart's golden file (deploy/helm/testdata) from its render
	SKIP_DEFAULTS=1 UPDATE_GOLDEN=1 hack/test-chart.sh $(CHART) ectobase-system e2e

# The sibling checkouts make dev-workspace puts into ../go.work. Add
# apiserver-kit to work on it too (its checkout is the v0.6.0-based fork).
WORKSPACE_MODULES ?= ectobase ectobase/eri ectobase-provider-ceph ectobase-provider-cloud-hypervisor ectobase-provider-evpn

.PHONY: dev-workspace
dev-workspace: ## Write ../go.work using the sibling checkouts, for local multi-repo work (untracked; GOWORK=off ignores it)
	hack/dev-workspace.sh $(WORKSPACE_MODULES)

.PHONY: bump-core
bump-core: ## Require core and its ERI module at REV, a pushed core commit: go.mod, go.sum, flake.nix, flake.lock and nix/vendor-hash
	@test -n "$(REV)" || { echo "usage: make bump-core REV=<core commit>"; exit 2; }
	hack/bump-core.sh $(REV) $(VENDOR_PACKAGE)

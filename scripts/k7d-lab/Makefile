# ============================================================================
# k7d lab Makefile
# ============================================================================
# 2-Layer System: This Makefile defines WHAT to do.
# Complex logic (>10 lines, OS branching) goes in makehelp.sh (HOW to do it).
#
# Builds and tests this Incus tree for the k7d VM backend. incusd builds only
# on Linux, so compiling and unit tests run in the build guest
# (K7D_BUILD_GUEST, default dcevant:k7d-build) and deployment runs in lab VM A
# (K7D_LAB_VM, default k7d-lab-a on K7D_LAB_HOST, default cypressLinux).
# Run from the repository root: make -C scripts/k7d-lab <target>
# ============================================================================

.DEFAULT_GOAL := help

# ---------------------------------------------------------------------------
# Variables
# ---------------------------------------------------------------------------

# Tools
GO := ./scripts/k7d-lab/guest-go.sh
MAKEHELP := ./scripts/k7d-lab/makehelp.sh

# Packages the k7d work touches.
PKGS := ./cmd/incusd/ ./cmd/incus/ ./internal/server/instance/... ./internal/instance/ ./client/ ./shared/api/

# Paths
ROOT := $(shell git rev-parse --show-toplevel)

# ---------------------------------------------------------------------------
# Targets
# ---------------------------------------------------------------------------

##@ General

.PHONY: help
help:  ## Display this help message
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make -C scripts/k7d-lab \033[36m<target>\033[0m\n"} \
		/^[a-zA-Z0-9_-]+:.*?##/ { printf "  \033[36m%-32s\033[0m %s\n", $$1, $$2 } \
		/^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) }' $(MAKEFILE_LIST)

.PHONY: prereqs
prereqs:  ## Check the build guest, lab VM A and its k7d daemon are reachable
	@cd $(ROOT) && $(MAKEHELP) prereqs

##@ Build

.PHONY: all
all: build  ## Alias for build — builds everything

.PHONY: build
build:  ## Compile incusd, incus and the touched packages in the build guest
	@cd $(ROOT) && $(GO) build $(PKGS)

##@ Test

.PHONY: test
test: test-unit  ## Run unit tests and the Phase 1, 2 and 3 acceptance suites in the lab
	@$(MAKE) test-acceptance
	@$(MAKE) test-acceptance-phase2
	@$(MAKE) test-acceptance-phase2-storage
	@$(MAKE) test-acceptance-cluster
	@$(MAKE) test-acceptance-phase3

.PHONY: test-unit
test-unit:  ## Run the driver registry, k7d, placement and incoming-volume unit tests in the build guest
	@cd $(ROOT) && $(GO) test -count=1 ./internal/server/instance/drivers/ ./internal/server/instance/drivers/k7d/ ./internal/instance/ ./internal/server/storage/
	@cd $(ROOT) && $(GO) test -count=1 -run 'TestInstanceRequiredDriver|TestFilterMembersWithoutDriver|TestValidateInstanceGroupPost' ./cmd/incusd/

.PHONY: test-baseline
test-baseline:  ## Rerun the QEMU and LXC lifecycle baseline in A (expect 27 PASS)
	@cd $(ROOT) && $(MAKEHELP) lab-script baseline-lifecycle.sh

.PHONY: test-acceptance
test-acceptance:  ## Run the phase 1 k7d acceptance suite in A (CASES="case-id ..." to select)
	@cd $(ROOT) && $(MAKEHELP) lab-script acceptance-phase1.sh $(CASES)

.PHONY: test-acceptance-phase2
test-acceptance-phase2:  ## Run the phase 2 k7d acceptance suite (streams, files, devices) in A (CASES="case-id ..." to select)
	@cd $(ROOT) && $(MAKEHELP) lab-script acceptance-phase2.sh $(CASES)

.PHONY: test-acceptance-phase2-storage
test-acceptance-phase2-storage:  ## Run the phase 2 k7d storage suite (snapshots, copies, images, backups) in A (CASES="case-id ..." to select)
	@cd $(ROOT) && $(MAKEHELP) lab-script acceptance-phase2-storage.sh $(CASES)

.PHONY: test-acceptance-cluster
test-acceptance-cluster:  ## Run the k7d cluster suite (placement, stopped moves, profile checks) in A; needs make cluster (CASES="case-id ..." to select)
	@cd $(ROOT) && $(MAKEHELP) lab-script acceptance-cluster.sh $(CASES)

.PHONY: register-phase3-tests
register-phase3-tests:  ## Register each Phase 3 case as a serial Testmaster test
	@cd $(ROOT) && $(MAKEHELP) register-phase3-tests

.PHONY: test-acceptance-phase3
test-acceptance-phase3:  ## Run the Phase 3 group, Kubernetes and cross-host suites in sequence
	@$(MAKE) test-acceptance-phase3-group CASES=
	@$(MAKE) test-acceptance-phase3-kubernetes CASES= KUBE_PROJECT=
	@$(MAKE) test-acceptance-phase3-cross-host CASES=

.PHONY: test-acceptance-phase3-group
test-acceptance-phase3-group:  ## Exercise group fork, isolation and crash recovery in A (CASES selects cases)
	@cd $(ROOT) && $(MAKEHELP) lab-script acceptance-phase3-group.py $(CASES)

.PHONY: prepare-phase3-kubernetes
prepare-phase3-kubernetes:  ## Prepare a reusable Kubernetes source cluster in A (KUBE_PROJECT selects the fixture)
	@cd $(ROOT) && $(MAKEHELP) lab-script acceptance-phase3-kubernetes.py --project $(or $(KUBE_PROJECT),k7d-acc-kube-phase3) prepare

.PHONY: test-acceptance-phase3-kubernetes
test-acceptance-phase3-kubernetes:  ## Fork Kubernetes, verify isolation and delete the child (KUBE_PROJECT reuses a prepared fixture)
	@cd $(ROOT) && $(MAKEHELP) lab-script acceptance-phase3-kubernetes.py $(if $(KUBE_PROJECT),--project $(KUBE_PROJECT)) run $(CASES)

.PHONY: clean-phase3-kubernetes
clean-phase3-kubernetes:  ## Remove the named Kubernetes fixture and its owned resources from A
	@cd $(ROOT) && $(MAKEHELP) lab-script acceptance-phase3-kubernetes.py --project $(or $(KUBE_PROJECT),k7d-acc-kube-phase3) cleanup

.PHONY: test-acceptance-phase3-cross-host
test-acceptance-phase3-cross-host:  ## Exercise running move, evacuation, member recovery and distributed-group refusal on A and B
	@cd $(ROOT) && $(MAKEHELP) lab-script acceptance-phase3-cross-host.py $(CASES)

##@ Quality

.PHONY: lint
lint:  ## Run go vet on the touched packages in the build guest
	@cd $(ROOT) && $(GO) vet $(PKGS)

.PHONY: fmt
fmt:  ## Format the Go files changed on this branch
	@cd $(ROOT) && $(MAKEHELP) fmt

.PHONY: check
check: lint test-unit  ## Run vet and the unit tests together

##@ Install

.PHONY: install
install: install-dev  ## Alias for install-dev

.PHONY: install-dev
install-dev: build  ## Sync this working tree to A, build it there, run it as incus-k7d.service and verify identity
	@cd $(ROOT) && $(MAKEHELP) deploy

.PHONY: install-production
install-production: install-dev  ## Same as install-dev: the lab has one install mode

.PHONY: fixtures
fixtures:  ## Build and import the k7d test images in A if missing (ubuntu-24.04-k7d, ubuntu-24.04-k7d-s); needs install-dev
	@cd $(ROOT) && $(MAKEHELP) fixtures

.PHONY: cluster-test-access
cluster-test-access:  ## Set up authenticated SSH from lab member A to B for cross-host tests
	@cd $(ROOT) && $(MAKEHELP) cluster-test-access

.PHONY: cluster
cluster:  ## Form the inner Incus cluster: A bootstraps, B joins (wipes B's Incus state); both must run the branch build
	@cd $(ROOT) && $(MAKEHELP) cluster

.PHONY: uninstall
uninstall:  ## Print the rollback for the lab install (does not run it)
	@cd $(ROOT) && $(MAKEHELP) uninstall

##@ Development

.PHONY: dev
dev: fmt check  ## Format, vet and unit test

.PHONY: cycle
cycle: build install  ## Build, then deploy to A

.PHONY: run
run: build  ## List instances and drivers on A's inner Incus with the branch client (ARGS="..." runs another incus command)
	@cd $(ROOT) && $(MAKEHELP) run $(ARGS)

##@ Cleanup

.PHONY: clean-fixtures
clean-fixtures:  ## Remove instances, profiles, projects, images and trust entries named k7d-acc-* from A (IMAGES=1 also drops the fixture images)
	@cd $(ROOT) && IMAGES=$(IMAGES) $(MAKEHELP) clean-fixtures

.PHONY: clean
clean:  ## Remove the build guest's copy of the tree
	@cd $(ROOT) && $(MAKEHELP) clean

.PHONY: package-zabbly
package-zabbly:  ## Package built Linux binaries for one exact Zabbly package version
	@cd $(ROOT) && scripts/k7d-lab/package-zabbly.sh "$(BIN_DIR)" "$(ZABBLY_VERSION)" "$(DEB_OUTPUT)"

# Copyright ectobase contributors
# SPDX-License-Identifier: Apache-2.0

GO ?= go
BIN := $(CURDIR)/bin/ectobase-qemu-machineruntime

.PHONY: build binaries fmt vet lint tidy test test-integration
build:
	$(GO) build ./...

binaries:
	$(GO) build -o $(BIN) ./cmd/ectobase-qemu-machineruntime

fmt:
	golangci-lint fmt

vet:
	$(GO) vet ./...

lint: vet
	golangci-lint run

tidy:
	$(GO) mod tidy

test:
	$(GO) test -race ./...

# A concurrent local rebuild must never change the provider half way
# through a crash and restart test.
test-integration: tags := integration
test-network: tags := integration,network
test-network: extra := ./internal/stagedtap
test-conformance: tags := integration,conformance
test-conformance: testargs = -run '$(RUN)'
test-uefi: tags := integration,uefi
test-uefi: testargs := -run '^TestSharedUEFIGuest$$'
test-uefi: export ECTOBASE_TEST_GUEST = $(shell nix build --no-link --print-out-paths path:./nix\#test-guest)/disk.raw
test-integration test-network test-conformance test-uefi:
	@set -eu; mkdir -p bin; \
	bin=$$(mktemp -d "$(CURDIR)/bin/test.XXXXXX"); \
	trap 'rm -f "$$bin/provider"; rmdir "$$bin"' EXIT; \
	$(GO) build -o "$$bin/provider" ./cmd/ectobase-qemu-machineruntime; \
	ECTOBASE_QEMU_RUNTIME="$$bin/provider" $(GO) test -count=1 -tags $(tags) -timeout 15m -v ./test/integration $(extra) $(testargs)

# MachineRuntime also has unconditional two-host live migration rows. Run
# the single-host rows on two separate daemons, including target grants.
# Set RUN=TestMachineRuntime to see the full upstream suite.
GRANTS := CreateMachine|POWER_|a_repeated_CreateMachine|a_superseded|a_MIGRATION_TARGET|a_second_MIGRATION_TARGET|a_released|dual-hold:
DELETE := DeleteMachine_(always|before|ends)|a_(machine|migration_target)_(that_was_deleted|whose_DeleteMachine)|G25|a_deleted_machine
DEVICES := safe_retry|a_call_on_a_volume|a_volume_has_the_serial|a_machine_without_a_free_slot|DetachVolume_unplugs
CONSOLE := a_runtime_has_a_console|the_headers_of_a_console|a_console_session|a_second_console|no_input_of_the_first|a_newer_epoch_ends|a_caller_that_does_not_read|a_restart_of_the_provider_ends
RUN ?= ^TestMachineRuntime$$/^(node_tier|GetInfo|Probe|GetMachine|ListMachines|PrepareMigration_of_an_ACTIVE|Migrate_of_a_MIGRATION_TARGET|$(GRANTS)|$(DELETE)|$(DEVICES)|$(CONSOLE))

# vmtest evaluates its current directory as a flake. Copy just the Nix
# files to avoid needing Git SHA-256 support in Nix's libgit2.
test-host:
	@set -eu; mkdir -p bin; \
	bin=$$(mktemp -d "$(CURDIR)/bin/host.XXXXXX"); \
	flake=$$(mktemp -d); \
	trap 'rm -rf "$$bin" "$$flake"' EXIT; \
	CGO_ENABLED=0 $(GO) build -o "$$bin/provider" ./cmd/ectobase-qemu-machineruntime; \
	CGO_ENABLED=0 $(GO) test -c -tags systemhost -o "$$bin/client.test" ./test/block; \
	as --32 -o "$$bin/boot.o" test/integration/testdata/boot.S; \
	ld -m elf_i386 -Ttext 0x7c00 --oformat binary -o "$$bin/boot.raw" "$$bin/boot.o"; \
	cp nix/* "$$flake"; cd "$$flake"; \
	ECTOBASE_VMTEST_BIN="$$bin" VMTEST_MACHINES=vms vmtest vm-block

# The simulator and the other provider use their own pinned modules.
# Build the test against core without importing Kubernetes in this module.
test-simulator:
	@set -eu; mkdir -p bin; \
	bin=$$(mktemp -d "$(CURDIR)/bin/sim.XXXXXX"); \
	trap 'rm -rf "$$bin"' EXIT; \
	tools=$$(nix build --no-link --print-out-paths path:./nix#simulator-tools); \
	guest=$$(nix build --no-link --print-out-paths path:./nix#test-guest); \
	$(GO) build -o "$$bin/provider" ./cmd/ectobase-qemu-machineruntime; \
	$(GO) -C "$$tools/core" build -mod=readonly -o "$$bin/ectoctl-sim" ./cmd/ectoctl-sim; \
	$(GO) -C "$$tools/provider" build -mod=readonly -o "$$bin/" \
	  ./cmd/ectobase-ch-machineruntime ./cmd/ectobase-ch-relay; \
	PATH="$$tools/bin:$$PATH" \
	ECTOBASE_QEMU_RUNTIME="$$bin/provider" \
	ECTOBASE_CH_RUNTIME="$$bin/ectobase-ch-machineruntime" \
	ECTOBASE_CH_FIRMWARE="$$tools/CLOUDHV.fd" \
	ECTOBASE_TEST_GUEST="$$guest/disk.raw" \
	ECTOBASE_SIM_BINARY="$$bin/ectoctl-sim" \
	ECTOBASE_SIM_KUBERNETES_BINARIES="$$tools/bin" \
	$(GO) -C "$$tools/core" test -mod=readonly -count=1 -timeout=6m -v "$(CURDIR)/test/simulator/mixed_test.go"

.PHONY: test-network test-conformance test-uefi test-host test-simulator

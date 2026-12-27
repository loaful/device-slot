.PHONY: build test check check-cli check-packages gate gate-parts static contract gate-packages gate-cli gate-matrix gate-reentry gate-timing hil test-macos install dist clean

# install puts the binary at $(DESTDIR)$(BINDIR)/device-slot.
PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin

# VERSION is embedded into `device-slot version` and dist tarball names.
VERSION ?= $(shell git describe --tags --exact-match 2>/dev/null || echo v0.8.2)

# verify-cli-contract.sh requires Bash 4.2+; prefer Homebrew/usr-local Bash
# before falling back to PATH so macOS's default /bin/bash 3.2 does not fail.
BASH ?= $(shell for b in /opt/homebrew/bin/bash /usr/local/bin/bash "$$(command -v bash)"; do [ -x "$$b" ] && "$$b" -c '(( BASH_VERSINFO[0] > 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] >= 2) ))' 2>/dev/null && echo "$$b" && break; done)

DIST_TARGETS ?= darwin/arm64 darwin/amd64 linux/amd64 linux/arm64
LDFLAGS ?= -s -w -X github.com/loaful/device-slot/internal/cli.version=$(VERSION)

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/device-slot ./cmd/device-slot

test:
	go test -race ./...

# check is the commit stage, run before every land and by ci.yml: build, format,
# vet, the CLI contract, and the race suite without what a short run leaves out
# (testing.Short). The tests of internal/cli run one after the other and mostly
# wait, so they go into several processes, beside the other packages.
CHECK_SHARDS ?= 6
check: static contract
	$(MAKE) -j2 check-cli check-packages

check-cli:
	scripts/test-shards.sh $(CHECK_SHARDS) ./internal/cli -short -race -count=1 -timeout 10m

check-packages:
	go test -short -race -count=1 -timeout 10m $$(go list ./... | grep -v '/internal/cli$$')

# gate is the full suite. full.yml runs its parts on a release candidate and at
# night, each on a machine of its own, and learns them from gate-parts.
GATE_PARTS := static contract gate-packages gate-cli gate-matrix gate-reentry gate-timing
gate: $(GATE_PARTS)

gate-parts:
	@printf '%s\n' $(GATE_PARTS) | jq -Rnc '[inputs]'

static:
	test -z "$$(gofmt -l .)"
	go vet ./...

# Every test under the race detector.
gate-packages:
	go test -race -count=1 -timeout 30m $$(go list ./... | grep -v '/internal/cli$$')

GATE_SHARDS ?= 4
gate-cli:
	scripts/test-shards.sh $(GATE_SHARDS) ./internal/cli -race -count=1 -timeout 30m

# And again without it, which measures their times: the lease matrix, the way
# back to a direct path, and the rest (the gaps at the transport, bulk beside
# input, the end of a lease, the start of an offer). A simulated lease mostly
# waits, so LEASES of them run at once, whatever the number of processors.
LEASES ?= 10
gate-matrix:
	go test -count=1 -timeout 30m -parallel $(LEASES) -run '^TestMatrix$$' ./internal/cli

gate-reentry:
	go test -count=1 -timeout 30m -parallel $(LEASES) -run '^TestReentry$$' ./internal/cli

gate-timing:
	go test -count=1 -p 1 -timeout 30m -run '^(TestRelayPicture|TestGapsAtTheTransport|TestInputBesideAnUploadOnDirect|TestDownloadAfterAnUpload|TestTransfersInTurnWhileWatched|TestUploadGoesOnWhenTheScreenOpens|TestOwnerStopIsHeardAfterTheDataEnds|TestLeavingConfirmsTheTerminalMessage|TestCloseDoesNotWaitForAStalledRoute|TestLendOfferOneCommandEveryDeviceKind|TestLendOfferHoldsNoCallerDescriptor|TestScreenServeDetachWithUI|TestBorrowDetachPendingOutcomes)$$' ./internal/leaseconn ./internal/cli

# contract is the unmodified black-box CLI contract check against a fresh build.
contract: build
	@test -n "$(BASH)" || { echo "the CLI contract requires Bash 4.2+ (install Homebrew bash, put it first on PATH, or pass BASH=/path/to/bash)" >&2; exit 2; }
	$(BASH) scripts/verify-cli-contract.sh --profile tests/device-slot.env bin/device-slot

# hil leases the one phone that is plugged in and looks at its screen over the
# saved broker, about 5 minutes. A release needs it on the candidate's files:
# make hil BIN=<the unpacked candidate>/device-slot
BIN ?= bin/device-slot
hil: test-macos
	@test -x "$(BIN)" || { echo "hil: no program at $(BIN); run make build, or pass BIN=" >&2; exit 2; }
	python3 -I scripts/record-phone.py check --bin "$(BIN)"

# test-macos runs what the Linux machines of full.yml skip: the tests that need
# AppleScript, plutil, VideoToolbox or the tools of LaunchServices. It is a part
# of hil, which runs on a Mac anyway: a hosted one may not come for 15 minutes.
MACOS_TESTS := TestEmbeddedAppleScriptsCompile TestDialogArgsKeepDataOutOfScriptText \
	TestOpenLoopbackURLScriptRefusesBadURLsOnStdin TestExecMacToolsStopsOnCancel \
	TestApproverScriptsCompile TestApproverAppletRefusesV1ApproveLinks \
	TestApproverAppletV2LendStdinAndFinderReopen TestURLHandlerInstallWithRealTools \
	TestDetachedWorkerWarnsAboutSSHLocalNetwork TestVideoHelperEncodes \
	TestBuildXCTestConfigurationPlistAndXCTestRunPatch
empty :=
test-macos:
	go test -count=1 -run '^($(subst $(empty) $(empty),|,$(strip $(MACOS_TESTS))))$$' ./internal/cli ./internal/ios ./internal/ioshost

# dist builds cross-compiled tarballs (device-slot + README + SKILL docs)
# and verifies SHA256SUMS from a clean git tree.
dist:
	@test -n "$(BASH)" || { echo "dist requires Bash 4.2+ (install Homebrew bash, put it first on PATH, or pass BASH=/path/to/bash)" >&2; exit 2; }
	VERSION="$(VERSION)" DIST_TARGETS="$(DIST_TARGETS)" $(BASH) scripts/dist.sh

install:
	mkdir -p $(DESTDIR)$(BINDIR)
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(DESTDIR)$(BINDIR)/device-slot ./cmd/device-slot

clean:
	rm -rf bin dist

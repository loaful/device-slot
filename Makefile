.PHONY: build test check gate static gate-race gate-timing contract install dist clean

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
# vet, the race suite without the tests that say testing.Short() leaves them
# out, and the CLI contract.
check: static contract
	go test -short -race -count=1 -timeout 10m ./...

# gate is the full suite. full.yml runs its parts on a release candidate and at
# night, each on a machine of its own.
gate: static contract gate-race gate-timing

static:
	test -z "$$(gofmt -l .)"
	go vet ./...

gate-race:
	go test -race -count=1 -timeout 30m ./...

# gate-timing runs the lease matrix, the gaps at its transport, bulk beside
# input, the end of a lease and the start of an offer again without the race
# detector, which measures their times (about 15 minutes).
gate-timing:
	go test -count=1 -p 1 -timeout 30m -run '^(TestMatrix|TestReentry|TestRelayPicture|TestGapsAtTheTransport|TestInputBesideAnUploadOnDirect|TestDownloadAfterAnUpload|TestTransfersInTurnWhileWatched|TestUploadGoesOnWhenTheScreenOpens|TestOwnerStopIsHeardAfterTheDataEnds|TestLeavingConfirmsTheTerminalMessage|TestCloseDoesNotWaitForAStalledRoute|TestLendOfferOneCommandEveryDeviceKind|TestLendOfferHoldsNoCallerDescriptor|TestScreenServeDetachWithUI|TestBorrowDetachPendingOutcomes)$$' ./internal/leaseconn ./internal/cli

# contract is the unmodified black-box CLI contract check against a fresh build.
contract: build
	@test -n "$(BASH)" || { echo "the CLI contract requires Bash 4.2+ (install Homebrew bash, put it first on PATH, or pass BASH=/path/to/bash)" >&2; exit 2; }
	$(BASH) scripts/verify-cli-contract.sh --profile tests/device-slot.env bin/device-slot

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

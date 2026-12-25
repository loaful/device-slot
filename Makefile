.PHONY: build test gate install dist clean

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

# gate is the full pre-merge check: format, vet, race test suite, the lease
# matrix, the gaps at its transport, bulk beside input, the end of a lease and
# the start of an offer again without the race detector, which measures their
# times (about 15 minutes), and the unmodified
# black-box CLI contract gate against a fresh build.
gate: build
	test -z "$$(gofmt -l .)"
	go vet ./...
	go test -race -count=1 -timeout 30m ./...
	go test -count=1 -p 1 -timeout 30m -run '^(TestMatrix|TestReentry|TestRelayPicture|TestGapsAtTheTransport|TestInputBesideAnUploadOnDirect|TestDownloadAfterAnUpload|TestTransfersInTurnWhileWatched|TestUploadGoesOnWhenTheScreenOpens|TestOwnerStopIsHeardAfterTheDataEnds|TestLeavingConfirmsTheTerminalMessage|TestCloseDoesNotWaitForAStalledRoute|TestLendOfferOneCommandEveryDeviceKind|TestLendOfferHoldsNoCallerDescriptor|TestScreenServeDetachWithUI|TestBorrowDetachPendingOutcomes)$$' ./internal/leaseconn ./internal/cli
	@test -n "$(BASH)" || { echo "gate requires Bash 4.2+ (install Homebrew bash, put it first on PATH, or pass BASH=/path/to/bash)" >&2; exit 2; }
	$(BASH) $(HOME)/.agents/skills/agent-cli-design/scripts/verify-cli-contract.sh --profile tests/device-slot.env bin/device-slot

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

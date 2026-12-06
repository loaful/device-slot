.PHONY: build test gate install dist clean

# install puts the binary at $(DESTDIR)$(BINDIR)/device-slot.
PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin

# VERSION is embedded into `device-slot version` and dist tarball names.
VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo 0.1.0-dev)

# verify-cli-contract.sh requires Bash 4.2+; prefer Homebrew/usr-local Bash
# before falling back to PATH so macOS's default /bin/bash 3.2 does not fail.
BASH ?= $(shell for b in /opt/homebrew/bin/bash /usr/local/bin/bash "$$(command -v bash)"; do [ -x "$$b" ] && "$$b" -c '(( BASH_VERSINFO[0] > 4 || (BASH_VERSINFO[0] == 4 && BASH_VERSINFO[1] >= 2) ))' 2>/dev/null && echo "$$b" && break; done)

# Hardened Tailscale tsnet build tags: compile out PeerAPI server (eliminating
# wildcard host TCP listeners), portmapper, routing, serve/funnel, SSH, and
# unused Tailscale surfaces (spec §2, Goal 05 BOUNDARIES).
TSNET_BUILD_TAGS ?= ts_omit_peerapiserver,ts_omit_peerapiclient,ts_omit_portmapper,ts_omit_advertiseexitnode,ts_omit_advertiseroutes,ts_omit_useexitnode,ts_omit_useroutes,ts_omit_osrouter,ts_omit_serve,ts_omit_ssh,ts_omit_taildrop,ts_omit_drive,ts_omit_webclient,ts_omit_logtail,ts_omit_relayserver,ts_omit_appconnectors,ts_omit_outboundproxy,ts_omit_wakeonlan,ts_omit_capture,ts_omit_debug,ts_omit_acme,ts_omit_bird,ts_omit_kube,ts_omit_aws
DIST_TARGETS ?= darwin/arm64 darwin/amd64 linux/amd64 linux/arm64
LDFLAGS ?= -s -w -X github.com/loaful/device-slot/internal/cli.version=$(VERSION)

build:
	go build -tags "$(TSNET_BUILD_TAGS)" -ldflags "$(LDFLAGS)" -o bin/device-slot ./cmd/device-slot

test:
	go test -race ./...

# gate is the full pre-merge check: format, vet, race test suite, and the
# unmodified black-box CLI contract gate against a fresh build.
gate: build
	test -z "$$(gofmt -l .)"
	go vet ./...
	go test -race -count=1 ./...
	@test -n "$(BASH)" || { echo "gate requires Bash 4.2+ (install Homebrew bash, put it first on PATH, or pass BASH=/path/to/bash)" >&2; exit 2; }
	$(BASH) $(HOME)/.agents/skills/agent-cli-design/scripts/verify-cli-contract.sh --profile tests/device-slot.env bin/device-slot

# dist builds cross-compiled hardened tarballs (device-slot + adb-slot symlink
# + README + SKILL docs) and verifies SHA256SUMS from a clean git tree.
dist:
	@test -n "$(BASH)" || { echo "dist requires Bash 4.2+ (install Homebrew bash, put it first on PATH, or pass BASH=/path/to/bash)" >&2; exit 2; }
	VERSION="$(VERSION)" TSNET_BUILD_TAGS="$(TSNET_BUILD_TAGS)" DIST_TARGETS="$(DIST_TARGETS)" $(BASH) scripts/dist.sh

install:
	mkdir -p $(DESTDIR)$(BINDIR)
	go build -tags "$(TSNET_BUILD_TAGS)" -ldflags "$(LDFLAGS)" -o $(DESTDIR)$(BINDIR)/device-slot ./cmd/device-slot

clean:
	rm -rf bin dist

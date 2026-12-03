VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
# The build date is the COMMIT time, not the wall clock: the same commit then
# builds the same binary on any machine, and `connect`, which compares the
# whole version line, never sees a rebuild of the running commit as stale.
# Outside a git checkout (a source tarball) it falls back to the clock.
ifeq ($(origin DATE),undefined)
DATE    := $(shell TZ=UTC git log -1 --date=format-local:%Y-%m-%dT%H:%M:%SZ --format=%cd 2>/dev/null || date -u +%Y-%m-%dT%H:%M:%SZ)
endif
# One string that names the build, in every binary of it. The client finds
# its own stamp in a cross binary before it stages that binary on a host
# (internal/cli/staged.go); -trimpath removes the build flags from the
# binary's build info, so this is what remains to tell two builds apart.
STAMP    = hauntty|build|$(VERSION)|$(COMMIT)|$(DATE)|end
LDFLAGS  = -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildDate=$(DATE) -X main.buildStamp=$(STAMP)
# -trimpath keeps the builder's directory names out of the binary;
# -buildvcs=false because version, commit and date are stamped above, and the
# toolchain's own VCS stamp changes with any untracked file in the checkout.
GOFLAGS_BUILD = -trimpath -buildvcs=false

.PHONY: build build-all clean test cover cover-profile check check-fmt check-tidy check-licenses vet lint \
        check-fuzz-targets fuzz vulncheck check-reproducible check-workflows check-links check-identifiers \
        check-docs check-e2e e2e licenses print-stamp print-govulncheck-version

# The Go commands of a module run with the toolchain the go command selects
# for it (go.mod's minimum, fetched when the local go is older); gofmt is a
# separate program, so it is taken from that same toolchain.
GOFMT ?= $(shell go env GOROOT)/bin/gofmt

# Single binary. cgo-free (cross-compiles with CGO_ENABLED=0, no C toolchain),
# but dynamically links glibc because purego pulls dlopen/dlsym from libc to
# read NVML at runtime. GPU source is decided at runtime: NVML if
# libnvidia-ml.so loads, else nvidia-smi if present, else host-only.
build:
	go build $(GOFLAGS_BUILD) -ldflags "$(LDFLAGS)" -o hauntty .

# Release artifacts: linux amd64 + arm64, darwin arm64 (remote Macs; connect
# picks hauntty-<os>-<arch> from `uname -sm`).
build-all: build
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build $(GOFLAGS_BUILD) -ldflags "-s -w $(LDFLAGS)" -o hauntty-linux-amd64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build $(GOFLAGS_BUILD) -ldflags "-s -w $(LDFLAGS)" -o hauntty-linux-arm64 .
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build $(GOFLAGS_BUILD) -ldflags "-s -w $(LDFLAGS)" -o hauntty-darwin-arm64 .

clean:
	rm -f hauntty hauntty-linux-amd64 hauntty-linux-arm64 hauntty-darwin-arm64

# The stamp `make build-all` puts in its binaries, for tools/ci/reproducible.sh.
print-stamp:
	@printf '%s\n' '$(STAMP)'

# ---------------------------------------------------------------------------
# Checks. Each job of .github/workflows/ci.yml runs the target named in its
# step, so what passes here is what a pull request is held to. `make check`
# runs the quick ones. The rest take minutes or need the network, and are
# run by name: fuzz, cover, check-reproducible, vulncheck.

check: check-fmt check-tidy check-licenses vet lint test check-fuzz-targets check-workflows check-docs check-e2e

check-fmt:
	@test -z "$$($(GOFMT) -l . | tee /dev/stderr)"

check-tidy:
	go mod tidy -diff

check-licenses:
	tools/third-party-licenses.sh --check

# This platform, then both platforms the binary is built for: each has files
# of its own (procmon, health, the port census).
vet:
	go vet ./...
	GOOS=linux go vet ./...
	GOOS=darwin go vet ./...

# golangci-lint with .golangci.yml, for linux and for darwin, at the version
# tools/ci/lint.sh states.
lint:
	tools/ci/lint.sh

# Under the race detector, against a real bash on a PTY.
test:
	go test -race -count=1 ./...

# The same tests with a coverage profile, and the floor of
# .github/coverage-floor.txt (a Linux figure; other platforms run fewer files).
cover: cover-profile
	python3 tools/ci/coverage.py coverage.out --floor-file .github/coverage-floor.txt

cover-profile:
	go test -race -count=1 -covermode=atomic -coverprofile=coverage.out ./...

check-fuzz-targets:
	tools/ci/fuzz.sh --named-in .github/workflows/nightly.yml

# Every fuzz target declared in the tree, FUZZTIME each.
FUZZTIME ?= 15s
fuzz:
	tools/ci/fuzz.sh --all $(FUZZTIME)

# Needs the network: the vulnerability database of the day. govulncheck is
# pinned like every other tool (the linter in tools/ci/lint.sh, actionlint
# below): built from source at this tag, its module checksum verified against
# the Go checksum database. The vulncheck job of ci.yml asks for the version
# with `make print-govulncheck-version`.
GOVULNCHECK_VERSION = v1.10.0
vulncheck:
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

print-govulncheck-version:
	@printf '%s\n' '$(GOVULNCHECK_VERSION)'

check-reproducible:
	tools/ci/reproducible.sh

# Syntax, expressions and embedded shell of the workflows (it uses shellcheck
# for `run:` blocks when there is one in PATH).
check-workflows:
	go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12 $(ACTIONLINT_FLAGS) .github/workflows/*.yml

check-links:
	python3 tools/check-links.py .

# Every identifier the reference documents name in backticks (components,
# architecture, security model, agent guide, contract, ADRs) exists in the
# code; the list of documents and the names that are not this project's are
# in the tool.
check-identifiers:
	go run tools/check-identifiers.go

check-docs: check-links check-identifiers

# What of the end-to-end suite runs without a container engine: it compiles
# and vets, and the estate generator passes its own tests.
check-e2e:
	go vet -tags e2e ./e2e/...
	go test -tags e2e -count=1 ./e2e/estate

# The suite itself: the real binary over real ssh against a generated estate.
# Needs docker or podman (e2e/README.md).
e2e:
	e2e/run.sh

# ---------------------------------------------------------------------------
# Generated files.

licenses:
	tools/third-party-licenses.sh

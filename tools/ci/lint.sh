#!/usr/bin/env bash
# Runs the linters, for each platform the binary is built for.
#
#   tools/ci/lint.sh                    golangci-lint for GOOS=linux, then GOOS=darwin
#   tools/ci/lint.sh darwin             for one platform
#   tools/ci/lint.sh --staticcheck linux   only the staticcheck step (see below)
#   tools/ci/lint.sh --version          the golangci-lint version this project is held to
#
# The linter's version is stated here and nowhere else; the lint job of
# .github/workflows/ci.yml asks this script for it. Change it deliberately,
# with its findings.
#
# golangci-lint is taken from $GOLANGCI_LINT, or from PATH when that one is
# the pinned version; otherwise it is built from source at the pinned tag
# into a temporary directory (the module's checksum is verified against the
# Go checksum database) and removed afterwards. Nothing is installed.
#
# staticcheck is one of golangci-lint's linters. It runs by itself only if
# .golangci.yml has switched it off there, so that it runs exactly once
# whatever the configuration says.
set -euo pipefail
cd "$(dirname "$0")/../.."

GOLANGCI_LINT_VERSION=v2.15.0
STATICCHECK_VERSION=2026.2.2

tmp=""
cleanup() { [ -z "$tmp" ] || rm -rf "$tmp"; }
trap cleanup EXIT

# Tools are built for this machine, whatever platform is being linted.
build_tool() { # <module path>@<version>; prints the path of the binary
  [ -n "$tmp" ] || tmp=$(mktemp -d)
  env -u GOOS -u GOARCH -u GOFLAGS GOBIN="$tmp" go install "$1" >&2
  echo "$tmp/$(basename "${1%@*}")"
}

linter=""
find_linter() {
  [ -z "$linter" ] || return 0
  local candidate
  for candidate in "${GOLANGCI_LINT:-}" "$(command -v golangci-lint || true)"; do
    [ -n "$candidate" ] || continue
    if "$candidate" version 2>/dev/null | grep -q "version ${GOLANGCI_LINT_VERSION#v} "; then
      linter=$candidate
      return 0
    fi
    echo "lint: $candidate is not golangci-lint $GOLANGCI_LINT_VERSION; not used" >&2
  done
  echo "lint: building golangci-lint $GOLANGCI_LINT_VERSION from source" >&2
  linter=$(build_tool "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$GOLANGCI_LINT_VERSION")
}

staticcheck_unless_enabled() { # goos
  find_linter
  if "$linter" linters | sed -n '/^Enabled/,/^Disabled/p' | grep -q '^staticcheck:'; then
    echo "lint: golangci-lint runs staticcheck; not running it a second time"
    return 0
  fi
  local sc
  sc=$(build_tool "honnef.co/go/tools/cmd/staticcheck@$STATICCHECK_VERSION")
  echo "lint: staticcheck $STATICCHECK_VERSION (GOOS=$1)"
  GOOS=$1 "$sc" ./...
}

case "${1:-}" in
  --version)
    echo "$GOLANGCI_LINT_VERSION"
    exit 0 ;;
  --staticcheck)
    staticcheck_unless_enabled "${2:?usage: tools/ci/lint.sh --staticcheck <goos>}"
    exit 0 ;;
  -*)
    echo "usage: tools/ci/lint.sh [goos ...] | --staticcheck <goos> | --version" >&2
    exit 2 ;;
esac

[ $# -gt 0 ] || set -- linux darwin
find_linter
for goos in "$@"; do
  echo "lint: golangci-lint $GOLANGCI_LINT_VERSION (GOOS=$goos)"
  GOOS=$goos "$linter" run ./...
  staticcheck_unless_enabled "$goos"
done

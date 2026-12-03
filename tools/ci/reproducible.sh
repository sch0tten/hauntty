#!/usr/bin/env bash
# Builds the release binaries twice and requires the same bytes both times,
# with no path of this machine inside them.
#
#   tools/ci/reproducible.sh
#
# The second build uses an empty build cache, so nothing the first one left
# behind can make the two agree. The binaries and first.sha256 (their digests)
# stay in the working directory, as `make build-all` leaves them.
#
# Outside a git checkout the Makefile would stamp the wall clock as the build
# date, and two builds a second apart would differ for that reason alone; the
# date is then fixed here to the Unix epoch.
set -euo pipefail
cd "$(dirname "$0")/../.."

binaries="hauntty-linux-amd64 hauntty-linux-arm64 hauntty-darwin-arm64"

sha256() { if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }

stamp=""
if ! git rev-parse --git-dir >/dev/null 2>&1; then
  stamp="DATE=1970-01-01T00:00:00Z"
  echo "reproducible: not a git checkout; build date fixed to the epoch"
fi

cache=$(mktemp -d)
trap 'chmod -R u+w "$cache" 2>/dev/null; rm -rf "$cache"' EXIT

# shellcheck disable=SC2086  # $binaries and $stamp are word lists
{
  make build-all $stamp
  sha256 $binaries > first.sha256
  GOCACHE="$cache" make build-all $stamp
  sha256 $binaries > second.sha256
}
if ! cmp -s first.sha256 second.sha256; then
  echo "reproducible: two builds of the same commit differ:" >&2
  diff first.sha256 second.sha256 >&2 || true
  rm -f second.sha256
  exit 1
fi
rm -f second.sha256
echo "reproducible: two builds, one with an empty cache, gave the same bytes"
cat first.sha256

# -trimpath is what keeps these out; this is the check that it still does.
here=$(pwd -P)
for f in $binaries; do
  for path in "$here" "$HOME" "${GITHUB_WORKSPACE:-}" /home/runner; do
    [ -n "$path" ] || continue
    if LC_ALL=C grep -aqF "$path/" "$f"; then
      echo "reproducible: $f contains a path of the build machine ($path)" >&2
      exit 1
    fi
  done
done
echo "reproducible: no path of the build machine in the binaries"

# The client stages a cross binary on a host only if it carries the stamp of
# the client's own build, and -trimpath leaves nothing else in the binary to
# tell builds apart. So the binaries just built, with the real flags, are
# checked by the code that will check them in use.
# shellcheck disable=SC2086
HAUNTTY_ARTIFACT_DIR="$here" HAUNTTY_ARTIFACT_STAMP="$(make -s print-stamp $stamp)" \
  go test -count=1 -run 'TestMakeArtifactsCarryTheStampOfTheirBuild' ./internal/cli
echo "reproducible: every binary carries the stamp of this build"

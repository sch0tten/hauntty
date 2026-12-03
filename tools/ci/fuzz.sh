#!/usr/bin/env bash
# Runs one fuzz target for a given time, wherever its package is.
#
#   tools/ci/fuzz.sh FuzzDecodeRequest 30s
#   tools/ci/fuzz.sh --all 15s      every target declared in the tree, one after another
#   tools/ci/fuzz.sh --list         their names
#   tools/ci/fuzz.sh --named-in .github/workflows/nightly.yml
#                                   exit 1 unless that workflow's matrix names
#                                   exactly the targets in the tree
#
# The package is found from the function's declaration, so neither this
# script nor the workflows that call it name a package path. A failing input
# is written by `go test` to <package>/testdata/fuzz/<target>/; the path is
# printed so that a workflow can keep it.
set -euo pipefail
cd "$(dirname "$0")/../.."

usage="usage: tools/ci/fuzz.sh <FuzzTarget>|--all <duration, e.g. 30s or 5m>  |  tools/ci/fuzz.sh --list  |  tools/ci/fuzz.sh --named-in <workflow>"
target=${1:?$usage}

# Targets are found by declaration, so a new one is run by --all without
# being named anywhere.
list_targets() {
  grep -rhoE --include='*_test.go' '^func Fuzz[A-Za-z0-9_]+\(' . | sed -e 's/^func //' -e 's/($//' | LC_ALL=C sort
}
if [ "$target" = "--list" ]; then
  list_targets
  exit 0
fi
# A workflow that runs one job per target has to name them: a target added to
# the tree and not to its matrix would never get that run.
if [ "$target" = "--named-in" ]; then
  workflow=${2:?$usage}
  named=$(sed -n 's/^ *- \(Fuzz[A-Za-z0-9_]*\)$/\1/p' "$workflow" | LC_ALL=C sort)
  if [ "$(list_targets)" != "$named" ]; then
    echo "fuzz: the targets in the tree (<) are not the ones $workflow names (>):" >&2
    diff <(list_targets) <(printf '%s\n' "$named") >&2 || true
    exit 1
  fi
  echo "fuzz: $workflow names all $(list_targets | grep -c .) targets in the tree"
  exit 0
fi
duration=${2:?$usage}
if [ "$target" = "--all" ]; then
  failed=""
  for t in $(list_targets); do
    "$0" "$t" "$duration" || failed="$failed $t"
  done
  if [ -n "$failed" ]; then
    echo "fuzz: failed:$failed" >&2
    exit 1
  fi
  exit 0
fi

case "$target" in
  Fuzz*[!A-Za-z0-9_]*|Fuzz) echo "fuzz: '$target' is not a fuzz target name" >&2; exit 2 ;;
  Fuzz*) ;;
  *) echo "fuzz: '$target' is not a fuzz target name" >&2; exit 2 ;;
esac

files=$(grep -rlE --include='*_test.go' "^func ${target}\(" . || true)
count=$(printf '%s' "$files" | grep -c . || true)
if [ "$count" -ne 1 ]; then
  echo "fuzz: expected one declaration of $target, found $count" >&2
  [ -z "$files" ] || printf '%s\n' "$files" | sed 's/^/  /' >&2
  exit 2
fi
pkg=$(dirname "$files")

echo "fuzz: $target in $pkg for $duration"
if ! go test "$pkg" -run '^$' -fuzz "^${target}\$" -fuzztime "$duration"; then
  echo "fuzz: $target failed; the input, if one was written, is under $pkg/testdata/fuzz/$target/" >&2
  exit 1
fi

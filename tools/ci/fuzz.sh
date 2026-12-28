#!/usr/bin/env bash
# Runs one fuzz target for a given time, wherever its package is.
#
#   tools/ci/fuzz.sh FuzzDecodeRequest 30s
#   tools/ci/fuzz.sh --all 15s      every target declared in the tree, one after another
#   FUZZ_JOBS=8 tools/ci/fuzz.sh --all 15s
#                                   the same targets, 8 at a time, each with
#                                   -parallel FUZZ_PARALLEL (default: the CPUs
#                                   divided by FUZZ_JOBS, at least 1); output
#                                   per target, in name order, once all ended.
#                                   Wall time ~ targets/FUZZ_JOBS x duration,
#                                   and each target gets fewer workers: a
#                                   pre-merge smoke, not the nightly search.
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
  jobs=${FUZZ_JOBS:-1}
  case "$jobs" in ''|*[!0-9]*|0) echo "fuzz: FUZZ_JOBS must be a positive integer, not '$jobs'" >&2; exit 2 ;; esac
  if [ "$jobs" -gt 1 ]; then
    cpus=$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 2)
    per=${FUZZ_PARALLEL:-$(( cpus / jobs ))}
    [ "$per" -ge 1 ] 2>/dev/null || per=1
    out=$(mktemp -d)
    trap 'rm -rf "$out"' EXIT
    # xargs, not `wait -n`: macOS ships bash 3.2. The single quotes are the
    # child shell's script; its variables come from the environment.
    # shellcheck disable=SC2016
    list_targets | FUZZ_OUT=$out FUZZ_PER=$per FUZZ_DUR=$duration FUZZ_SELF=$0 \
      xargs -P "$jobs" -I{} sh -c 'FUZZ_PARALLEL_FLAG="-parallel=$FUZZ_PER" "$FUZZ_SELF" "$1" "$FUZZ_DUR" > "$FUZZ_OUT/$1.log" 2>&1; echo $? > "$FUZZ_OUT/$1.rc"' _ {}
    for t in $(list_targets); do
      cat "$out/$t.log"
      [ "$(cat "$out/$t.rc" 2>/dev/null)" = 0 ] || failed="$failed $t"
    done
  else
    for t in $(list_targets); do
      "$0" "$t" "$duration" || failed="$failed $t"
    done
  fi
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

echo "fuzz: $target in $pkg for $duration${FUZZ_PARALLEL_FLAG:+ ($FUZZ_PARALLEL_FLAG)}"
if ! go test "$pkg" -run '^$' -fuzz "^${target}\$" -fuzztime "$duration" ${FUZZ_PARALLEL_FLAG:+"$FUZZ_PARALLEL_FLAG"}; then
  echo "fuzz: $target failed; the input, if one was written, is under $pkg/testdata/fuzz/$target/" >&2
  exit 1
fi

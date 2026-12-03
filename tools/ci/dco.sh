#!/usr/bin/env bash
# Checks that every commit in a range carries a sign-off (dco.yml).
#
#   tools/ci/dco.sh <base> <head>      commits reachable from head, not from base
#
# A commit passes if its message has a trailer `Signed-off-by: Name <email>`.
# Merge commits are skipped: they have no content of their own to certify.
# If no sign-off names the commit's author, that is said, and does not fail:
# a sign-off by the person submitting someone else's patch is valid under the
# DCO.
set -euo pipefail

base=${1:?usage: tools/ci/dco.sh <base> <head>}
head=${2:?usage: tools/ci/dco.sh <base> <head>}

commits=$(git rev-list --no-merges "$base..$head")
if [ -z "$commits" ]; then
  echo "dco: no commits between $base and $head"
  exit 0
fi

missing=0
total=0
for c in $commits; do
  total=$((total + 1))
  short=$(git log -1 --format=%h "$c")
  subject=$(git log -1 --format=%s "$c")
  author=$(git log -1 --format=%ae "$c")
  signoffs=$(git log -1 --format='%(trailers:key=Signed-off-by,valueonly)' "$c" | grep -E '^.+ <[^<> ]+@[^<> ]+>$' || true)
  if [ -z "$signoffs" ]; then
    missing=$((missing + 1))
    # Only the abbreviated hash goes into the annotation; the subject is
    # the contributor's text and is printed as plain output.
    echo "::error title=No Signed-off-by::commit $short has no Signed-off-by line"
    printf 'MISSING  %s  %s\n' "$short" "$subject"
    continue
  fi
  printf 'ok       %s  %s\n' "$short" "$subject"
  if ! printf '%s\n' "$signoffs" | grep -qiF "<$author>"; then
    printf 'note     %s  signed off, but not by its author\n' "$short"
  fi
done

if [ "$missing" -gt 0 ]; then
  cat <<'MSG'

Sign your commits off with `git commit -s`. To add the line to commits you
have already made:

    git rebase --signoff <base branch>
    git push --force-with-lease

The line states that you have the right to submit the change:
https://developercertificate.org/
MSG
  echo "dco: $missing of $total commits are not signed off" >&2
  exit 1
fi
echo "dco: all commits are signed off ($total)"

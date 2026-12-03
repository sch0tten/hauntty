#!/usr/bin/env bash
# Keeps at most ONE open issue about the nightly run (nightly.yml).
#
#   a job failed    open the issue, or add a comment to the one already open
#   all passed      if the issue is open, say so on it and close it
#
# So a failing night is never silent, and a week of failing nights is one
# issue with seven comments, not seven issues.
#
# Environment (all set by the workflow):
#   GH_TOKEN, GH_REPO          a token with issues: write, and owner/name
#   RUN_URL, COMMIT            the run and the commit it tested
#   RESULT_FUZZ, RESULT_E2E, RESULT_VULNCHECK   success | failure | cancelled | skipped
#   E2E_SEED, E2E_NODES        the estate the end-to-end suite ran against
#
# The backticks in the printf formats below are Markdown, not shell.
# shellcheck disable=SC2016
set -euo pipefail

TITLE="Nightly checks are failing"
BOT="github-actions[bot]"

: "${GH_REPO:?}" "${RUN_URL:?}" "${COMMIT:?}"
: "${RESULT_FUZZ:?}" "${RESULT_E2E:?}" "${RESULT_VULNCHECK:?}"

# The issue is recognised by its exact title and by having been opened by the
# workflow, so an issue a person opens is never commented on or closed here.
number=$(gh api --paginate "repos/$GH_REPO/issues?state=open&per_page=100" \
  --jq ".[] | select(.pull_request == null and .title == \"$TITLE\" and .user.login == \"$BOT\") | .number" \
  | head -1)

failed=0
for r in "$RESULT_FUZZ" "$RESULT_E2E" "$RESULT_VULNCHECK"; do
  [ "$r" = success ] || failed=1
done

body=$(mktemp)
trap 'rm -f "$body"' EXIT

if [ "$failed" -eq 0 ]; then
  if [ -z "$number" ]; then
    echo "nightly: all jobs passed; no open issue"
    exit 0
  fi
  printf 'Passing again: %s (commit `%s`). Closing.\n' "$RUN_URL" "$COMMIT" > "$body"
  gh issue close "$number" --comment "$(cat "$body")"
  echo "nightly: all jobs passed; closed #$number"
  exit 0
fi

{
  printf 'The nightly run failed: %s\n\n' "$RUN_URL"
  printf 'Commit `%s`.\n\n' "$COMMIT"
  printf '| Job | Result |\n|---|---|\n'
  printf '| fuzz (both targets) | %s |\n' "$RESULT_FUZZ"
  printf '| end-to-end suite | %s |\n' "$RESULT_E2E"
  printf '| govulncheck | %s |\n\n' "$RESULT_VULNCHECK"
  if [ "$RESULT_E2E" != success ] && [ -n "${E2E_SEED:-}" ]; then
    printf 'The end-to-end suite ran against a generated estate. To reproduce it:\n\n'
    printf '    E2E_SEED=%s E2E_NODES=%s e2e/run.sh\n\n' "$E2E_SEED" "${E2E_NODES:-5}"
    printf 'The driver log and the daemons'"'"' logs are artifacts of the run.\n\n'
  fi
  if [ "$RESULT_FUZZ" != success ]; then
    printf 'A failing fuzz input, if one was found, is an artifact of the run; copy it\n'
    printf 'into the package'"'"'s `testdata/fuzz/<target>/` and `go test` replays it.\n\n'
  fi
  if [ "$RESULT_VULNCHECK" != success ]; then
    printf 'govulncheck reports only vulnerabilities the code can reach; the job log names\n'
    printf 'the module and the fixed version.\n\n'
  fi
  printf 'This issue is kept by `.github/workflows/nightly.yml`: later failures are added\n'
  printf 'as comments, and the first passing night closes it.\n'
} > "$body"

if [ -n "$number" ]; then
  gh issue comment "$number" --body-file "$body"
  echo "nightly: failure added to #$number"
else
  gh issue create --title "$TITLE" --body-file "$body"
  echo "nightly: opened an issue"
fi

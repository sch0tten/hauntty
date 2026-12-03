## What this changes

## Why

## How it was tested

<!-- The command you ran and what it printed. "CI passes" is not a test of the change. -->

## Checklist

- [ ] `go vet ./...` and `go test -race ./...` pass
- [ ] A test fails without this change and passes with it
- [ ] Agent-visible behavior changed: `internal/cli/guide_contract.md` and the reference it touches (`docs/protocol.md`, `docs/json-output.md` or `docs/census.md`) are updated in this PR
- [ ] It changes what a daemon can reach or what a client trusts: `docs/security-model.md` is updated in this PR, and `SECURITY.md` too for a new gap or advisory
- [ ] Commits are signed off (`git commit -s`), see CONTRIBUTING.md

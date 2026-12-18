<!--
PR title: Conventional Commits, e.g. `fix(rpc): ...`, `feat(evm)!: ...` for breaking changes.
One lowercase imperative sentence stating the intent, no trailing period. It becomes the commit on `develop`.
See https://github.com/crypto-org-chain/ethermint/blob/develop/CONTRIBUTING.md#pr-titles
-->

Closes: #

## Problem

<!-- What is wrong or missing, and who it affects. -->

## Solution

<!-- What this PR changes and why this approach. Point reviewers to the files that matter most. -->

## Checklist

- [ ] The branch is rebased on the latest `develop` (or targets the right `release/*` branch).
- [ ] Non-trivial changes have tests, and `make test-unit` passes.
- [ ] `make lint` passes (run `make lint-fix` to format).
- [ ] State-machine changes are flagged with `!` in the title and listed under `State Machine Breaking`.
- [ ] After Go dependency changes, `gomod2nix.toml` is regenerated and `make vulncheck` is clean.
- [ ] If the change affects nodes or RPC, the relevant integration tests pass (`TESTS_TO_RUN=<marker> make run-integration-tests`).
- [ ] If users see a change, `CHANGELOG.md` has one entry under `## Unreleased` ([format](https://github.com/crypto-org-chain/ethermint/blob/develop/CONTRIBUTING.md#changelog)).

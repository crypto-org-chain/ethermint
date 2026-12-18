# Contributing

Thank you for considering a contribution to Ethermint, the EVM library behind
[Cronos](https://github.com/crypto-org-chain/cronos). Contributions can be discussion, issues or code.

All contributors are expected to follow the [Code of Conduct](./CODE_OF_CONDUCT.md). Report security
issues privately as described in [SECURITY.md](./SECURITY.md), never in a public issue.

## Issues and proposals

1. [Open](https://github.com/crypto-org-chain/ethermint/issues/new/choose) or
   [find](https://github.com/crypto-org-chain/ethermint/issues) an issue for the problem.
2. For a proposal, wait until it is accepted before writing code. Comment on the issue to say you are
   working on it, so nobody duplicates the work.
3. Consensus-breaking or large structural changes start as an
   [Architecture Decision Record](./docs/architecture/PROCESS.md).

Small, obvious fixes such as typos don't need an issue. A larger PR opened without a design discussion
is likely to be rejected.

## Development workflow

1. Fork the repository, or push a branch if you have write access.
2. Branch from the latest `develop` and target `develop` with the PR. Fixes for a release are
   backported to `release/vX.Y.x` afterwards.
3. Make the change with tests for any non-trivial code.
4. Run the checks below, and rebase on `develop` before asking for review.
5. Open the PR (a draft is fine for early feedback) with a title following [PR titles](#pr-titles),
   then fill in the template.

Build, test and lint commands are listed in [AGENTS.md](./AGENTS.md#build-test-lint). Before pushing:

```bash
make lint-fix && make lint   # golangci-lint (gofumpt), flake8, nixfmt
make test-unit               # Go unit tests, with -race
```

After changing Go dependencies, regenerate `gomod2nix.toml` with `nix run -f ./nix gomod2nix` and run
`make vulncheck`.

### Code style

Style is enforced by `make lint` (configured in `.golangci.yml`) and follows the
[Uber Go Style Guide](https://github.com/uber-go/guide/blob/master/style.md). The specific rules,
including errors, tests and determinism, are in [AGENTS.md](./AGENTS.md#code-style).

Tests use `testify`'s `require` and are table-driven where a function is checked against several
inputs. Name each case so a failure says which one broke.

### Code comments

Default to no comment. Write one only when the code cannot say it: a non-obvious *why*, an invariant,
a consensus/determinism or security constraint, a workaround for an external bug, or a surprising edge
case. Don't restate the code or narrate the change; that belongs in the commit message. Exported
identifiers still get a short doc comment. The full rules are in
[AGENTS.md](./AGENTS.md#code-comments).

### Protobuf

Proto sources live in `proto/` and are built in a Docker image, so Docker must be running.

- `make proto-gen` regenerates the Go code.
- `make proto-format`, `make proto-lint` and `make proto-check-breaking` format, lint and check for
  breaking changes; `make proto-all` runs them all.

## Pull requests

### PR titles

PRs are usually squash-merged, so the title becomes the commit message on `develop`.

- Use [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/), checked by the `Lint PR`
  workflow: `type(scope): summary`, e.g. `fix(rpc): ...`, `feat(evm): ...`, `refactor(mempool): ...`.
- Add `!` for state-machine or API breaking changes (`feat!:`, `fix(ante)!:`).
- The summary is one sentence stating the intent or user-visible effect, not the mechanics:
  lowercase, imperative, no trailing period.
- The PR body states the problem, then the solution.
- Each PR addresses a single issue.

### Changelog

Every PR that changes something for users of the library, node or RPC must update
[CHANGELOG.md](./CHANGELOG.md). Skip it when nothing changes for them (docs, tests, CI). The changelog
tells users how their expectations of the software should change; it is not a list of merged PRs.

- Add one entry per PR, describing its net effect.
- Put it under `## Unreleased` in the matching section, creating it if missing:
  `State Machine Breaking`, `API Breaking`, `Features`, `Improvements`, `Bug Fixes`.
- Use this format, with the PR title as the description:

  ```text
  * (<module>) [#N](https://github.com/crypto-org-chain/ethermint/pull/N) <PR title>.
  ```

  Open the PR first so the entry can use its number.
- Don't edit, reorder or reformat existing entries.

### Reviews

PRs need approval from a code owner (see [CODEOWNERS](./.github/CODEOWNERS)) and passing CI before they
merge. Reviewers check correctness, tests, security and incentive issues, determinism, naming, and
whether code lives in a sensible package. Comment `@claude` on a PR to request an automated review.
Push fixes to the same branch; don't open a new PR.

## Releases

Ethermint follows [semantic versioning](https://semver.org/).

1. Create the release branch `release/vX.Y.x` from `develop`. Later fixes land on `develop` first and
   reach the release branch through a backport PR.
2. On the release branch, move the `Unreleased` entries into a version section with the date.
3. Tag the release with an annotated tag (`git tag -a vX.Y.Z`) and push it. The `goreleaser`
   workflow publishes the release.
4. Bring the changelog update back to `develop`.

# AGENTS.md

Guidance for coding agents (and humans) working in this repository. Most agent tools read this file
natively; Claude Code loads it through `CLAUDE.md`, Gemini CLI through `.gemini/settings.json` and Aider
through `.aider.conf.yml`. A Claude Code `PreToolUse` hook (`.claude/settings.json`) checks it on every
`git commit` and stages a fix when the commit makes a fact here stale.

## Project

Ethermint is an EVM-compatible Cosmos SDK library maintained by crypto-org-chain and consumed by
Cronos. It is a library first: downstream chains import its modules.

| Path | Contents |
| --- | --- |
| `x/evm`, `x/feemarket` | EVM execution (keeper, statedb, precompiles) and the EIP-1559 fee market |
| `ante/` | Ante handlers, including Ethereum tx and EIP-712 signature checks |
| `rpc/` | Ethereum JSON-RPC (`eth`, `debug`, `net`, `personal`, `txpool`, `web3` namespaces, websockets) |
| `server/` | Node start-up, JSON-RPC and indexer wiring |
| `appmempool/` | App-side mempool helpers such as EVM signature pre-verification |
| `types/`, `crypto/`, `encoding/`, `indexer/` | Shared types, `eth_secp256k1` keys, codecs, tx indexer |
| `upgrades/` | Upgrade steps shared with downstream chains (one folder per upgrade, e.g. `sdk55`) |
| `evmd/`, `cmd/ethermintd` | Example chain app and its `ethermintd` binary, used by simulations and integration tests |
| `tests/` | Importer, RPC, Solidity and Python integration tests |

Key dependencies are crypto-org-chain forks pinned by `replace` in `go.mod`: cosmos-sdk,
go-ethereum and cometbft. When reading or auditing their code, read the fork at the pinned version
(`go list -m -f '{{.Dir}}' <module>`), not upstream. The cometbft `replace` does not carry over to
importers, so downstream apps must repeat it.

## Build, test, lint

Go version: the `go` directive in `go.mod`; CI reads it from there. Run from the repo root:

| Task | Command |
| --- | --- |
| Build `build/ethermintd` | `make build` (`LEDGER_ENABLED=false` if gcc is missing) |
| Unit tests (with `-race`) | `make test-unit` |
| Unit tests with coverage | `make test-unit-cover` |
| Importer test | `make test-import` |
| Simulations | `make test-sim-nondeterminism`, `make test-sim-import-export`, ... |
| Integration tests (Nix) | `make run-integration-tests` (`TESTS_TO_RUN=unmarked\|upgrade\|filter`) |
| Lint (golangci-lint, flake8, nixfmt) | `make lint` |
| Auto-fix lint | `make lint-fix` |
| Check / apply gofumpt | `make format` / `make format-fix` |
| Regenerate protobuf (Docker) | `make proto-gen` |
| Vulnerability scan | `make vulncheck` |

While iterating, run one package: `go test ./x/evm/keeper/... -run TestName`. Integration tests are
pytest suites under `tests/integration_tests/`, run inside `nix-shell tests/integration_tests/shell.nix`.
After changing Go dependencies, regenerate `gomod2nix.toml` (`nix run -f ./nix gomod2nix`); CI fails
if it is stale.

## Code style

`.golangci.yml` is the source of truth; run `make lint-fix` rather than hand-formatting. Beyond it,
follow the [Uber Go Style Guide](https://github.com/uber-go/guide/blob/master/style.md), with
[Go Code Review Comments](https://go.dev/wiki/CodeReviewComments) as the baseline.

- Formatting is `gofumpt`. Imports: standard library first, then the rest; `goimports` keeps them
  grouped.
- Module errors are registered in `x/<module>/types/errors.go` with `errorsmod.Register` and wrapped
  with `errorsmod.Wrap`/`Wrapf` (`errorsmod "cosmossdk.io/errors"`). Elsewhere use `errors.New` for
  static messages and `fmt.Errorf` with `%w` for dynamic ones. Compare with `errors.Is`/`errors.As`.
  Handle an error once: don't both log and return it.
- Accept interfaces, return concrete types; assert compliance with `var _ Iface = (*T)(nil)`.
- Give `make` a capacity hint when the size is known; return `nil`, not `[]T{}`, for empty slices.
- No fire-and-forget goroutines; background workers need a shutdown path.
- Reduce nesting: handle errors and edge cases first.
- Tests are table-driven with `testify` (`require`, `suite.Suite`); helpers call `t.Helper()`.
- State-machine code must stay deterministic: no map iteration order, wall-clock time, randomness or
  floats in consensus paths. Consensus-breaking changes go under `State Machine Breaking` in the
  changelog, and shared migrations go in `upgrades/`.

## Code comments

Default to no comment. Write one only when the code cannot say it: a non-obvious *why*, an invariant,
a consensus/determinism or security constraint, a workaround for an external bug, or a surprising edge
case. One or two lines, plain and direct.

- Never restate the code (`// loop over txs`, `// return error`).
- Never narrate the change (`// added for X`, `// moved from Y`, `// now checks Z`); that belongs in the
  commit message.
- No ticket, PR or review references unless the surrounding code already uses them.
- Only state what you have verified in the code. No guesses about callers, inputs or intent.
- Exported identifiers get a short doc comment starting with the identifier's name; don't repeat the
  signature.
- When you change code, fix or remove comments it makes wrong. Otherwise leave existing comments alone.

## PR titles and changelog

Full rules: [`CONTRIBUTING.md`](./CONTRIBUTING.md#pr-titles). In short:

- Target `develop`. PRs are usually squash-merged, so the title becomes the commit.
- Title: Conventional Commits, `type(scope): summary` (checked by `lint-pr.yml`), `!` for
  state-machine or API breaking changes; one lowercase imperative sentence stating the intent, no
  trailing period.
- Body: the problem, then the solution.
- Changelog: one entry per PR under `## Unreleased` in `CHANGELOG.md`, only when users of the library,
  node or RPC see a change, in `State Machine Breaking`, `API Breaking`, `Features`, `Improvements` or
  `Bug Fixes`: `* (<module>) [#N](https://github.com/crypto-org-chain/ethermint/pull/N) <PR title>.`
  Don't touch existing entries.

## Before opening a PR

1. `make lint-fix`, then `make lint`.
2. `make test-unit`, plus the integration tests the change touches.
3. Regenerate `gomod2nix.toml` and run `make vulncheck` after dependency changes.
4. Add the changelog entry if users see a change.
5. Update this file if a command, layout or convention it describes changed.

# upstream-sync

Composite action that keeps a crypto-org-chain fork in step with its upstream patch releases.

- `mode: sync` cherry-picks (`-x`) the upstream commits missing from a fork branch and opens a PR. A conflict stops the run and opens a draft PR that lists the remaining commits, or an issue if the first commit conflicts. A commit that changes nothing on the fork (already there in another form, or empty upstream) is kept as an empty commit, so its `(cherry picked from commit ...)` line marks it as done; a PR can hold only such commits. Merge these PRs with a merge commit: squash loses those lines, and a rebase may drop the empty commits.
- `mode: pin-bump` opens a PR in a downstream repo (ethermint) that moves the `go.mod` require and replace lines to the newest upstream tag the fork already contains.

Re-runs are safe. Any open PR into the base branch whose title names a tag of the series, or that this action opened, skips the run, and so does a closed (rejected) PR from this action for the same tag. Closing a sync PR without merging it leaves that tag unsynced, so the pin bump waits for a later one. The `result` output says which case happened, and the step summary also names the blocking PR.

## Setup

Create a GitHub App installed on the fork with read and write on contents, pull requests, issues and workflows. Store its id and key as the secrets `APP_ID` and `APP_PRIVATE_KEY`. The app token is needed because `GITHUB_TOKEN` cannot trigger CI on the PR and cannot push workflow files. Sync commits are pushed as picked: they keep their upstream authors and are unsigned, so the fork branch must not require signed commits. The single pin-bump commit is created through the GraphQL API, so GitHub signs it.

Upstream commits that change `.github/workflows/` run on the sync branch with the fork's secrets before anyone reviews them. Keep `APP_ID` and `APP_PRIVATE_KEY` in an environment with required reviewers if that matters for the fork.

Conflicts in files matched by the `union-paths` globs (default `CHANGELOG.md */CHANGELOG.md`) are resolved by keeping both sides; any other conflicted file stops the run.

## Caller example

```yaml
name: upstream-sync
on:
  schedule:
    - cron: "17 6 * * *"
  workflow_dispatch:
    inputs:
      dry-run:
        type: boolean
        default: false
permissions:
  contents: read
jobs:
  sync:
    runs-on: ubuntu-latest
    concurrency: upstream-sync-v0.40.x
    steps:
      - id: app
        uses: actions/create-github-app-token@f418cff399f7aef4c2f0ad47e25ca7a6abbdd6fc # v3.4.0
        with:
          app-id: ${{ secrets.APP_ID }}
          private-key: ${{ secrets.APP_PRIVATE_KEY }}
      - uses: crypto-org-chain/ethermint/.github/actions/upstream-sync@<sha>
        with:
          token: ${{ steps.app.outputs.token }}
          upstream: cometbft/cometbft
          series: v0.40
          base: v0.40.x
          dry-run: ${{ inputs.dry-run || 'false' }}
```

For pin-bump mode, see `.github/workflows/fork-pin-bump.yml`, which bumps ethermint's go-ethereum pin.

The action needs a Linux runner with bash 4.4 or later, git 2.45 or later, `gh` and `jq`; GitHub's `ubuntu-latest` has them. Run `bash .github/actions/upstream-sync/test.sh` to test the script locally; it also needs go (macOS ships bash 3.2: use `nix-shell -p bash`).

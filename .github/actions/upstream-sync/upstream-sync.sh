#!/usr/bin/env bash
# Opens a PR when an upstream project ships a new patch release, see README.md.
# SC2016: backticks in single-quoted formats are Markdown. SC2153: SERIES, BASE and the like come from the environment.
# shellcheck disable=SC2016,SC2153
set -euo pipefail
# Without it, a failure inside $(...) is ignored and the caller reads empty output as a result; needs bash >= 4.4.
# Process substitutions still ignore failures, so loops read from a captured variable instead.
shopt -s inherit_errexit

SERIES_RE='^v[0-9]+\.[0-9]+$'
TAG_RE='^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$'
CREATE_COMMIT_MUTATION='mutation($input: CreateCommitOnBranchInput!) { createCommitOnBranch(input: $input) { commit { oid } } }'

: "${PRERELEASE:=false}"
: "${DRY_RUN:=false}"
: "${UNION_PATHS:=CHANGELOG.md */CHANGELOG.md}"
: "${POST_UPDATE:=go mod tidy}"

WORK=""
SUMMARY_LABEL="upstream-sync"
LATEST="" CURRENT="" PENDING="" PLAN_STATUS=""
APPLIED="" PRESENT="" UNION_RESOLVED="" CONFLICT_SHA="" REMAINING=""
UNSIGNED_REASON=""

log() { printf '%s\n' "$*" >&2; }
die() { log "error: $*"; exit 1; }
is_true() { [ "${1:-false}" = "true" ]; }

require_env() {
  local name
  for name in "$@"; do
    [ -n "${!name:-}" ] || die "$name is required"
  done
}

make_work_dir() {
  WORK=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/upstream-sync.XXXXXX")
  trap 'rm -rf "$WORK"' EXIT
}

validate_series() {
  [[ $1 =~ $SERIES_RE ]] || die "series '$1' must match $SERIES_RE"
}

validate_ref() { # name value
  case $2 in -*) die "$1 '$2' must not start with '-'" ;; esac
  git check-ref-format --branch "$2" >/dev/null 2>&1 || die "$1 '$2' is not a valid branch name"
}

validate_repo() { # name value
  [[ $2 =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || die "$1 '$2' must be owner/repo"
}

validate_common() {
  require_env UPSTREAM SERIES BASE GITHUB_REPOSITORY
  validate_series "$SERIES"
  validate_ref base "$BASE"
  validate_repo upstream "$UPSTREAM"
  validate_repo GITHUB_REPOSITORY "$GITHUB_REPOSITORY"
  case $PRERELEASE in true | false) ;; *) die "prerelease must be true or false" ;; esac
  case $DRY_RUN in true | false) ;; *) die "dry-run must be true or false" ;; esac
}

emit() { # result [detail]
  printf 'result: %s\n' "$1"
  if [ -n "${GITHUB_OUTPUT:-}" ]; then
    printf 'result=%s\n' "$1" >>"$GITHUB_OUTPUT"
  fi
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    printf -- '- %s: %s %s\n' "$SUMMARY_LABEL" "$1" "${2:-}" >>"$GITHUB_STEP_SUMMARY"
  fi
}

setup_identity() {
  git config --local commit.gpgsign false
  if [ -z "$(git config user.email || true)" ]; then
    export GIT_AUTHOR_NAME="upstream-sync[bot]" GIT_COMMITTER_NAME="upstream-sync[bot]"
    export GIT_AUTHOR_EMAIL="upstream-sync@users.noreply.github.com"
    export GIT_COMMITTER_EMAIL="upstream-sync@users.noreply.github.com"
  fi
}

count() {
  printf '%s\n' "$1" | grep -c . || true
}

code_span() { printf '`%s`' "$(printf '%s' "$1" | tr -d '`\n')"; }

# Semver order on stdin tags, ascending: a prerelease sorts below its release, numeric identifiers compare as numbers.
tag_sort() {
  awk '
    function pad(s) { return substr("00000000000000000000", length(s) + 1) s }
    NF {
      t = $0; v = substr(t, 2); pre = ""
      i = index(v, "-")
      if (i > 0) { pre = substr(v, i + 1); v = substr(v, 1, i - 1) }
      sub(/\+.*/, "", pre)
      split(v, n, ".")
      key = pad(n[1]) "." pad(n[2]) "." pad(n[3])
      if (pre == "") {
        key = key " 1"
      } else {
        key = key " 0 "
        m = split(pre, p, ".")
        for (j = 1; j <= m; j++) key = key (p[j] ~ /^[0-9]+$/ ? pad(p[j]) : "~" p[j]) "."
      }
      print key "\t" t
    }' | LC_ALL=C sort | cut -f2
}

tag_sort_desc() {
  tag_sort | awk '{ a[NR] = $0 } END { for (i = NR; i >= 1; i--) print a[i] }'
}

tag_max() { tag_sort | tail -n 1; }

tag_gt() { # a b: true when a is a higher version than b
  [ "$1" != "$2" ] && [ "$(printf '%s\n%s\n' "$1" "$2" | tag_sort | tail -n 1)" = "$1" ]
}

# Tags of the series that pass the tag format check; prerelease tags only when asked.
series_tags() { # gitdir series include-prerelease
  local re="^${2//./\\.}\\.[0-9]+(-[0-9A-Za-z.]+)?\$"
  git --git-dir="$1" for-each-ref --format='%(refname:strip=2)' refs/tags |
    { grep -E "$re" || true; } | { grep -E "$TAG_RE" || true; } |
    if is_true "$3"; then cat; else { grep -v -e '-' || true; }; fi
}

# Upstream commits of <tag> that the fork head lacks: not patch-equivalent and not named by a "cherry picked from" line.
pending_for() { # gitdir head tag
  local gitdir=$1 head=$2 tag=$3 mb picked
  mb=$(git --git-dir="$gitdir" merge-base "$head" "refs/tags/$tag") || die "no merge base between $head and $tag"
  picked=$(git --git-dir="$gitdir" log --format=%B "$mb..$head" |
    sed -n 's/.*cherry picked from commit \([0-9a-f]\{40\}\).*/\1/p' | sort -u)
  git --git-dir="$gitdir" rev-list --topo-order --reverse --right-only --cherry-pick --no-merges "$head...refs/tags/$tag" |
    { grep -vxF -f <(printf '%s\n' "$picked") || true; }
}

is_ancestor() { git --git-dir="$1" merge-base --is-ancestor "$2" "$3"; }

compute_plan() { # gitdir head series
  local gitdir=$1 head=$2 series=$3 all rel t ancestors=""
  LATEST="" CURRENT="" PENDING="" PLAN_STATUS="up-to-date"
  all=$(series_tags "$gitdir" "$series" true)
  rel=$(series_tags "$gitdir" "$series" "$PRERELEASE")
  LATEST=$(printf '%s\n' "$rel" | tag_max)
  [ -n "$LATEST" ] || return 0
  while IFS= read -r t; do
    if [ -n "$t" ] && is_ancestor "$gitdir" "refs/tags/$t" "$head"; then
      ancestors+="$t"$'\n'
    fi
  done <<<"$all"
  CURRENT=$(printf '%s' "$ancestors" | tag_max)
  if [ -n "$CURRENT" ] && ! tag_gt "$LATEST" "$CURRENT"; then
    return 0
  fi
  PENDING=$(pending_for "$gitdir" "$head" "$LATEST")
  if [ -n "$PENDING" ]; then PLAN_STATUS="pending"; fi
}

# Highest release tag the fork already contains, by ancestry or by patch equivalence.
synced_tag() { # gitdir head series
  local t pending tags
  tags=$(series_tags "$1" "$3" "$PRERELEASE" | tag_sort_desc)
  while IFS= read -r t; do
    [ -n "$t" ] || continue
    if is_ancestor "$1" "refs/tags/$t" "$2"; then
      printf '%s\n' "$t"
      return 0
    fi
    pending=$(pending_for "$1" "$2" "$t")
    if [ -z "$pending" ]; then
      printf '%s\n' "$t"
      return 0
    fi
  done <<<"$tags"
}

# Prints "<kind>\t<old mode>\t<new mode>\t<path>" per path changed by the commit.
raw_changes() { # commit
  local meta path om nm status
  git diff-tree -r --no-renames --raw -z "$1^" "$1" |
    while IFS= read -r -d '' meta && IFS= read -r -d '' path; do
      read -r om nm _ _ status <<<"${meta#:}"
      printf '%s\t%s\t%s\t%s\n' "$status" "$om" "$nm" "$path"
    done
}

# Commits in base..head that the GitHub API cannot recreate: modes other than 100644 or 000000.
unsafe_modes() { # base head
  local c commits changes status om nm path
  commits=$(git rev-list --reverse "$1..$2")
  for c in $commits; do
    changes=$(raw_changes "$c")
    [ -n "$changes" ] || continue
    while IFS=$'\t' read -r status om nm path; do
      case $om:$nm in
        100644:100644 | 100644:000000 | 000000:100644) ;;
        *) printf '%s\t%s\t%s\t%s\n' "$c" "$path" "$om" "$nm" ;;
      esac
    done <<<"$changes"
  done
}

# Prints "<result> PR #<number>" when an existing PR blocks a new one: any open PR for the series, or <branch> closed unmerged.
blocking_pr() { # repo base branch prefix series
  local prs
  prs=$(gh pr list --repo "$1" --base "$2" --state all --json number,state,headRefName,title --limit 200)
  jq -r --arg branch "$3" --arg prefix "$4" --arg series "$5" '
    ("(^|[^0-9A-Za-z.])" + ($series | gsub("\\."; "\\.")) + "\\.[0-9]") as $tag
    | (map(select(.state == "OPEN" and ((.title | test($tag)) or (.headRefName | startswith($prefix))))) | first) as $open
    | (map(select(.state == "CLOSED" and .headRefName == $branch)) | first) as $rejected
    | if $open then "skipped-open-pr PR #\($open.number)"
      elif $rejected then "skipped-rejected PR #\($rejected.number)"
      else empty end' <<<"$prs"
}

github_commit_url() { printf 'https://github.com/%s/commit/%s' "$1" "$2"; }

replay_commit() { # commit expected-head-oid branch
  local c=$1 expected=$2 branch=$3 changes status om nm path body author headline
  changes=$(raw_changes "$c")
  : >"$WORK/adds.jsonl"
  : >"$WORK/dels.jsonl"
  while IFS=$'\t' read -r status om nm path; do
    if [ "$status" = D ]; then
      jq -cn --arg p "$path" '{path: $p}' >>"$WORK/dels.jsonl"
    else
      git cat-file blob "$c:$path" | base64 | tr -d '\n' >"$WORK/blob.b64"
      jq -cn --arg p "$path" --rawfile c "$WORK/blob.b64" '{path: $p, contents: $c}' >>"$WORK/adds.jsonl"
    fi
  done <<<"$changes"
  headline=$(git log -1 --format=%s "$c")
  author=$(git log -1 --format='%an <%ae>' "$c")
  body=$(git log -1 --format=%b "$c")
  # Credit the upstream author on cherry-picks; GitHub records the app as the author of every replayed commit.
  case $body in *"(cherry picked from commit "*) body+=$'\n\n'"Co-authored-by: $author" ;; esac
  jq -n --arg q "$CREATE_COMMIT_MUTATION" --arg repo "$GITHUB_REPOSITORY" --arg branch "$branch" \
    --arg headline "$headline" --arg body "$body" --arg oid "$expected" \
    --slurpfile adds "$WORK/adds.jsonl" --slurpfile dels "$WORK/dels.jsonl" \
    '{query: $q, variables: {input: {
        branch: {repositoryNameWithOwner: $repo, branchName: $branch},
        message: {headline: $headline, body: $body},
        fileChanges: {additions: $adds, deletions: $dels},
        expectedHeadOid: $oid}}}' >"$WORK/request.json"
  gh api graphql --input "$WORK/request.json" --jq '.data.createCommitOnBranch.commit.oid'
}

# Replays the commits with the GraphQL API so GitHub signs them, then proves the trees match.
publish_signed() { # branch base-sha
  local branch=$1 base_sha=$2 oid c commits
  gh api -X POST "repos/$GITHUB_REPOSITORY/git/refs" -f "ref=refs/heads/$branch" -f "sha=$base_sha" >/dev/null 2>&1 ||
    gh api -X PATCH "repos/$GITHUB_REPOSITORY/git/refs/heads/$branch" -f "sha=$base_sha" -F force=true >/dev/null
  oid=$base_sha
  commits=$(git rev-list --reverse "$base_sha..HEAD")
  for c in $commits; do
    oid=$(replay_commit "$c" "$oid" "$branch")
    case $oid in "" | null) die "createCommitOnBranch returned no commit for $c" ;; esac
  done
  git fetch -q origin "+refs/heads/$branch:refs/upstream-sync/published"
  [ "$(git rev-parse 'HEAD^{tree}')" = "$(git rev-parse 'refs/upstream-sync/published^{tree}')" ] ||
    die "published branch $branch differs from the local tree"
}

publish() { # branch base-sha
  if [ -n "$UNSIGNED_REASON" ]; then
    git push -q --force origin "HEAD:refs/heads/$1"
  else
    publish_signed "$1" "$2"
  fi
}

compute_unsigned_reason() { # base-sha
  local modes first c path om nm
  modes=$(unsafe_modes "$1" HEAD)
  first=${modes%%$'\n'*}
  UNSIGNED_REASON=""
  if [ -n "$first" ]; then
    IFS=$'\t' read -r c path om nm <<<"$first"
    UNSIGNED_REASON="commit ${c:0:12} changes $(code_span "$path") from mode $om to $nm, which the GitHub API cannot create"
  fi
}

# Publishes the local commits as <branch>, signed through the API unless a mode change forbids it.
open_pr() { # branch title body-file draft base-sha
  local branch=$1 title=$2 body=$3 draft=$4 base_sha=$5 kind=opened url
  local create=(gh pr create --repo "$GITHUB_REPOSITORY" --base "$BASE" --head "$branch" --title "$title" --body-file "$body")
  compute_unsigned_reason "$base_sha"
  if [ -n "$UNSIGNED_REASON" ]; then
    printf '\n- These commits are unsigned: %s, so the branch was pushed directly.\n' "$UNSIGNED_REASON" >>"$body"
  fi
  if is_true "$draft"; then
    kind=opened-draft
    create+=(--draft)
  fi
  if is_true "$DRY_RUN"; then
    printf -- '--- body ---\n'
    cat "$body"
    printf -- '--- end body ---\nwould-be: %s\n' "$kind"
    emit dry-run "$branch"
    return 0
  fi
  publish "$branch" "$base_sha"
  url=$("${create[@]}")
  emit "$kind" "$url"
}

pick_one() { # upstream-commit
  local c=$1 before paths attrs backup="" p pat ok=1 patterns
  if git diff-tree --quiet "$c^" "$c"; then
    PRESENT+="$c"$'\n'
    return 0
  fi
  before=$(git rev-parse HEAD)
  if git cherry-pick -x --empty=drop "$c" >/dev/null 2>"$WORK/pick.err"; then
    if [ "$(git rev-parse HEAD)" = "$before" ]; then PRESENT+="$c"$'\n'; else APPLIED+="$c"$'\n'; fi
    return 0
  fi
  paths=$(git diff --name-only --diff-filter=U)
  git cherry-pick --abort >/dev/null 2>&1 || true
  [ -n "$paths" ] || die "cherry-pick of $c failed without a conflict: $(cat "$WORK/pick.err")"
  read -r -a patterns <<<"$(printf '%s' "$UNION_PATHS" | tr '\n' ' ')"
  while IFS= read -r p; do
    # A space or glob character would split or widen the attributes line written below.
    case $p in *[[:space:]*?[\\]*) return 1 ;; esac
    for pat in "${patterns[@]}"; do
      # shellcheck disable=SC2254 # patterns are globs on purpose
      case $p in $pat) continue 2 ;; esac
    done
    return 1
  done <<<"$paths"
  attrs=$(git rev-parse --git-path info/attributes)
  mkdir -p "$(dirname "$attrs")"
  if [ -f "$attrs" ]; then backup=$(cat "$attrs"); fi
  while IFS= read -r p; do printf '/%s merge=union\n' "$p" >>"$attrs"; done <<<"$paths"
  git cherry-pick -x --empty=drop "$c" >/dev/null 2>&1 || ok=0
  if [ -n "$backup" ]; then printf '%s\n' "$backup" >"$attrs"; else rm -f "$attrs"; fi
  if [ "$ok" = 0 ]; then
    git cherry-pick --abort >/dev/null 2>&1 || true
    return 1
  fi
  APPLIED+="$c"$'\n'
  UNION_RESOLVED+="$c $(printf '%s' "$paths" | tr '\n' ' ')"$'\n'
  return 0
}

pick_all() {
  local c
  while IFS= read -r c; do
    [ -n "$c" ] || continue
    if ! pick_one "$c"; then
      CONFLICT_SHA=$c
      REMAINING=$(printf '%s\n' "$PENDING" | sed -n "/^$c\$/,\$p")
      return 0
    fi
  done <<<"$PENDING"
}

list_commits() { # shas: upstream commit links with untrusted subjects kept in code spans
  local c
  while IFS= read -r c; do
    [ -n "$c" ] || continue
    printf -- '- [`%s`](%s) %s\n' "${c:0:12}" "$(github_commit_url "$UPSTREAM" "$c")" "$(code_span "$(git log -1 --format=%s "$c")")"
  done <<<"$1"
}

write_sync_body() { # file
  local n_applied n_present n_remaining remaining_args
  n_applied=$(count "$APPLIED")
  n_present=$(count "$PRESENT")
  n_remaining=$(count "$REMAINING")
  remaining_args=$(printf '%s' "$REMAINING" | tr '\n' ' ')
  {
    printf '### What\n\n- Sync `%s` with upstream `%s`: %s commits cherry-picked with `-x`.\n\n' "$BASE" "$LATEST" "$n_applied"
    printf '### Issue\n\n- `%s` published `%s`; this branch is on `%s`.\n' "$UPSTREAM" "$LATEST" "${CURRENT:-no series tag}"
    if [ "$n_present" -gt 0 ]; then
      printf -- '- %s commits were already present and dropped:\n' "$n_present"
      list_commits "$PRESENT" | sed 's/^/  /'
    fi
    if [ -n "$UNION_RESOLVED" ]; then
      printf -- '- Conflicts in union paths were resolved by keeping both sides:\n'
      while IFS= read -r line; do
        [ -n "$line" ] || continue
        printf -- '  - `%s` in %s\n' "${line%% *}" "$(code_span "${line#* }")"
      done <<<"$UNION_RESOLVED"
    fi
    if [ -n "$CONFLICT_SHA" ]; then
      printf -- '- %s does not apply and stopped the sync, %s commits remain.\n' "$(code_span "${CONFLICT_SHA:0:12} $(git log -1 --format=%s "$CONFLICT_SHA")")" "$n_remaining"
    fi
    printf '\n### Solution\n\n- Commits keep upstream order and carry the `(cherry picked from commit ...)` line.\n'
    if [ -n "$CONFLICT_SHA" ]; then
      printf -- '- Finish by hand on this branch: `git cherry-pick -x %s`\n' "${remaining_args% }"
    fi
    printf -- '- Merge with a merge commit or rebase, not squash, so the trailers survive.\n\n'
    printf '<details>\n<summary>Picked commits (%s)</summary>\n\n' "$n_applied"
    list_commits "$APPLIED"
    printf '\n</details>\n'
  } >"$1"
}

open_issue() {
  local title="upstream-sync: $BASE needs manual sync to $LATEST" existing url body="$WORK/issue.md"
  {
    printf '`%s` published `%s` but the first pending commit does not apply to `%s`.\n\n' "$UPSTREAM" "$LATEST" "$BASE"
    printf -- '- Conflicting commit: %s\n' "$(code_span "$CONFLICT_SHA $(git log -1 --format=%s "$CONFLICT_SHA")")"
    printf -- '- Pending commits: %s\n\n' "$(count "$PENDING")"
    printf 'Sync by hand with `git cherry-pick -x %s`, then merge with a merge commit or rebase.\n' "$(printf '%s' "$REMAINING" | tr '\n' ' ' | sed 's/ $//')"
  } >"$body"
  existing=$(gh issue list --repo "$GITHUB_REPOSITORY" --state all --json number,title --limit 200 |
    jq -r --arg t "$title" 'map(select(.title == $t)) | length')
  if is_true "$DRY_RUN"; then
    printf 'would-be: issue (already filed: %s)\n' "$([ "$existing" -gt 0 ] && echo yes || echo no)"
    emit dry-run "$title"
  elif [ "$existing" -gt 0 ]; then
    emit issue "already filed"
  else
    url=$(gh issue create --repo "$GITHUB_REPOSITORY" --title "$title" --body-file "$body")
    emit issue "$url"
  fi
}

print_pick_summary() {
  printf 'picked: %s\nalready-present: %s\nunion-resolved: %s\n' "$(count "$APPLIED")" "$(count "$PRESENT")" "$(count "$UNION_RESOLVED")"
  printf 'conflict: %s\nremaining: %s\n' "${CONFLICT_SHA:-none}" "$(count "$REMAINING")"
  if [ -n "$UNION_RESOLVED" ]; then printf '%s\n' "$UNION_RESOLVED" | sed "s/^/union-detail: /;/: $/d"; fi
}

print_plan() { # gitdir
  local c
  printf 'latest: %s\ncurrent: %s\nstatus: %s\npending: %s\n' "${LATEST:-none}" "${CURRENT:-none}" "$PLAN_STATUS" "$(count "$PENDING")"
  while IFS= read -r c; do
    [ -n "$c" ] || continue
    git --git-dir="$1" log -1 --format='%h %s' "$c"
  done <<<"$PENDING"
}

cmd_plan() { # gitdir fork-ref series
  [ $# -eq 3 ] || die "usage: plan <gitdir> <fork-ref> <series>"
  validate_series "$3"
  compute_plan "$1" "$2" "$3"
  print_plan "$1"
}

cmd_synced() { # gitdir fork-ref series
  [ $# -eq 3 ] || die "usage: synced <gitdir> <fork-ref> <series>"
  validate_series "$3"
  synced_tag "$1" "$2" "$3"
}

cmd_sync() {
  SUMMARY_LABEL="upstream-sync $BASE"
  validate_common
  make_work_dir
  setup_identity
  local upstream_url="${UPSTREAM_URL:-https://github.com/$UPSTREAM.git}" head="refs/remotes/origin/$BASE" gitdir branch blocked base_sha
  if git remote get-url upstream >/dev/null 2>&1; then
    git remote set-url upstream "$upstream_url"
  else
    git remote add upstream "$upstream_url"
  fi
  # Only upstream's tags may decide the plan; the checkout also brings the fork's own tags.
  git for-each-ref --format='delete %(refname)' "refs/tags/$SERIES.*" | git update-ref --stdin
  git fetch -q --no-tags upstream "+refs/tags/$SERIES.*:refs/tags/$SERIES.*"
  gitdir=$(git rev-parse --absolute-git-dir)
  compute_plan "$gitdir" "$head" "$SERIES"
  print_plan "$gitdir"
  if [ "$PLAN_STATUS" = "up-to-date" ]; then
    emit up-to-date "${CURRENT:-no series tag}"
    return 0
  fi
  branch="upstream-sync/$BASE/$LATEST"
  blocked=$(blocking_pr "$GITHUB_REPOSITORY" "$BASE" "$branch" "upstream-sync/$BASE/" "$SERIES")
  if [ -n "$blocked" ]; then
    emit "${blocked%% *}" "$LATEST, ${blocked#* }"
    return 0
  fi
  base_sha=$(git rev-parse "$head")
  git checkout -q -B "$branch" "$head"
  pick_all
  print_pick_summary
  if [ -z "$APPLIED" ]; then
    if [ -n "$CONFLICT_SHA" ]; then
      open_issue
    else
      emit up-to-date "all pending commits already present"
    fi
    return 0
  fi
  write_sync_body "$WORK/body.md"
  open_pr "$branch" "chore: sync $BASE with upstream $LATEST" "$WORK/body.md" "$([ -n "$CONFLICT_SHA" ] && echo true || echo false)" "$base_sha"
}

go_mod_version() { # module
  go mod edit -json | jq -r --arg m "$1" '.Require[]? | select(.Path == $m) | .Version'
}

cmd_pin_bump() {
  validate_common
  require_env MODULE FORK_REPO FORK_BRANCH
  validate_ref fork-branch "$FORK_BRANCH"
  validate_repo fork-repo "$FORK_REPO"
  [[ $MODULE =~ ^[A-Za-z0-9_.~/-]+$ ]] || die "module '$MODULE' has unexpected characters"
  local elem="${MODULE##*/}" required required_tag synced fork_sha branch blocked analysis base_sha dependency_files
  SUMMARY_LABEL="upstream-sync pin-bump $elem"
  make_work_dir
  setup_identity
  analysis="$WORK/analysis.git"
  git init -q --bare "$analysis"
  git --git-dir="$analysis" remote add fork "${FORK_URL:-https://github.com/$FORK_REPO.git}"
  git --git-dir="$analysis" remote add upstream "${UPSTREAM_URL:-https://github.com/$UPSTREAM.git}"
  git --git-dir="$analysis" fetch -q --no-tags --filter=blob:none fork "+refs/heads/$FORK_BRANCH:refs/fork/head"
  git --git-dir="$analysis" fetch -q --no-tags --filter=blob:none upstream "+refs/tags/$SERIES.*:refs/tags/$SERIES.*"
  fork_sha=$(git --git-dir="$analysis" rev-parse refs/fork/head)
  required=$(go_mod_version "$MODULE")
  [ -n "$required" ] || die "go.mod does not require $MODULE"
  required_tag=${required%+incompatible}
  synced=$(synced_tag "$analysis" refs/fork/head "$SERIES")
  printf 'required: %s\nsynced: %s\nfork-head: %s\n' "$required" "${synced:-none}" "$fork_sha"
  if [ -z "$synced" ] || ! tag_gt "$synced" "$required_tag"; then
    emit up-to-date "${required}"
    return 0
  fi
  branch="pin-bump/$elem/$synced"
  blocked=$(blocking_pr "$GITHUB_REPOSITORY" "$BASE" "$branch" "pin-bump/$elem/" "$SERIES")
  if [ -n "$blocked" ]; then
    emit "${blocked%% *}" "$synced, ${blocked#* }"
    return 0
  fi
  base_sha=$(git rev-parse HEAD)
  git checkout -q -B "$branch"
  go mod edit "-require=$MODULE@$synced" "-replace=$MODULE=github.com/$FORK_REPO@$fork_sha"
  env -u GH_TOKEN bash -c "$POST_UPDATE"
  if git diff --quiet HEAD -- go.mod; then die "go.mod is unchanged after post-update"; fi
  dependency_files=$(git diff --name-only HEAD)
  printf 'changed: %s\n' "$(printf '%s' "$dependency_files" | tr '\n' ' ')"
  git add -u
  git commit -q -m "chore(deps): bump $elem to $synced"
  {
    printf '### What\n\n- Bump `%s` to `%s` and replace it with `%s` at `%s`.\n\n' "$MODULE" "$synced" "$FORK_REPO" "${fork_sha:0:12}"
    printf '### Issue\n\n- `%s` branch `%s` has synced upstream `%s`; this repo requires `%s`.\n\n' "$FORK_REPO" "$FORK_BRANCH" "$synced" "$required"
    printf '### Solution\n\n- Fork commit: %s\n- Upstream changes: https://github.com/%s/compare/%s...%s\n' "$(github_commit_url "$FORK_REPO" "$fork_sha")" "$UPSTREAM" "$required_tag" "$synced"
  } >"$WORK/body.md"
  open_pr "$branch" "chore(deps): bump $elem to $synced" "$WORK/body.md" false "$base_sha"
}

# plan, synced, tag-gt and unsafe-modes only read state; the tests drive them.
main() {
  local cmd=${1:-}
  [ $# -gt 0 ] && shift
  case $cmd in
    sync) cmd_sync ;;
    pin-bump) cmd_pin_bump ;;
    plan) cmd_plan "$@" ;;
    synced) cmd_synced "$@" ;;
    tag-gt) tag_gt "$1" "$2" ;;
    unsafe-modes) unsafe_modes "$1" "$2" ;;
    *) die "usage: $0 sync|pin-bump|plan|synced|tag-gt|unsafe-modes" ;;
  esac
}

main "$@"

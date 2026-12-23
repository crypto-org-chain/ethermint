#!/usr/bin/env bash
# Hermetic tests for upstream-sync.sh: local file:// repos, a gh stub on PATH, no network.
# Usage: test.sh [case-name...]   KEEP=1 keeps the temp dirs.
# shellcheck disable=SC2337,SC2119,SC2120,SC2181
set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/upstream-sync.sh"
BASE_BRANCH=release/v0.55.x
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=Tester GIT_AUTHOR_EMAIL=tester@example.com GIT_COMMITTER_NAME=Tester GIT_COMMITTER_EMAIL=tester@example.com

command -v go >/dev/null || { echo "go is required" >&2; exit 1; }
command -v jq >/dev/null || { echo "jq is required" >&2; exit 1; }

T="" U="" F="" FW="" W="" C="" STUB="" OUT="" GH_LOG="" GH_PRS="" GH_ISSUES="" RC=0

fail() {
  echo "FAIL: $*" >&2
  if [ -n "$OUT" ] && [ -f "$OUT" ]; then
    echo "--- last output ---" >&2
    cat "$OUT" >&2
  fi
  exit 1
}
assert_out() { grep -qF -- "$1" "$OUT" || fail "output lacks: $1"; }
assert_not_out() { ! grep -qF -- "$1" "$OUT" || fail "output unexpectedly has: $1"; }
assert_log() { grep -qF -- "$1" "$GH_LOG" || fail "gh log lacks: $1"; }
assert_not_log() { ! grep -qF -- "$1" "$GH_LOG" || fail "gh log unexpectedly has: $1"; }
assert_eq() { [ "$1" = "$2" ] || fail "$3: got '$1', want '$2'"; }
assert_rc() { assert_eq "$RC" "$1" "exit code"; }

write_gh_stub() {
  mkdir -p "$STUB"
  cat >"$STUB/gh" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$GH_LOG"
if [ "$1" = api ]; then
  shift
  method=GET endpoint="" input="" ref="" sha=""
  while [ $# -gt 0 ]; do
    case $1 in
      -X) method=$2; shift ;;
      --input) input=$2; shift ;;
      --jq) shift ;;
      -f | -F) case $2 in ref=*) ref=${2#ref=} ;; sha=*) sha=${2#sha=} ;; esac; shift ;;
      *) endpoint=$1 ;;
    esac
    shift
  done
  R=$GH_REMOTE
  case "$method $endpoint" in
    "POST repos/o/fork/git/refs")
      if git --git-dir "$R" rev-parse -q --verify "$ref" >/dev/null; then echo "Reference already exists" >&2; exit 1; fi
      git --git-dir "$R" update-ref "$ref" "$sha" ;;
    "PATCH repos/o/fork/git/refs/heads/"*)
      git --git-dir "$R" update-ref "refs/heads/${endpoint#repos/o/fork/git/refs/heads/}" "$sha" ;;
    "GET graphql")
      branch=$(jq -r .variables.input.branch.branchName "$input")
      expected=$(jq -r .variables.input.expectedHeadOid "$input")
      cur=$(git --git-dir "$R" rev-parse "refs/heads/$branch")
      [ "$cur" = "$expected" ] || { echo "expectedHeadOid mismatch" >&2; exit 1; }
      export GIT_INDEX_FILE="$R/fake-index"
      rm -f "$GIT_INDEX_FILE"
      git --git-dir "$R" --work-tree "$R" read-tree "$cur"
      skip=${GH_CORRUPT:-0}
      while IFS=$'\t' read -r path contents; do
        if [ "$skip" = 1 ]; then skip=0; continue; fi
        blob=$(printf '%s' "$contents" | base64 -d | git --git-dir "$R" hash-object -w --stdin)
        git --git-dir "$R" --work-tree "$R" update-index --add --cacheinfo "100644,$blob,$path"
      done < <(jq -r '.variables.input.fileChanges.additions[] | [.path, .contents] | @tsv' "$input")
      while IFS= read -r path; do
        git --git-dir "$R" --work-tree "$R" update-index --force-remove -- "$path"
      done < <(jq -r '.variables.input.fileChanges.deletions[].path' "$input")
      tree=$(git --git-dir "$R" write-tree)
      msg=$(jq -r '.variables.input.message | .headline + "\n\n" + .body' "$input")
      new=$(GIT_AUTHOR_NAME=app GIT_AUTHOR_EMAIL=app@example.com GIT_COMMITTER_NAME=app GIT_COMMITTER_EMAIL=app@example.com \
        git --git-dir "$R" commit-tree "$tree" -p "$cur" -m "$msg")
      git --git-dir "$R" update-ref "refs/heads/$branch" "$new"
      rm -f "$GIT_INDEX_FILE"
      echo "$new" ;;
    *) echo "unexpected gh api call: $method $endpoint" >&2; exit 1 ;;
  esac
  exit 0
fi
case "$1 ${2:-}" in
  "pr list") if [ -n "${GH_FAIL_PR_LIST:-}" ]; then echo "HTTP 502" >&2; exit 1; fi
    if [ -f "${GH_PRS:-}" ]; then cat "$GH_PRS"; else echo '[]'; fi ;;
  "issue list") if [ -f "${GH_ISSUES:-}" ]; then cat "$GH_ISSUES"; else echo '[]'; fi ;;
  "pr create" | "issue create")
    while [ $# -gt 0 ]; do
      if [ "$1" = --body-file ]; then cp "$2" "$GH_LOG.body"; fi
      shift
    done
    echo "https://github.com/o/fork/pull/1" ;;
  *) echo "unexpected gh call: $*" >&2; exit 1 ;;
esac
EOF
  chmod +x "$STUB/gh"
}

new_world() {
  T=$(mktemp -d "${TMPDIR:-/tmp}/upstream-sync-test.XXXXXX")
  if [ "${KEEP:-0}" != 1 ]; then trap 'rm -rf "$T"' EXIT; fi
  STUB=$T/stub OUT=$T/out GH_LOG=$T/gh.log GH_PRS=$T/prs.json GH_ISSUES=$T/issues.json
  U=$T/upstream F=$T/fork.git FW=$T/fork-work W=$T/work C=$T/caller
  echo 0 >"$T/tick"
  : >"$GH_LOG"
  write_gh_stub
  git init -q -b main "$U"
  ucommit CHANGELOG.md $'# Changelog\n\nline\n' "initial" >/dev/null
  ucommit a.txt $'1\n' "add a" >/dev/null
}

commit_file() { # repo path content message ; prints the new sha
  local repo=$1 n d
  n=$(($(cat "$T/tick") + 1))
  echo "$n" >"$T/tick"
  d="$((1700000000 + n * 60)) +0000"
  mkdir -p "$repo/$(dirname "$2")"
  printf '%s' "$3" >"$repo/$2"
  git -C "$repo" add -A
  GIT_AUTHOR_NAME=${AUTH_NAME:-Fork Dev} GIT_AUTHOR_EMAIL=${AUTH_EMAIL:-fork@example.com} \
    GIT_COMMITTER_NAME=${AUTH_NAME:-Fork Dev} GIT_COMMITTER_EMAIL=${AUTH_EMAIL:-fork@example.com} \
    GIT_AUTHOR_DATE=$d GIT_COMMITTER_DATE=$d git -C "$repo" commit -q -m "$4"
  git -C "$repo" rev-parse HEAD
}
ucommit() { AUTH_NAME="Upstream Dev" AUTH_EMAIL=dev@upstream.example commit_file "$U" "$@"; }
fcommit() { commit_file "$FW" "$@"; }

fork_start() {
  git clone -q "$U" "$FW"
  git -C "$FW" checkout -q -b "$BASE_BRANCH"
}

fork_pull_upstream() { git -C "$FW" fetch -q "$U" main && git -C "$FW" merge -q --ff-only FETCH_HEAD; }

finish_world() {
  git clone -q --bare "$FW" "$F"
  git --git-dir "$F" symbolic-ref HEAD "refs/heads/$BASE_BRANCH"
  git clone -q "$F" "$W"
}

run_script() { # dir subcommand [VAR=value ...]
  local dir=$1 cmd=$2
  shift 2
  (cd "$dir" && env PATH="$STUB:$PATH" GH_LOG="$GH_LOG" GH_PRS="$GH_PRS" GH_ISSUES="$GH_ISSUES" GH_REMOTE="$F" \
    GITHUB_REPOSITORY=o/fork DRY_RUN=true "$@" bash "$SCRIPT" "$cmd") >"$OUT" 2>&1 && RC=0 || RC=$?
}

run_query() { # plan|synced gitdir fork-ref series [VAR=value ...]
  local args=("$1" "$2" "$3" "$4")
  shift 4
  (cd "$T" && env "$@" bash "$SCRIPT" "${args[@]}") >"$OUT" 2>&1 && RC=0 || RC=$?
}

run_sync() {
  run_script "$W" sync UPSTREAM_URL="file://$U" UPSTREAM=o/up SERIES=v0.55 BASE="$BASE_BRANCH" "$@"
}

sync_branch() { echo "upstream-sync/$BASE_BRANCH/$1"; }

branch_subjects() { # tag ; subjects of the commits the sync branch adds, oldest first
  git -C "$W" log --reverse --format=%s "origin/$BASE_BRANCH..$(sync_branch "$1")"
}

t_up_to_date_ancestor() {
  new_world
  fork_start
  ucommit a.txt $'2\n' "u1" >/dev/null
  git -C "$U" tag v0.55.1
  fork_pull_upstream
  finish_world
  run_sync
  assert_rc 0
  assert_out "result: up-to-date"
  assert_out "pending: 0"
}

t_up_to_date_cherry_pick_trailer_with_different_patch() {
  new_world
  fork_start
  local u1
  u1=$(ucommit a.txt $'2\n' "u1")
  git -C "$U" tag v0.55.1
  fcommit a.txt $'2\n' "f0" >/dev/null
  fcommit b.txt $'extra\n' "fix a

(cherry picked from commit $u1)" >/dev/null
  finish_world
  run_sync
  assert_out "result: up-to-date"
  assert_out "pending: 0"
}

t_up_to_date_patch_equivalent_without_trailer() {
  new_world
  fork_start
  local u1
  u1=$(ucommit a.txt $'2\n' "u1")
  git -C "$U" tag v0.55.1
  fcommit f.txt $'fork\n' "f0" >/dev/null
  git -C "$FW" fetch -q "$U" main
  git -C "$FW" -c user.name=x -c user.email=x@example.com cherry-pick "$u1" >/dev/null
  finish_world
  run_sync
  assert_out "result: up-to-date"
  assert_out "pending: 0"
}

t_up_to_date_fork_on_prerelease_from_other_line() {
  new_world
  fork_start
  local c0
  c0=$(git -C "$U" rev-parse HEAD)
  ucommit a.txt $'main\n' "m1" >/dev/null
  git -C "$U" tag v0.55.1-rc.2
  git -C "$U" checkout -q -b rel "$c0"
  ucommit a.txt $'final\n' "r1" >/dev/null
  git -C "$U" tag v0.55.0
  git -C "$U" checkout -q main
  fork_pull_upstream
  finish_world
  run_sync
  assert_out "latest: v0.55.0"
  assert_out "current: v0.55.1-rc.2"
  assert_out "result: up-to-date"
}

t_current_is_the_last_picked_tag() {
  new_world
  git -C "$U" tag v0.55.0
  fork_start
  local u1
  u1=$(ucommit x.txt $'x\n' "u1")
  git -C "$U" tag v0.55.1
  ucommit y.txt $'y\n' "u2" >/dev/null
  git -C "$U" tag v0.55.2
  fcommit f.txt $'fork\n' "f1" >/dev/null
  git -C "$FW" fetch -q "$U" main
  git -C "$FW" cherry-pick -x "$u1" >/dev/null
  finish_world
  run_sync
  assert_out "current: v0.55.1"
  assert_out "published \`v0.55.2\`; this branch is on \`v0.55.1\`"
  assert_out "picked: 1"
}

t_clean_picks_keep_order_and_trailers() {
  new_world
  fork_start
  local u1 u2
  u1=$(ucommit x.txt $'x\n' "u1")
  u2=$(ucommit y.txt $'y\n' "u2")
  git -C "$U" tag v0.55.1
  fcommit f.txt $'fork\n' "f1" >/dev/null
  finish_world
  run_sync
  assert_rc 0
  assert_out "result: dry-run"
  assert_out "would-be: opened"
  assert_out "picked: 2"
  assert_eq "$(branch_subjects v0.55.1 | tr '\n' ' ')" "u1 u2 " "picked order"
  assert_eq "$(git -C "$W" log --format=%B "origin/$BASE_BRANCH..$(sync_branch v0.55.1)" | grep -c 'cherry picked from commit')" 2 "-x lines"
  git -C "$W" log --format=%B "origin/$BASE_BRANCH..$(sync_branch v0.55.1)" | grep -q "cherry picked from commit $u1" || fail "u1 trailer missing"
  git -C "$W" log --format=%B "origin/$BASE_BRANCH..$(sync_branch v0.55.1)" | grep -q "cherry picked from commit $u2" || fail "u2 trailer missing"
  assert_out "not squash"
  assert_not_log "pr create"
  assert_not_log "api"
}

t_commit_already_made_differently_is_dropped() {
  new_world
  fork_start
  local u1
  u1=$(ucommit a.txt $'2\n' "u1")
  ucommit y.txt $'y\n' "u2" >/dev/null
  git -C "$U" tag v0.55.1
  printf 'more\n' >"$FW/more.txt"
  fcommit a.txt $'2\n' "f1 does the same and more" >/dev/null
  fcommit z.txt $'z\n' "f2" >/dev/null
  finish_world
  run_sync
  assert_out "already-present: 1"
  assert_out "picked: 1"
  assert_eq "$(branch_subjects v0.55.1 | tr '\n' ' ')" "u2 " "only u2 is picked"
  assert_out "1 commits were already present and dropped"
  assert_out "${u1:0:12}"
}

t_conflict_on_first_commit_files_issue() {
  new_world
  fork_start
  local u1
  u1=$(ucommit a.txt $'upstream\n' "u1")
  git -C "$U" tag v0.55.1
  fcommit a.txt $'fork\n' "f1" >/dev/null
  finish_world
  run_sync
  assert_out "conflict: $u1"
  assert_out "would-be: issue (already filed: no)"
  assert_not_log "pr create"
  [ ! -e "$W/.git/CHERRY_PICK_HEAD" ] || fail "cherry-pick left in progress"
  run_sync DRY_RUN=false
  assert_out "result: issue"
  assert_log "issue create --repo o/fork --title upstream-sync: $BASE_BRANCH needs manual sync to v0.55.1"
  : >"$GH_LOG"
  echo "[{\"number\":3,\"title\":\"upstream-sync: $BASE_BRANCH needs manual sync to v0.55.1\"}]" >"$GH_ISSUES"
  run_sync DRY_RUN=false
  assert_out "result: issue"
  assert_not_log "issue create"
}

t_conflict_midway_opens_draft_with_remaining_list() {
  new_world
  fork_start
  local u2 u3
  ucommit d.txt $'d\n' "u1" >/dev/null
  u2=$(ucommit a.txt $'upstream\n' "u2")
  u3=$(ucommit e.txt $'e\n' "u3")
  git -C "$U" tag v0.55.1
  fcommit a.txt $'fork\n' "f1" >/dev/null
  finish_world
  run_sync
  assert_out "picked: 1"
  assert_out "conflict: $u2"
  assert_out "remaining: 2"
  assert_out "would-be: opened-draft"
  assert_out "git cherry-pick -x $u2 $u3"
  assert_eq "$(branch_subjects v0.55.1 | tr '\n' ' ')" "u1 " "only u1 is on the branch"
  run_sync DRY_RUN=false UPSTREAM_URL="file://$U"
  assert_out "result: opened-draft"
  assert_log "--draft"
}

changelog_conflict_is_union_resolved() { # path [existing info/attributes]
  local path=$1 attrs=${2:-} u1
  new_world
  ucommit "$path" $'# Changelog\n\nbase\n' "set up $path" >/dev/null
  fork_start
  u1=$(ucommit "$path" $'# Changelog\n\nupstream entry\n' "u1")
  git -C "$U" tag v0.55.1
  fcommit "$path" $'# Changelog\n\nfork entry\n' "f1" >/dev/null
  finish_world
  if [ -n "$attrs" ]; then printf '%s\n' "$attrs" >"$W/.git/info/attributes"; fi
  run_sync
  assert_out "union-resolved: 1"
  assert_out "union-detail: $u1 $path"
  assert_out "conflict: none"
  assert_out "would-be: opened"
  git -C "$W" show "$(sync_branch v0.55.1):$path" | grep -q "upstream entry" || fail "upstream entry lost"
  git -C "$W" show "$(sync_branch v0.55.1):$path" | grep -q "fork entry" || fail "fork entry lost"
  if [ -n "$attrs" ]; then
    assert_eq "$(cat "$W/.git/info/attributes")" "$attrs" "restored attributes"
  else
    [ ! -e "$W/.git/info/attributes" ] || fail "attributes left behind: $(cat "$W/.git/info/attributes")"
  fi
}
t_root_changelog_conflict_is_union_resolved() { changelog_conflict_is_union_resolved CHANGELOG.md; }
t_module_changelog_conflict_is_union_resolved() { changelog_conflict_is_union_resolved x/bank/CHANGELOG.md '*.bin binary'; }

t_changelog_conflict_with_code_conflict_stops() {
  new_world
  fork_start
  local u1
  printf '# Changelog\n\nupstream entry\n' >"$U/CHANGELOG.md"
  u1=$(ucommit a.txt $'upstream\n' "u1")
  git -C "$U" tag v0.55.1
  printf '# Changelog\n\nfork entry\n' >"$FW/CHANGELOG.md"
  fcommit a.txt $'fork\n' "f1" >/dev/null
  finish_world
  run_sync
  assert_out "conflict: $u1"
  assert_out "union-resolved: 0"
}
t_changelog_path_with_glob_character_is_not_union_resolved() {
  new_world
  ucommit 'x/a*b/CHANGELOG.md' $'# Changelog\n\nbase\n' "set up" >/dev/null
  fork_start
  local u1
  u1=$(ucommit 'x/a*b/CHANGELOG.md' $'# Changelog\n\nupstream entry\n' "u1")
  git -C "$U" tag v0.55.1
  fcommit 'x/a*b/CHANGELOG.md' $'# Changelog\n\nfork entry\n' "f1" >/dev/null
  finish_world
  run_sync
  assert_out "conflict: $u1"
  assert_out "union-resolved: 0"
}

t_empty_upstream_commit_counts_as_present() {
  new_world
  fork_start
  ucommit x.txt $'x\n' "u1" >/dev/null
  git -C "$U" commit -q --allow-empty -m "trigger ci"
  local empty
  empty=$(git -C "$U" rev-parse HEAD)
  ucommit y.txt $'y\n' "u3" >/dev/null
  git -C "$U" tag v0.55.1
  finish_world
  run_sync
  assert_rc 0
  assert_out "picked: 2"
  assert_out "already-present: 1"
  assert_out "conflict: none"
  assert_out "${empty:0:12}"
}

t_pick_failure_without_conflict_stops_the_run() {
  new_world
  fork_start
  ucommit x.txt $'x\n' "u1" >/dev/null
  git -C "$U" tag v0.55.1
  finish_world
  printf 'local\n' >"$W/x.txt"
  run_sync
  [ "$RC" != 0 ] || fail "a failed pick with no conflict must stop the run"
  assert_out "failed without a conflict"
  assert_not_out "would-be: issue"
}

t_fork_only_series_tag_is_ignored() {
  new_world
  fork_start
  ucommit x.txt $'x\n' "u1" >/dev/null
  git -C "$U" tag v0.55.1
  fcommit f.txt $'f\n' "f1" >/dev/null
  git -C "$FW" tag v0.55.9
  finish_world
  run_sync
  assert_out "latest: v0.55.1"
  assert_out "picked: 1"
}

# shellcheck disable=SC2016 # backticks are literal Markdown
t_upstream_subject_stays_inside_code_span() {
  local body
  new_world
  fork_start
  ucommit x.txt $'x\n' 'u1 `rm -rf` @someone </details> [x](https://e.example)' >/dev/null
  git -C "$U" tag v0.55.1
  finish_world
  run_sync
  body=$(sed -n '/^--- body ---$/,/^--- end body ---$/p' "$OUT")
  case $body in *'`u1 rm -rf @someone </details> [x](https://e.example)`'*) ;; *) fail "subject not kept in one code span" ;; esac
  case $body in *'`rm -rf`'*) fail "subject backticks reached the body" ;; esac
}

t_synced_fails_when_fork_shares_no_history() {
  new_world
  git -C "$U" tag v1.17.1
  git -C "$U" checkout -q --orphan unrelated
  ucommit z.txt $'z\n' "unrelated root" >/dev/null
  run_query synced "$U/.git" refs/heads/unrelated v1.17
  [ "$RC" != 0 ] || fail "synced must fail when the pending list cannot be computed"
  assert_out "no merge base"
}

t_prerelease_tags_only_with_prerelease_true() {
  new_world
  git -C "$U" tag v0.55.0
  git -C "$U" branch fork
  ucommit a.txt $'2\n' "u1" >/dev/null
  git -C "$U" tag v0.55.1
  ucommit a.txt $'3\n' "u2" >/dev/null
  git -C "$U" tag v0.55.2-rc.1
  git -C "$U" tag v0.56.0
  git -C "$U" tag 'v0.55.9+meta'
  git -C "$U" tag v0.55.x
  run_query plan "$U/.git" refs/heads/fork v0.55
  assert_out "latest: v0.55.1"
  run_query plan "$U/.git" refs/heads/fork v0.55 PRERELEASE=true
  assert_out "latest: v0.55.2-rc.1"
  assert_out "pending: 2"
}

dedupe_case() { # prs-json expected-result
  printf '%s\n' "$1" >"$GH_PRS"
  : >"$GH_LOG"
  run_sync
  assert_out "result: $2"
  assert_log "pr list --repo o/fork --base $BASE_BRANCH --state all"
}

t_dedupe_against_existing_prs() {
  new_world
  fork_start
  ucommit x.txt $'x\n' "u1" >/dev/null
  git -C "$U" tag v0.55.1
  finish_world
  local head="upstream-sync/$BASE_BRANCH"
  dedupe_case '[{"number":5,"state":"OPEN","headRefName":"human/fix","title":"chore: sync with upstream v0.55.1"}]' skipped-open-pr
  dedupe_case "[{\"number\":6,\"state\":\"OPEN\",\"headRefName\":\"$head/v0.55.0\",\"title\":\"old bot pr\"}]" skipped-open-pr
  dedupe_case "[{\"number\":7,\"state\":\"CLOSED\",\"headRefName\":\"$head/v0.55.1\",\"title\":\"rejected\"}]" skipped-rejected
  dedupe_case '[{"number":8,"state":"OPEN","headRefName":"human/fix","title":"bump to v0.55.0"}]' skipped-open-pr
  dedupe_case "[{\"number\":9,\"state\":\"MERGED\",\"headRefName\":\"$head/v0.55.1\",\"title\":\"merged\"}]" dry-run
  dedupe_case "[{\"number\":10,\"state\":\"CLOSED\",\"headRefName\":\"$head/v0.55.0\",\"title\":\"older rejected\"}]" dry-run
  dedupe_case "[{\"number\":11,\"state\":\"OPEN\",\"headRefName\":\"upstream-sync/$BASE_BRANCH-pos/v0.55.0\",\"title\":\"other base\"}]" dry-run
  dedupe_case '[{"number":12,"state":"OPEN","headRefName":"human/fix","title":"bump to v0.56.1"}]' dry-run
  dedupe_case '[]' dry-run
}

t_dedupe_stops_when_pr_list_fails() {
  new_world
  fork_start
  ucommit x.txt $'x\n' "u1" >/dev/null
  git -C "$U" tag v0.55.1
  finish_world
  run_sync GH_FAIL_PR_LIST=1
  [ "$RC" != 0 ] || fail "a failed PR lookup must stop the run"
  assert_not_out "would-be:"
}

t_dedupe_title_names_a_tag_of_the_series() {
  new_world
  fork_start
  ucommit x.txt $'x\n' "u1" >/dev/null
  git -C "$U" tag v0.55.10
  finish_world
  local title
  for title in "sync v0.55.1" "sync v0.55.10." "sync (v0.55.10)" "sync v0.55.2-rc.1"; do
    dedupe_case "[{\"number\":5,\"state\":\"OPEN\",\"headRefName\":\"human/fix\",\"title\":\"$title\"}]" skipped-open-pr
  done
  for title in "sync v0.5.5" "sync v0.550.1" "sync v10.55.1" "sync store/v1.0.55.1" "work on v0.55.x"; do
    dedupe_case "[{\"number\":5,\"state\":\"OPEN\",\"headRefName\":\"human/fix\",\"title\":\"$title\"}]" dry-run
  done
}

t_summary_names_the_blocking_pr() {
  new_world
  fork_start
  ucommit x.txt $'x\n' "u1" >/dev/null
  git -C "$U" tag v0.55.1
  finish_world
  echo '[{"number":22,"state":"OPEN","headRefName":"human/fix","title":"sync v0.55.0"}]' >"$GH_PRS"
  run_sync GITHUB_STEP_SUMMARY="$T/summary" GITHUB_OUTPUT="$T/output"
  assert_eq "$(cat "$T/summary")" "- upstream-sync $BASE_BRANCH: skipped-open-pr v0.55.1, PR #22" "step summary"
  assert_eq "$(cat "$T/output")" "result=skipped-open-pr" "action output"
}

t_tag_version_order() {
  local a b want got
  while read -r a b want; do
    if bash "$SCRIPT" tag-gt "$a" "$b"; then got=true; else got=false; fi
    assert_eq "$got" "$want" "tag-gt $a $b"
  done <<'EOF'
v1.17.11 v1.17.9 true
v1.17.9 v1.17.11 false
v11.2.1 v11.2.1-rc.2 true
v11.2.0 v11.2.1-rc.2 false
v11.2.1-rc.2 v11.2.1-rc.10 false
v11.2.1-rc.10 v11.2.1-rc.2 true
v1.17.11 v1.17.11 false
v1.17.11 v1.17.11-0.20261029080720-43022f1730ed true
EOF
}

pin_world() { # fork-setup: ancestor | behind | picked ; required-version
  new_world
  local c0
  c0=$(git -C "$U" rev-parse HEAD)
  git -C "$U" tag v1.17.9
  local u1 u2
  u1=$(ucommit a.txt $'2\n' "u1")
  git -C "$U" tag v1.17.10
  u2=$(ucommit b.txt $'b\n' "u2")
  git -C "$U" tag v1.17.11
  git clone -q "$U" "$FW"
  git -C "$FW" checkout -q -b release/1.17 "$c0"
  fcommit f.txt $'fork\n' "f0" >/dev/null
  case $1 in
    ancestor) git -C "$FW" -c user.name=x -c user.email=x@example.com merge -q --no-edit v1.17.11 ;;
    behind) git -C "$FW" -c user.name=x -c user.email=x@example.com merge -q --no-edit v1.17.10 ;;
    picked) git -C "$FW" -c user.name=x -c user.email=x@example.com cherry-pick -x "$u1" "$u2" >/dev/null ;;
  esac
  git init -q -b main "$C"
  printf 'module example.com/app\n\ngo 1.21\n\nrequire github.com/ethereum/go-ethereum %s\n\nreplace github.com/ethereum/go-ethereum => github.com/crypto-org-chain/go-ethereum v1.10.20-0.20261029080720-43022f1730ed\n' "$2" >"$C/go.mod"
  git -C "$C" add -A
  git -C "$C" -c user.name=x -c user.email=x@example.com commit -q -m init
}

run_pin() {
  run_script "$C" pin-bump UPSTREAM_URL="file://$U" FORK_URL="file://$FW" UPSTREAM=o/up SERIES=v1.17 BASE=main \
    MODULE=github.com/ethereum/go-ethereum FORK_REPO=crypto-org-chain/go-ethereum FORK_BRANCH=release/1.17 POST_UPDATE=: "$@"
}

pin_expect_bump() { # fork-setup expected-synced
  pin_world "$1" v1.17.9
  run_pin
  assert_rc 0
  assert_out "synced: $2"
  assert_out "result: dry-run"
  local fork_sha
  fork_sha=$(git -C "$FW" rev-parse HEAD)
  grep -q "go-ethereum $2\$" "$C/go.mod" || fail "require line not updated: $(cat "$C/go.mod")"
  grep -q "=> github.com/crypto-org-chain/go-ethereum $fork_sha\$" "$C/go.mod" || fail "replace line not updated: $(cat "$C/go.mod")"
  assert_eq "$(git -C "$C" rev-parse --abbrev-ref HEAD)" "pin-bump/go-ethereum/$2" "branch"
  assert_eq "$(git -C "$C" log -1 --format=%s)" "chore(deps): bump go-ethereum to $2" "commit subject"
  assert_out "https://github.com/o/up/compare/v1.17.9...$2"
  assert_out "https://github.com/crypto-org-chain/go-ethereum/commit/$fork_sha"
}

t_pin_bump_fork_contains_latest_tag() { pin_expect_bump ancestor v1.17.11; }
t_pin_bump_fork_behind_by_one_patch() { pin_expect_bump behind v1.17.10; }
t_pin_bump_fork_has_equivalent_picks() { pin_expect_bump picked v1.17.11; }

t_pin_bump_up_to_date_when_required_is_synced() {
  pin_world ancestor v1.17.11
  run_pin
  assert_out "synced: v1.17.11"
  assert_out "result: up-to-date"
  assert_eq "$(git -C "$C" rev-parse --abbrev-ref HEAD)" main "no branch is made"
}

t_pin_bump_publishes_signed_commit_without_bot_coauthor() {
  pin_world behind v1.17.9
  git init -q --bare "$F"
  git -C "$C" remote add origin "$F"
  git -C "$C" push -q origin main
  run_pin DRY_RUN=false
  assert_rc 0
  assert_out "result: opened"
  local body
  body=$(git --git-dir "$F" log -1 --format=%B "refs/heads/pin-bump/go-ethereum/v1.17.10")
  case $body in *Co-authored-by*) fail "pin-bump commit credits a co-author: $body" ;; esac
}

t_pin_bump_fails_when_fork_shares_no_history() {
  pin_world ancestor v1.17.9
  git -C "$FW" checkout -q --orphan unrelated
  git -C "$FW" rm -rqf .
  fcommit z.txt $'z\n' "unrelated root" >/dev/null
  git -C "$FW" branch -qf release/1.17 unrelated
  run_pin
  [ "$RC" != 0 ] || fail "pin-bump must fail when the synced tag cannot be computed"
  assert_not_out "would-be:"
}

t_pin_bump_fails_when_post_update_leaves_gomod_unchanged() {
  pin_world behind v1.17.9
  run_pin POST_UPDATE='git checkout go.mod'
  [ "$RC" != 0 ] || fail "pin-bump must fail when go.mod ends up unchanged"
  assert_out "go.mod is unchanged after post-update"
  assert_not_out "would-be:"
  run_pin POST_UPDATE='git add go.mod'
  assert_rc 0
  assert_out "would-be: opened"
}

# shellcheck disable=SC2016 # expanded by the script's bash -c
t_pin_bump_post_update_does_not_see_token() {
  pin_world ancestor v1.17.9
  run_pin GH_TOKEN=secret POST_UPDATE='test -z "${GH_TOKEN:-}"'
  assert_rc 0
  assert_out "would-be: opened"
}

t_pin_bump_skips_rejected_pr_for_same_version() {
  pin_world ancestor v1.17.9
  echo '[{"number":2,"state":"CLOSED","headRefName":"pin-bump/go-ethereum/v1.17.11","title":"chore(deps): bump go-ethereum to v1.17.11"}]' >"$GH_PRS"
  run_pin
  assert_out "result: skipped-rejected"
}

t_pin_bump_skips_open_pr_for_older_version() {
  pin_world ancestor v1.17.9
  echo '[{"number":2,"state":"OPEN","headRefName":"human/geth","title":"chore(deps): bump go-ethereum to v1.17.10"}]' >"$GH_PRS"
  run_pin
  assert_out "result: skipped-open-pr"
}

t_validation_rejects_bad_inputs() {
  new_world
  git init -q -b main "$W"
  run_script "$W" sync UPSTREAM=o/up SERIES=v0.55.x BASE=main
  [ "$RC" != 0 ] || fail "series v0.55.x must fail"
  assert_out "series 'v0.55.x' must match"
  run_script "$W" sync UPSTREAM=o/up SERIES=v0.55 BASE=-evil
  [ "$RC" != 0 ] || fail "base starting with dash must fail"
  run_script "$W" sync UPSTREAM=o/up SERIES=v0.55 BASE='a..b'
  [ "$RC" != 0 ] || fail "base a..b must fail"
  run_script "$W" sync UPSTREAM='o/up;rm' SERIES=v0.55 BASE=main
  [ "$RC" != 0 ] || fail "upstream with shell characters must fail"
  run_script "$W" sync UPSTREAM=o/up SERIES=v0.55 BASE=main DRY_RUN=maybe
  [ "$RC" != 0 ] || fail "dry-run must be true or false"
  local pin=(UPSTREAM=o/up SERIES=v1.17 BASE=main MODULE=github.com/ethereum/go-ethereum FORK_REPO=o/geth FORK_BRANCH=release/1.17)
  run_script "$W" pin-bump "${pin[@]}" MODULE='github.com/x;rm'
  assert_out "module 'github.com/x;rm' has unexpected characters"
  run_script "$W" pin-bump "${pin[@]}" FORK_REPO='o/geth x'
  assert_out "must be owner/repo"
  run_script "$W" pin-bump "${pin[@]}" FORK_BRANCH=-evil
  [ "$RC" != 0 ] || fail "fork branch starting with dash must fail"
  assert_out "fork-branch"
}

t_api_safety_flags_exec_bit_and_symlink() {
  new_world
  local base
  base=$(git -C "$U" rev-parse HEAD)
  ucommit plain.txt $'p\n' "plain" >/dev/null
  printf '#!/bin/sh\n' >"$U/run.sh"
  chmod +x "$U/run.sh"
  git -C "$U" add run.sh
  git -C "$U" commit -q -m "exec"
  ln -s a.txt "$U/link"
  git -C "$U" add link
  git -C "$U" commit -q -m "symlink"
  git -C "$U" rm -q a.txt
  git -C "$U" commit -q -m "delete"
  git -C "$U" commit -q --allow-empty -m "empty"
  (cd "$U" && bash "$SCRIPT" unsafe-modes "$base" HEAD) >"$OUT" 2>&1
  assert_eq "$(wc -l <"$OUT" | tr -d ' ')" 2 "number of unsafe changes"
  assert_out $'run.sh\t000000\t100755'
  assert_out $'link\t000000\t120000'
  assert_not_out plain.txt
  assert_not_out a.txt
}

t_unsafe_commit_is_pushed_unsigned_and_said_so() {
  new_world
  fork_start
  local f
  for f in run.sh lint.sh; do
    printf '#!/bin/sh\n' >"$U/$f"
    chmod +x "$U/$f"
    git -C "$U" add "$f"
    git -C "$U" commit -q -m "add $f"
  done
  ucommit x.txt $'x\n' "u3" >/dev/null
  git -C "$U" tag v0.55.1
  finish_world
  run_sync DRY_RUN=false
  assert_rc 0
  assert_out "result: opened"
  git --git-dir "$F" rev-parse --verify -q "refs/heads/$(sync_branch v0.55.1)" >/dev/null || fail "branch not pushed"
  assert_log "pr create --repo o/fork --base $BASE_BRANCH --head $(sync_branch v0.55.1) --title chore: sync $BASE_BRANCH with upstream v0.55.1"
  assert_not_log "--draft"
  assert_not_log "api"
  grep -q "unsigned" "$GH_LOG.body" || fail "PR body does not say the commits are unsigned"
  grep -q "run.sh" "$GH_LOG.body" || fail "PR body does not name the file"
}

signed_world() {
  new_world
  ucommit sub/old.txt $'old\n' "seed" >/dev/null
  fork_start
  ucommit a.txt $'changed\n' "u1 modify" >/dev/null
  ucommit sub/dir/new.txt 'no trailing newline, café' $'u2 add\n\nbody paragraph' >/dev/null
  git -C "$U" rm -q sub/old.txt
  git -C "$U" commit -q -m "u3 delete"
  git -C "$U" tag v0.55.1
  finish_world
}

t_signed_publish_replays_commits_and_verifies_tree() {
  signed_world
  run_sync DRY_RUN=false
  assert_rc 0
  assert_out "result: opened"
  local b
  b=$(sync_branch v0.55.1)
  assert_eq "$(git --git-dir "$F" rev-parse "refs/heads/$b^{tree}")" "$(git -C "$W" rev-parse "$b^{tree}")" "published tree"
  assert_eq "$(git --git-dir "$F" rev-list --count "refs/heads/$BASE_BRANCH..refs/heads/$b")" 3 "published commits"
  git --git-dir "$F" log --format=%B "refs/heads/$BASE_BRANCH..refs/heads/$b" | grep -q "Co-authored-by: Upstream Dev <dev@upstream.example>" || fail "co-author trailer missing"
  git --git-dir "$F" log --format=%B "refs/heads/$BASE_BRANCH..refs/heads/$b" | grep -q "cherry picked from commit" || fail "cherry-pick trailer missing"
  assert_log "pr create"
  assert_not_log "--draft"
  grep -q "not squash" "$GH_LOG.body" || fail "PR body lacks the merge advice"
  grep -q "unsigned" "$GH_LOG.body" && fail "PR body wrongly says unsigned"
  : >"$GH_LOG"
  run_sync DRY_RUN=false
  assert_out "result: opened"
  assert_log "-X PATCH repos/o/fork/git/refs/heads/$b"
  assert_eq "$(git --git-dir "$F" rev-parse "refs/heads/$b^{tree}")" "$(git -C "$W" rev-parse "$b^{tree}")" "republished tree"
}

t_signed_publish_fails_loudly_when_replay_is_unfaithful() {
  signed_world
  run_sync DRY_RUN=false GH_CORRUPT=1
  [ "$RC" != 0 ] || fail "a corrupted replay must fail"
  assert_out "differs from the local tree"
  assert_not_log "pr create"
}

CASES=$(declare -F | awk '$3 ~ /^t_/ { print $3 }')

main() {
  local selected=("$@") name passed=0 failed=0 log
  if [ ${#selected[@]} -eq 0 ]; then
    # shellcheck disable=SC2206
    selected=($CASES)
  fi
  for name in "${selected[@]}"; do
    log=$(mktemp "${TMPDIR:-/tmp}/upstream-sync-case.XXXXXX")
    ( set -e; "$name" ) >"$log" 2>&1
    if [ $? -eq 0 ]; then
      echo "ok   $name"
      passed=$((passed + 1))
    else
      echo "FAIL $name"
      sed 's/^/     /' "$log"
      failed=$((failed + 1))
    fi
    rm -f "$log"
  done
  echo "$passed passed, $failed failed"
  [ "$failed" -eq 0 ]
}

main "$@"

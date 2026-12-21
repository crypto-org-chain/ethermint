#!/usr/bin/env bash
# The Dependabot workflows' logic, here so check_test.sh covers it: what an update builds and
# whether it may merge without human review. Every subcommand fails on error, and each check
# exits 0 only when it passes.
set -euo pipefail

# Only modules no non-test package links (the unlinked subcommand checks this in CI): anything the
# node links runs at least its package init, so it waits for a human.
AUTO_MERGE_MODULES=(
  github.com/onsi/ginkgo/v2
  github.com/onsi/gomega
)

# Checks that must pass on the PR head before a Go update is approved, as APP_SLUG/CHECK_NAME. Each
# must run on pull_request: the approval relies on its check existing only once the PR head moved.
SCAN_CHECKS=(
  "github-actions/dependency-review"
  "socket-security/Socket Security: Pull Request Alerts"
)

usage() {
  cat >&2 <<'EOF'
usage: check.sh module NAME
       check.sh go-get-targets < UPDATED_DEPENDENCIES_JSON
       check.sh staged-files < GIT_DIFF_RAW_Z
       check.sh file-changes HEAD_SHA OUT_DIR
       check.sh go-mod-scope NAME OLD_GO_MOD NEW_GO_MOD
       check.sh go-files EXPECTED_JSON < COMPARE_JSON
       check.sh unlinked < LINKED_MODULES
       check.sh replaced-ignored GO_MOD DEPENDABOT_YML
       check.sh scans < CHECK_RUNS_PAGES
EOF
  exit 2
}

# NAME is exactly one module that may auto-merge.
module() {
  local allowed
  for allowed in "${AUTO_MERGE_MODULES[@]}"; do
    [ "$1" = "$allowed" ] && return
  done
  echo "$1 needs human review" >&2
  return 1
}

# Prints a `go get` argument per dependency in fetch-metadata's updated-dependencies-json (stdin),
# refusing anything that is not a plain module path and version, including an empty list.
go-get-targets() {
  local deps name version
  deps=$(jq -r '.[] | "\(.dependencyName) \(.newVersion)"')
  while read -r name version; do
    if ! [[ "$name" =~ ^[A-Za-z0-9][A-Za-z0-9./_~-]*$ && "$version" =~ ^[0-9A-Za-z.+-]+$ ]]; then
      echo "unexpected dependency '$name' or version '$version'" >&2
      return 1
    fi
    echo "$name@v$version"
  done <<< "$deps"
}

# Maps each path in `git diff --cached --raw -z --no-renames --no-abbrev` (stdin) to its new blob,
# "" when deleted.
staged-files() {
  jq -Rsc 'split("\u0000") | .[:-1] | [range(0; length; 2) as $i |
    {key: .[$i + 1], value: (.[$i] | split(" ")[3] | if test("^0+$") then "" else . end)}] | from_entries'
}

# Writes the createCommitOnBranch file changes for the staged files whose content differs from
# HEAD_SHA, which must be fetched: OUT_DIR/additions.jsonl and OUT_DIR/deletions.jsonl.
file-changes() {
  local status f
  : > "$2/additions.jsonl"
  : > "$2/deletions.jsonl"
  git diff --cached --name-only -z --no-renames |
    xargs -0 -r git diff --cached --name-status -z --no-renames "$1" -- |
    while IFS= read -r -d '' status && IFS= read -r -d '' f; do
      if [ "$status" = D ]; then
        jq -nc --arg path "$f" '{path: $path}' >> "$2/deletions.jsonl"
        continue
      fi
      base64 < "$f" | tr -d '\n' > "$2/content"
      jq -nc --arg path "$f" --rawfile contents "$2/content" '{path: $path, contents: $contents}' >> "$2/additions.jsonl"
    done
  rm -f "$2/content"
}

# The new go.mod differs from the old one only in NAME's require line, which rises by a patch
# release, so a downgrade or a non-patch bump waits for a human whatever the PR metadata says.
go-mod-scope() {
  local old new
  old=$(go mod edit -json "$2")
  new=$(go mod edit -json "$3")
  # Through stdin, not argv, which caps one argument at 128 KiB.
  printf '%s\n%s\n' "$old" "$new" | jq -es --arg name "$1" '
    def others: del(.Require[]? | select(.Path == $name));
    def version: [.Require[]? | select(.Path == $name) | .Version] |
      if length == 1 then .[0] | capture("^v(?<x>[0-9]+)\\.(?<y>[0-9]+)\\.(?<z>[0-9]+)$") | map_values(tonumber)
      else error("not one require line") end;
    (.[0] | version) as $old | (.[1] | version) as $new |
      (.[0] | others) == (.[1] | others) and $old.x == $new.x and $old.y == $new.y and $new.z > $old.z' > /dev/null || {
    echo "$3 changes more than a patch bump of $1" >&2
    return 1
  }
}

# Every file in the compare result (stdin) has the blob update-all built ("" when it deleted it).
# EXPECTED_JSON maps each path to that blob.
go-files() {
  local unexpected
  unexpected=$(jq -r --argjson want "$1" '.files[] |
    select(.previous_filename != null or
      $want[.filename] != (if .status == "removed" then "" else .sha end)) | .filename')
  if [ -n "$unexpected" ]; then
    echo "files update-all did not build: $unexpected" >&2
    return 1
  fi
}

# No module that may auto-merge is in the list of linked module paths (stdin, one per line).
# Empty input fails, since it means listing the modules failed.
unlinked() {
  local all linked status=0
  all=$(cat)
  if [ -z "$all" ]; then
    echo "no linked modules given" >&2
    return 1
  fi
  linked=$(grep -Fx -f <(printf '%s\n' "${AUTO_MERGE_MODULES[@]}") <<< "$all") || status=$?
  [ "$status" -le 1 ] || return "$status"
  if [ -n "$linked" ]; then
    echo "linked by non-test packages, so not safe to auto-merge: $linked" >&2
    return 1
  fi
}

# Every SCAN_CHECKS check in the check-runs pages (stdin) succeeded. Exits 75 (EX_TEMPFAIL), meaning
# retry later, while any is missing or running and none has failed.
scans() {
  local result
  result=$(jq -rs 'if length == 0 then error("no check-runs pages") else . end |
    [.[].check_runs[]] as $runs | $ARGS.positional[] |
    index("/") as $i | .[:$i] as $app | .[$i + 1:] as $name |
    [$runs[] | select(.app.slug == $app and .name == $name)] as $got |
    if any($got[]; .status == "completed" and .conclusion != "success") then "failed: \($name)"
    elif ($got | length) == 0 or any($got[]; .status != "completed") then "pending: \($name)"
    else empty end' --args "${SCAN_CHECKS[@]}")
  [ -z "$result" ] && return
  echo "$result" >&2
  if grep -q '^failed' <<< "$result"; then
    return 1
  fi
  return 75
}

# The root gomod entry for the default branch ignores every update of each replaced module (one
# way: it may ignore more). Needs mikefarah yq v4.
replaced-ignored() {
  local replaced ignored missing
  replaced=$(go mod edit -json "$1" | jq -r '.Replace[]?.Old.Path' | sort -u)
  ignored=$(yq -o=json . "$2" | jq -rs 'if length == 1 then .[0] else error("expected one YAML document") end
    | .updates | arrays[]
    | select(.["package-ecosystem"] == "gomod" and (has("target-branch") | not)
      and (.directory == "/" or any((.directories // [])[]?; . == "/")))
    | .ignore[]? | select(has("versions") or has("update-types") | not) | .["dependency-name"]')
  missing=$(comm -23 <(printf '%s\n' "$replaced") <(sort -u <<< "$ignored") | grep -v '^$' || true)
  if [ -n "$missing" ]; then
    echo "add to the gomod ignore list in $2: $missing" >&2
    return 1
  fi
}

case "${1:-}" in
  module | go-files) [ $# = 2 ] || usage ;;
  go-get-targets | staged-files | unlinked | scans) [ $# = 1 ] || usage ;;
  file-changes | replaced-ignored) [ $# = 3 ] || usage ;;
  go-mod-scope) [ $# = 4 ] || usage ;;
  *) usage ;;
esac
"$@"

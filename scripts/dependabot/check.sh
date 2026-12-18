#!/usr/bin/env bash
# Checks that decide whether a Dependabot PR may merge without human review.
# Checks exit 0 only when they pass, so any error holds the PR or fails CI; staged-files only maps.
set -euo pipefail

# Only modules no non-test package links (the unlinked subcommand checks this in CI): anything the
# node links runs at least its package init, so it waits for a human.
AUTO_MERGE_MODULES=(
  github.com/onsi/ginkgo/v2
  github.com/onsi/gomega
)

usage() {
  cat >&2 <<'EOF'
usage: check.sh module NAME
       check.sh staged-files < GIT_DIFF_RAW_Z
       check.sh go-mod-scope NAME OLD_GO_MOD NEW_GO_MOD
       check.sh go-files EXPECTED_JSON < COMPARE_JSON
       check.sh unlinked < LINKED_MODULES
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

# Maps each path in `git diff --cached --raw -z --no-renames --no-abbrev` (stdin) to its new blob,
# "" when deleted.
staged-files() {
  jq -Rsc 'split("\u0000") | .[:-1] | [range(0; length; 2) as $i |
    {key: .[$i + 1], value: (.[$i] | split(" ")[3] | if test("^0+$") then "" else . end)}] | from_entries'
}

# The new go.mod differs from the old one only in NAME's require line.
go-mod-scope() {
  local old new
  old=$(go mod edit -json "$2")
  new=$(go mod edit -json "$3")
  # Through stdin, not argv, which caps one argument at 128 KiB.
  printf '%s\n%s\n' "$old" "$new" | jq -es --arg name "$1" '
    def others: del(.Require[]? | select(.Path == $name));
    (.[0] | others) == (.[1] | others)' > /dev/null || {
    echo "$3 changes more than $1" >&2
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

case "${1:-}" in
  module) [ $# = 2 ] || usage ;;
  staged-files) [ $# = 1 ] || usage ;;
  go-mod-scope) [ $# = 4 ] || usage ;;
  go-files) [ $# = 2 ] || usage ;;
  unlinked) [ $# = 1 ] || usage ;;
  *) usage ;;
esac
"$@"

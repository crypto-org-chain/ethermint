#!/usr/bin/env bash
set -euo pipefail

check="$(cd "$(dirname "$0")" && pwd)/check.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failed=0

# expect NAME pass|hold|pending|usage STDIN ARGS...
expect() {
  local name=$1 want=$2 stdin=$3 got=0 result
  shift 3
  "$check" "$@" <<< "$stdin" > /dev/null 2>&1 || got=$?
  case $got in
    0) result=pass ;;
    2) result=usage ;;
    75) result=pending ;;
    *) result=hold ;;
  esac
  if [ "$result" = "$want" ]; then
    echo "ok   $name"
  else
    echo "FAIL $name: got $result (exit $got), want $want"
    failed=1
  fi
}

# expect_output NAME WANT STDIN ARGS...: passes and prints exactly WANT.
expect_output() {
  local name=$1 want=$2 stdin=$3 got
  shift 3
  if got=$("$check" "$@" <<< "$stdin" 2> /dev/null) && [ "$got" = "$want" ]; then
    echo "ok   $name"
  else
    echo "FAIL $name: got '$got', want '$want'"
    failed=1
  fi
}

gomod() {
  local file=$tmp/$1
  printf "module example.com/app\n\ngo %s\n\nrequire (\n" "$2" > "$file"
  printf "\t%s\n" "${@:3}" >> "$file"
  echo ")" >> "$file"
}

gomod base.mod 1.26.11 "github.com/spf13/cast v1.10.0" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
gomod named.mod 1.26.11 "github.com/spf13/cast v1.10.1" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
gomod transitive.mod 1.26.11 "github.com/spf13/cast v1.10.1" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.41.0 // indirect"
gomod added.mod 1.26.11 "github.com/spf13/cast v1.10.1" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect" "golang.org/x/sys v0.30.0 // indirect"
gomod minor.mod 1.26.11 "github.com/spf13/cast v1.11.0" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
gomod prerelease.mod 1.26.11 "github.com/spf13/cast v1.10.1-rc.1" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
gomod dropped.mod 1.26.11 "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
gomod go-bump.mod 1.27 "github.com/spf13/cast v1.10.1" "google.golang.org/grpc v1.86.0" "golang.org/x/net v0.40.0 // indirect"
cp "$tmp/named.mod" "$tmp/toolchain.mod"
echo 'toolchain go1.26.12' >> "$tmp/toolchain.mod"
cp "$tmp/named.mod" "$tmp/replace.mod"
echo 'replace google.golang.org/grpc => example.com/grpc v1.0.0' >> "$tmp/replace.mod"

built='{"go.mod":"aaa","go.sum":"bbb","gone.txt":""}'

expect "module: test framework auto-merges" pass "" module github.com/onsi/ginkgo/v2
expect "module: test matcher auto-merges" pass "" module github.com/onsi/gomega
expect "module: JSON-RPC router needs review" hold "" module github.com/gorilla/mux
expect "module: gateway compiled into x/evm needs review" hold "" module github.com/grpc-ecosystem/grpc-gateway
expect "module: EVM needs review" hold "" module github.com/ethereum/go-ethereum
expect "module: EVM integer type needs review" hold "" module github.com/holiman/uint256
expect "module: node config parser needs review" hold "" module github.com/spf13/cast
expect "module: flag parser needs review" hold "" module github.com/spf13/cobra
expect "module: test library the node links needs review" hold "" module github.com/stretchr/testify
expect "module: cosmos sdk module needs review" hold "" module cosmossdk.io/math
expect "module: other major version needs review" hold "" module github.com/onsi/ginkgo
expect "module: prefix of an allowed module needs review" hold "" module github.com/onsi/gomega/v2
expect "module: several modules need review" hold "" module "github.com/onsi/ginkgo/v2, github.com/onsi/gomega"

expect_output "go-get-targets: one per dependency" $'github.com/onsi/gomega@v1.38.3\ngithub.com/onsi/ginkgo/v2@v2.25.4' \
  '[{"dependencyName":"github.com/onsi/gomega","newVersion":"1.38.3"},{"dependencyName":"github.com/onsi/ginkgo/v2","newVersion":"2.25.4"}]' go-get-targets
expect "go-get-targets: flag as module" hold '[{"dependencyName":"-modfile=x","newVersion":"1.0.0"}]' go-get-targets
expect "go-get-targets: space in version" hold '[{"dependencyName":"github.com/onsi/gomega","newVersion":"1.0.0 -x"}]' go-get-targets
expect "go-get-targets: empty list" hold '[]' go-get-targets
expect "go-get-targets: malformed metadata" hold 'not json' go-get-targets

repo=$tmp/repo
git init -q "$repo"
printf 'a\n' > "$repo/keep"
printf 'b\n' > "$repo/gone"
git -C "$repo" add .
git -C "$repo" -c user.name=t -c user.email=t@t commit -qm base
printf 'c\n' > "$repo/keep"
printf 'd\n' > "$repo/with space"
rm "$repo/gone"
git -C "$repo" add -A
want=$(jq -nc --arg keep "$(git -C "$repo" rev-parse :keep)" --arg new "$(git -C "$repo" rev-parse ":with space")" \
  '{gone: "", keep: $keep, "with space": $new}')
got=$(git -C "$repo" diff --cached --raw -z --no-renames --no-abbrev | "$check" staged-files | jq -cS .)
if [ "$got" = "$(jq -cS . <<< "$want")" ]; then
  echo "ok   staged-files: added, modified and deleted paths"
else
  echo "FAIL staged-files: got $got, want $want"
  failed=1
fi
got=$("$check" staged-files < /dev/null)
if [ "$got" = "{}" ]; then
  echo "ok   staged-files: nothing staged"
else
  echo "FAIL staged-files: nothing staged gave $got"
  failed=1
fi

repo=$tmp/changes
git init -q "$repo"
printf 'a\n' > "$repo/keep"
printf 'b\n' > "$repo/gone"
printf 'old\n' > "$repo/same"
git -C "$repo" add .
git -C "$repo" -c user.name=t -c user.email=t@t commit -qm base
git -C "$repo" checkout -qb pr
printf 'new\n' > "$repo/same"
git -C "$repo" -c user.name=t -c user.email=t@t commit -qam pr
head=$(git -C "$repo" rev-parse HEAD)
git -C "$repo" checkout -q -
printf 'c\n' > "$repo/keep"
printf 'new\n' > "$repo/same"
rm "$repo/gone"
git -C "$repo" add -A
mkdir "$tmp/out"
(cd "$repo" && "$check" file-changes "$head" "$tmp/out")
got="$(cat "$tmp/out/additions.jsonl") $(cat "$tmp/out/deletions.jsonl")"
want="$(jq -nc --arg c "$(printf 'c\n' | base64)" '{path: "keep", contents: $c}') {\"path\":\"gone\"}"
if [ "$got" = "$want" ]; then
  echo "ok   file-changes: only files that differ from the PR head"
else
  echo "FAIL file-changes: got $got, want $want"
  failed=1
fi

expect "go-mod-scope: only the named module changes" pass "" go-mod-scope github.com/spf13/cast "$tmp/base.mod" "$tmp/named.mod"
expect "go-mod-scope: named module unchanged" hold "" go-mod-scope github.com/spf13/cast "$tmp/base.mod" "$tmp/base.mod"
expect "go-mod-scope: patch downgrade" hold "" go-mod-scope github.com/spf13/cast "$tmp/named.mod" "$tmp/base.mod"
expect "go-mod-scope: minor bump" hold "" go-mod-scope github.com/spf13/cast "$tmp/base.mod" "$tmp/minor.mod"
expect "go-mod-scope: prerelease" hold "" go-mod-scope github.com/spf13/cast "$tmp/base.mod" "$tmp/prerelease.mod"
expect "go-mod-scope: named module dropped" hold "" go-mod-scope github.com/spf13/cast "$tmp/base.mod" "$tmp/dropped.mod"
expect "go-mod-scope: transitive bump" hold "" go-mod-scope github.com/spf13/cast "$tmp/base.mod" "$tmp/transitive.mod"
expect "go-mod-scope: new requirement" hold "" go-mod-scope github.com/spf13/cast "$tmp/base.mod" "$tmp/added.mod"
expect "go-mod-scope: go directive bump" hold "" go-mod-scope github.com/spf13/cast "$tmp/base.mod" "$tmp/go-bump.mod"
expect "go-mod-scope: new toolchain" hold "" go-mod-scope github.com/spf13/cast "$tmp/base.mod" "$tmp/toolchain.mod"
expect "go-mod-scope: new replace" hold "" go-mod-scope github.com/spf13/cast "$tmp/base.mod" "$tmp/replace.mod"
expect "go-mod-scope: unreadable go.mod" hold "" go-mod-scope github.com/spf13/cast "$tmp/base.mod" "$tmp/missing.mod"

expect "go-files: built blobs" pass '{"files":[{"filename":"go.mod","status":"modified","sha":"aaa"},{"filename":"gone.txt","status":"removed","sha":"old"}]}' go-files "$built"
expect "go-files: different blob" hold '{"files":[{"filename":"go.mod","status":"modified","sha":"evil"}]}' go-files "$built"
expect "go-files: extra file" hold '{"files":[{"filename":"main.go","status":"modified","sha":"ccc"}]}' go-files "$built"
expect "go-files: file kept that update-all deleted" hold '{"files":[{"filename":"gone.txt","status":"modified","sha":"old"}]}' go-files "$built"
expect "go-files: file removed that update-all kept" hold '{"files":[{"filename":"go.sum","status":"removed","sha":"bbb"}]}' go-files "$built"
expect "go-files: rename" hold '{"files":[{"filename":"go.mod","previous_filename":"x.mod","status":"renamed","sha":"aaa"}]}' go-files "$built"
expect "go-files: malformed compare" hold 'not json' go-files "$built"

dependabot_yml() { printf 'version: 2\nupdates:\n%s\n' "$2" > "$tmp/$1.yml"; }
dependabot_yml missing '- package-ecosystem: gomod
  directory: /
  ignore:
  - dependency-name: example.com/other'
dependabot_yml ignored "- package-ecosystem: 'gomod'
  directory: \"/\"
  ignore:
  - dependency-name: example.com/other
  # replaced
  - dependency-name: \"google.golang.org/grpc\""
dependabot_yml other '- package-ecosystem: docker
  directory: /
  ignore:
  - dependency-name: google.golang.org/grpc
- package-ecosystem: gomod
  directory: /'
dependabot_yml subdirectory '- package-ecosystem: gomod
  directory: /
- package-ecosystem: gomod
  directory: /tools
  ignore:
  - dependency-name: google.golang.org/grpc'
dependabot_yml directories '- package-ecosystem: gomod
  directories: [/tools, /]
  ignore: [{dependency-name: google.golang.org/grpc}]'
dependabot_yml allow '- package-ecosystem: gomod
  directory: /
  allow:
  - dependency-name: google.golang.org/grpc'
dependabot_yml update-types '- package-ecosystem: gomod
  directory: /
  ignore:
  - update-types: [version-update:semver-major]
    dependency-name: google.golang.org/grpc'
dependabot_yml versions '- package-ecosystem: gomod
  directory: /
  ignore:
  - dependency-name: google.golang.org/grpc
    versions: [">= 2"]'
dependabot_yml branch '- package-ecosystem: gomod
  directory: /
- package-ecosystem: gomod
  directory: /
  target-branch: release
  ignore:
  - dependency-name: google.golang.org/grpc'
dependabot_yml string-directories '- package-ecosystem: gomod
  directories: /tools
  ignore:
  - dependency-name: google.golang.org/grpc'
cat "$tmp/missing.yml" - > "$tmp/documents.yml" <<'EOF2'
---
updates:
- package-ecosystem: gomod
  directory: /
  ignore:
  - dependency-name: google.golang.org/grpc
EOF2
printf 'version: 2\nupdates:\n  a: {package-ecosystem: gomod, directory: /, ignore: [{dependency-name: google.golang.org/grpc}]}\n' > "$tmp/map.yml"
dependabot_yml malformed '- package-ecosystem: gomod
  ignore: [dependency-name: google.golang.org/grpc'
expect "replaced-ignored: replaced module ignored" pass "" replaced-ignored "$tmp/replace.mod" "$tmp/ignored.yml"
expect "replaced-ignored: ignored with directories" pass "" replaced-ignored "$tmp/replace.mod" "$tmp/directories.yml"
expect "replaced-ignored: replaced module not ignored" hold "" replaced-ignored "$tmp/replace.mod" "$tmp/missing.yml"
expect "replaced-ignored: ignored by another ecosystem" hold "" replaced-ignored "$tmp/replace.mod" "$tmp/other.yml"
expect "replaced-ignored: ignored for another directory" hold "" replaced-ignored "$tmp/replace.mod" "$tmp/subdirectory.yml"
expect "replaced-ignored: allowed, not ignored" hold "" replaced-ignored "$tmp/replace.mod" "$tmp/allow.yml"
expect "replaced-ignored: only some update types ignored" hold "" replaced-ignored "$tmp/replace.mod" "$tmp/update-types.yml"
expect "replaced-ignored: only some versions ignored" hold "" replaced-ignored "$tmp/replace.mod" "$tmp/versions.yml"
expect "replaced-ignored: ignored for another branch" hold "" replaced-ignored "$tmp/replace.mod" "$tmp/branch.yml"
expect "replaced-ignored: directories as a string" hold "" replaced-ignored "$tmp/replace.mod" "$tmp/string-directories.yml"
expect "replaced-ignored: ignored in a second document" hold "" replaced-ignored "$tmp/replace.mod" "$tmp/documents.yml"
expect "replaced-ignored: updates as a map" hold "" replaced-ignored "$tmp/replace.mod" "$tmp/map.yml"
expect "replaced-ignored: malformed yaml" hold "" replaced-ignored "$tmp/replace.mod" "$tmp/malformed.yml"
expect "replaced-ignored: no replaces" pass "" replaced-ignored "$tmp/base.mod" "$tmp/missing.yml"

expect "unlinked: no allowed module linked" pass $'github.com/stretchr/testify\ngithub.com/onsi/gomega/v2' unlinked
expect "unlinked: empty module list" hold "" unlinked
expect "unlinked: allowed module linked" hold $'github.com/cosmos/cosmos-sdk\ngithub.com/onsi/gomega' unlinked

review_ok='{"app":{"slug":"github-actions"},"name":"dependency-review","status":"completed","conclusion":"success"}'
socket_ok='{"app":{"slug":"socket-security"},"name":"Socket Security: Pull Request Alerts","status":"completed","conclusion":"success"}'
socket_running='{"app":{"slug":"socket-security"},"name":"Socket Security: Pull Request Alerts","status":"in_progress","conclusion":null}'
socket_alerts='{"app":{"slug":"socket-security"},"name":"Socket Security: Pull Request Alerts","status":"completed","conclusion":"failure"}'
review_spoofed='{"app":{"slug":"other-app"},"name":"dependency-review","status":"completed","conclusion":"success"}'
review_neutral='{"app":{"slug":"github-actions"},"name":"dependency-review","status":"completed","conclusion":"neutral"}'
build_ok='{"app":{"slug":"github-actions"},"name":"build","status":"completed","conclusion":"success"}'
socket_report_ok='{"app":{"slug":"socket-security"},"name":"Socket Security: Project Report","status":"completed","conclusion":"success"}'
expect "scans: both passed" pass "{\"check_runs\":[$review_ok]} {\"check_runs\":[$socket_ok]}" scans
expect "scans: one still running" pending "{\"check_runs\":[$review_ok,$socket_running]}" scans
expect "scans: one not started" pending "{\"check_runs\":[$review_ok]}" scans
expect "scans: no check runs" pending '{"check_runs":[]}' scans
expect "scans: empty response" hold "" scans
expect "scans: alerts" hold "{\"check_runs\":[$review_ok,$socket_alerts]}" scans
expect "scans: neutral while another runs" hold "{\"check_runs\":[$review_neutral,$socket_running]}" scans
expect "scans: same name from another app" pending "{\"check_runs\":[$review_spoofed,$socket_ok]}" scans
expect "scans: other check from the same app" pending "{\"check_runs\":[$build_ok,$socket_ok]}" scans
expect "scans: other socket check" pending "{\"check_runs\":[$review_ok,$socket_report_ok]}" scans
expect "scans: one of two runs failed" hold "{\"check_runs\":[$review_ok,$socket_ok,$socket_alerts]}" scans
expect "scans: malformed check runs" hold "not json" scans
expect "scans: extra argument" usage "" scans x

expect "unknown subcommand" usage "" usage
expect "missing argument" usage "" go-files

exit "$failed"

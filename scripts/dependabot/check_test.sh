#!/usr/bin/env bash
set -euo pipefail

check="$(cd "$(dirname "$0")" && pwd)/check.sh"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
failed=0

# expect NAME pass|hold|usage STDIN ARGS...
expect() {
  local name=$1 want=$2 stdin=$3 got=0 result
  shift 3
  "$check" "$@" <<< "$stdin" > /dev/null 2>&1 || got=$?
  case $got in
    0) result=pass ;;
    2) result=usage ;;
    *) result=hold ;;
  esac
  if [ "$result" = "$want" ]; then
    echo "ok   $name"
  else
    echo "FAIL $name: got $result (exit $got), want $want"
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

expect "go-mod-scope: only the named module changes" pass "" go-mod-scope github.com/spf13/cast "$tmp/base.mod" "$tmp/named.mod"
expect "go-mod-scope: no change" pass "" go-mod-scope github.com/spf13/cast "$tmp/base.mod" "$tmp/base.mod"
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

expect "unlinked: no allowed module linked" pass $'github.com/stretchr/testify\ngithub.com/onsi/gomega/v2' unlinked
expect "unlinked: empty module list" hold "" unlinked
expect "unlinked: allowed module linked" hold $'github.com/cosmos/cosmos-sdk\ngithub.com/onsi/gomega' unlinked

expect "unknown subcommand" usage "" usage
expect "missing argument" usage "" go-files

exit "$failed"

#!/usr/bin/env bash

set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
installer="$repo_root/scripts/install-gt-binary.sh"
test_root=$(mktemp -d "${TMPDIR:-/tmp}/gt-install-test.XXXXXX")

cleanup() {
  rm -rf -- "$test_root"
}
trap cleanup EXIT

inode_of() {
  stat -f '%i' "$1" 2>/dev/null || stat -c '%i' "$1"
}

write_fixture() {
  local path=$1
  local marker=$2
  local status=${3:-0}
  printf '#!/usr/bin/env bash\nprintf "%%s\\n" "%s"\nexit %s\n' "$marker" "$status" >"$path"
  chmod 0755 "$path"
}

assert_no_staging_files() {
  local directory=$1
  if find "$directory" -maxdepth 1 -name '.gt.install.*' -print -quit | grep -q .; then
    echo "staging file leaked in $directory" >&2
    exit 1
  fi
}

mkdir -p "$test_root/success"
write_fixture "$test_root/success/source" "new-version"
write_fixture "$test_root/success/gt" "old-version"
old_inode=$(inode_of "$test_root/success/gt")
"$installer" "$test_root/success/source" "$test_root/success/gt"
new_inode=$(inode_of "$test_root/success/gt")
[[ "$old_inode" != "$new_inode" ]] || { echo "destination inode did not change" >&2; exit 1; }
[[ $("$test_root/success/gt" version --verbose) == "new-version" ]]
assert_no_staging_files "$test_root/success"

mkdir -p "$test_root/failure"
write_fixture "$test_root/failure/source" "invalid-version" 23
write_fixture "$test_root/failure/gt" "preserved-version"
old_inode=$(inode_of "$test_root/failure/gt")
if "$installer" "$test_root/failure/source" "$test_root/failure/gt" >/dev/null 2>&1; then
  echo "installer accepted a failing staged executable" >&2
  exit 1
fi
[[ $(inode_of "$test_root/failure/gt") == "$old_inode" ]]
[[ $("$test_root/failure/gt" version --verbose) == "preserved-version" ]]
assert_no_staging_files "$test_root/failure"

mkdir -p "$test_root/same-inode"
write_fixture "$test_root/same-inode/gt" "same-inode"
ln "$test_root/same-inode/gt" "$test_root/same-inode/source"
if "$installer" "$test_root/same-inode/source" "$test_root/same-inode/gt" >/dev/null 2>&1; then
  echo "installer accepted source and destination on the same inode" >&2
  exit 1
fi
assert_no_staging_files "$test_root/same-inode"

if [[ $(uname -s) == "Darwin" ]]; then
  mkdir -p "$test_root/macho/source" "$test_root/macho/destination"
  printf 'package main\nimport ("fmt"; "os")\nfunc main() { if len(os.Args) > 1 && os.Args[1] == "version" { fmt.Println("test-version"); return }; os.Exit(2) }\n' >"$test_root/macho/source/main.go"
  (cd "$test_root/macho/source" && go build -o gt main.go)
  "$installer" "$test_root/macho/source/gt" "$test_root/macho/destination/gt"
  codesign --verify --strict --verbose=2 "$test_root/macho/destination/gt"
  [[ $("$test_root/macho/destination/gt" version --verbose) == "test-version" ]]
  assert_no_staging_files "$test_root/macho/destination"
fi

echo "install-gt-binary tests passed"


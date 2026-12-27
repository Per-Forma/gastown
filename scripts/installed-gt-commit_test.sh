#!/usr/bin/env bash

set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
reader="$repo_root/scripts/installed-gt-commit.sh"
test_root=$(mktemp -d "${TMPDIR:-/tmp}/gt-commit-reader-test.XXXXXX")

cleanup() {
  rm -rf -- "$test_root"
}
trap cleanup EXIT

mkdir -p "$test_root/bin"
printf 'fixture\n' >"$test_root/gt"

write_fake_go() {
  local metadata=$1
  printf '#!/usr/bin/env bash\nprintf "%%s\\n" %q\n' "$metadata" >"$test_root/bin/go"
  chmod 0755 "$test_root/bin/go"
}

write_fake_go $'fixture: go1.26\n\tbuild\tvcs.revision=0123456789abcdef\n\tbuild\t-ldflags="-X github.com/steveyegge/gastown/internal/cmd.Commit=deadbeef"'
[[ $(PATH="$test_root/bin:$PATH" "$reader" "$test_root/gt") == "0123456789abcdef" ]]

write_fake_go $'fixture: go1.26\n\tbuild\t-ldflags="-s -w -X github.com/steveyegge/gastown/internal/cmd.Commit=deadbeef -X github.com/steveyegge/gastown/internal/cmd.BuiltProperly=1"'
[[ $(PATH="$test_root/bin:$PATH" "$reader" "$test_root/gt") == "deadbeef" ]]

write_fake_go $'fixture: go1.26\n\tbuild\tGOOS=darwin'
[[ -z $(PATH="$test_root/bin:$PATH" "$reader" "$test_root/gt") ]]

echo "installed GT commit reader tests passed"


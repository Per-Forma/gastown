#!/usr/bin/env bash

set -euo pipefail

repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
files=(
  "$repo_root/AGENTS.md"
  "$repo_root/README.md"
  "$repo_root/RELEASING.md"
  "$repo_root/docs/INSTALLING.md"
  "$repo_root/docs/design/architecture.md"
  "$repo_root/internal/formula/formulas/gastown-release.formula.toml"
  "$repo_root/plugins/rebuild-gt/plugin.md"
)

forbidden='go build -o .*([.]local/bin/gt|GOPATH.*/bin/gt)|cp .*([.]local/bin/gt|GOPATH.*/bin/gt)|codesign .*([.]local/bin/gt|GOPATH.*/bin/gt)'
if rg -n "$forbidden" "${files[@]}"; then
  echo "canonical instructions contain an unsafe GT installation command" >&2
  exit 1
fi

rg -q 'make safe-install' "$repo_root/internal/formula/formulas/gastown-release.formula.toml"
rg -q 'Never overwrite an installed GT executable in place' "$repo_root/AGENTS.md"
rg -q 'COMMIT_READER.*INSTALL_DIR' "$repo_root/Makefile"
if rg -q 'INSTALL_DIR.*BINARY.*version --verbose' "$repo_root/Makefile"; then
  echo "forward-only check still executes the installed binary" >&2
  exit 1
fi

echo "GT installation instruction tests passed"

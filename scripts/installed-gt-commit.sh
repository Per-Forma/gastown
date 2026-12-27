#!/usr/bin/env bash

set -euo pipefail

if [[ $# -ne 1 ]]; then
  echo "Usage: $0 GT_BINARY" >&2
  exit 2
fi

metadata=$(go version -m "$1" 2>/dev/null || true)

commit=$(printf '%s\n' "$metadata" | awk '$1 == "build" && $2 ~ /^vcs.revision=/ { sub(/^vcs.revision=/, "", $2); print $2; exit }')
if [[ -z "$commit" ]]; then
  commit=$(printf '%s\n' "$metadata" | sed -nE 's/.*github\.com\/steveyegge\/gastown\/internal\/cmd\.Commit=([0-9a-f]+).*/\1/p' | head -1)
fi

printf '%s\n' "$commit"


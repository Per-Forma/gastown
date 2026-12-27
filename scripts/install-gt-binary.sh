#!/usr/bin/env bash

set -euo pipefail

usage() {
  echo "Usage: $0 SOURCE DESTINATION" >&2
}

die() {
  echo "install-gt-binary: $*" >&2
  exit 1
}

inode_of() {
  local path=$1
  stat -f '%i' "$path" 2>/dev/null || stat -c '%i' "$path"
}

if [[ $# -ne 2 ]]; then
  usage
  exit 2
fi

source_path=$1
destination_path=$2
destination_dir=$(dirname "$destination_path")
destination_name=$(basename "$destination_path")
staged_path=""

cleanup() {
  if [[ -n "$staged_path" && -e "$staged_path" ]]; then
    rm -f -- "$staged_path"
  fi
}
trap cleanup EXIT HUP INT TERM

[[ -f "$source_path" ]] || die "source is not a regular file: $source_path"
[[ -x "$source_path" ]] || die "source is not executable: $source_path"
[[ -d "$destination_dir" ]] || die "destination directory does not exist: $destination_dir"

if [[ -e "$destination_path" && "$source_path" -ef "$destination_path" ]]; then
  die "source and destination are the same inode; refusing in-place replacement"
fi

old_inode=""
if [[ -e "$destination_path" ]]; then
  old_inode=$(inode_of "$destination_path")
fi

staged_path=$(mktemp "$destination_dir/.${destination_name}.install.XXXXXX")
cp -- "$source_path" "$staged_path"
chmod 0755 "$staged_path"

cmp -s -- "$source_path" "$staged_path" || die "staged bytes differ from source"
[[ -x "$staged_path" ]] || die "staged binary is not executable"

if [[ $(uname -s) == "Darwin" ]] && file "$staged_path" | grep -q 'Mach-O'; then
  codesign --verify --strict --verbose=2 "$staged_path"
fi

"$staged_path" version --verbose >/dev/null

staged_inode=$(inode_of "$staged_path")
if [[ -n "$old_inode" && "$staged_inode" == "$old_inode" ]]; then
  die "staged binary reused the destination inode"
fi

mv -f -- "$staged_path" "$destination_path"
staged_path=""

new_inode=$(inode_of "$destination_path")
[[ "$new_inode" == "$staged_inode" ]] || die "atomic replacement did not preserve the staged inode"
if [[ -n "$old_inode" && "$new_inode" == "$old_inode" ]]; then
  die "destination inode did not change"
fi


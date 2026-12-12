#!/usr/bin/env bash
# Validate the files that are allowed to cross into the release workflow job.
set -Eeuo pipefail

usage() {
  printf 'Usage: bash %s <artifact-root>\n' "${0##*/}" >&2
  exit 2
}

fail() {
  printf 'ERROR: %s\n' "$*" >&2
  exit 1
}

(($# == 1)) || usage
root=$1

[[ -d "$root" && ! -L "$root" ]] || fail "artifact root must be a real directory: $root"
for dir in "$root/dist" "$root/build"; do
  [[ -d "$dir" && ! -L "$dir" ]] || fail "artifact directory must be a real directory: $dir"
done

summary="$root/build/release-summary.md"
[[ -f "$summary" && ! -L "$summary" && -s "$summary" ]] || fail "release summary must be a non-empty regular file: $summary"
summary_links=$(stat -c '%h' -- "$summary") || fail "unable to inspect release summary: $summary"
[[ "$summary_links" == 1 ]] || fail "release summary must not have hard links: $summary"

# Inspect every direct entry (including dotfiles). Requiring a flat directory
# of ordinary, single-link .dat files prevents artifact tools from following
# a converter-created symlink or carrying an unexpected path into the release.
shopt -s nullglob dotglob
entries=("$root/dist"/*)
((${#entries[@]} > 0)) || fail "no release .dat assets found in $root/dist"

for asset in "${entries[@]}"; do
  [[ "${asset##*/}" == *.dat ]] || fail "unexpected entry in release asset directory: $asset"
  [[ -f "$asset" && ! -L "$asset" && -s "$asset" ]] || fail "release asset must be a non-empty regular file: $asset"
  asset_links=$(stat -c '%h' -- "$asset") || fail "unable to inspect release asset: $asset"
  [[ "$asset_links" == 1 ]] || fail "release asset must not have hard links: $asset"
done

printf 'OK: verified release summary and %d regular .dat asset(s) under %s\n' "${#entries[@]}" "$root"

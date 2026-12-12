#!/usr/bin/env bash
# Regression tests for the shared verifier and the workflow's trusted inline
# pre-upload check. The inline block is extracted from the workflow itself so
# the test exercises the exact code that runs after the downloaded converter.
set -Eeuo pipefail

(($# == 0)) || {
  printf 'Usage: bash %s\n' "${0##*/}" >&2
  exit 2
}

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
verifier="$root/scripts/verify-release-assets.sh"
workflow="$root/.github/workflows/build.yml"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
inline_verifier="$work/inline-verifier.sh"

awk '
  /^      - name: Verify files before artifact upload$/ { found=1; next }
  found && /^      - name:/ { exit }
  found && /^        run: \|$/ { in_run=1; next }
  found && in_run {
    sub(/^          /, "")
    print
  }
' "$workflow" >"$inline_verifier"
[[ -s "$inline_verifier" ]] || {
  printf 'FAIL: unable to extract the workflow inline release-asset check\n' >&2
  exit 1
}
grep -Fq 'set -Eeuo pipefail' "$inline_verifier" || {
  printf 'FAIL: extracted workflow check is missing strict shell mode\n' >&2
  exit 1
}

case_count=0

new_fixture() {
  case_count=$((case_count + 1))
  fixture="$work/fixture-$case_count"
  mkdir -p "$fixture/dist" "$fixture/build"
  printf 'release notes\n' >"$fixture/build/release-summary.md"
  printf 'ruleset bytes\n' >"$fixture/dist/adblock.dat"
}

run_both() {
  local expected="$1" message="$2" output
  if [[ "$expected" == success ]]; then
    if ! output=$(bash "$verifier" "$fixture" 2>&1); then
      printf 'FAIL: shared verifier rejected valid fixture %s:\n%s\n' "$fixture" "$output" >&2
      exit 1
    fi
    if ! output=$(cd "$fixture" && bash "$inline_verifier" 2>&1); then
      printf 'FAIL: workflow verifier rejected valid fixture %s:\n%s\n' "$fixture" "$output" >&2
      exit 1
    fi
  else
    if output=$(bash "$verifier" "$fixture" 2>&1); then
      printf 'FAIL: shared verifier accepted invalid fixture %s\n' "$fixture" >&2
      exit 1
    fi
    [[ "$output" == *"$message"* ]] || {
      printf 'FAIL: shared verifier did not report %q for %s:\n%s\n' "$message" "$fixture" "$output" >&2
      exit 1
    }
    if output=$(cd "$fixture" && bash "$inline_verifier" 2>&1); then
      printf 'FAIL: workflow verifier accepted invalid fixture %s\n' "$fixture" >&2
      exit 1
    fi
    [[ "$output" == *"$message"* ]] || {
      printf 'FAIL: workflow verifier did not report %q for %s:\n%s\n' "$message" "$fixture" "$output" >&2
      exit 1
    }
  fi
}

run_shared_failure() {
  local expected="$1" output
  if output=$(bash "$verifier" "$fixture" 2>&1); then
    printf 'FAIL: shared verifier accepted invalid fixture %s (expected %s)\n' "$fixture" "$expected" >&2
    exit 1
  fi
  [[ "$output" == *"$expected"* ]] || {
    printf 'FAIL: shared verifier did not report %q for %s:\n%s\n' "$expected" "$fixture" "$output" >&2
    exit 1
  }
}

new_fixture
run_both success 'valid artifacts'

new_fixture
printf 'second ruleset\n' >"$fixture/dist/another.dat"
run_both success 'multiple valid assets'

new_fixture
rm "$fixture/dist/adblock.dat"
run_both failure 'no release .dat assets found'

new_fixture
rm "$fixture/build/release-summary.md"
run_both failure 'release summary must be a non-empty regular file'

new_fixture
: >"$fixture/build/release-summary.md"
run_both failure 'release summary must be a non-empty regular file'

new_fixture
: >"$fixture/dist/adblock.dat"
run_both failure 'release asset must be a non-empty regular file'

new_fixture
printf 'unexpected\n' >"$fixture/dist/extra.txt"
run_both failure 'unexpected entry in release asset directory'

new_fixture
mkdir "$fixture/dist/subdirectory"
run_both failure 'unexpected entry in release asset directory'

new_fixture
external="$work/external-summary"
printf 'external summary data\n' >"$external"
rm "$fixture/build/release-summary.md"
ln -s "$external" "$fixture/build/release-summary.md"
run_both failure 'release summary must be a non-empty regular file'
[[ "$(cat "$external")" == 'external summary data' ]]

new_fixture
external="$work/external-summary-hardlink"
printf 'external summary data\n' >"$external"
rm "$fixture/build/release-summary.md"
if ln "$external" "$fixture/build/release-summary.md" 2>/dev/null; then
  run_shared_failure 'release summary must not have hard links'
  (cd "$fixture" && bash "$inline_verifier" >/dev/null 2>&1) && {
    printf 'FAIL: workflow verifier accepted a hard-linked summary\n' >&2
    exit 1
  }
  [[ "$(cat "$external")" == 'external summary data' ]]
else
  printf 'SKIP: hard-link summary fixture is unsupported\n'
fi

new_fixture
external="$work/external-asset"
printf 'external asset data\n' >"$external"
rm "$fixture/dist/adblock.dat"
ln -s "$external" "$fixture/dist/adblock.dat"
run_both failure 'release asset must be a non-empty regular file'
[[ "$(cat "$external")" == 'external asset data' ]]

new_fixture
external="$work/external-asset-hardlink"
printf 'external asset data\n' >"$external"
rm "$fixture/dist/adblock.dat"
if ln "$external" "$fixture/dist/adblock.dat" 2>/dev/null; then
  run_shared_failure 'release asset must not have hard links'
  (cd "$fixture" && bash "$inline_verifier" >/dev/null 2>&1) && {
    printf 'FAIL: workflow verifier accepted a hard-linked asset\n' >&2
    exit 1
  }
  [[ "$(cat "$external")" == 'external asset data' ]]
else
  printf 'SKIP: hard-link asset fixture is unsupported\n'
fi

new_fixture
external="$work/external-dist"
mkdir -p "$external"
printf 'external ruleset\n' >"$external/adblock.dat"
rm -rf "$fixture/dist"
ln -s "$external" "$fixture/dist"
run_shared_failure 'artifact directory must be a real directory'
(cd "$fixture" && bash "$inline_verifier" >/dev/null 2>&1) && {
  printf 'FAIL: workflow verifier accepted a symlinked dist directory\n' >&2
  exit 1
}

new_fixture
external="$work/external-build"
mkdir -p "$external"
printf 'external notes\n' >"$external/release-summary.md"
rm -rf "$fixture/build"
ln -s "$external" "$fixture/build"
run_shared_failure 'artifact directory must be a real directory'
(cd "$fixture" && bash "$inline_verifier" >/dev/null 2>&1) && {
  printf 'FAIL: workflow verifier accepted a symlinked build directory\n' >&2
  exit 1
}

new_fixture
alias="$work/root-alias"
ln -s "$fixture" "$alias"
if output=$(bash "$verifier" "$alias" 2>&1); then
  printf 'FAIL: shared verifier accepted symlinked artifact root\n' >&2
  exit 1
fi
[[ "$output" == *'artifact root must be a real directory'* ]] || {
  printf 'FAIL: wrong symlinked-root error:\n%s\n' "$output" >&2
  exit 1
}

printf 'OK: release asset verification regression tests passed (%d cases; shared and workflow checks exercised)\n' "$case_count"

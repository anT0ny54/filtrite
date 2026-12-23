#!/usr/bin/env bash
# Regression tests for build.sh checks that must complete before cleanup.
set -Eeuo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
fakebin="$work/bin"
real_go="$(type -P go)"
mkdir -p "$fakebin"
cat >"$fakebin/go" <<'GO'
#!/usr/bin/env bash
if [[ "${1:-}" == env && "${2:-}" == GOVERSION ]]; then
  printf '%s\n' "${FAKE_GO_VERSION:-go1.27.5}"
  exit 0
fi
if [[ "${1:-}" == mod && "${2:-}" == edit && "${3:-}" == -json ]]; then
  exec env GOTOOLCHAIN=local "$REAL_GO" "$@"
fi
if [[ "${1:-}" == build ]]; then
  printf 'GO_BUILD_GOTOOLCHAIN=%s\n' "${GOTOOLCHAIN:-unset}" | tee -a "${GO_BUILD_LOG:-/dev/null}" >&2
  if [[ "${GOTOOLCHAIN:-}" == local ]]; then
    exit 91
  fi
  exit 92
fi
printf 'unexpected go invocation during rejected preflight: %s\n' "$*" >&2
exit 90
GO
chmod +x "$fakebin/go"

case_count=0

new_fixture() {
  local name="$1"
  case_count=$((case_count + 1))
  repo="$work/$name"
  mkdir -p "$repo/lists" "$repo/filters" "$repo/dist" "$repo/build/work" "$repo/build/source-cache"
  cp "$root/build.sh" "$repo/build.sh"
  cp "$root/go.mod" "$repo/go.mod"
  printf 'https://example.com/list.txt\n' >"$repo/lists/adblock.txt"
  printf '! custom rules\n' >"$repo/custom-rules.txt"
  printf 'keep filters\n' >"$repo/filters/sentinel.txt"
  printf 'keep dist\n' >"$repo/dist/sentinel.txt"
  printf 'keep work\n' >"$repo/build/work/sentinel.txt"
  printf 'keep cache\n' >"$repo/build/source-cache/sentinel.txt"
}

run_expect_failure() {
  local expected="$1"
  shift
  local log="$work/build.log"
  if (cd "$repo" && env PATH="$fakebin:$PATH" REAL_GO="$real_go" FAKE_GO_VERSION="${FAKE_GO_VERSION:-go1.27.5}" "$@" bash ./build.sh) >"$log" 2>&1; then
    echo "FAIL: build.sh unexpectedly succeeded (expected: $expected)" >&2
    cat "$log" >&2
    exit 1
  fi
  if ! grep -Fq "$expected" "$log"; then
    printf 'FAIL: build.sh did not report %q\n' "$expected" >&2
    cat "$log" >&2
    exit 1
  fi
}

assert_generated_sentinels_preserved() {
  for path in \
    filters/sentinel.txt \
    dist/sentinel.txt \
    build/work/sentinel.txt \
    build/source-cache/sentinel.txt; do
    [[ -f "$repo/$path" ]] || {
      printf 'FAIL: preflight removed %s\n' "$path" >&2
      exit 1
    }
  done
}

# A custom-rules symlink into a directory removed by build.sh must be rejected
# while its target and all old generated artifacts are still present.
new_fixture custom-under-work
printf '||custom.example^\n' >"$repo/build/work/custom-rules.txt"
rm "$repo/custom-rules.txt"
ln -s build/work/custom-rules.txt "$repo/custom-rules.txt"
run_expect_failure 'custom rules resolves inside a directory cleared by build.sh'
assert_generated_sentinels_preserved
[[ -f "$repo/build/work/custom-rules.txt" ]]

# The same guard applies to source-manifest symlinks into the shared cache.
new_fixture manifest-under-cache
mv "$repo/lists/adblock.txt" "$repo/build/source-cache/manifest.txt"
ln -s ../build/source-cache/manifest.txt "$repo/lists/adblock.txt"
run_expect_failure 'source manifest resolves inside a directory cleared by build.sh'
assert_generated_sentinels_preserved
[[ -f "$repo/build/source-cache/manifest.txt" ]]

# A symlinked release summary must never truncate the source manifest.
new_fixture summary-symlink
ln -s ../lists/adblock.txt "$repo/build/release-summary.md"
run_expect_failure 'managed build file must not be a symlink: build/release-summary.md'
assert_generated_sentinels_preserved
[[ "$(cat "$repo/lists/adblock.txt")" == 'https://example.com/list.txt' ]]

# Hard links to overwritten build files are also rejected before truncation.
new_fixture summary-hardlink
ln "$repo/lists/adblock.txt" "$repo/build/release-summary.md"
run_expect_failure 'source manifest is hard-linked to a file overwritten by build.sh'
assert_generated_sentinels_preserved
[[ "$(cat "$repo/lists/adblock.txt")" == 'https://example.com/list.txt' ]]

# A symlinked build root would make rm -rf build/work operate outside the repo.
new_fixture build-root-symlink
external="$work/external-build"
mkdir -p "$external/work"
printf 'keep external work\n' >"$external/work/sentinel.txt"
rm -rf "$repo/build"
ln -s "$external" "$repo/build"
run_expect_failure 'managed build directory must not be a symlink: build'
[[ -f "$external/work/sentinel.txt" ]]

# A managed output hard-linked to an unrelated file would corrupt that file.
new_fixture summary-hardlink-external
printf 'preserve this external file\n' >"$work/external-summary-data"
ln "$work/external-summary-data" "$repo/build/release-summary.md"
run_expect_failure 'managed build file has multiple hard links: build/release-summary.md'
assert_generated_sentinels_preserved
[[ "$(cat "$work/external-summary-data")" == 'preserve this external file' ]]

# A converter symlink to another managed output would be truncated by the build.
new_fixture converter-alias-summary
printf 'summary content\n' >"$repo/build/release-summary.md"
chmod +x "$repo/build/release-summary.md"
mkdir -p "$repo/deps"
ln -s ../build/release-summary.md "$repo/deps/ruleset_converter"
run_expect_failure 'managed build files resolve to the same path'
assert_generated_sentinels_preserved
[[ -s "$repo/build/release-summary.md" ]]

# A converter hard-linked to external data is unsafe when it needs refresh.
new_fixture converter-hardlink-external
mkdir -p "$repo/deps"
printf 'external converter data\n' >"$work/external-converter-data"
ln "$work/external-converter-data" "$repo/deps/ruleset_converter"
run_expect_failure 'cached converter has multiple hard links and cannot be safely refreshed'
assert_generated_sentinels_preserved
[[ "$(cat "$work/external-converter-data")" == 'external converter data' ]]

# A deps symlink into a generated directory would erase the converter cache.
new_fixture deps-under-filters
rm -rf "$repo/deps"
ln -s filters "$repo/deps"
printf 'converter\n' >"$repo/filters/ruleset_converter"
chmod +x "$repo/filters/ruleset_converter"
run_expect_failure 'deps resolves inside a directory cleared by build.sh'
assert_generated_sentinels_preserved
[[ -x "$repo/filters/ruleset_converter" ]]

# A cached converter symlink must not target a directory cleared by the build.
new_fixture converter-under-filters
mkdir -p "$repo/deps"
printf 'converter\n' >"$repo/filters/ruleset_converter"
chmod +x "$repo/filters/ruleset_converter"
ln -s ../filters/ruleset_converter "$repo/deps/ruleset_converter"
run_expect_failure 'cached converter resolves inside a directory cleared by build.sh'
assert_generated_sentinels_preserved
[[ -x "$repo/filters/ruleset_converter" ]]

# Reject malformed HTTPS URLs before downloading or deleting prior outputs.
new_fixture bad-converter-url
run_expect_failure 'CONVERTER_URL must be HTTPS with a valid host' env CONVERTER_URL=https:///download.zip
assert_generated_sentinels_preserved

new_fixture converter-url-empty-host
run_expect_failure 'CONVERTER_URL must be HTTPS with a valid host' env CONVERTER_URL=https://:443/download.zip
assert_generated_sentinels_preserved

new_fixture converter-url-invalid-port
run_expect_failure 'CONVERTER_URL port must be between 1 and 65535' env CONVERTER_URL=https://example.com:65536/download.zip
assert_generated_sentinels_preserved

# Malformed percent escapes anywhere in the URL must fail before cleanup.
new_fixture converter-url-malformed-percent-escape
run_expect_failure 'CONVERTER_URL contains a malformed percent escape' env CONVERTER_URL=https://example.com/%zz
assert_generated_sentinels_preserved

new_fixture converter-url-incomplete-percent-escape
run_expect_failure 'CONVERTER_URL contains a malformed percent escape' env CONVERTER_URL=https://example.com/download%
assert_generated_sentinels_preserved

new_fixture converter-url-one-digit-percent-escape
run_expect_failure 'CONVERTER_URL contains a malformed percent escape' env CONVERTER_URL=https://example.com/%A
assert_generated_sentinels_preserved

new_fixture converter-url-non-hex-percent-escape
run_expect_failure 'CONVERTER_URL contains a malformed percent escape' env CONVERTER_URL=https://example.com/%0G
assert_generated_sentinels_preserved

# Correctly encoded path bytes are valid and must reach later URL checks.
new_fixture converter-url-valid-percent-escape
run_expect_failure 'CONVERTER_URL port must be between 1 and 65535' env CONVERTER_URL=https://example.com:65536/a%2Fb.zip
assert_generated_sentinels_preserved

# Malformed DNS names (empty labels, labels with bad boundaries) must fail
# preflight, before cleanup, instead of surfacing later inside curl.
new_fixture converter-url-malformed-host
run_expect_failure 'CONVERTER_URL must be HTTPS with a valid host' env CONVERTER_URL=https://bad..host.example/download.zip
assert_generated_sentinels_preserved

new_fixture converter-url-bad-label-boundary
run_expect_failure 'CONVERTER_URL must be HTTPS with a valid host' env CONVERTER_URL=https://-bad.example.com/download.zip
assert_generated_sentinels_preserved

# Bracketed hosts must be syntactically valid IPv6 literals, not merely strings
# made from hexadecimal characters, colons, and dots.
new_fixture converter-url-invalid-ipv6-groups
run_expect_failure 'CONVERTER_URL must be HTTPS with a valid host' env 'CONVERTER_URL=https://[::::]/download.zip'
assert_generated_sentinels_preserved

new_fixture converter-url-multiple-ipv6-compression
run_expect_failure 'CONVERTER_URL must be HTTPS with a valid host' env 'CONVERTER_URL=https://[1::2::3]/download.zip'
assert_generated_sentinels_preserved

new_fixture converter-url-invalid-ipv4-tail
run_expect_failure 'CONVERTER_URL must be HTTPS with a valid host' env 'CONVERTER_URL=https://[::ffff:192.0.2.256]/download.zip'
assert_generated_sentinels_preserved

new_fixture converter-url-ipv4-tail-trailing-dot
run_expect_failure 'CONVERTER_URL must be HTTPS with a valid host' env 'CONVERTER_URL=https://[::ffff:192.0.2.1.]/download.zip'
assert_generated_sentinels_preserved

# A numeric dotted host is interpreted as an IPv4 literal, not a DNS name;
# malformed octets must fail before cleanup while a valid address reaches
# the subsequent port check.
new_fixture converter-url-invalid-ipv4
run_expect_failure 'CONVERTER_URL must be HTTPS with a valid host' env 'CONVERTER_URL=https://999.999.999.999/download.zip'
assert_generated_sentinels_preserved

new_fixture converter-url-ipv4-valid
run_expect_failure 'CONVERTER_URL port must be between 1 and 65535' env 'CONVERTER_URL=https://192.0.2.1:65536/download.zip'
assert_generated_sentinels_preserved

# Four 63-character labels exceed the DNS maximum total hostname length.
long_label="$(printf '%063s' '' | tr ' ' a)"
long_host="$long_label.$long_label.$long_label.$long_label"
new_fixture converter-url-host-too-long
run_expect_failure 'CONVERTER_URL must be HTTPS with a valid host' env "CONVERTER_URL=https://$long_host/download.zip"
assert_generated_sentinels_preserved

# A valid IPv6 literal is accepted by host parsing; this later port error proves
# the literal itself passed validation without starting a network request.
new_fixture converter-url-ipv6-valid-host
run_expect_failure 'CONVERTER_URL port must be between 1 and 65535' env 'CONVERTER_URL=https://[2001:db8::1]:65536/download.zip'
assert_generated_sentinels_preserved

new_fixture converter-url-ipv6-ipv4-tail-valid
run_expect_failure 'CONVERTER_URL port must be between 1 and 65535' env 'CONVERTER_URL=https://[::ffff:192.0.2.1]:65536/download.zip'
assert_generated_sentinels_preserved

# The DNS maximum is inclusive: 253 characters pass host validation.
label_61="$(printf '%061s' '' | tr ' ' b)"
max_host="$long_label.$long_label.$long_label.$label_61"
new_fixture converter-url-host-at-limit
run_expect_failure 'CONVERTER_URL port must be between 1 and 65535' env "CONVERTER_URL=https://$max_host:65536/download.zip"
assert_generated_sentinels_preserved

# A prerelease or decorated GOVERSION string is not a stable toolchain.
new_fixture go-prerelease
FAKE_GO_VERSION=go1.27.5rc1 run_expect_failure 'unrecognized Go toolchain version'
assert_generated_sentinels_preserved

# The required toolchain is read from go.mod, not duplicated in build.sh.
new_fixture go-version-requirement-from-mod
sed -i 's/^go 1\.27\.5$/go 1.27.6/' "$repo/go.mod"
FAKE_GO_VERSION=go1.27.5 run_expect_failure 'Go 1.27.6 or newer is required'
assert_generated_sentinels_preserved

new_fixture go-version-toolchain-directive
printf 'toolchain go1.27.6\n' >>"$repo/go.mod"
FAKE_GO_VERSION=go1.27.5 run_expect_failure 'Go 1.27.6 or newer is required'
assert_generated_sentinels_preserved

new_fixture go-toolchain-older-than-go-directive
printf 'toolchain go1.27.4\n' >>"$repo/go.mod"
run_expect_failure 'must not be older than its go directive'
assert_generated_sentinels_preserved

new_fixture go-toolchain-missing-prefix
printf 'toolchain 1.27.6\n' >>"$repo/go.mod"
run_expect_failure 'invalid Go toolchain directive in go.mod'
assert_generated_sentinels_preserved

# The Go toolchain directive's special `default` value is valid and disables
# automatic toolchain switching; the go directive remains the minimum version.
new_fixture go-toolchain-default
printf 'toolchain default\n' >>"$repo/go.mod"
run_expect_failure 'CONVERTER_URL must be a non-empty HTTPS URL' \
  env CONVERTER_URL=http://example.com/converter.zip
assert_generated_sentinels_preserved

# A caller-supplied GOTOOLCHAIN selector must not trigger a toolchain download
# after the generated directories have been cleared. Later Go builds stay on
# the exact local toolchain that passed preflight.
new_fixture go-build-forces-local-toolchain
mkdir -p "$repo/deps"
printf 'cached converter placeholder\n' >"$repo/deps/ruleset_converter"
chmod +x "$repo/deps/ruleset_converter"
go_build_log="$work/go-build-toolchain.log"
: >"$go_build_log"
run_expect_failure 'GO_BUILD_GOTOOLCHAIN=local' \
  env GOTOOLCHAIN=go1.99.0+auto GO_BUILD_LOG="$go_build_log"
[[ "$(wc -l <"$go_build_log")" -eq 2 ]] || {
  printf 'FAIL: expected both helper builds to use local GOTOOLCHAIN, got:\n' >&2
  cat "$go_build_log" >&2
  exit 1
}

new_fixture go-toolchain-short-version
printf 'toolchain go1.27\n' >>"$repo/go.mod"
run_expect_failure 'invalid Go toolchain directive in go.mod'
assert_generated_sentinels_preserved

new_fixture go-mod-duplicate-go-directives
printf 'go 1.27.6\n' >>"$repo/go.mod"
run_expect_failure 'unable to read the Go version directive from go.mod'
assert_generated_sentinels_preserved

new_fixture go-mod-duplicate-toolchain-directives
printf 'toolchain go1.27.6\ntoolchain go1.27.7\n' >>"$repo/go.mod"
run_expect_failure 'unable to read the Go version directive from go.mod'
assert_generated_sentinels_preserved

new_fixture go-mod-go-directive-extra-token
printf 'go 1.27.5 unexpected\n' >"$repo/go.mod"
run_expect_failure 'unable to read the Go version directive from go.mod'
assert_generated_sentinels_preserved

new_fixture go-mod-toolchain-directive-extra-token
printf 'toolchain go1.27.6 unexpected\n' >>"$repo/go.mod"
run_expect_failure 'unable to read the Go version directive from go.mod'
assert_generated_sentinels_preserved

new_fixture go-mod-inline-comments
sed -i 's/^go 1\.27\.5$/go 1.27.5 \/\/ minimum Go version/' "$repo/go.mod"
printf 'toolchain go1.27.6 // minimum toolchain\n' >>"$repo/go.mod"
FAKE_GO_VERSION=go1.27.5 run_expect_failure 'Go 1.27.6 or newer is required'
assert_generated_sentinels_preserved

# Version components are compared as decimal strings, not signed Bash
# integers, so unusually large values cannot overflow into a lower version.
new_fixture go-mod-huge-minimum-version
sed -i 's/^go 1\.27\.5$/go 1.999999999999999999999999.5/' "$repo/go.mod"
run_expect_failure 'Go 1.999999999999999999999999.5 or newer is required'
assert_generated_sentinels_preserved

new_fixture go-mod-huge-toolchain-version
printf 'toolchain go1.999999999999999999999999.5\n' >>"$repo/go.mod"
run_expect_failure 'Go 1.999999999999999999999999.5 or newer is required'
assert_generated_sentinels_preserved

new_fixture go-huge-installed-version
FAKE_GO_VERSION=go1.999999999999999999999999.5 \
  run_expect_failure 'CONVERTER_URL must be a non-empty HTTPS URL' \
  env CONVERTER_URL=http://example.com/converter.zip
assert_generated_sentinels_preserved

new_fixture go-mod-missing-go-directive
printf 'module test\n\ntoolchain go1.27.5\n' >"$repo/go.mod"
run_expect_failure 'unable to read the Go version directive from go.mod'
assert_generated_sentinels_preserved

# Validate the complete module grammar before cleanup, including directives
# that are unrelated to the version check above.
new_fixture go-mod-malformed-require-directive
cat >>"$repo/go.mod" <<'MOD'

require (
  example.com/invalid v1.2.3 unexpected-token
)
MOD
run_expect_failure 'go.mod contains invalid module syntax'
assert_generated_sentinels_preserved

# Invalid user configuration is caught before removing prior output as well.
new_fixture bad-checksum
run_expect_failure 'CONVERTER_SHA256 must contain exactly 64 hexadecimal characters' env CONVERTER_SHA256=invalid
assert_generated_sentinels_preserved

# A checksum pin must force the download/preflight path even when a valid
# cached converter exists; an invalid pin must not be silently ignored.
new_fixture bad-checksum-with-cached-converter
mkdir -p "$repo/deps"
printf 'cached converter placeholder\n' >"$repo/deps/ruleset_converter"
chmod +x "$repo/deps/ruleset_converter"
run_expect_failure 'CONVERTER_SHA256 must contain exactly 64 hexadecimal characters' env CONVERTER_SHA256=invalid
assert_generated_sentinels_preserved

# A valid pin also forces refresh of an otherwise-valid cache and therefore
# validates the download URL before removing previous build outputs.
new_fixture pinned-cache-invalid-url
mkdir -p "$repo/deps"
printf 'cached converter placeholder\n' >"$repo/deps/ruleset_converter"
chmod +x "$repo/deps/ruleset_converter"
run_expect_failure 'CONVERTER_URL must be a non-empty HTTPS URL' \
  env CONVERTER_SHA256=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa CONVERTER_URL=http://example.com/converter.zip
assert_generated_sentinels_preserved

# Replacing a converter cache entry must not truncate an external hard link.
new_fixture pinned-cache-hardlink
mkdir -p "$repo/deps"
printf 'external converter data\n' >"$work/pinned-external-converter"
ln "$work/pinned-external-converter" "$repo/deps/ruleset_converter"
chmod +x "$repo/deps/ruleset_converter"
run_expect_failure 'cached converter has multiple hard links and cannot be safely refreshed' \
  env CONVERTER_SHA256=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
assert_generated_sentinels_preserved
[[ "$(cat "$work/pinned-external-converter")" == 'external converter data' ]]

new_fixture bad-size-limit
run_expect_failure 'MAX_RULESET_BYTES must be a positive decimal integer' env MAX_RULESET_BYTES=0
assert_generated_sentinels_preserved

new_fixture old-go-patch
FAKE_GO_VERSION=go1.27.4 run_expect_failure 'Go 1.27.5 or newer is required'
assert_generated_sentinels_preserved

# A pinned cache refresh verifies the downloaded archive and atomically
# replaces a cached symlink without modifying its external target. Fake curl
# and unzip keep this path deterministic and fully offline.
cat >"$fakebin/curl" <<'CURL'
#!/usr/bin/env bash
out=''
while (($#)); do
  if [[ "$1" == --output ]]; then
    out="$2"
    shift 2
  else
    shift
  fi
done
[[ -n "$out" ]] || exit 2
printf 'mock archive payload' >"$out"
CURL
cat >"$fakebin/unzip" <<'UNZIP'
#!/usr/bin/env bash
case "${1:-}" in
  -Z1) printf 'nested/ruleset_converter\n' ;;
  -p) printf 'mock converter binary\n' ;;
  *) printf 'unexpected fake unzip invocation: %s\n' "$*" >&2; exit 2 ;;
esac
UNZIP
chmod +x "$fakebin/curl" "$fakebin/unzip"
archive_sha256="$(printf 'mock archive payload' | sha256sum | awk '{print $1}')"

new_fixture pinned-cache-checksum-mismatch
mkdir -p "$repo/deps"
printf 'old cached converter\n' >"$repo/deps/ruleset_converter"
chmod +x "$repo/deps/ruleset_converter"
printf 'keep release summary\n' >"$repo/build/release-summary.md"
run_expect_failure 'converter archive checksum mismatch' \
  env CONVERTER_SHA256=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa CONVERTER_URL=https://example.com/converter.zip
assert_generated_sentinels_preserved
[[ "$(cat "$repo/deps/ruleset_converter")" == 'old cached converter' ]]
[[ "$(cat "$repo/build/release-summary.md")" == 'keep release summary' ]]

# A failed network request must also leave the previous generated outputs,
# release summary, and cached converter untouched.
cp "$fakebin/curl" "$fakebin/curl-success"
cat >"$fakebin/curl" <<'CURL_FAIL'
#!/usr/bin/env bash
printf 'simulated converter download failure\n' >&2
exit 22
CURL_FAIL
chmod +x "$fakebin/curl"
new_fixture pinned-cache-download-failure
mkdir -p "$repo/deps"
printf 'old cached converter\n' >"$repo/deps/ruleset_converter"
chmod +x "$repo/deps/ruleset_converter"
printf 'keep release summary\n' >"$repo/build/release-summary.md"
run_expect_failure 'simulated converter download failure' \
  env CONVERTER_SHA256="$archive_sha256" CONVERTER_URL=https://example.com/converter.zip
assert_generated_sentinels_preserved
[[ "$(cat "$repo/deps/ruleset_converter")" == 'old cached converter' ]]
[[ "$(cat "$repo/build/release-summary.md")" == 'keep release summary' ]]
mv "$fakebin/curl-success" "$fakebin/curl"

# An archive extraction failure must happen before prior generated output is
# cleaned, and must leave the old converter cache entry untouched.
cp "$fakebin/unzip" "$fakebin/unzip-success"
cat >"$fakebin/unzip" <<'UNZIP_FAIL'
#!/usr/bin/env bash
case "${1:-}" in
  -Z1) printf 'nested/ruleset_converter\n' ;;
  -p) printf 'simulated converter extraction failure\n' >&2; exit 3 ;;
  *) exit 2 ;;
esac
UNZIP_FAIL
chmod +x "$fakebin/unzip"
new_fixture pinned-cache-extraction-failure
mkdir -p "$repo/deps"
printf 'old cached converter\n' >"$repo/deps/ruleset_converter"
chmod +x "$repo/deps/ruleset_converter"
printf 'keep release summary\n' >"$repo/build/release-summary.md"
run_expect_failure 'simulated converter extraction failure' \
  env CONVERTER_SHA256="$archive_sha256" CONVERTER_URL=https://example.com/converter.zip
assert_generated_sentinels_preserved
[[ "$(cat "$repo/deps/ruleset_converter")" == 'old cached converter' ]]
[[ "$(cat "$repo/build/release-summary.md")" == 'keep release summary' ]]
mv "$fakebin/unzip-success" "$fakebin/unzip"

# CONVERTER_SHA256 is hexadecimal and case-insensitive by contract, so an uppercase
# pin of the same archive must verify. build.sh normalizes the pin to lowercase
# before comparing, so the result no longer depends on how sha256sum treats case.
new_fixture pinned-uppercase-sha-accepted
mkdir -p "$repo/deps"
printf 'old cached converter\n' >"$repo/deps/ruleset_converter"
chmod +x "$repo/deps/ruleset_converter"
run_expect_failure 'GO_BUILD_GOTOOLCHAIN=local' \
  env CONVERTER_SHA256="${archive_sha256^^}" CONVERTER_URL=https://example.com/converter.zip
[[ "$(cat "$repo/deps/ruleset_converter")" == 'mock converter binary' ]]

new_fixture pinned-cache-symlink-replacement
mkdir -p "$repo/deps"
printf 'external cached converter target\n' >"$work/pinned-external-converter"
chmod +x "$work/pinned-external-converter"
ln -s "$work/pinned-external-converter" "$repo/deps/ruleset_converter"
run_expect_failure 'GO_BUILD_GOTOOLCHAIN=local' \
  env CONVERTER_SHA256="$archive_sha256" CONVERTER_URL=https://example.com/converter.zip
[[ -f "$repo/deps/ruleset_converter" && ! -L "$repo/deps/ruleset_converter" && -x "$repo/deps/ruleset_converter" ]]
[[ "$(stat -c '%a' -- "$repo/deps/ruleset_converter")" == '700' ]]
[[ "$(cat "$repo/deps/ruleset_converter")" == 'mock converter binary' ]]
[[ "$(cat "$work/pinned-external-converter")" == 'external cached converter target' ]]

printf 'OK: build preflight regression tests passed (%d cases)\n' "$case_count"

# ⚡ Filtrite

**Version 4.3** — see [`CHANGELOG.md`](CHANGELOG.md) for the release notes.

Filtrite builds a **legacy Chromium `subresource_filter`** network-filter list and converts it to an unindexed Chromium ruleset for browsers/builds that still use that engine.

> **Important:** modern Cromite uses a modified Adblock Plus engine for its normal ad blocker. The legacy Bromite engine is a separate, older `subresource_filter` path and is disabled by default in Cromite. This repository intentionally targets the legacy path only.

## What the build produces

The build has two stages, run once per source manifest (see "Multiple named lists" below):

1. `legacy-filter-builder` downloads a manifest's source lists, validates each line, canonicalizes supported network rules, rejects unsupported syntax, and streams accepted rules through an external sort/merge so the complete rule set is not held in RAM. A shared per-build source cache avoids downloading the same URL again for another manifest.
2. `filtrite` passes the sorted legacy-compatible list to Chromium's `ruleset_converter` with `--input_format=filter-list --output_format=unindexed-ruleset`, producing `dist/<name>.dat`.

Chromium documents this `ruleset_converter` flow for development/testing of custom legacy `subresource_filter` rulesets.

With only the default `lists/adblock.txt` present, `<name>` is `adblock`, so the build produces `filters/adblock.txt` as an intermediate text artifact and `dist/adblock.dat` as the release artifact. `dist/adblock.dat`'s path is unchanged from earlier versions of this project.

Before any cleanup, `build.sh` checks the installed Go toolchain against the `go` and optional `toolchain` directives in `go.mod`, then runs `GOTOOLCHAIN=local go mod edit -json` to validate the complete module-file syntax without triggering an automatic toolchain download. Malformed module directives therefore fail while the previous generated output is still intact. If the converter cache needs refreshing, `build.sh` downloads the archive, verifies any configured SHA-256 pin, validates and extracts the converter, and atomically installs it before cleaning generated output. A converter-archive download, checksum, or extraction failure therefore preserves the previous generated artifacts and release summary; this pre-cleanup guarantee does not apply to source-list downloads that occur later in the build. Only after these steps succeed does `build.sh` delete `filters/`, `dist/`, `build/work/`, and `build/source-cache/` and truncate `build/release-summary.md`; the compiled helper binaries in `build/` and the cached `deps/ruleset_converter` are kept (the binaries are simply rebuilt). The preflight rejects symlinked/non-directory managed output paths and prevents source manifests or custom rules from resolving into directories that will be cleared or aliasing build files that will be overwritten. The release workflow publishes the matching `dist/<name>.dat` files and no redundant root-level `filters.txt` copy. The per-list download links written to `build/release-summary.md` use `$GITHUB_REPOSITORY` (set automatically in GitHub Actions) and fall back to `anT0ny54/filtrite` for local runs, so set `GITHUB_REPOSITORY=<owner>/<repo>` when building a fork locally.

## 🧩 Legacy filter syntax policy

The generated `filters/<name>.txt` files are deliberately **not** the output of a general-purpose uBlock Origin, AdGuard, or modern Adblock Plus filter compiler. Every source rule must fit the smaller legacy syntax accepted by Chromium's `subresource_filter` rule parser. Unsupported rules are rejected rather than rewritten into an approximation.

### Accepted

- `||host^` and `||host/path...` network rules. One trailing `|` may be used as an end anchor; internal or repeated pipes are rejected.
- `@@` network exceptions using the same supported network syntax.
- Fully anchored `|http://...` and `|https://...` network rules, including `@@` exceptions. A single trailing `|` (end-of-URL anchor, e.g. `|https://example.com/ads.js|`) is accepted. A host-only anchored rule such as `|https://example.com` is rejected as `unterminated-host-rule` unless it ends with `|` (`|https://example.com|`) or carries a path or query, because without a terminator it would also match longer hosts such as `example.com.evil.example`; the URL tail may only use the conservative character set described under "Validation". A literal dollar sign in the URL tail must be percent-encoded as `%24`, because `$` is reserved as the modifier delimiter.
- Hosts-file entries using `0.0.0.0`, `127.0.0.1`, or `::1` followed by **one ASCII space and exactly one hostname**. Tabs, multiple separators, and trailing fields/comments are rejected.
- These rule modifiers, matching exactly what Chromium's legacy `rule_parser` accepts ([`rule_parser.cc`](https://chromium.googlesource.com/chromium/src/+/1d0244ea5b870edebab547606aa19d4594ce1de5/components/subresource_filter/tools/rule_parser/rule_parser.cc)):
  - `$third-party` / `$~third-party`
  - `$match-case`
  - `$domain=example.com|~excluded.example`
  - Resource-type (`ElementType`) filters — `script`, `image`, `stylesheet`, `object`, `xmlhttprequest`, `object-subrequest`, `subdocument`, `ping`, `media`, `font`, `websocket`, `other` — each optionally negated with `~` (e.g. `$script,image` or `$~image,~stylesheet`). `popup` is rejected because the legacy indexed engine strips popup element types. **A single rule must use one sign only**: Chromium's parser decides whether the unspecified types start out included or excluded based on the *first* type's sign, so mixing `script,~image` in one rule is order-dependent and is rejected rather than guessed at.
  - Whitelist-only (`ActivationType`) filters — `document`, `genericblock` — only on `@@` exception rules, never negated (e.g. `@@||example.com^$document`). CSS-related `elemhide` and `generichide` are rejected because the legacy indexed engine removes those activation bits. These activation filters can't be combined with resource-type filters in the same rule.

Hostnames are ASCII-only and canonicalized to lower case. IP literals, single-label hosts, underscores, ports, and IDN/non-ASCII hosts are rejected; URL paths retain their original case. Modifier duplicates and conflicts are rejected rather than resolved implicitly. A rule may contain only one `$` modifier delimiter; additional delimiters are rejected instead of being preserved inside the URL pattern. Domain lists are validated and canonicalized into Chromium's deterministic ordering — longest domain first, then lexicographically by bare domain string within equal-length groups (the `~` exclude marker is not part of the sort key, matching Chromium's `DomainListParser::Canonicalize`); a domain that appears twice in one `$domain=` list (as a duplicate or as an include/exclude conflict) rejects the rule. Because Chromium's parser stores first/third-party state, case sensitivity, resource type, activation type, and initiator-domain constraints as distinct rule metadata, none of these scopes are collapsed together.

### Rejected

Cosmetic selectors, scriptlets/procedural syntax, regex filters, metadata records, malformed hosts, malformed modifiers, non-ASCII/whitespace-bearing rules, and any other network syntax outside the supported subset. This includes `$` options Chromium's own rule parser marks as not implemented for this legacy engine — `$sitekey`, `$collapse`, `$donottrack` — plus deprecated element-type aliases; these are rejected the same way Chromium's parser itself would reject them, not silently dropped or approximated.

This is intentional: a rule is either safely representable in the target engine or it is rejected. Exception-prefixed hosts-file records (e.g. `@@0.0.0.0 host.example`) are rejected as unsupported exception rules rather than silently converted into block rules.

### Third-party guard

Bare domain blocks such as `||example.com^` are emitted as `||example.com^$third-party`.

This is not an arbitrary optimization. Chromium's own filter-list generation script applies the same transformation to prevent an unconditional domain rule from also matching a top-level navigation to that domain. The builder applies the guard when streaming rules into the external sorter (`ExternalSorter.Add`), and `scripts/validate.sh` enforces that generated bare `||host^` rules are never emitted without `$third-party`.

Other metadata-scoped rules are **not** removed merely because a broader host rule exists. For example, `$domain=...` and `$~third-party` can have different matching scope and therefore cannot safely be treated as redundant.

## Rejected-rule reports

Each successfully downloaded source of every list `<name>` gets a `build/work/<name>/rejected-*.txt` report (see "Multiple named lists" below). A source that failed to download has no report. Each report contains the original source line number, rejection reason, and sanitized original rule so unsupported syntax is auditable rather than silently discarded.

Comment lines starting with `!` and blank lines are skipped without being reported. Lines starting with `#` (hosts-file comments) are not treated as comments and show up as rejections. A single source line with more than 2 MiB of content (excluding its line ending) aborts the build with a scan error rather than being skipped; a line exactly at the limit is accepted.

Each report starts with a `# line<TAB>reason<TAB>rule` header. Reports are written to a temporary file in the destination directory and atomically renamed into place, so an existing hard link at the report path cannot cause an unrelated file to be truncated. Before rename, the writer requires the temporary path to remain the same regular file captured from its original descriptor; detected symlink, special-file, or unrelated hard-link substitutions are rejected and cleaned up. Permissions are changed through the original descriptor rather than by pathname. A partially generated report is still committed on a scan or sink error when it can be flushed and closed; a failure to write, flush, close, validate, or replace a report file fails the build. Rejected source text is sanitized: malformed UTF-8 is replaced, and non-printing characters (including terminal controls, bidirectional formatting, and zero-width formatting) become spaces. Report files are named `rejected-<hash>.txt` — one per successfully downloaded source URL, where `<hash>` is the first 12 hex characters of the SHA-256 of that URL (the writer and the path-collision preflight share one helper, so the two cannot disagree on the name) — plus `rejected-custom.txt` for `custom-rules.txt`, which is only written when that file exists and is non-empty.

## 🌐 Source lists

Every file matching `lists/*.txt` is an independent source manifest; the default is [`lists/adblock.txt`](lists/adblock.txt). Each manifest is a simple URL-per-line file; a UTF-8 BOM is accepted only at the very beginning, and blank lines and `#` comments are ignored.

Source URLs must be valid **HTTPS URLs without embedded credentials**, with no leading/trailing whitespace or literal `#` fragment delimiter. Explicit ports must be in the range 1–65535, and a source manifest must be a regular file rather than a pipe or directory. Fragments are not sent in HTTP requests; encode a literal hash as `%23`. Invalid entries fail the build with a line-numbered error instead of being silently skipped. Duplicate URLs are collapsed after canonicalizing the case-insensitive scheme and host. Manifest parsing checks the build context between lines, so large comment-heavy manifests also stop promptly on cancellation.

The downloader uses a **2-minute per-request timeout** and up to **4 retries** (5 attempts per source) with exponential backoff of **0.5 s, 1 s, 2 s, and 4 s** (`Retry-After` is honored and capped at 2 minutes). Each generated list gets one hardcoded **15-minute manifest-wide deadline** in `cmd/legacy-filter-builder` (not a fresh deadline for each source URL), shared by cache validation, source downloads, rule parsing, and sorting. Before each retry, the downloader checks the live remaining time and starts another attempt only when the selected backoff (including any `Retry-After` delay) plus one full per-request timeout will fit. It checks again after sleeping to account for scheduler delays, so sources handled later by the worker pool do not inherit a stale retry allowance. A source still failing after its attempts is release-fatal unless `--allow-partial` is set, while the deadline expiring is always fatal. Only HTTP 200 is accepted as a complete source response; `206 Partial Content` and other non-200 success statuses are rejected instead of being published or cached as a full list. It retries transient HTTP failures (408, 429, 500, 502, 503, 504; other statuses such as 404 or 501 are not retried), request/network timeouts, unexpected EOF/connection closure, and `ECONNRESET`; caller cancellation and the overall deadline are not retried. Each source is capped at 50 MiB and each manifest at 500 MiB, including cached bytes; concurrent readers reserve the shared budget before reading and wait for in-flight reservations to settle before declaring exhaustion. Bytes from failed or rejected attempts are refunded, including bytes already read when a local destination write fails partway through. A response reader that returns `(0, nil)` 100 times consecutively is treated as stalled (using `io.ErrNoProgress`), both while budget remains and during the one-byte probe that distinguishes exact-budget EOF from additional data; any delivered bytes or read error resets that counter. If cached sources alone exhaust the manifest budget, the sources that were never fetched are reported as failed (so `--allow-partial` cannot count them as successes). At most 100 sources are accepted (an empty or oversized list is rejected before any download or cache directory is created) and up to 8 workers are used (never more than the number of sources still to download). Redirects are limited to 4 hops (the redirect guard counts the initial request, so a 5th hop is refused), HTTPS→HTTP downgrades and credential-bearing redirects are refused, HTML error pages are rejected (a response whose body begins, after an optional BOM and surrounding whitespace, with `<!doctype html`, `<html`, `<head`, or `<body` is treated as an error, compared case-insensitively), and source result order is preserved for deterministic reporting. A fresh response is staged in an exclusive temporary file in the cache directory; HTML validation reads through that still-open file descriptor, then immediately before rename the downloader checks that the temporary pathname still identifies the same regular file. A substituted symlink, special file, or unrelated hard link detected at that check is rejected and the temporary entry is removed. This narrows the path-substitution window but does not make the separate identity check and rename indivisible against another process that can concurrently modify the cache directory. The command-line builder handles Ctrl-C (`SIGINT`) and termination (`SIGTERM`) as context cancellation, stopping in-flight downloads and checking cancellation between input lines. Intermediate and final external-sort merges also poll the context during long merge work, and the sorter checks again at its atomic publication boundary, leaving any previous output intact when cancellation is observed before replacement. Successful output publication is the build commit point: cancellation arriving after the atomic rename does not turn the committed build into a reported failure or suppress its summary.

The production builder uses an external merge sort with an 8 MiB default in-memory chunk size. That trades some temporary disk I/O for substantially lower peak RAM when large filter collections are processed. The final output is synced and permissioned through the original temporary-file descriptor, then its path is checked with a non-following regular-file and identity check immediately before atomic rename. Detected temporary-path substitutions are rejected and cleaned up; the identity check and rename remain separate filesystem operations, so this narrows rather than eliminates races from another process concurrently modifying the output directory. The same identity-checked rename (`pathutil.PublishTemp`) is shared by the sorted filter output, the rejected-rule reports, the build summary, and the source-cache entries, so each of those is published under one rule; the converter wrapper keeps its own checks because it must also set permissions between the identity check and the rename.

All configured source downloads are release-critical by default. If any source fails, `legacy-filter-builder` refuses to publish a partial ruleset. This prevents a transient mirror failure from silently reducing a release. For an explicitly intentional partial build, pass `--allow-partial`; cancellation and timeout remain fatal.

When multiple manifests contain the same source URL, a shared cache directory can reuse the already downloaded file so the URL is fetched only once during that build. Source-cache entries must be regular files; symlink and other invalid entries are discarded rather than followed, then fetched again. Cache entries never expire automatically; `build.sh` removes the cache at the start of each build.

## 🧾 Multiple named lists

`build.sh` builds **every** manifest under `lists/*.txt`, independently, into its own `filters/<name>.txt` intermediate and `dist/<name>.dat` release artifact (`<name>` is the manifest's filename without `.txt`). `custom-rules.txt` is layered onto every list the same way, while identical source URLs are reused from the shared per-build download cache. `custom-rules.txt` is only layered on when it exists **and is non-empty**: when the file is missing, `build.sh` passes an empty `--custom ""` (which disables custom rules), and the builder skips a 0-byte file.

To add another list (e.g. a smaller or region-specific one), drop a new manifest next to the default one:

```sh
lists/adblock.txt   -> filters/adblock.txt , dist/adblock.dat   (default, shipped with the repo)
lists/german.txt    -> filters/german.txt  , dist/german.dat
lists/minimal.txt   -> filters/minimal.txt , dist/minimal.dat
```

Each manifest is otherwise identical in format to `lists/adblock.txt`: one HTTPS URL per line, `#` comments and blank lines ignored. This mirrors the one-file-per-list convention used by the original [xarantolus/filtrite](https://github.com/xarantolus/filtrite) project.

## 🛠️ Build

Requirements:

- Stable Go 1.27.5+ installed locally for this source tree. Before cleanup, `build.sh` reads exactly one `go` directive and at most one optional `toolchain` directive from `go.mod`, rejects malformed or conflicting declarations, and compares version components as decimal strings to avoid integer overflow. The valid special directive `toolchain default` is accepted; it disables automatic toolchain switching, while the `go` directive remains the minimum required version. The script checks the installed version with `GOTOOLCHAIN=local go env GOVERSION`, then exports `GOTOOLCHAIN=local` so later helper builds cannot honor a caller setting that would download another toolchain after cleanup. It also validates the complete module-file syntax before clearing generated output. GitHub Actions selects its toolchain from `go.mod` through `actions/setup-go` and `go-version-file: go.mod`.
- Bash 4+, `awk`, and GNU coreutils (`realpath`, `stat`, plus standard file utilities used by the script).
- `mktemp`, `curl`, and `unzip` when `deps/ruleset_converter` needs a refresh (missing, empty, or non-executable) or `CONVERTER_SHA256` is set (which forces a fresh archive download).
- `sha256sum` only when `CONVERTER_SHA256` is set.

- A Linux-compatible `ruleset_converter` binary is downloaded automatically on the first `build.sh` run and cached in `deps/`. A cached converter must be a non-empty executable file; invalid directories and broken/non-executable converter symlinks are rejected.

The command examples invoke shell scripts through `bash`, so they also work when a downloaded source archive does not preserve executable permission bits.

Run:

```sh
bash ./build.sh
```

Outputs (per list `<name>`, see "Multiple named lists" above):

```text
build/legacy-filter-builder
build/filtrite
deps/ruleset_converter            (downloaded once, then cached)
filters/<name>.txt
build/source-cache/                 (shared downloaded source snapshots, one file per URL)
build/work/<name>/raw/              (only when the builder runs without --cache-dir)
build/work/<name>/build-summary.env
build/work/<name>/rejected-*.txt
build/work/<name>/ruleset-converter.log
dist/<name>.dat
build/release-summary.md
```

`build.sh` always passes `--cache-dir build/source-cache`, so downloads are written there and `build/work/<name>/raw/` is never created. Only when `legacy-filter-builder` is run by hand without `--cache-dir` is `raw/` created and the snapshots written into it. The sorter's temporary `build/work/<name>/sort/` directory is removed when the builder exits.

With only the default `lists/adblock.txt`, that's `filters/adblock.txt`, `build/work/adblock/rejected-*.txt`, `build/work/adblock/ruleset-converter.log`, and `dist/adblock.dat`.

`--custom` defaults to `custom-rules.txt`, which must exist; a missing or mistyped path fails the direct builder run rather than silently dropping custom rules. Pass `--custom ""` to disable custom rules. `build.sh` does this automatically only when `custom-rules.txt` is truly absent. When the path exists, it must resolve to a readable regular file; a directory, unreadable file, or dangling symlink is an error. Every `lists/*.txt` manifest must also be a readable regular file. Before cleanup, `build.sh` resolves both kinds of input and rejects symlinks into `filters/`, `dist/`, `build/work/`, or `build/source-cache/`, as well as aliases (including hard links) to the helper binaries, release summary, or converter path that the build may overwrite. It rejects hard-linked managed output files and collisions between managed output paths so truncating one output cannot corrupt another file. The `deps/` directory may point to an external shared cache, but neither its resolved root nor a cached converter symlink target may be inside a directory cleared by the build. It also validates the stable Go version, output-directory/file types, `MAX_RULESET_BYTES`, and any converter-download/checksum prerequisites before deleting old artifacts.

For direct builder use, partial source failures are disabled by default. Use `--allow-partial` only when an intentionally incomplete build is acceptable:

```sh
./build/legacy-filter-builder \
  --sources lists/adblock.txt \
  --custom custom-rules.txt \
  --output filters/adblock.txt \
  --build-dir build/work/adblock \
  --cache-dir build/source-cache \
  --allow-partial
```

`build.sh` does not pass `--allow-partial`, so release builds remain complete-or-fail.

`build.sh` downloads the prebuilt `ruleset_converter` (Chromium `subresource_filter_tools`) from the rolling latest-release archive below and caches it as `deps/ruleset_converter`; both the initial request and every redirect are restricted to HTTPS. Delete the binary to force a refresh:

```text
https://github.com/xarantolus/subresource_filter_tools/releases/latest/download/subresource_filter_tools_linux-x64.zip
```

A refreshed converter is extracted to a same-directory temporary file under `deps/` and atomically replaces the cache entry with owner-only (`0700`) permissions; a valid symlink at the cache leaf is replaced rather than followed. Override the location with `CONVERTER_URL=<https url>` — before cleanup, the preflight checks the HTTPS scheme, rejects whitespace and any percent sign not followed by two ASCII hexadecimal digits (valid percent escapes are preserved), and validates the authority as a DNS name (dot-separated labels of 1–63 alphanumeric characters with optional interior hyphens and a 253-character total limit, or a single label such as `localhost`), a strict dotted-quad IPv4 literal when the host is entirely numeric (exactly four decimal octets, each 0–255, with no leading zeros or trailing dot), or a bracketed IPv6 literal (including an optional final strict IPv4 dotted-quad tail, with at most one `::` compression and valid group/octet counts); an optional port must be 1–65535. These malformed scheme, authority, host, port, whitespace, or percent-escape configurations fail before prior output is deleted; the preflight does not perform a network request or validate whether the remote path exists. Pin the converter archive with `CONVERTER_SHA256=<hex>` (64 hexadecimal characters, either case). When set, `build.sh` downloads a fresh archive even if a cached converter exists, verifies its SHA-256 before extraction, and aborts on a mismatch. The existing cached converter is left untouched until the replacement has been verified and extracted; a failed download, checksum, or extraction therefore preserves the prior cached converter. Without a pin, a valid cached converter is reused; each fresh download uses whatever is currently published, so reproducible builds require preserving a known converter binary separately.

`filtrite` itself fails on a missing or empty converter output, so `build.sh` does not re-check for an empty file. `build.sh` checks every generated `dist/<name>.dat` against a **20 MiB default release limit** and fails the build when it is exceeded: the oversized artifact is deleted and the script exits with a nonzero status, so an over-limit ruleset can never be published. Override the ceiling with `MAX_RULESET_BYTES=<bytes>` when intentionally shipping a larger ruleset.

`filtrite` (the converter wrapper) takes `--input`, `--output`, `--converter`, `--log`, and `--timeout` (default 5 minutes; must be positive, otherwise it exits with an error instead of expiring immediately); it also stops the converter on `SIGINT`/`SIGTERM`. An already-canceled conversion exits before touching the log or output. Cancellation is checked again immediately before final output publication, so a result completed just as cancellation arrives cannot replace the previous artifact. The wrapper resolves the executable before touching the log or output and rejects path aliases among the input, converter, output, and log so a misconfigured path cannot truncate the source or replace the converter binary. The output and log leaves themselves must not be symlinks and, when they exist, must be regular files. The wrapper writes logs to a same-directory temporary file and atomically replaces the requested path after the converter exits and the log has been finalized successfully, so a hard-linked external file is not truncated and a failed log finalization leaves the previous log intact. Before publishing the log, it verifies that the temporary path is still the same regular file the wrapper created; a converter that replaces it with a symlink, special file, or hard link to an unrelated file is rejected. After conversion, it uses a non-following file-type check and compares the temporary output's file identity with the file initially created by the wrapper before changing permissions. Permissions are changed through the original still-open descriptor, then the closed temporary path is checked again for the same regular-file identity immediately before publication; a converter that replaces that path with a symlink, special file, or hard link to an unrelated file is rejected without applying permissions to the replacement target. A converter failure still publishes its captured log when log finalization succeeds, preserving diagnostics. Unaliased dangling or external symlink targets are rejected before output or temporary files are created. `legacy-filter-builder` takes `--sources`, `--custom`, `--output`, `--build-dir`, `--cache-dir`, `--summary`, `--allow-partial`, and `--sort-chunk-bytes`. The summary is a key=value file containing `sources_configured`, `sources_succeeded`, `sources_cached`, and the rule-effectiveness counters `rules_read`, `rules_rejected`, `rules_duplicates`, and `rules_output` (`rules_read` counts every source line, including `!` comments and blank lines, so it is an input-line count rather than a rule count); an old summary is removed after source and path preflight succeeds, and a new one is written only after success. The builder creates the summary's parent directory before any source download starts; if the directory cannot be created, the build fails before publishing a new output. `TestRunCreatesSummaryParentBeforeFailedSourceDownload` exercises the failed-download path and verifies that the nested summary parent exists while neither a summary file nor a new filter output is published. After the filter output has been atomically committed, the summary is written to a same-directory temporary file, synced, and atomically renamed into place. Immediately before rename, the builder verifies that the temporary path still identifies the same regular file created for this build; a symlink, special-file, or unrelated hard-link substitution detected at that check is rejected. `TestPublishBuildSummaryRejectsReplacedTemporaryPath` covers symlink and unrelated hard-link substitutions. This prevents a partial key=value summary from becoming visible and replaces a summary symlink or hard-link entry without modifying its target. A summary-publication error is reported as a failed build, but the already-committed filter output is not rolled back. The builder rejects collisions between input files and generated output, summary, rejected-report, and managed staging/cache paths. Collision checks resolve existing symlinked path components in filesystem order—including `..` components that follow a symlink—and handle dangling symlinks to future paths before creating the work directory or cleaning scratch paths. This prevents lexical path cleaning from hiding an alias to an input or generated file. Generated output/report files and builder-owned sort/raw directories cannot be symlinks and must have the expected file/directory type; the explicitly configured shared cache directory may be a symlink to a directory. The sort scratch directory is cleared before sorting starts so each run has an isolated scratch tree, without leftover files from an interrupted build. Chunk files are also created with exclusive, unpredictable temporary names rather than truncating predictable paths, so a stale symlink or hard link in a directly reused sorter directory cannot redirect writes outside the workspace. `build.sh` reads only the first two source keys, as plain key=value data (the summary is never sourced or executed as shell), while the rest are available to other tooling.

The legacy-filter builder uses an **8 MiB default in-memory sort chunk**, measured as the bytes of rule text (plus one newline per rule); Go string headers and slice overhead are not counted, so real memory use is somewhat higher. Flushed rule strings are cleared from the chunk buffer so completed batches do not remain referenced in memory. A single rule larger than a configured chunk is written immediately as a standalone chunk. For larger-memory environments, increase the limit with `--sort-chunk-bytes <bytes>` to reduce temporary chunk-file I/O; the default is retained for low-memory CI/build hosts. For unusually large rule sets the merge runs with a bounded fan-in (256 chunk files per pass); inputs above that merge in multi-pass rounds so peak file-descriptor usage stays constant, with deduplication still performed only in the final pass.

## ✅ Validation

Run the text-level sanity check on a generated list with:

```sh
bash ./scripts/validate.sh filters/adblock.txt
```

`build.sh` runs this on every generated list before invoking the converter. The validator checks whitespace, cosmetic/scriptlet/regex syntax, the supported modifier subset, hostname label boundaries and length limits (matching the Go normalizer), and the required `$third-party` guard on bare `||host^` rules. It does not fully emulate Chromium's parser; the final authority remains Chromium's `ruleset_converter`, which is executed by `build.sh` after the text builder completes.

The Go normalizer uses `anchoredURLChars` (`internal/filter/filter.go`) as its canonical printable-ASCII URL character set. The shell validator maintains a separate mirrored character class in `scripts/validate.sh`; keep it synchronized with the Go constant when either changes. The validator's cosmetic/scriptlet marker list and accepted-modifier checks are also deliberate partial mirrors; update their shell checks and fixtures alongside any parser-policy change. `$` is deliberately excluded from the raw URL tail because it separates modifiers; encode a literal dollar as `%24`. Both stages treat exactly one trailing `|` as the end-of-URL anchor (not part of the URL); a second trailing `|` or a `|` anywhere inside the URL is rejected.

The shell validator is deliberately a line-local sanity check rather than a second copy of the Go parser (`internal/filter/filter.go` remains the single source of normalization logic). It rejects unterminated `||host` rules and only reads a readable, non-empty regular file. Regression tests keep it honest:

```sh
bash ./scripts/validate_test.sh
```

This feeds known-good and known-malformed generated rules through `validate.sh`. When `deps/ruleset_converter` exists (after `bash ./build.sh`), each known-good fixture rule is also run through the real converter, which catches a fixture the validator accepts but Chromium rejects. Malformed fixtures are not sent to the converter. The validator is only a line-local sanity check, so it is not a full emulation of Chromium; the complete generated list is converted by `build.sh` itself, and a list Chromium rejects fails the build. The CI workflow runs this test after the build.

`scripts/prune-releases.sh` requires an authenticated GitHub CLI (`gh`), `jq`, and `GITHUB_REPOSITORY=owner/repository`. It passes that repository explicitly to both release listing and deletion, so cleanup does not depend on whichever repository the current checkout has configured as `gh`'s default. It keeps the two newest published releases by publication time (unpublished drafts do not count) and deletes older published releases with their tags. The helper uses `gh api --paginate --slurp` to retrieve every page, then pipes the combined JSON to standalone `jq` for filtering and sorting; it does not combine `gh api --slurp` with `--jq`, which are mutually exclusive options. To run it manually, set `GITHUB_REPOSITORY` to the intended repository, install `jq`, and authenticate `gh` with permission to delete releases. `scripts/prune_releases_test.sh` checks the helper offline using a fake `gh` command and real `jq`; it covers paginated and out-of-order release data, publication-time ordering, draft exclusion (including draft-only repositories), empty release lists, explicit target-repository selection, and API/deletion failures. The fake `gh` accepts only the single paginated `--slurp` releases request, so any other `gh api` argument combination fails the test. The CI workflow runs this regression test before building.

`scripts/build_preflight_test.sh` covers the path-safety preflight that `build.sh` runs before it deletes any previous output: symlink, hard-link, and alias rejection, plus converter URL authority checks (including IPv6 structure and DNS length), percent-escape validation (malformed or incomplete escapes are rejected while valid escapes pass), checksum, size-limit, and Go-version validation. Go-version fixtures cover duplicate/malformed directives, including the required rejection of duplicate `toolchain` directives before the preflight selects a required toolchain version; they also cover optional inline comments and oversized numeric components to guard against signed-integer overflow. It uses a fake `go` binary that reports the version under test and forwards only `go mod edit -json` to the real `go` that was on `PATH` when the suite started. It therefore needs no network access and does not require a Go 1.27.5 toolchain, but a Go installation of any version must be present. The script reports its fixture count dynamically:

```sh
bash ./scripts/build_preflight_test.sh
```

The release-maintenance regression checks can also be run offline:

```sh
bash ./scripts/prune_releases_test.sh
bash ./scripts/verify_release_assets_test.sh
```

The first exercises release-retention behavior with a fake GitHub CLI. The
second checks both the shared release-asset verifier and the matching inline
pre-upload check in the GitHub Actions workflow. The build-job check
intentionally remains inline: the downloaded converter has already executed
by then and is not trusted to leave workspace scripts untouched, so the check
must not call a repository script that the converter could have replaced. The
later release job runs separately and uses the checked-in shared verifier
against the downloaded artifact.

For one complete maintainer verification pass from the repository root, run
all four shell regression suites followed by the Go tests and static analysis:

```sh
set -eu
export GOTOOLCHAIN=local
for script in build.sh scripts/*.sh; do
  bash -n "$script"
done
bash ./scripts/build_preflight_test.sh
bash ./scripts/prune_releases_test.sh
bash ./scripts/verify_release_assets_test.sh
bash ./scripts/validate_test.sh
go test ./...
go test -race -p 1 ./...
go vet ./...
go test ./... -cover
GOMAXPROCS=1 go test ./internal/filter -timeout=30s -run='^$' -fuzz='^FuzzNormalize$' -fuzztime=2s -parallel=1
GOMAXPROCS=1 go test ./internal/download -timeout=30s -run='^$' -fuzz='^FuzzURLsFromFile$' -fuzztime=2s -parallel=1
unformatted="$(find cmd internal -type f -name '*.go' -exec gofmt -l {} +)"
if [ -n "$unformatted" ]; then
  printf 'Go files need gofmt:\n%s\n' "$unformatted" >&2
  exit 1
fi
```

The block uses portable `set -eu`; each Bash regression script is invoked
explicitly with `bash`, so the sequence does not depend on a Bash-only shell
option. `go test ./... -cover` reports statement coverage for each package; it
is diagnostic only and does not enforce a coverage threshold. The
`GOTOOLCHAIN=local` setting prevents Go from downloading or switching
toolchains implicitly; install the version required by `go.mod` before running
the sequence. The race suite uses `-p 1` to serialize package
execution while retaining race instrumentation and reducing peak resource
use. The first loop checks the syntax of `build.sh` and every shell script
without executing them. The two fuzz commands smoke-test the normalizer and
source-manifest parser with one worker. Each has a 2-second fuzzing budget
and a 30-second `-timeout` for the Go test binary. That timeout bounds test
execution, not toolchain setup or compilation, so install the required Go
toolchain before running the block; execution counts vary by machine and load
and are not a pass threshold. These smoke tests supplement
the longer fuzzing guidance above. The final check fails and names any Go source
files under `cmd/` or `internal/` that are not formatted with `gofmt`.

Run this sequence with the Go toolchain required by `go.mod`. Running the Go
suite in a temporary copy with a lowered module directive can help diagnose
source compatibility on an older compiler, but it is not a substitute for
verification with the required toolchain or for running the full build.

The validator test also cross-checks accepted fixtures with
`deps/ruleset_converter` when that executable is available; otherwise it
reports that optional check as skipped.

The last three commands can also be run independently when you do not need
the full shell regression set.

For an additional local lint pass, install `golangci-lint` v2 and run:

```sh
golangci-lint run
```

The repository's `.golangci.yml` enables `govet`, `staticcheck`,
`ineffassign`, `unused`, `misspell`, and `gofmt`. This is an optional
maintainer check; the GitHub Actions workflow's required static-analysis
step remains `go vet ./...`.

Keep the two test commands separate: `go test ./...` exercises the suite
without race instrumentation, while `go test -race -p 1 ./...` adds runtime data-race
detection with serial package execution. The race-enabled run complements rather
than replaces the regular run.

Longer fuzzing runs are available for the two most security-relevant parsers;
use them when touching normalization or source-manifest parsing:

```sh
go test -fuzz=FuzzNormalize -fuzztime=60s ./internal/filter/
go test -fuzz=FuzzURLsFromFile -fuzztime=60s ./internal/download/
```

The complete maintainer verification block above already includes a
resource-constrained smoke run for both fuzz targets (one worker and two
seconds per target). Those short runs check that the targets initialize and
execute; they do not replace longer fuzzing when changing either parser.

`FuzzNormalize` checks that every accepted rule is non-empty, carries no
rejection reason, and is idempotent (re-normalizing an emitted rule yields the
identical text). `FuzzURLsFromFile` checks that accepted manifests never
contain duplicate URLs after canonical deduplication.

The download tests cover cancellation and deadline handling for fully cached manifests, including cancellation during long whitespace-prefixed cache validation, after a fresh response body completes, and at the cache-publication boundary. The cache scan also checks the context between source entries. Cache metadata inspection and invalid-entry cleanup errors are propagated rather than treated as cache misses; HTML error-page validation likewise fails closed on filesystem open/read errors, with only normal end-of-file treated as a non-HTML result. A cache entry or temporary response that could not be inspected is therefore not accepted, and filesystem failures do not silently trigger another network download. Tests cover these error paths, concurrent/failure-path accounting of the shared byte budget, and partial destination writes. They also verify that transient per-request HTTP timeouts remain retryable using a deterministic transport that waits for the actual client-timeout context, and verify retry admission against the live manifest deadline: the selected backoff (including `Retry-After`) and a full per-request timeout must fit before another attempt starts, and the deadline is checked again after sleeping. In particular, a failed copy refunds the bytes actually consumed by the response reader, not merely the smaller number of bytes the destination reports writing; this avoids leaking manifest budget when a local write fails partway through. Tests also cover a reader temporarily reserving all remaining bytes and repeated empty reads. The full `go test -race -p 1 ./...` command above checks these paths alongside the other packages.
The converter-wrapper tests also simulate a converter replacing its temporary output or captured-log path with a symlink or hard link. The wrapper must reject these substitutions before publishing the artifact or changing an unrelated external file; output permissions are applied through the original descriptor and the path identity is checked again before rename. The log-path test uses Linux procfs to locate the inherited stdout file and is skipped where `/proc/self/fd` is unavailable. The sorter tests similarly replace their temporary paths with symlinks or unrelated hard links and verify that those paths are not published and external file contents and permissions remain unchanged. Rejected-report integration tests also verify cleanup of the replaced temporary entry.

Generated directories (`build/`, `deps/`, `dist/`, `filters/`) are listed in `.gitignore`, so they are not committed by accident. See [`CHANGELOG.md`](CHANGELOG.md) for notable changes.

## 📦 Bromite / legacy-engine usage

The [Bromite subresource-adblocker patch](https://github.com/bromite/bromite/blob/master/build/patches/Bromite-subresource-adblocker.patch) is Chromium-side integration, not a standalone filter compiler. Bromite documents that its legacy ad-blocking implementation uses Chromium's `subresource_filter` and distributes an unindexed filter file in its [build documentation](https://github.com/bromite/bromite#how-to-build). The patch's indexed summary in [Cromite's patch notes](https://github.com/uazo/cromite/blob/master/docs/PATCHES.md) highlights configurable filter URLs, keeping ad filtering enabled, and checking `Last-Modified` before downloading updated filters. In this repository, source URLs are configured in `lists/*.txt`, and `ruleset_converter` produces the unindexed Chromium ruleset; browser settings, enablement policy, and an in-browser update service are outside this project's scope.

The cache behavior is intentionally different from a long-lived browser updater: `build.sh` clears `build/source-cache` before each build, so each release build fetches fresh source snapshots and has no previous body to validate with `If-Modified-Since`. A manually reused `legacy-filter-builder --cache-dir` is a persistent snapshot cache: entries do not expire or revalidate automatically, so clear that directory when a fresh upstream snapshot is required. Adding conditional `Last-Modified` requests to the disposable release-build cache would add complexity without avoiding a download.

For Cromite, use this output only when the specific build/configuration you are running exposes or consumes its legacy engine. Cromite's [ad-blocking documentation](https://github.com/uazo/cromite/blob/master/docs/ADBLOCKING.md) describes its normal ad blocker as a modified Adblock Plus implementation and its legacy Bromite subresource-filter engine as disabled by default; this repository is not a drop-in compiler for Cromite's modern engine.

## Create a custom build

1. Fork the repository if you want your own independently maintained build.
2. Edit `lists/adblock.txt` to add/remove source URLs, and/or add another `lists/<name>.txt` manifest for a separate named list.
3. Edit `custom-rules.txt` for local legacy-compatible network rules; it's applied to every list when non-empty (an empty file is skipped).
4. Run the complete maintainer verification block in the “Validation” section before publishing. It includes the shell regression suites, Go unit and race tests, static analysis, bounded fuzz smoke tests, and formatting check.
5. Run `bash ./build.sh`.
6. Publish the generated `dist/<name>.dat` assets from your release process.

Keep custom rules within the supported syntax policy above. A rule that is useful in uBlock Origin may still be invalid for this legacy engine.

## 🔐 Supply-chain and maintenance notes

Third-party filter sources keep their own licenses and terms. Do not assume that the MIT license covering this repository also licenses the downloaded filter content.

The build workflow (`.github/workflows/build.yml`) separates building from publishing so downloaded build tools do not run in a job with release-write permission. The read-only build job runs `go test ./...`, `go test -race -p 1 ./...`, `go vet ./...`, `scripts/build_preflight_test.sh`, `scripts/prune_releases_test.sh`, and `scripts/verify_release_assets_test.sh` (Go module caching is disabled because the module has no dependencies and no `go.sum`), runs `build.sh` (which validates every generated list), and then runs `scripts/validate_test.sh` against the freshly downloaded converter. Its `GITHUB_TOKEN` is limited to `contents: read`, and checkout credentials are not persisted. Because `actions/upload-artifact` follows symbolic links while collecting matching paths, a workflow-inline check runs before upload and rejects symlinked or non-regular `dist/` and `build/` paths, empty files, hard-linked release assets/summary, and unexpected entries under `dist/`; this check is inline because the downloaded converter has already executed and must not be trusted to leave workspace scripts unchanged. The job uploads only `dist/*.dat` and `build/release-summary.md` as a one-day workflow artifact. A separate release job downloads that artifact with digest verification, runs `scripts/verify-release-assets.sh` from a fresh checkout to repeat the file-type/link checks, and is the only job granted `contents: write`; it uses the GitHub CLI for both release creation and retention cleanup, avoiding a third-party release action in the write-enabled job. It runs daily at 03:17 UTC, on manual dispatch, and on pushes to `main` that touch `lists/*.txt`, `custom-rules.txt`, `cmd/**`, `internal/**`, `build.sh`, `scripts/**`, `go.mod`, or the workflow itself. Runs are serialized (`cancel-in-progress: false`) so a release in progress is never cancelled. Each run publishes every `dist/*.dat` as a new UTC timestamp-tagged release (body from `build/release-summary.md`) and keeps only the latest 2 releases. The cleanup step paginates through all releases, excludes drafts, orders published releases by publication time, and deletes older releases together with their tags via the GitHub CLI and `jq`; it uses the release job's `contents: write` token rather than a third-party release-cleanup action. Source-download failures are release-fatal unless a caller explicitly uses the builder's `--allow-partial` option outside the release workflow. Documentation-only pushes (for example, changes limited to `README.md` or `CHANGELOG.md`) do not start an immediate build; the scheduled and manual runs remain available.

### Keep-alive workflow

GitHub disables scheduled workflows after 60 days without repository activity, which would silently stop the daily 03:17 UTC build described above. To prevent that, `.github/workflows/Keep-Alive.yml` ("Keep Fork Alive") runs at 03:17 UTC on the **1st and 15th of each month** (and on manual dispatch). It rewrites `.github/keep-alive.txt` with a UTC timestamp and pushes a `chore: update repository keep-alive [skip ci]` commit to the branch it ran on. That file is not in the build workflow's `paths` filter, and pushes made with the default `GITHUB_TOKEN` do not start new workflow runs anyway, so these commits do not trigger extra builds (the `[skip ci]` marker is an additional safeguard).

The workflow needs the `contents: write` permission (declared in the workflow itself) so it can push that commit. Runs are serialized (`cancel-in-progress: false`) and time out after 5 minutes. If you fork this repository and your organization restricts the default `GITHUB_TOKEN` to read-only, allow workflow write access under *Settings -> Actions -> General -> Workflow permissions*, or the keep-alive push will fail and scheduled builds can still be disabled after 60 days of inactivity.

## 🔗 Related projects (not part of this repository)

The services below are maintained separately and are **not** part of this repository, its build pipeline, or its release cycle. They are listed here for convenience only.

### 🌐 Free DNS Services

High-performance DNS utilizing HaGeZi Blocklists (Multi Pro + TIF).

| Blocklist | DNS-over-HTTPS (DoH) |
| :--- | :--- |
| Multi Pro + TIF | `https://freedns.koyeb.app/dns-query` (Recommended) |
| Multi Pro + TIF | `https://dns.mydoh.workers.dev/dns-query` (Recommended) |
| Multi Pro + TIF | `https://dns-pi.vercel.app/api/doh/dns-query` (Recommended) |
| Multi Pro + TIF | `https://dnssix.netlify.app/api/doh/dns-query` |
| Multi Pro + TIF | `https://dns-93aca.containers.snapdeploy.app/dns-query` |
| Multi Pro + TIF | `https://doh-93aca.containers.snapdeploy.app/dns-query` |

### ⚡ Bandwidth Hero Server

A lightweight image optimization proxy designed to slash bandwidth usage and accelerate web browsing.

Bandwidth Hero Server fetches remote images, compresses them on the fly, and delivers optimized versions to the client. This significantly reduces data consumption while improving page load performance.

🖥️ **Live Demo:** [Bandwidth Hero](https://bhserv.netlify.app/).

## Supporting the Project

If you find this project useful, donations are appreciated:

- **Bitcoin**: `1HntwKxyqGCfnSGvGLMUTRAqLnTvLarAQP`

## License

See [`LICENSE`](LICENSE).

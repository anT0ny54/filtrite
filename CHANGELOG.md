# Changelog

## [4.1] - 2026-12-12

### Changed
- `internal/ruleset/ruleset.go`: the temporary converter output and the temporary converter log are removed only when they were not published. The previous unconditional deferred removal ran against a path that had already been renamed into place.
- `internal/filter/sorter.go`: the same published-flag cleanup applies to the sorter's temporary output. The temporary file is now named after the destination (`.<name>.tmp-*`) instead of the fixed prefix `.filters.tmp-`, matching the converter wrapper.
- `internal/download/download.go`: the HTTP User-Agent is `filtrite/4.1`.
- `README.md`: states the current version and points to this changelog.
- Build, validation, release, and keep-alive behavior, rule syntax, and generated output are unchanged.
- `internal/filter/filter.go`: `normalize` strips the `@@` exception prefix before the regex and metadata checks. Exception-prefixed regex lines now report `regex-filter` and metadata lines report `metadata`, instead of `unsupported-exception-rule` or `non-ascii-or-whitespace`. Both forms are still rejected; only the rejected-report reason label changes.
- `internal/download/download.go`: removed a redundant second context check in the all-cached path of `AllWithCache`. The check that runs immediately after the cache scan already covers cancellation and deadlines.
- `README.md`: corrected the description of `scripts/build_preflight_test.sh`. It forwards `go mod edit -json` to the real `go` on `PATH`, so a Go installation is still required.

### Added
- `internal/filter/sorter_test.go`: regression test asserting that no temporary publication file survives a successful publish or a failed rename.
- `internal/filter/normalize_reason_test.go`: regression test pinning the specific rejection reasons for exception-prefixed regex, metadata, and bare `@@` lines.

### Notes
- Valid inputs produce byte-identical output to 4.0.
- Verified with `go vet`, `go test`, `go test -race`, the four shell test suites, and an offline end-to-end build that ran the real Chromium `ruleset_converter`. That run predates the cleanup edits listed above; re-run `go test ./...`, `go test -race ./...`, and `go vet ./...` before release.

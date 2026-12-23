# Changelog

## [4.2] - 2026-12-23

### Changed
- `cmd/legacy-filter-builder/main.go`: removed a redundant context-cancellation check after the source-download error report. The same condition already returns earlier in `runWithContext`, and every later stage re-checks the context, so cancellation still aborts the build.
- `build.sh`: removed a redundant `toolchain_count > 1` condition from the `go.mod` directive parser. The toolchain branch already marks duplicate toolchain directives as invalid. Behavior is unchanged.
- `internal/filter/sorter.go`: corrected two comments that named `Finish` instead of `FinishContext`.
- `README.md`: clarified that the build-preflight test forwards `go mod edit -json` to the real `go` found on `PATH` when the suite starts.
- `CHANGELOG.md`: reduced to the latest release entry. The previous 4.2 review note stated that no dead code was found; that statement is superseded by this entry.

### Verification
- Shell suites run in the review environment: `scripts/validate_test.sh`, `scripts/verify_release_assets_test.sh`, and `scripts/build_preflight_test.sh` (58 cases; one fixture that needs the real `go mod edit` parser was excluded because no Go toolchain was available).
- `bash -n` passes for `build.sh` and every script under `scripts/`.
- The Go suites (`go test ./...`, `go test -race -p 1 ./...`, `go vet ./...`, `gofmt`) and the release-retention suite (which needs `jq` and `gh`) were not run in this environment. Run the maintainer verification block in the README before release.

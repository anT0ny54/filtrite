# Changelog

## [4.3] - 2027-01-01

Application version remains 4.3 (`internal/download/download.go` `Version`, README header); this entry records the latest cleanup pass only.

### Removed
- `internal/download/download.go`: removed the single-use `publishDownloadedSource` wrapper. Cache entries are now published by calling `pathutil.PublishTemp("download temporary path", ...)` directly, with the same label and the same identity check.
- `internal/filter/filter.go`: removed the single-use `publishRejectedReport` wrapper. Rejected-rule reports are now published by calling `pathutil.PublishTemp("temporary rejected report", ...)` directly, with the same label and the same identity check.

### Verification
- Passed: `scripts/validate_test.sh` (converter cross-check skipped because no `deps/ruleset_converter` was present) and `scripts/verify_release_assets_test.sh` (15 cases).
- Not run in this environment: the Go suites (`go test ./...`, `go test -race -p 1 ./...`, `go vet ./...`, the fuzz smoke runs, `gofmt`), `scripts/build_preflight_test.sh` and `scripts/prune_releases_test.sh` (these need the Go toolchain or `jq`), and the network-backed `build.sh` run. The Go edits replace a one-line wrapper with a direct call using identical arguments and were checked by reading only. Run the full verification block in the README before publishing.

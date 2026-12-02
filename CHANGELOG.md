# Changelog

## [Unreleased] - 2026-12-03

### Fixed
- `scripts/prune_releases_test.sh`: the draft-only fixture was written with `printf`, which kept a backslash before every quote. The result was invalid JSON, so the regression test would fail as soon as `jq` ran. The fixture is now a heredoc, like the other fixtures.
- `cmd/legacy-filter-builder` cancellation test (`TestRunCompletesSummaryWhenCancellationOccursAfterOutputPublication`): the previous version canceled its own context after the run, so it never exercised cancellation at the commit point. The test now cancels the build from inside the run, at the `Read lines:` status line. That line is printed only after the output is atomically published and before the summary is written.
- `README.md`: the build-workflow description omitted `scripts/prune_releases_test.sh`, which the workflow runs before building.
- Comments that named removed functions (`sorter.go`, the builder's `main.go`, `filter_test.go`) and the `lists/adblock.txt` header (`URLsFromFile`) now name the functions that exist.

### Removed
- Test-only wrappers with no production callers: `filter.ReadFileToSink`, `(*filter.ExternalSorter).Finish`, `download.URLsFromFile`, and the builder's `run`. Production code already calls `ReadFileToSinkContext`, `FinishContext`, `URLsFromFileContext`, and `runWithContext`. These packages live under `internal/`, so no external API changes. Tests call the context-aware functions with `context.Background()`.
- The helper type `cancelAfterOutputPublicationContext`, which only the replaced test used.

### Changed
- `README.md`: invoke local build and shell-test scripts through `bash` in command examples. The supplied source archive stores shell scripts without executable permission bits, so direct `./script.sh` examples would fail after extraction. The commands now work with both such archives and executable checkouts.
- `.github/workflows/build.yml`: run `go test -race ./...` in CI. The downloader and aggregate byte-budget reader use concurrent workers, so race detection is now part of every release build rather than only a local recommendation.
- `README.md`: document the race-enabled CI check, explain why the normal and race-instrumented test runs are kept separate, and include both in the custom-build verification steps.
- `README.md`: clarify that local builds require the Go version declared in `go.mod`, and that GitHub Actions selects the same version through `actions/setup-go` with `go-version-file: go.mod`.
- `README.md`: clarify that documentation-only pushes do not trigger the path-filtered build workflow; scheduled and manual builds remain available.
- `README.md`: clarify that the 15-minute deadline is one manifest-wide budget for each generated list build, shared across all source URLs and the parsing/sorting stages rather than reset for every source.

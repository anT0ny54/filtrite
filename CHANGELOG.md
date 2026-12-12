# Changelog

## [Unreleased] - 2026-12-12

### Changed
- `build.sh`: reads `sources_configured` and `sources_succeeded` from the builder's summary file with a line parser instead of `source`-ing it. Generated summary text is no longer executed as shell. The parser resets both values for each manifest and keeps a final line that has no trailing newline.
- `internal/filter` (`sanitizeReport`): rejected rules that are printable ASCII skip the `strings.Map` and `ToValidUTF8` pass, which removes two allocations per rejected line in large reports. The report text is byte-identical to before.

### Removed
- Unreachable `ctx == nil` fallbacks in `filter.ReadFileToSinkContext`, `ExternalSorter.FinishContext`, `download.URLsFromFileContext`, `download.AllWithCache`, `download.cachedFileContext`, `download.htmlErrorContext`, `ruleset.Convert`, and the builder's `runWithContext`. Every caller passes a real context, and a nil context is not valid Go usage.

### Fixed
- `cmd/legacy-filter-builder`: the `--sort-chunk-bytes` policy comment sat above the error check instead of the call it describes. It now sits directly above that call.

### Notes
- Valid inputs produce the same output as before.
- Cancellation checks are unchanged. Several tests count `ctx.Err()` calls to trigger cancellation at an exact point, so those call sites were left as they were.

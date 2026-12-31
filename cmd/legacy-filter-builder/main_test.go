package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filtrite/internal/filter"
)

// writeCachedSource stores body as the shared-cache entry for sourceURL. The
// file name is derived here with SHA-256 directly rather than through the
// production helper, so the tests check the builder's naming independently.
func writeCachedSource(t *testing.T, cacheDir, sourceURL, body string) {
	t.Helper()
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(sourceURL))
	path := filepath.Join(cacheDir, hex.EncodeToString(sum[:])+".txt")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunWithCanceledContextLeavesExistingFilesUntouched(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.txt")
	buildDir := filepath.Join(dir, "work")
	summary := filepath.Join(buildDir, "build-summary.env")
	output := filepath.Join(dir, "filters.txt")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sources, []byte("https://example.com/list.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const summarySentinel = "previous success summary\n"
	const outputSentinel = "previous filter output\n"
	if err := os.WriteFile(summary, []byte(summarySentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(output, []byte(outputSentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := runWithContext(ctx, sources, "", output, buildDir, filepath.Join(dir, "cache"), summary, false, filter.DefaultSortChunkBytes)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("runWithContext error=%v, want context.Canceled", err)
	}
	if got, readErr := os.ReadFile(summary); readErr != nil || string(got) != summarySentinel {
		t.Fatalf("summary changed for canceled build: got=%q err=%v", got, readErr)
	}
	if got, readErr := os.ReadFile(output); readErr != nil || string(got) != outputSentinel {
		t.Fatalf("output changed for canceled build: got=%q err=%v", got, readErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "cache")); !os.IsNotExist(statErr) {
		t.Fatalf("cache directory was created for canceled build: stat=%v", statErr)
	}
}

func TestRunCompletesSummaryWhenCancellationOccursAfterOutputPublication(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.txt")
	buildDir := filepath.Join(dir, "work")
	cacheDir := filepath.Join(dir, "cache")
	output := filepath.Join(dir, "filters.txt")
	summary := filepath.Join(buildDir, "build-summary.env")
	const sourceURL = "https://cached.example/list.txt"
	if err := os.WriteFile(sources, []byte(sourceURL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeCachedSource(t, cacheDir, sourceURL, "||cached.example^\n")
	const previousOutput = "previous output\n"
	if err := os.WriteFile(output, []byte(previousOutput), 0o644); err != nil {
		t.Fatal(err)
	}

	// The "Read lines:" status line is printed only after the sorter has
	// atomically published the output and before the summary is written. Watch
	// stdout and cancel the build at that line, so cancellation provably arrives
	// after the commit boundary rather than before it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stdoutReader, stdoutWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	originalStdout := os.Stdout
	os.Stdout = stdoutWriter
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		var captured string
		chunk := make([]byte, 4096)
		for {
			n, readErr := stdoutReader.Read(chunk)
			captured += string(chunk[:n])
			if strings.Contains(captured, "Read lines:") {
				cancel()
			}
			if readErr != nil {
				return
			}
		}
	}()
	runErr := runWithContext(ctx, sources, "", output, buildDir, cacheDir, summary, false, filter.DefaultSortChunkBytes)
	os.Stdout = originalStdout
	if err := stdoutWriter.Close(); err != nil {
		t.Fatal(err)
	}
	<-watched
	if err := stdoutReader.Close(); err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatalf("runWithContext error=%v, want committed build success", runErr)
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal("cancellation was not delivered after the output was published")
	}
	if got, readErr := os.ReadFile(output); readErr != nil || string(got) != "||cached.example^$third-party\n" {
		t.Fatalf("published output=%q err=%v", got, readErr)
	}
	gotSummary, err := os.ReadFile(summary)
	if err != nil {
		t.Fatalf("build summary missing after output publication: %v", err)
	}
	for _, want := range []string{"sources_configured=1\n", "sources_succeeded=1\n", "sources_cached=1\n", "rules_output=1\n"} {
		if !strings.Contains(string(gotSummary), want) {
			t.Fatalf("build summary %q missing %q", gotSummary, want)
		}
	}
}

func TestRunCreatesSummaryParentBeforeFailedSourceDownload(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.txt")
	buildDir := filepath.Join(dir, "work")
	cacheDir := filepath.Join(dir, "cache")
	output := filepath.Join(dir, "filters.txt")
	summary := filepath.Join(dir, "summaries", "nested", "build-summary.env")
	failedURL := "https://127.0.0.1:1/missing.txt"
	if err := os.WriteFile(sources, []byte(failedURL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := runWithContext(context.Background(), sources, "", output, buildDir, cacheDir, summary, false, filter.DefaultSortChunkBytes)
	if err == nil || !strings.Contains(err.Error(), "refusing to publish a partial ruleset") {
		t.Fatalf("run error=%v, want source-download failure", err)
	}
	if info, statErr := os.Stat(filepath.Dir(summary)); statErr != nil || !info.IsDir() {
		t.Fatalf("summary parent was not created before the failed download: info=%v err=%v", info, statErr)
	}
	if _, statErr := os.Stat(summary); !os.IsNotExist(statErr) {
		t.Fatalf("summary file exists after failed download: stat=%v", statErr)
	}
	if _, statErr := os.Stat(output); !os.IsNotExist(statErr) {
		t.Fatalf("output was published after failed download: stat=%v", statErr)
	}
}

func TestRunFailsOnPartialSourceDownloadsByDefault(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.txt")
	cacheDir := filepath.Join(dir, "cache")
	buildDir := filepath.Join(dir, "work")
	output := filepath.Join(dir, "filters", "adblock.txt")
	custom := filepath.Join(dir, "custom.txt")
	cachedURL := "https://cached.example/list.txt"
	failedURL := "https://127.0.0.1:1/missing.txt"
	if err := os.WriteFile(sources, []byte(cachedURL+"\n"+failedURL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(custom, []byte("||custom.example^\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeCachedSource(t, cacheDir, cachedURL, "||cached.example^\n")

	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}
	summary := filepath.Join(buildDir, "build-summary.env")
	if err := os.WriteFile(summary, []byte("stale=true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := runWithContext(context.Background(), sources, custom, output, buildDir, cacheDir, summary, false, filter.DefaultSortChunkBytes)
	if err == nil || !strings.Contains(err.Error(), "refusing to publish a partial ruleset") {
		t.Fatalf("run error=%v, want release-fatal partial-download error", err)
	}
	if _, statErr := os.Stat(output); !os.IsNotExist(statErr) {
		t.Fatalf("output exists after failed partial build: stat=%v", statErr)
	}
	if _, statErr := os.Stat(summary); !os.IsNotExist(statErr) {
		t.Fatalf("stale summary survived failed build: stat=%v", statErr)
	}
}

func TestRunAllowsExplicitPartialBuild(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.txt")
	cacheDir := filepath.Join(dir, "cache")
	buildDir := filepath.Join(dir, "work")
	output := filepath.Join(dir, "filters", "adblock.txt")
	custom := filepath.Join(dir, "custom.txt")
	cachedURL := "https://cached.example/list.txt"
	failedURL := "https://127.0.0.1:1/missing.txt"
	if err := os.WriteFile(sources, []byte(cachedURL+"\n"+failedURL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(custom, []byte("||custom.example^\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeCachedSource(t, cacheDir, cachedURL, "||cached.example^\n")

	if err := runWithContext(context.Background(), sources, custom, output, buildDir, cacheDir, "", true, filter.DefaultSortChunkBytes); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	for _, want := range []string{"||cached.example^$third-party\n", "||custom.example^$third-party\n"} {
		if !strings.Contains(text, want) {
			t.Fatalf("output=%q missing %q", text, want)
		}
	}
}

func TestRunValidatesCustomBeforeDownload(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.txt")
	custom := filepath.Join(dir, "missing-custom.txt")
	if err := os.WriteFile(sources, []byte("https://127.0.0.1:1/missing.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := runWithContext(context.Background(), sources, custom, filepath.Join(dir, "filters.txt"), filepath.Join(dir, "work"), "", "", false, filter.DefaultSortChunkBytes)
	if err == nil || !strings.Contains(err.Error(), "custom rules") {
		t.Fatalf("run error=%v, want custom-rule validation error before download", err)
	}
}

func TestRunWithCacheDoesNotCreateRawDir(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.txt")
	cacheDir := filepath.Join(dir, "cache")
	buildDir := filepath.Join(dir, "work")
	output := filepath.Join(dir, "filters", "adblock.txt")
	custom := filepath.Join(dir, "custom.txt")
	cachedURL := "https://cached.example/list.txt"
	if err := os.WriteFile(sources, []byte(cachedURL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(custom, []byte("||custom.example^\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeCachedSource(t, cacheDir, cachedURL, "||cached.example^\n")

	if err := runWithContext(context.Background(), sources, custom, output, buildDir, cacheDir, filepath.Join(buildDir, "build-summary.env"), false, filter.DefaultSortChunkBytes); err != nil {
		t.Fatal(err)
	}
	// Regression: a cache-enabled build must never create the raw/ staging
	// directory; snapshots live in the shared cache instead. This failed
	// before because download.AllWithCache created its download directory
	// unconditionally.
	if _, err := os.Stat(filepath.Join(buildDir, "raw")); !os.IsNotExist(err) {
		t.Fatalf("raw staging directory exists after cache-enabled build: stat=%v", err)
	}
	// The build directory itself and the summary must still exist.
	if _, err := os.Stat(filepath.Join(buildDir, "build-summary.env")); err != nil {
		t.Fatalf("build summary missing after cache-enabled build: %v", err)
	}
}

func TestRunRejectsOutputOrSummaryAliasingSourceManifest(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.txt")
	manifest := "https://example.com/list.txt\n"
	if err := os.WriteFile(sources, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	custom := ""
	buildDir := filepath.Join(dir, "work")
	normalOutput := filepath.Join(dir, "filters.txt")

	tests := []struct {
		name    string
		output  string
		summary string
	}{
		{name: "output aliases manifest", output: sources},
		{name: "summary aliases manifest", output: normalOutput, summary: sources},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := runWithContext(context.Background(), sources, custom, tt.output, buildDir, "", tt.summary, false, filter.DefaultSortChunkBytes)
			if err == nil || !strings.Contains(err.Error(), "must not alias") {
				t.Fatalf("run error=%v, want path-alias rejection", err)
			}
			got, readErr := os.ReadFile(sources)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(got) != manifest {
				t.Fatalf("source manifest was modified: %q", got)
			}
		})
	}
}

func TestRunRejectsSummaryCollidingWithRejectedReportWithoutDeletingIt(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.txt")
	const sourceURL = "https://example.com/list.txt"
	if err := os.WriteFile(sources, []byte(sourceURL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	buildDir := filepath.Join(dir, "work")
	hash := sha256.Sum256([]byte(sourceURL))
	summary := filepath.Join(buildDir, "rejected-"+hex.EncodeToString(hash[:])[:12]+".txt")
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const sentinel = "preserve this existing report\n"
	if err := os.WriteFile(summary, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	err := runWithContext(context.Background(), sources, "", filepath.Join(dir, "filters.txt"), buildDir, "", summary, false, filter.DefaultSortChunkBytes)
	if err == nil || !strings.Contains(err.Error(), "must not alias or overlap") {
		t.Fatalf("run error=%v, want summary/report collision rejection", err)
	}
	got, readErr := os.ReadFile(summary)
	if readErr != nil {
		t.Fatalf("existing rejection report was deleted during preflight: %v", readErr)
	}
	if string(got) != sentinel {
		t.Fatalf("existing rejection report changed: %q", got)
	}
}

func TestRunRejectsOutputInsideSharedCacheDirectory(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.txt")
	if err := os.WriteFile(sources, []byte("https://example.com/list.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(dir, "cache")
	output := filepath.Join(cacheDir, "filters.txt")
	err := runWithContext(context.Background(), sources, "", output, filepath.Join(dir, "work"), cacheDir, "", false, filter.DefaultSortChunkBytes)
	if err == nil || !strings.Contains(err.Error(), "must not alias or overlap") {
		t.Fatalf("run error=%v, want output/cache collision rejection", err)
	}
	if _, statErr := os.Stat(cacheDir); !os.IsNotExist(statErr) {
		t.Fatalf("cache directory was unexpectedly created during preflight: stat=%v", statErr)
	}
}

func TestRunRejectsInputsInsideDeletedStagingDirectories(t *testing.T) {
	dir := t.TempDir()
	buildDir := filepath.Join(dir, "work")
	rawDir := filepath.Join(buildDir, "raw")
	if err := os.MkdirAll(rawDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sources := filepath.Join(rawDir, "sources.txt")
	manifest := "https://example.com/list.txt\n"
	if err := os.WriteFile(sources, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	err := runWithContext(context.Background(), sources, "", filepath.Join(dir, "filters.txt"), buildDir, "", "", false, filter.DefaultSortChunkBytes)
	if err == nil || !strings.Contains(err.Error(), "must not alias or overlap") {
		t.Fatalf("run error=%v, want staging-directory overlap rejection", err)
	}
	got, readErr := os.ReadFile(sources)
	if readErr != nil {
		t.Fatalf("source manifest was deleted by path validation: %v", readErr)
	}
	if string(got) != manifest {
		t.Fatalf("source manifest changed: %q", got)
	}
}

func TestRunRejectsInputAliasedThroughSymlinkedSortDirectory(t *testing.T) {
	root := t.TempDir()
	buildDir := filepath.Join(root, "work")
	sortDir := filepath.Join(buildDir, "sort")
	if err := os.MkdirAll(sortDir, 0o755); err != nil {
		t.Fatal(err)
	}
	aliasDir := filepath.Join(root, "work-alias")
	if err := os.Symlink(buildDir, aliasDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	sources := filepath.Join(aliasDir, "sort", "sources.txt")
	const sourceURL = "https://cached.example/list.txt"
	const manifest = sourceURL + "\n"
	if err := os.WriteFile(sources, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(root, "cache")
	writeCachedSource(t, cacheDir, sourceURL, "||cached.example^\n")
	err := runWithContext(context.Background(), sources, "", filepath.Join(root, "filters.txt"), buildDir, cacheDir, "", false, filter.DefaultSortChunkBytes)
	if err == nil || !strings.Contains(err.Error(), "must not alias or overlap") {
		t.Fatalf("run error=%v, want symlink-resolved staging overlap rejection", err)
	}
	got, readErr := os.ReadFile(sources)
	if readErr != nil {
		t.Fatalf("source manifest was removed during preflight: %v", readErr)
	}
	if string(got) != manifest {
		t.Fatalf("source manifest changed: %q", got)
	}
}

func TestRunRejectsSymlinkedRejectedReportPath(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.txt")
	buildDir := filepath.Join(dir, "work")
	output := filepath.Join(dir, "filters.txt")
	const sourceURL = "https://example.com/list.txt"
	if err := os.WriteFile(sources, []byte(sourceURL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "outside.txt")
	const sentinel = "preserve this unrelated file\n"
	if err := os.WriteFile(outside, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	reportPath := rejectedReportPath(buildDir, sourceURL)
	if err := os.Symlink(outside, reportPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	err := runWithContext(context.Background(), sources, "", output, buildDir, "", "", false, filter.DefaultSortChunkBytes)
	if err == nil || !strings.Contains(err.Error(), "source rejection report path must not be a symlink") {
		t.Fatalf("run error=%v, want symlinked report-path rejection", err)
	}
	got, readErr := os.ReadFile(outside)
	if readErr != nil || string(got) != sentinel {
		t.Fatalf("unrelated symlink target changed: got=%q err=%v", got, readErr)
	}
}

func TestRunRejectsSymlinkedSortDirectoryBeforeCleaningIt(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.txt")
	buildDir := filepath.Join(dir, "work")
	output := filepath.Join(dir, "filters.txt")
	if err := os.WriteFile(sources, []byte("https://example.com/list.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	externalDir := filepath.Join(dir, "external")
	if err := os.MkdirAll(externalDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinelPath := filepath.Join(externalDir, ".chunk-000000.txt")
	const sentinel = "preserve external scratch data\n"
	if err := os.WriteFile(sentinelPath, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalDir, filepath.Join(buildDir, "sort")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	err := runWithContext(context.Background(), sources, "", output, buildDir, "", "", false, filter.DefaultSortChunkBytes)
	if err == nil || !strings.Contains(err.Error(), "sort temporary directory path must not be a symlink") {
		t.Fatalf("run error=%v, want symlinked sort-directory rejection", err)
	}
	got, readErr := os.ReadFile(sentinelPath)
	if readErr != nil || string(got) != sentinel {
		t.Fatalf("external sort target changed: got=%q err=%v", got, readErr)
	}
}

func TestRunRejectsNonDirectorySortPathWithoutDeletingIt(t *testing.T) {
	dir := t.TempDir()
	sources := filepath.Join(dir, "sources.txt")
	buildDir := filepath.Join(dir, "work")
	output := filepath.Join(dir, "filters.txt")
	if err := os.WriteFile(sources, []byte("https://example.com/list.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(buildDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sortPath := filepath.Join(buildDir, "sort")
	const sentinel = "preserve unexpected file\n"
	if err := os.WriteFile(sortPath, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}

	err := runWithContext(context.Background(), sources, "", output, buildDir, "", "", false, filter.DefaultSortChunkBytes)
	if err == nil || !strings.Contains(err.Error(), "sort temporary directory path is not a directory") {
		t.Fatalf("run error=%v, want non-directory sort-path rejection", err)
	}
	got, readErr := os.ReadFile(sortPath)
	if readErr != nil || string(got) != sentinel {
		t.Fatalf("unexpected sort-path file changed: got=%q err=%v", got, readErr)
	}
}

func TestRunRejectsOutputAliasedThroughSymlinkThenParent(t *testing.T) {
	root := t.TempDir()
	realDir := filepath.Join(root, "real", "sub")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	aliasDir := filepath.Join(root, "alias")
	if err := os.Symlink(realDir, aliasDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	sources := filepath.Join(root, "real", "sources.txt")
	const sourceURL = "https://cached.example/list.txt"
	const manifest = sourceURL + "\n"
	if err := os.WriteFile(sources, []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	cacheDir := filepath.Join(root, "cache")
	writeCachedSource(t, cacheDir, sourceURL, "||cached.example^\n")

	// Keep the raw "alias/.." spelling: filepath.Join would clean it before
	// the path resolver could apply symlink-aware filesystem semantics.
	output := aliasDir + string(os.PathSeparator) + ".." + string(os.PathSeparator) + "sources.txt"
	err := runWithContext(context.Background(), sources, "", output, filepath.Join(root, "work"), cacheDir, "", false, filter.DefaultSortChunkBytes)
	if err == nil || !strings.Contains(err.Error(), "source manifest and output paths must not alias") {
		t.Fatalf("run error=%v, want symlink/parent path-alias rejection", err)
	}
	got, readErr := os.ReadFile(sources)
	if readErr != nil || string(got) != manifest {
		t.Fatalf("source manifest changed during alias preflight: got=%q err=%v", got, readErr)
	}
}

func TestWriteBuildSummaryDoesNotModifyExternalHardLink(t *testing.T) {
	dir := t.TempDir()
	external := filepath.Join(dir, "external.txt")
	summary := filepath.Join(dir, "build-summary.env")
	const externalContents = "preserve external data\n"
	if err := os.WriteFile(external, []byte(externalContents), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(external, summary); err != nil {
		t.Skipf("hard links unavailable: %v", err)
	}

	const summaryContents = "sources_configured=1\nsources_succeeded=1\n"
	if err := writeBuildSummary(summary, []byte(summaryContents)); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(external); err != nil || string(got) != externalContents {
		t.Fatalf("external hard-link target changed: got=%q err=%v", got, err)
	}
	if got, err := os.ReadFile(summary); err != nil || string(got) != summaryContents {
		t.Fatalf("summary=%q err=%v, want atomically published contents", got, err)
	}
}

func TestWriteBuildSummaryFailedRenameRemovesTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	summary := filepath.Join(dir, "build-summary.env")
	if err := os.Mkdir(summary, 0o755); err != nil {
		t.Fatal(err)
	}
	const sentinel = "keep directory contents\n"
	if err := os.WriteFile(filepath.Join(summary, "sentinel"), []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := writeBuildSummary(summary, []byte("sources_configured=1\n")); err == nil {
		t.Fatal("writeBuildSummary succeeded when rename destination was a directory")
	}
	if got, err := os.ReadFile(filepath.Join(summary, "sentinel")); err != nil || string(got) != sentinel {
		t.Fatalf("existing destination directory changed: got=%q err=%v", got, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(summary) {
		t.Fatalf("temporary summary leaked after failed rename: entries=%v", entries)
	}
}

func TestPublishBuildSummaryRejectsReplacedTemporaryPath(t *testing.T) {
	for _, replacement := range []string{"symlink", "hard link"} {
		t.Run(replacement, func(t *testing.T) {
			dir := t.TempDir()
			tmp, err := os.CreateTemp(dir, ".build-summary.env.tmp-*")
			if err != nil {
				t.Fatal(err)
			}
			tmpPath := tmp.Name()
			defer os.Remove(tmpPath)
			if _, err := tmp.WriteString("intended summary\n"); err != nil {
				t.Fatal(err)
			}
			originalInfo, err := tmp.Stat()
			if err != nil {
				t.Fatal(err)
			}
			if err := tmp.Close(); err != nil {
				t.Fatal(err)
			}

			external := filepath.Join(dir, "external.txt")
			const externalContents = "preserve external data\n"
			if err := os.WriteFile(external, []byte(externalContents), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(tmpPath); err != nil {
				t.Fatal(err)
			}
			switch replacement {
			case "symlink":
				if err := os.Symlink(external, tmpPath); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			case "hard link":
				if err := os.Link(external, tmpPath); err != nil {
					t.Skipf("hard links unavailable: %v", err)
				}
			}

			summary := filepath.Join(dir, "build-summary.env")
			if err := publishBuildSummary(tmpPath, summary, originalInfo); err == nil {
				t.Fatal("publishBuildSummary accepted a replaced temporary path")
			}
			if _, err := os.Lstat(summary); !os.IsNotExist(err) {
				t.Fatalf("summary destination exists after rejected replacement: err=%v", err)
			}
			if got, err := os.ReadFile(external); err != nil || string(got) != externalContents {
				t.Fatalf("external target changed: got=%q err=%v", got, err)
			}
		})
	}
}

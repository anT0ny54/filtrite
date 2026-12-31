package filter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type cancelAfterErrChecksContext struct {
	context.Context
	cancel   context.CancelFunc
	checks   int
	cancelAt int
}

func (c *cancelAfterErrChecksContext) Err() error {
	c.checks++
	if c.checks == c.cancelAt {
		c.cancel()
	}
	return c.Context.Err()
}

func TestExternalSorterFinishContextCancellationPreservesOutput(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "filters.txt")
	const sentinel = "previous output\n"
	if err := os.WriteFile(output, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	sorter, err := NewExternalSorter(filepath.Join(dir, "sort"), 8)
	if err != nil {
		t.Fatal(err)
	}
	if err := sorter.Add("||example.com^"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := sorter.FinishContext(ctx, output); !errors.Is(err, context.Canceled) {
		t.Fatalf("FinishContext error=%v, want context.Canceled", err)
	}
	got, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != sentinel {
		t.Fatalf("output changed after canceled sort: got %q, want %q", got, sentinel)
	}
}

func TestExternalSorterMergesDeduplicatesAndGuardsBareDomains(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "filters.txt")
	sorter, err := NewExternalSorter(filepath.Join(dir, "sort"), 24)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{
		"||z.example^",
		"||a.example^$third-party",
		"||a.example^",
		"||b.example/path",
		"||z.example^",
	} {
		if err := sorter.Add(rule); err != nil {
			t.Fatal(err)
		}
	}
	result, err := sorter.FinishContext(context.Background(), output)
	if err != nil {
		t.Fatal(err)
	}
	if result.Rules != 3 || result.Duplicates != 2 {
		t.Fatalf("result=%+v, want 3 rules and 2 duplicates", result)
	}
	got, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	want := "||a.example^$third-party\n||b.example/path\n||z.example^$third-party\n"
	if string(got) != want {
		t.Fatalf("output=%q, want %q", got, want)
	}
	if info, err := os.Stat(output); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("generated filter permissions=%v err=%v, want 0644", info, err)
	}
}

func TestExternalSorterForcesMultipleChunks(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "filters.txt")
	sorter, err := NewExternalSorter(filepath.Join(dir, "sort"), 8)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{"||d.example/path", "||a.example/path", "||c.example/path", "||b.example/path", "||a.example/path"} {
		if err := sorter.Add(rule); err != nil {
			t.Fatal(err)
		}
	}
	result, err := sorter.FinishContext(context.Background(), output)
	if err != nil {
		t.Fatal(err)
	}
	if result.Rules != 4 || result.Duplicates != 1 {
		t.Fatalf("result=%+v, want 4 rules and 1 duplicate", result)
	}
	gotText, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(gotText), "\n"), "\n")
	want := []string{"||a.example/path", "||b.example/path", "||c.example/path", "||d.example/path"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rules=%v, want %v", got, want)
	}
}

func TestExternalSorterRejectsUseAfterFinish(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "filters.txt")
	sorter, err := NewExternalSorter(filepath.Join(dir, "sort"), 24)
	if err != nil {
		t.Fatal(err)
	}
	if err := sorter.Add("||example.com^"); err != nil {
		t.Fatal(err)
	}
	if _, err := sorter.FinishContext(context.Background(), output); err != nil {
		t.Fatal(err)
	}
	if err := sorter.Add("||another.example^"); err == nil {
		t.Fatal("Add after Finish succeeded")
	}
	if _, err := sorter.FinishContext(context.Background(), output); err == nil {
		t.Fatal("second Finish succeeded")
	}
}

func TestExternalSorterScalesInitialCapacityForSmallChunks(t *testing.T) {
	sorter, err := NewExternalSorter(t.TempDir(), 8)
	if err != nil {
		t.Fatal(err)
	}
	if cap(sorter.rules) != 1 {
		t.Fatalf("initial rule capacity=%d, want 1 for an 8-byte chunk", cap(sorter.rules))
	}
}

func TestExternalSorterFlushesOversizedSingleRuleImmediatelyAndReleasesIt(t *testing.T) {
	dir := t.TempDir()
	sorter, err := NewExternalSorter(filepath.Join(dir, "sort"), 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := sorter.Add("||large.example/" + strings.Repeat("x", 128)); err != nil {
		t.Fatal(err)
	}
	if len(sorter.rules) != 0 || len(sorter.chunks) != 1 {
		t.Fatalf("after oversized Add: buffered rules=%d chunks=%d, want 0 and 1", len(sorter.rules), len(sorter.chunks))
	}
	for i, rule := range sorter.rules[:cap(sorter.rules)] {
		if rule != "" {
			t.Fatalf("sorter retained flushed rule reference at slot %d", i)
		}
	}
}

func TestExternalSorterDoesNotFollowPreexistingChunkLinks(t *testing.T) {
	for _, linkType := range []string{"symlink", "hardlink"} {
		t.Run(linkType, func(t *testing.T) {
			dir := t.TempDir()
			sortDir := filepath.Join(dir, "sort")
			if err := os.Mkdir(sortDir, 0o755); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(dir, "outside.txt")
			const sentinel = "preserve external data\n"
			if err := os.WriteFile(target, []byte(sentinel), 0o644); err != nil {
				t.Fatal(err)
			}
			staleChunk := filepath.Join(sortDir, ".chunk-000000.txt")
			switch linkType {
			case "symlink":
				if err := os.Symlink(target, staleChunk); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			case "hardlink":
				if err := os.Link(target, staleChunk); err != nil {
					t.Skipf("hard links unavailable: %v", err)
				}
			}

			sorter, err := NewExternalSorter(sortDir, 8)
			if err != nil {
				t.Fatal(err)
			}
			if err := sorter.Add("||safe.example/path"); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(dir, "filters.txt")
			if _, err := sorter.FinishContext(context.Background(), output); err != nil {
				t.Fatal(err)
			}

			if got, err := os.ReadFile(target); err != nil || string(got) != sentinel {
				t.Fatalf("external chunk target changed: got=%q err=%v", got, err)
			}
			if _, err := os.Lstat(staleChunk); err != nil {
				t.Fatalf("pre-existing scratch entry was unexpectedly removed: %v", err)
			}
			got, err := os.ReadFile(output)
			if err != nil || string(got) != "||safe.example/path\n" {
				t.Fatalf("output=%q err=%v, want normalized sorted rule", got, err)
			}
		})
	}
}

func TestExternalSorterMergesBeyondFanInAndDeduplicatesAcrossGroups(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "filters.txt")
	sorter, err := NewExternalSorter(filepath.Join(dir, "sort"), 1)
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < maxMergeFanIn+1; i++ {
		var rule string
		switch i {
		case 0:
			rule = "||duplicate.example^$third-party"
		case maxMergeFanIn:
			rule = "||duplicate.example^"
		default:
			rule = "||rule-" + fmt.Sprintf("%03d", i) + ".example/path"
		}
		if err := sorter.Add(rule); err != nil {
			t.Fatal(err)
		}
	}

	result, err := sorter.FinishContext(context.Background(), output)
	if err != nil {
		t.Fatal(err)
	}
	if result.Rules != maxMergeFanIn || result.Duplicates != 1 {
		t.Fatalf("result=%+v, want %d rules and 1 duplicate across merge groups", result, maxMergeFanIn)
	}
	got, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	if len(lines) != maxMergeFanIn {
		t.Fatalf("output has %d lines, want %d", len(lines), maxMergeFanIn)
	}
	for i := 1; i < len(lines); i++ {
		if lines[i-1] > lines[i] {
			t.Fatalf("output is not sorted at line %d: %q > %q", i+1, lines[i-1], lines[i])
		}
	}
}

func TestExternalSorterCancelsDuringIntermediateMergeAndPreservesOutput(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "filters.txt")
	const sentinel = "previous output\n"
	if err := os.WriteFile(output, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	sorter, err := NewExternalSorter(filepath.Join(dir, "sort"), 1)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxMergeFanIn+1; i++ {
		if err := sorter.Add(fmt.Sprintf("||rule-%03d.example/path", i)); err != nil {
			t.Fatal(err)
		}
	}

	baseCtx, cancel := context.WithCancel(context.Background())
	ctx := &cancelAfterErrChecksContext{Context: baseCtx, cancel: cancel, cancelAt: 6}
	if _, err := sorter.FinishContext(ctx, output); !errors.Is(err, context.Canceled) {
		t.Fatalf("FinishContext error=%v, want context.Canceled during merge", err)
	}
	got, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != sentinel {
		t.Fatalf("output changed after canceled intermediate merge: got %q, want %q", got, sentinel)
	}
}

// Temporary publication files are named after the destination and must never
// survive: after a successful publish, or after a failed rename, the directory
// must contain only the expected entries.
func TestExternalSorterTemporaryFileNamedAfterOutputAndNeverLeaked(t *testing.T) {
	leftoverTemps := func(t *testing.T, dir string) []string {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var left []string
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp-") {
				left = append(left, e.Name())
			}
		}
		return left
	}

	t.Run("successful publish", func(t *testing.T) {
		dir := t.TempDir()
		output := filepath.Join(dir, "adblock.txt")
		sorter, err := NewExternalSorter(filepath.Join(dir, "sort"), 8)
		if err != nil {
			t.Fatal(err)
		}
		if err := sorter.Add("||example.com/path"); err != nil {
			t.Fatal(err)
		}
		if _, err := sorter.FinishContext(context.Background(), output); err != nil {
			t.Fatal(err)
		}
		if left := leftoverTemps(t, dir); len(left) != 0 {
			t.Fatalf("temporary files left after publish: %v", left)
		}
		if got, err := os.ReadFile(output); err != nil || string(got) != "||example.com/path\n" {
			t.Fatalf("output=%q err=%v", got, err)
		}
	})

	t.Run("failed rename removes temporary file", func(t *testing.T) {
		dir := t.TempDir()
		// A directory at the destination makes the final rename fail after the
		// temporary file has been fully written and closed.
		output := filepath.Join(dir, "adblock.txt")
		if err := os.Mkdir(output, 0o755); err != nil {
			t.Fatal(err)
		}
		sorter, err := NewExternalSorter(filepath.Join(dir, "sort"), 8)
		if err != nil {
			t.Fatal(err)
		}
		if err := sorter.Add("||example.com/path"); err != nil {
			t.Fatal(err)
		}
		if _, err := sorter.FinishContext(context.Background(), output); err == nil {
			t.Fatal("FinishContext succeeded although the destination is a directory")
		}
		if left := leftoverTemps(t, dir); len(left) != 0 {
			t.Fatalf("temporary files left after failed publish: %v", left)
		}
	})
}

func TestPublishSortedOutputRejectsReplacedTemporaryPath(t *testing.T) {
	for _, replacement := range []string{"symlink", "hardlink"} {
		t.Run(replacement, func(t *testing.T) {
			dir := t.TempDir()
			tmp, err := os.CreateTemp(dir, ".filters.txt.tmp-*")
			if err != nil {
				t.Fatal(err)
			}
			tmpPath := tmp.Name()
			if _, err := tmp.WriteString("generated rules\n"); err != nil {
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
			output := filepath.Join(dir, "filters.txt")
			const sentinel = "preserve external data\n"
			if err := os.WriteFile(external, []byte(sentinel), 0o600); err != nil {
				t.Fatal(err)
			}
			const previousOutput = "preserve previous filter output\n"
			if err := os.WriteFile(output, []byte(previousOutput), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(tmpPath); err != nil {
				t.Fatal(err)
			}
			if replacement == "symlink" {
				if err := os.Symlink(external, tmpPath); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			} else if err := os.Link(external, tmpPath); err != nil {
				t.Skipf("hard links unavailable: %v", err)
			}

			err = publishSortedOutput(tmpPath, output, originalInfo)
			if err == nil || !strings.Contains(err.Error(), "temporary generated filter list") {
				t.Fatalf("publishSortedOutput error=%v, want temporary-file identity rejection", err)
			}
			if got, readErr := os.ReadFile(output); readErr != nil || string(got) != previousOutput {
				t.Fatalf("previous filter output was replaced: got=%q err=%v", got, readErr)
			}
			if got, readErr := os.ReadFile(external); readErr != nil || string(got) != sentinel {
				t.Fatalf("external target content changed: got=%q err=%v", got, readErr)
			}
			if info, statErr := os.Stat(external); statErr != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("external target permissions changed: info=%v err=%v", info, statErr)
			}
		})
	}
}

// countdownErrContext reports cancellation after a fixed number of Err calls,
// letting a test stop mergeRound precisely at the start of a later group.
type countdownErrContext struct {
	context.Context
	remaining int
}

func (c *countdownErrContext) Err() error {
	if c.remaining <= 0 {
		return context.Canceled
	}
	c.remaining--
	return nil
}

// A failure in a later merge group must leave the cleanup list naming only
// files that still exist: inputs already merged and deleted are dropped, and
// the completed group's output stays tracked.
func TestMergeRoundFailureKeepsCleanupListAccurate(t *testing.T) {
	dir := t.TempDir()
	sorter, err := NewExternalSorter(filepath.Join(dir, "sort"), 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{"||a.example/x", "||b.example/x"} {
		if err := sorter.Add(rule); err != nil {
			t.Fatal(err)
		}
	}
	inputs := append([]string(nil), sorter.chunks...)
	if len(inputs) != 2 {
		t.Fatalf("setup produced %d chunks, want 2", len(inputs))
	}
	// Calls per single-chunk group: group start, merge start, open loop, first
	// iteration. Four passing calls therefore complete group one and cancel at
	// the start of group two.
	ctx := &countdownErrContext{Context: context.Background(), remaining: 4}
	if _, err := sorter.mergeRound(ctx, inputs, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("mergeRound error=%v, want context.Canceled", err)
	}
	for _, path := range sorter.chunks {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("cleanup list names a missing file %s: %v", path, err)
		}
	}
	if _, err := os.Stat(inputs[0]); !os.IsNotExist(err) {
		t.Fatalf("merged input still exists: %v", err)
	}
	if len(sorter.chunks) != 2 {
		t.Fatalf("cleanup list=%v, want the unmerged input and the completed output", sorter.chunks)
	}
}

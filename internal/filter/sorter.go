package filter

import (
	"bufio"
	"container/heap"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"filtrite/internal/pathutil"
)

// DefaultSortChunkBytes bounds the in-memory rule set used by the production
// builder before an external sort/merge. Keeping this small leaves most RAM
// available for the converter and the rest of the CI/build environment.
const DefaultSortChunkBytes int64 = 8 << 20

// maxMergeFanIn bounds how many chunk files a single merge pass opens at
// once. Rule sets whose chunk count stays at or under this merge in exactly
// one pass; larger sets merge in bounded multi-pass rounds so peak
// file-descriptor usage never scales with the number of chunks.
const maxMergeFanIn = 256

const initialRuleCapacity = 4096

type SortResult struct {
	Rules      int
	Duplicates int
}

type ExternalSorter struct {
	dir        string
	chunkBytes int64
	rules      []string
	bytes      int64
	duplicates int
	chunks     []string
	finished   bool
}

func NewExternalSorter(dir string, chunkBytes int64) (*ExternalSorter, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("sort directory is empty")
	}
	if chunkBytes <= 0 {
		// Same policy as runWithContext() in cmd/legacy-filter-builder: silent
		// coercion to the default hides caller mistakes, so reject them.
		return nil, fmt.Errorf("sort chunk size must be positive")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create sort directory: %w", err)
	}
	// Keep the default chunk's fast preallocation, but don't reserve space
	// for thousands of string headers when a caller deliberately configures a
	// tiny chunk for low-memory operation or deterministic tests.
	capacity := initialRuleCapacity
	if chunkBytes < int64(initialRuleCapacity*32) {
		capacity = int(chunkBytes / 32)
		if capacity < 1 {
			capacity = 1
		}
	}
	return &ExternalSorter{
		dir:        dir,
		chunkBytes: chunkBytes,
		rules:      make([]string, 0, capacity),
	}, nil
}

func (s *ExternalSorter) Add(rule string) error {
	if s == nil {
		return fmt.Errorf("external sorter is nil")
	}
	if s.finished {
		return fmt.Errorf("external sorter is already finished")
	}
	if rule == "" {
		return nil
	}

	// Apply Chromium's required bare-domain guard before sorting/deduplication.
	// Doing this at ingestion time means a bare-domain rule and an already
	// guarded equivalent collapse into the same canonical string without a
	// second global in-memory map.
	rule = optimizeRule(rule)
	ruleBytes := int64(len(rule)) + 1 // include the newline stored in chunks
	if len(s.rules) > 0 && s.bytes+ruleBytes > s.chunkBytes {
		if err := s.flushChunk(); err != nil {
			return err
		}
	}
	s.rules = append(s.rules, rule)
	s.bytes += ruleBytes
	// A single rule may be larger than a caller's configured chunk. Keep it
	// as a standalone disk chunk instead of retaining it in the in-memory
	// batch until another rule arrives or FinishContext is called.
	if ruleBytes > s.chunkBytes {
		return s.flushChunk()
	}
	return nil
}

// FinishContext sorts and atomically publishes the generated rules unless ctx
// is canceled before the publication boundary. The existing output is left
// untouched when cancellation is observed.
func (s *ExternalSorter) FinishContext(ctx context.Context, output string) (result SortResult, err error) {
	if err := ctx.Err(); err != nil {
		return SortResult{}, err
	}
	if s == nil {
		return SortResult{}, fmt.Errorf("external sorter is nil")
	}
	if s.finished {
		return SortResult{}, fmt.Errorf("external sorter is already finished")
	}
	s.finished = true
	defer func() {
		for _, path := range s.chunks {
			_ = os.Remove(path)
		}
	}()

	if err := s.flushChunk(); err != nil {
		return SortResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return SortResult{}, fmt.Errorf("sort canceled: %w", err)
	}
	if len(s.chunks) == 0 {
		return SortResult{}, fmt.Errorf("no compatible rules generated")
	}
	result.Duplicates = s.duplicates

	outDir := filepath.Dir(output) // never empty: "." for a bare filename
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return SortResult{}, fmt.Errorf("create output directory: %w", err)
	}

	tmp, err := os.CreateTemp(outDir, "."+filepath.Base(output)+".tmp-*")
	if err != nil {
		return SortResult{}, err
	}
	tmpPath := tmp.Name()
	tmpInfo, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return SortResult{}, fmt.Errorf("inspect temporary generated filter list: %w", err)
	}
	// Remove the temporary file on every failure path. Once it has been renamed
	// onto output it no longer exists under tmpPath, so skip the second removal.
	tmpPublished := false
	defer func() {
		_ = tmp.Close() // no-op after the explicit Close below; covers early errors
		if !tmpPublished {
			_ = os.Remove(tmpPath)
		}
	}()

	// Merge in bounded rounds until few enough chunks remain for the final
	// single-pass merge. Intermediate rounds must NOT deduplicate: a
	// duplicate pair can live in two different groups, and only the final
	// pass sees the whole stream, so collapsing early would corrupt the
	// duplicate count and could emit a rule twice.
	chunks := s.chunks
	for len(chunks) > maxMergeFanIn {
		chunks, err = s.mergeRound(ctx, chunks, maxMergeFanIn)
		if err != nil {
			return SortResult{}, err
		}
	}

	w := bufio.NewWriterSize(tmp, 1<<20)
	mergedRules, mergedDuplicates, err := mergeToWriterContext(ctx, chunks, w, true)
	if err != nil {
		return SortResult{}, err
	}
	result.Rules = mergedRules
	result.Duplicates += mergedDuplicates

	if err := w.Flush(); err != nil {
		return SortResult{}, fmt.Errorf("flush generated filter list: %w", err)
	}
	// Change permissions through the original descriptor, never by pathname:
	// a replaced temporary directory entry must not let chmod modify an
	// unrelated symlink or hard-link target.
	if err := tmp.Chmod(0o644); err != nil {
		return SortResult{}, fmt.Errorf("set generated filter list permissions: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return SortResult{}, fmt.Errorf("sync generated filter list: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return SortResult{}, fmt.Errorf("close generated filter list: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return SortResult{}, fmt.Errorf("sort canceled before publication: %w", err)
	}
	if err := publishSortedOutput(tmpPath, output, tmpInfo); err != nil {
		return SortResult{}, fmt.Errorf("publish generated filter list: %w", err)
	}
	tmpPublished = true
	return result, nil
}

// publishSortedOutput refuses to publish a temporary path that no longer
// names the regular file created by FinishContext. The descriptor-based chmod
// happens before this check, so a substituted path cannot redirect permissions
// to an unrelated target.
func publishSortedOutput(tmpPath, output string, original os.FileInfo) error {
	return pathutil.PublishTemp("temporary generated filter list", tmpPath, output, original)
}

// mergeRound merges consecutive groups of at most fanIn sorted chunks into
// single sorted intermediate chunks (without deduplication) and returns the
// replacement chunk list. Consumed input chunks are removed immediately;
// intermediate chunks are tracked on s.chunks so FinishContext's deferred cleanup
// still removes them on any error path.
func (s *ExternalSorter) mergeRound(ctx context.Context, chunks []string, fanIn int) ([]string, error) {
	next := make([]string, 0, (len(chunks)+fanIn-1)/fanIn)
	// Inputs leave the cleanup list once their group has been merged and
	// deleted. The deferred update runs on every return path, so a failure in a
	// later group still leaves the cleanup list accurate.
	var consumed []string
	defer func() {
		s.chunks = dropChunkPaths(s.chunks, consumed)
	}()
	for start := 0; start < len(chunks); start += fanIn {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("sort canceled during merge: %w", err)
		}
		end := start + fanIn
		if end > len(chunks) {
			end = len(chunks)
		}
		group := chunks[start:end]

		merged, err := os.CreateTemp(s.dir, ".merge-*.txt")
		if err != nil {
			return nil, fmt.Errorf("create merge chunk: %w", err)
		}
		w := bufio.NewWriterSize(merged, 1<<20)
		if _, _, err := mergeToWriterContext(ctx, group, w, false); err != nil {
			_ = merged.Close()
			_ = os.Remove(merged.Name())
			return nil, err
		}
		if err := w.Flush(); err != nil {
			_ = merged.Close()
			_ = os.Remove(merged.Name())
			return nil, fmt.Errorf("flush merge chunk: %w", err)
		}
		if err := merged.Close(); err != nil {
			_ = os.Remove(merged.Name())
			return nil, fmt.Errorf("close merge chunk: %w", err)
		}
		next = append(next, merged.Name())
		s.chunks = append(s.chunks, merged.Name())
		for _, path := range group {
			_ = os.Remove(path)
		}
		consumed = append(consumed, group...)
	}
	return next, nil
}

// dropChunkPaths removes paths from a cleanup list in a single pass.
func dropChunkPaths(chunks, paths []string) []string {
	if len(paths) == 0 {
		return chunks
	}
	drop := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		drop[path] = struct{}{}
	}
	return slices.DeleteFunc(chunks, func(path string) bool {
		_, ok := drop[path]
		return ok
	})
}

// mergeToWriterContext k-way merges the sorted chunk files into w and returns
// the number of rules written and duplicates collapsed. It checks ctx while
// opening chunks and processing merged lines. When dedupe is false the output
// is a pure sort-merge (used for intermediate rounds, where duplicates
// spanning groups must survive until the final pass). The caller owns the
// chunk files: this function opens and closes them but never removes them.
func mergeToWriterContext(ctx context.Context, chunks []string, w *bufio.Writer, dedupe bool) (rules int, duplicates int, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, fmt.Errorf("sort canceled during merge: %w", err)
	}
	files := make([]*os.File, len(chunks))
	defer func() {
		for _, f := range files {
			if f != nil {
				_ = f.Close()
			}
		}
	}()

	h := make(mergeHeap, 0, len(chunks))
	for i, path := range chunks {
		if i%16 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, 0, fmt.Errorf("sort canceled during merge: %w", err)
			}
		}
		f, err := os.Open(path)
		if err != nil {
			return 0, 0, fmt.Errorf("open sort chunk %s: %w", path, err)
		}
		files[i] = f
		reader := bufio.NewReaderSize(f, 64<<10)
		line, err := nextChunkLine(reader)
		if err == io.EOF {
			continue
		}
		if err != nil {
			return 0, 0, fmt.Errorf("read sort chunk %s: %w", path, err)
		}
		heap.Push(&h, mergeItem{line: line, reader: reader})
	}

	last := ""
	iterations := 0
	for h.Len() > 0 {
		if iterations%256 == 0 {
			if err := ctx.Err(); err != nil {
				return 0, 0, fmt.Errorf("sort canceled during merge: %w", err)
			}
		}
		iterations++
		// Work on the heap root in place: replacing it and calling heap.Fix
		// costs one sift-down instead of a Pop plus a Push per line.
		line := h[0].line
		if dedupe && line == last {
			duplicates++
		} else {
			if err := writeLine(w, line); err != nil {
				return 0, 0, fmt.Errorf("write merged rules: %w", err)
			}
			rules++
			last = line
		}

		next, err := nextChunkLine(h[0].reader)
		switch {
		case err == nil:
			h[0].line = next
			heap.Fix(&h, 0)
		case err == io.EOF:
			heap.Pop(&h)
		default:
			return 0, 0, fmt.Errorf("read merged sort chunk: %w", err)
		}
	}
	return rules, duplicates, nil
}

func (s *ExternalSorter) flushChunk() error {
	if len(s.rules) == 0 {
		return nil
	}
	slices.Sort(s.rules)
	n := len(s.rules)
	s.rules = slices.Compact(s.rules)
	s.duplicates += n - len(s.rules)

	// Use an exclusive, unpredictable name instead of os.Create on a
	// predictable path. A reused scratch directory may contain stale entries;
	// following one of those symlinks or truncating a hard link could modify
	// a file outside the sort workspace.
	f, err := os.CreateTemp(s.dir, ".chunk-*.txt")
	if err != nil {
		return fmt.Errorf("create sort chunk: %w", err)
	}
	path := f.Name()
	w := bufio.NewWriterSize(f, 1<<20)
	for _, rule := range s.rules {
		if err := writeLine(w, rule); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return fmt.Errorf("write sort chunk: %w", err)
		}
	}
	if err := w.Flush(); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return fmt.Errorf("flush sort chunk: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("close sort chunk: %w", err)
	}
	s.chunks = append(s.chunks, path)
	// Reslicing alone retains references to every string in the backing
	// array. Clear them so flushed chunks can be reclaimed before the sorter
	// finishes processing the next batch.
	clear(s.rules)
	s.rules = s.rules[:0]
	s.bytes = 0
	return nil
}

type mergeItem struct {
	line   string
	reader *bufio.Reader
}

type mergeHeap []mergeItem

func (h mergeHeap) Len() int           { return len(h) }
func (h mergeHeap) Less(i, j int) bool { return h[i].line < h[j].line }
func (h mergeHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *mergeHeap) Push(x any)        { *h = append(*h, x.(mergeItem)) }
func (h *mergeHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

func writeLine(w *bufio.Writer, s string) error {
	if _, err := w.WriteString(s); err != nil {
		return err
	}
	return w.WriteByte('\n')
}

func nextChunkLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if len(line) > 0 {
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")
		if err == io.EOF {
			return line, nil
		}
	}
	if err != nil {
		return "", err
	}
	return line, nil
}

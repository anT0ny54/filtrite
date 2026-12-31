package download

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// remainingBytes reports the unreserved balance; only tests need to inspect it.
func (b *byteBudget) remainingBytes() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.remaining
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type cancelOnEOFReader struct {
	io.Reader
	cancel context.CancelFunc
}

func (r cancelOnEOFReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		r.cancel()
	}
	return n, err
}

type replaceDownloadTempOnEOFReader struct {
	data       []byte
	dir        string
	tempPrefix string
	target     string
	mode       string
	sent       bool
	replaced   bool
}

func (r *replaceDownloadTempOnEOFReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, r.data), nil
	}
	if !r.replaced {
		r.replaced = true
		entries, err := os.ReadDir(r.dir)
		if err != nil {
			return 0, err
		}
		var tempPath string
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), r.tempPrefix) {
				tempPath = filepath.Join(r.dir, entry.Name())
				break
			}
		}
		if tempPath == "" {
			return 0, errors.New("download temporary file not found")
		}
		if err := os.Remove(tempPath); err != nil {
			return 0, err
		}
		switch r.mode {
		case "symlink":
			if err := os.Symlink(r.target, tempPath); err != nil {
				return 0, err
			}
		case "hardlink":
			if err := os.Link(r.target, tempPath); err != nil {
				return 0, err
			}
		default:
			return 0, errors.New("unknown temporary-path replacement mode")
		}
	}
	return 0, io.EOF
}

type cancelAfterErrContext struct {
	context.Context
	cancel   context.CancelFunc
	cancelAt int64
	calls    atomic.Int64
}

func (c *cancelAfterErrContext) Err() error {
	if c.calls.Add(1) >= c.cancelAt {
		c.cancel()
	}
	return c.Context.Err()
}

// seedOversizedCache writes a sparse 50 MiB cache entry for every URL. Each
// entry is at the per-source limit, so together they exceed the manifest budget.
func seedOversizedCache(t *testing.T, cacheDir string, urls []string) {
	t.Helper()
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, u := range urls {
		file, err := os.Create(filepath.Join(cacheDir, SourceName(u)+".txt"))
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Truncate(50 << 20); err != nil {
			file.Close()
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// seedCache writes a small valid cache entry for every URL so AllWithCache
// treats them all as cache hits.
func seedCache(t *testing.T, cacheDir string, urls []string) {
	t.Helper()
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, u := range urls {
		path := filepath.Join(cacheDir, SourceName(u)+".txt")
		if err := os.WriteFile(path, []byte("||cached.example^\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGetOnceRejectsReplacedTemporaryDownloadPath(t *testing.T) {
	const (
		sourceURL  = "https://download.example/list.txt"
		bodyText   = "||downloaded.example^\n"
		targetText = "||external.example^\n"
	)
	for _, mode := range []string{"symlink", "hardlink"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "external.txt")
			if err := os.WriteFile(target, []byte(targetText), 0o600); err != nil {
				t.Fatal(err)
			}
			reader := &replaceDownloadTempOnEOFReader{
				data:       []byte(bodyText),
				dir:        root,
				tempPrefix: "." + SourceName(sourceURL) + ".txt.tmp-",
				target:     target,
				mode:       mode,
			}
			client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode:    http.StatusOK,
					Header:        make(http.Header),
					Body:          io.NopCloser(reader),
					ContentLength: int64(len(bodyText)),
					Request:       req,
				}, nil
			})}
			budget := newByteBudget(MaxTotalBytes)

			path, n, err := getOnce(context.Background(), client, sourceURL, root, budget)
			if err == nil || !strings.Contains(err.Error(), "temporary path") {
				t.Fatalf("getOnce error=%v, want temporary-path replacement rejection", err)
			}
			if path != "" || n != int64(len(bodyText)) {
				t.Fatalf("getOnce path=%q bytes=%d, want no path and %d copied bytes", path, n, len(bodyText))
			}
			if !reader.replaced {
				t.Fatal("response reader did not replace the temporary path")
			}
			gotTarget, readErr := os.ReadFile(target)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(gotTarget) != targetText {
				t.Fatalf("external target changed to %q, want %q", gotTarget, targetText)
			}
			final := filepath.Join(root, SourceName(sourceURL)+".txt")
			if _, statErr := os.Lstat(final); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("final cache path stat error=%v, want os.ErrNotExist", statErr)
			}
			entries, readErr := os.ReadDir(root)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 1 || entries[0].Name() != "external.txt" {
				t.Fatalf("directory entries after rejected publication=%v, want only external.txt", entries)
			}
			if got := budget.remainingBytes(); got != MaxTotalBytes {
				t.Fatalf("remaining budget=%d, want full refund %d", got, MaxTotalBytes)
			}
		})
	}
}

func TestAllWithCacheFullyCachedSucceedsWithLiveContext(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	urls := []string{"https://a.example/list.txt", "https://b.example/list.txt"}
	seedCache(t, cacheDir, urls)

	res, err := AllWithCache(context.Background(), urls, filepath.Join(root, "out"), cacheDir, 1, 0, time.Second)
	if err != nil {
		t.Fatalf("err=%v, want success for a live context", err)
	}
	if len(res) != len(urls) {
		t.Fatalf("results=%d, want %d", len(res), len(urls))
	}
	for _, r := range res {
		if r.Err != nil || !r.Cached {
			t.Fatalf("result=%#v, want successful cache hit", r)
		}
	}
}

func TestAllWithCacheFullyCachedHonorsCanceledContext(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	urls := []string{"https://a.example/list.txt", "https://b.example/list.txt"}
	seedCache(t, cacheDir, urls)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := AllWithCache(ctx, urls, filepath.Join(root, "out"), cacheDir, 1, 0, time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled even though every source is cached", err)
	}
	if len(res) != 0 {
		t.Fatalf("results=%#v, want no results when already canceled at entry", res)
	}
}

func TestAllWithCacheCancellationInterruptsLongCacheValidation(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	const sourceURL = "https://cache.example/large-whitespace.txt"
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(cacheDir, SourceName(sourceURL)+".txt")
	content := strings.Repeat(" ", 1<<20) + "||cached.example^\n"
	if err := os.WriteFile(cachePath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	// AllWithCache checks the context at entry and before each cache item;
	// cachedFileContext checks once before opening; htmlErrorContext polls
	// every 4096 runes. Cancel during the whitespace scan, not at entry/exit.
	ctx := &cancelAfterErrContext{Context: base, cancel: cancel, cancelAt: 5}
	results, err := AllWithCache(ctx, []string{sourceURL}, filepath.Join(root, "out"), cacheDir, 1, 0, time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("AllWithCache error=%v, want context.Canceled during cache validation", err)
	}
	if len(results) != 1 || results[0].URL != sourceURL || !errors.Is(results[0].Err, context.Canceled) {
		t.Fatalf("results=%#v, want one canceled result for %s", results, sourceURL)
	}
	if ctx.calls.Load() < ctx.cancelAt {
		t.Fatalf("context Err calls=%d, want cancellation from the periodic cache scan", ctx.calls.Load())
	}
}

func TestGetOnceCancellationDuringResponseValidationRefundsBudget(t *testing.T) {
	root := t.TempDir()
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	body := cancelOnEOFReader{
		Reader: strings.NewReader(strings.Repeat(" ", 1<<20)),
		cancel: cancel,
	}
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        make(http.Header),
			Body:          io.NopCloser(body),
			ContentLength: 1 << 20,
			Request:       req,
		}, nil
	})}
	budget := newByteBudget(MaxTotalBytes)

	path, n, err := getOnce(base, client, "https://example.test/list.txt", root, budget)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("getOnce error=%v, want context.Canceled during response validation", err)
	}
	if path != "" || n != 0 {
		t.Fatalf("getOnce path=%q bytes=%d, want no published response", path, n)
	}
	if got := budget.remainingBytes(); got != MaxTotalBytes {
		t.Fatalf("remaining budget=%d, want full refund %d", got, MaxTotalBytes)
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("temporary response files left after cancellation: %v", entries)
	}
}

func TestGetOnceLateCancellationBeforeCachePublicationRefundsBudget(t *testing.T) {
	root := t.TempDir()
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	const bodyText = "plain text response\n"
	ctx := &cancelAfterErrContext{Context: base, cancel: cancel, cancelAt: 4}
	client := &http.Client{Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        make(http.Header),
			Body:          io.NopCloser(strings.NewReader(bodyText)),
			ContentLength: int64(len(bodyText)),
			Request:       req,
		}, nil
	})}
	budget := newByteBudget(MaxTotalBytes)

	path, n, err := getOnce(ctx, client, "https://example.test/late-cancel.txt", root, budget)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("getOnce error=%v, want cancellation at cache publication boundary", err)
	}
	if path != "" || n != 0 {
		t.Fatalf("getOnce path=%q bytes=%d, want no published response", path, n)
	}
	if got := budget.remainingBytes(); got != MaxTotalBytes {
		t.Fatalf("remaining budget=%d, want full refund %d", got, MaxTotalBytes)
	}
	entries, readErr := os.ReadDir(root)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("temporary response files left after cancellation: %v", entries)
	}
}

func TestAllWithCacheFullyCachedHonorsExpiredDeadline(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	urls := []string{"https://a.example/list.txt"}
	seedCache(t, cacheDir, urls)

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	res, err := AllWithCache(ctx, urls, filepath.Join(root, "out"), cacheDir, 1, 0, time.Second)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v, want context.DeadlineExceeded even though every source is cached", err)
	}
	if len(res) != 0 {
		t.Fatalf("results=%#v, want no results when deadline expired at entry", res)
	}
}

func TestAllWithCacheCancellationMarksCachedResultsFailedWhenDownloadsRemain(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	cachedURL := "https://cached.example/list.txt"
	seedCache(t, cacheDir, []string{cachedURL})

	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	type outcome struct {
		results []Result
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		results, err := AllWithCache(ctx, []string{cachedURL, srv.URL}, filepath.Join(root, "out"), cacheDir, 1, 0, 5*time.Second)
		done <- outcome{results: results, err: err}
	}()
	<-started
	cancel()
	got := <-done
	if !errors.Is(got.err, context.Canceled) {
		t.Fatalf("AllWithCache error=%v, want context.Canceled", got.err)
	}
	if len(got.results) != 2 {
		t.Fatalf("results=%#v, want one result per source", got.results)
	}
	for i, result := range got.results {
		if !errors.Is(result.Err, context.Canceled) {
			t.Errorf("result %d error=%v, want context.Canceled", i, result.Err)
		}
	}
}

// chunkReader hands out data in small fixed-size pieces to force many
// interleavings between concurrent budgetReaders.
type chunkReader struct {
	data  []byte
	chunk int
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := r.chunk
	if n > len(p) {
		n = len(p)
	}
	if n > len(r.data) {
		n = len(r.data)
	}
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

// failAfterReader returns its data, then a fixed error.
type failAfterReader struct {
	data []byte
	err  error
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// zeroReader never makes progress.
type zeroReader struct{ calls int }

func (r *zeroReader) Read([]byte) (int, error) {
	r.calls++
	return 0, nil
}

type gatedReader struct {
	entered chan struct{}
	release chan struct{}
	read    bool
}

func (r *gatedReader) Read(p []byte) (int, error) {
	if r.read {
		return 0, io.EOF
	}
	r.read = true
	close(r.entered)
	<-r.release
	p[0] = 'a'
	return 1, nil
}

func TestBudgetReaderWaitsForInFlightReservation(t *testing.T) {
	budget := newByteBudget(100)
	gate := &gatedReader{entered: make(chan struct{}), release: make(chan struct{})}
	first := &budgetReader{r: gate, budget: budget}
	firstDone := make(chan struct {
		data string
		err  error
	}, 1)
	go func() {
		data, err := io.ReadAll(first)
		firstDone <- struct {
			data string
			err  error
		}{string(data), err}
	}()
	<-gate.entered // The first reader has reserved the entire budget.

	secondReadStarted := make(chan struct{})
	secondBody := strings.NewReader("b")
	secondSource := readerFunc(func(p []byte) (int, error) {
		select {
		case <-secondReadStarted:
		default:
			close(secondReadStarted)
		}
		return secondBody.Read(p)
	})
	second := &budgetReader{r: secondSource, budget: budget}
	secondDone := make(chan struct {
		data string
		err  error
	}, 1)
	go func() {
		data, err := io.ReadAll(second)
		secondDone <- struct {
			data string
			err  error
		}{string(data), err}
	}()
	select {
	case <-secondReadStarted:
		t.Fatal("second source was read while the first reader still held its reservation")
	case <-time.After(25 * time.Millisecond):
	}
	close(gate.release)

	gotFirst := <-firstDone
	gotSecond := <-secondDone
	if gotFirst.err != nil || gotFirst.data != "a" {
		t.Fatalf("first read=%q err=%v, want a successful one-byte read", gotFirst.data, gotFirst.err)
	}
	if gotSecond.err != nil || gotSecond.data != "b" {
		t.Fatalf("second read=%q err=%v, want a successful one-byte read after refund", gotSecond.data, gotSecond.err)
	}
	if got := budget.remainingBytes(); got != 98 {
		t.Fatalf("remaining budget=%d, want 98", got)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestBudgetReaderConcurrentReadersNeverExceedBudget(t *testing.T) {
	const (
		readers = 16
		size    = 1000
		limit   = int64(5000) // far less than readers*size, so they fight over the tail
	)
	budget := newByteBudget(limit)
	accepted := make([]int64, readers)
	errs := make([]error, readers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			r := &budgetReader{r: &chunkReader{data: make([]byte, size), chunk: 7}, budget: budget}
			accepted[i], errs[i] = io.Copy(io.Discard, r)
		}(i)
	}
	close(start)
	wg.Wait()

	var total int64
	failed := 0
	for i := range accepted {
		total += accepted[i]
		if errs[i] != nil {
			if !errors.Is(errs[i], ErrTooLarge) {
				t.Fatalf("reader %d err=%v, want ErrTooLarge", i, errs[i])
			}
			failed++
		}
	}
	if total > limit {
		t.Fatalf("accepted %d bytes, exceeds budget %d", total, limit)
	}
	left := budget.remainingBytes()
	if left < 0 {
		t.Fatalf("budget went negative: %d", left)
	}
	if total+left != limit {
		t.Fatalf("accounting leak: accepted=%d remaining=%d budget=%d", total, left, limit)
	}
	if failed == 0 {
		t.Fatal("expected at least one reader to be rejected when demand exceeds the budget")
	}
}

func TestBudgetReaderInterruptedReadKeepsAccurateAccounting(t *testing.T) {
	budget := newByteBudget(100)
	r := &budgetReader{r: &failAfterReader{data: []byte("0123456789"), err: io.ErrUnexpectedEOF}, budget: budget}
	n, err := io.Copy(io.Discard, r)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err=%v, want io.ErrUnexpectedEOF", err)
	}
	if n != 10 {
		t.Fatalf("n=%d, want 10", n)
	}
	// Only the bytes actually delivered stay charged; the caller (getOnce)
	// refunds them when it discards the failed attempt.
	if got := budget.remainingBytes(); got != 90 {
		t.Fatalf("budget=%d, want 90 (unused reservation refunded)", got)
	}
	budget.refund(n)
	if got := budget.remainingBytes(); got != 100 {
		t.Fatalf("budget after refund=%d, want 100", got)
	}
}

func TestBudgetReaderStopsRepeatedZeroByteReadsWithoutConsumingBudget(t *testing.T) {
	budget := newByteBudget(10)
	zr := &zeroReader{}
	r := &budgetReader{r: zr, budget: budget}
	buf := make([]byte, 8)
	for i := 0; i < maxConsecutiveEmptyReads-1; i++ {
		n, err := r.Read(buf)
		if n != 0 || err != nil {
			t.Fatalf("read %d: n=%d err=%v, want 0,nil before stall limit", i, n, err)
		}
	}
	n, err := r.Read(buf)
	if n != 0 || !errors.Is(err, io.ErrNoProgress) || !strings.Contains(err.Error(), "download stalled") {
		t.Fatalf("terminal read: n=%d err=%v, want bounded stalled-reader error", n, err)
	}
	if zr.calls != maxConsecutiveEmptyReads {
		t.Fatalf("reader calls=%d, want %d", zr.calls, maxConsecutiveEmptyReads)
	}
	if got := budget.remainingBytes(); got != 10 {
		t.Fatalf("budget=%d after zero-byte reads, want 10", got)
	}
}

type shortErrorWriter struct{}

func (shortErrorWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return 1, errors.New("simulated destination write failure")
}

func TestFailedCopyRefundsAllBytesReadAfterShortWrite(t *testing.T) {
	budget := newByteBudget(10)
	reader := &budgetReader{r: strings.NewReader("0123456789"), budget: budget}
	written, err := io.Copy(shortErrorWriter{}, reader)
	if err == nil {
		t.Fatal("io.Copy unexpectedly succeeded with a failing destination")
	}
	if written != 1 {
		t.Fatalf("io.Copy wrote %d bytes, want the writer's one-byte partial write", written)
	}
	if reader.bytesRead != 10 {
		t.Fatalf("reader consumed %d bytes, want all 10 bytes returned by Read", reader.bytesRead)
	}
	if got := budget.remainingBytes(); got != 0 {
		t.Fatalf("budget before refund=%d, want 0 after reserving all bytes", got)
	}

	// getOnce refunds bytesRead, not io.Copy's smaller written count, because
	// the temporary file is discarded after a destination write failure.
	budget.refund(reader.bytesRead)
	if got := budget.remainingBytes(); got != 10 {
		t.Fatalf("budget after failed-copy refund=%d, want full 10-byte budget", got)
	}
}

func TestBudgetReaderProgressResetsStallCounter(t *testing.T) {
	budget := newByteBudget(10)
	readerCalls := 0
	reader := readerFunc(func(p []byte) (int, error) {
		if readerCalls < maxConsecutiveEmptyReads-1 {
			readerCalls++
			return 0, nil
		}
		if readerCalls == maxConsecutiveEmptyReads-1 {
			readerCalls++
			p[0] = 'x'
			return 1, nil
		}
		readerCalls++
		return 0, nil
	})
	r := &budgetReader{r: reader, budget: budget}
	buf := make([]byte, 8)
	for i := 0; i < maxConsecutiveEmptyReads-1; i++ {
		n, err := r.Read(buf)
		if n != 0 || err != nil {
			t.Fatalf("pre-progress read %d: n=%d err=%v", i, n, err)
		}
	}
	if n, err := r.Read(buf); n != 1 || err != nil || buf[0] != 'x' {
		t.Fatalf("progress read: n=%d err=%v data=%q, want one byte", n, err, buf[:1])
	}
	for i := 0; i < maxConsecutiveEmptyReads-1; i++ {
		n, err := r.Read(buf)
		if n != 0 || err != nil {
			t.Fatalf("post-progress read %d: n=%d err=%v", i, n, err)
		}
	}
	if n, err := r.Read(buf); n != 0 || !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("terminal read after progress: n=%d err=%v, want stalled error", n, err)
	}
	if got := budget.remainingBytes(); got != 9 {
		t.Fatalf("budget=%d, want 9 after the one delivered byte", got)
	}
}

func TestBudgetReaderStalledReaderAtExhaustedBudgetFails(t *testing.T) {
	budget := newByteBudget(0)
	zr := &zeroReader{}
	r := &budgetReader{r: zr, budget: budget}
	var err error
	for i := 0; i < maxConsecutiveEmptyReads; i++ {
		_, err = r.Read(make([]byte, 8))
		if i < maxConsecutiveEmptyReads-1 && err != nil {
			t.Fatalf("probe read %d: err=%v, want (0, nil) before the stall limit", i+1, err)
		}
	}
	if err == nil || errors.Is(err, ErrTooLarge) || !strings.Contains(err.Error(), "stalled") {
		t.Fatalf("terminal probe error=%v, want a stalled-reader error", err)
	}
	if zr.calls == 0 || zr.calls > 200 {
		t.Fatalf("probe calls=%d, want a small bounded number", zr.calls)
	}
	if got := budget.remainingBytes(); got != 0 {
		t.Fatalf("budget=%d, want 0", got)
	}
}

func TestGetOnceBudgetBoundary(t *testing.T) {
	body := strings.Repeat("||example.com^\n", 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := newClient(5 * time.Second)
	defer c.CloseIdleConnections()

	t.Run("exact budget is accepted", func(t *testing.T) {
		budget := newByteBudget(int64(len(body)))
		path, n, err := get(context.Background(), c, srv.URL, t.TempDir(), 0, budget)
		if err != nil || path == "" || n != int64(len(body)) {
			t.Fatalf("path=%q n=%d err=%v, want success", path, n, err)
		}
		if got := budget.remainingBytes(); got != 0 {
			t.Fatalf("budget=%d, want 0", got)
		}
	})

	t.Run("one byte short is rejected and refunded", func(t *testing.T) {
		start := int64(len(body) - 1)
		budget := newByteBudget(start)
		dir := t.TempDir()
		_, _, err := get(context.Background(), c, srv.URL, dir, 0, budget)
		if !errors.Is(err, ErrTooLarge) {
			t.Fatalf("err=%v, want ErrTooLarge", err)
		}
		if got := budget.remainingBytes(); got != start {
			t.Fatalf("budget=%d, want full refund to %d", got, start)
		}
		entries, readErr := os.ReadDir(dir)
		if readErr != nil {
			t.Fatal(readErr)
		}
		if len(entries) != 0 {
			t.Fatalf("leftover files after rejected download: %v", entries)
		}
	})
}

// partialHandler promises the full body but sends only a prefix on the
// first failFirst requests, so the client sees io.ErrUnexpectedEOF.
func partialHandler(body string, failFirst int64, calls *atomic.Int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if n <= failFirst {
			_, _ = w.Write([]byte(body[:len(body)/3]))
			return
		}
		_, _ = w.Write([]byte(body))
	}
}

func TestGetRejectsPartialContentResponse(t *testing.T) {
	const body = "||partial.example^\n"
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Range", "bytes 0-"+strconv.Itoa(len(body)-1)+"/100")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	dir := t.TempDir()
	c := newClient(5 * time.Second)
	defer c.CloseIdleConnections()
	_, _, err := get(context.Background(), c, srv.URL, dir, 3, newByteBudget(MaxTotalBytes))
	if err == nil || !strings.Contains(err.Error(), "206 Partial Content") {
		t.Fatalf("get error=%v, want HTTP 206 rejection", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("server calls=%d, want one non-retried request", calls.Load())
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("partial response was published or left temporary files: %v", entries)
	}
}

func TestGetRetriesAfterPartialResponseWithoutLeakingBudget(t *testing.T) {
	body := strings.Repeat("||example.com^\n", 20)
	var calls atomic.Int64
	srv := httptest.NewServer(partialHandler(body, 1, &calls))
	defer srv.Close()
	c := newClient(5 * time.Second)
	defer c.CloseIdleConnections()

	budget := newByteBudget(MaxTotalBytes)
	path, n, err := get(context.Background(), c, srv.URL, t.TempDir(), 1, budget)
	if err != nil {
		t.Fatalf("err=%v, want success on the retry", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("server calls=%d, want 2", calls.Load())
	}
	if n != int64(len(body)) {
		t.Fatalf("n=%d, want %d", n, len(body))
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil || string(got) != body {
		t.Fatalf("published file mismatch: err=%v len=%d", readErr, len(got))
	}
	// Only the successful attempt stays charged.
	if want := MaxTotalBytes - int64(len(body)); budget.remainingBytes() != want {
		t.Fatalf("budget=%d, want %d", budget.remainingBytes(), want)
	}
}

func TestGetFailedPartialAttemptsDoNotConsumeBudget(t *testing.T) {
	body := strings.Repeat("||example.com^\n", 20)
	var calls atomic.Int64
	srv := httptest.NewServer(partialHandler(body, 1<<30, &calls))
	defer srv.Close()
	c := newClient(5 * time.Second)
	defer c.CloseIdleConnections()

	dir := t.TempDir()
	budget := newByteBudget(MaxTotalBytes)
	_, _, err := get(context.Background(), c, srv.URL, dir, 1, budget)
	if err == nil {
		t.Fatal("expected failure when every attempt is truncated")
	}
	if calls.Load() != 2 {
		t.Fatalf("server calls=%d, want 2 attempts", calls.Load())
	}
	if got := budget.remainingBytes(); got != MaxTotalBytes {
		t.Fatalf("budget=%d, want full refund to %d", got, MaxTotalBytes)
	}
	entries, readErr := os.ReadDir(dir)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover temp files after failed attempts: %v", entries)
	}
}

func TestCachedDirectoryEntryIsDiscardedAndRedownloaded(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte("||fresh.example^\n"))
	}))
	defer srv.Close()

	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cacheEntry := filepath.Join(cacheDir, SourceName(srv.URL)+".txt")
	if err := os.Mkdir(cacheEntry, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheEntry, "stale"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	results, err := AllWithCache(context.Background(), []string{srv.URL}, filepath.Join(root, "out"), cacheDir, 1, 0, 5*time.Second)
	if err != nil {
		t.Fatalf("AllWithCache error=%v, want invalid cache entry to be replaced", err)
	}
	if len(results) != 1 || results[0].Err != nil || results[0].Cached {
		t.Fatalf("results=%#v, want one fresh successful download", results)
	}
	if calls.Load() != 1 {
		t.Fatalf("server calls=%d, want one download after discarding stale directory", calls.Load())
	}
	got, readErr := os.ReadFile(results[0].Path)
	if readErr != nil || string(got) != "||fresh.example^\n" {
		t.Fatalf("downloaded body=%q err=%v", got, readErr)
	}
}

func TestCachedFilePropagatesInspectionErrors(t *testing.T) {
	root := t.TempDir()
	cachePath := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(cachePath, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, _, ok, err := cachedFileContext(context.Background(), cachePath, "https://cache.example/list.txt")
	if ok {
		t.Fatal("cachedFileContext accepted a cache entry below a non-directory parent")
	}
	if err == nil || !strings.Contains(err.Error(), "inspect cached source") {
		t.Fatalf("cachedFileContext error=%v, want propagated cache inspection error", err)
	}
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("cachedFileContext error=%v, want errors.Is(ENOTDIR)", err)
	}
}

func TestCachedFileRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const sourceURL = "https://cache.example/list.txt"
	target := filepath.Join(root, "outside.txt")
	if err := os.WriteFile(target, []byte("||outside.example^\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(cacheDir, SourceName(sourceURL)+".txt")
	if err := os.Symlink(target, entry); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if _, _, ok, err := cachedFileContext(context.Background(), cacheDir, sourceURL); err != nil {
		t.Fatalf("cache validation error=%v", err)
	} else if ok {
		t.Fatal("symlink cache entry was accepted")
	}
	if _, err := os.Lstat(entry); !os.IsNotExist(err) {
		t.Fatalf("invalid symlink cache entry was not removed: stat=%v", err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "||outside.example^\n" {
		t.Fatalf("target was modified while discarding cache symlink: got=%q err=%v", got, err)
	}
}

func TestAllWithCacheRejectsInvalidInputBeforeCreatingDirectories(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "out")
	cacheDir := filepath.Join(root, "cache")
	if _, err := AllWithCache(context.Background(), nil, dir, cacheDir, 1, 0, time.Second); err == nil {
		t.Fatal("expected an error for an empty URL list")
	}
	for _, p := range []string{dir, cacheDir} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s was created despite invalid input: stat=%v", p, err)
		}
	}
}

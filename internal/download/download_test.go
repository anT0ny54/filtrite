package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestRetryableClassification(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "http 408", err: &statusError{Code: 408, Status: "408 Request Timeout"}, want: true},
		{name: "http 429", err: &statusError{Code: 429, Status: "429 Too Many Requests"}, want: true},
		{name: "http 503", err: &statusError{Code: 503, Status: "503 Service Unavailable"}, want: true},
		{name: "http 404", err: &statusError{Code: 404, Status: "404 Not Found"}, want: false},
		{name: "request deadline", err: context.DeadlineExceeded, want: true},
		{name: "too large", err: ErrTooLarge, want: false},
		{name: "plain error", err: errors.New("disk full"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := retryable(tt.err); got != tt.want {
				t.Fatalf("retryable(%v)=%v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestRepositorySourceManifestIsValid(t *testing.T) {
	path := filepath.Join("..", "..", "lists", "adblock.txt")
	urls, err := URLsFromFileContext(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if len(urls) < 10 {
		t.Fatalf("unexpectedly small source manifest: %d URLs", len(urls))
	}
}

func TestURLsFromFileContextStopsBetweenLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sources.txt")
	input := "# first comment\nhttps://first.example/list.txt\nhttps://second.example/list.txt\n"
	if err := os.WriteFile(path, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}

	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The parser checks once on entry and before each scan. Cancel at the
	// second loop check, after the comment line has been consumed but before
	// the first URL is parsed.
	ctx := &cancelAfterErrContext{Context: base, cancel: cancel, cancelAt: 3}
	urls, err := URLsFromFileContext(ctx, path)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("URLsFromFileContext error=%v, want context.Canceled", err)
	}
	if len(urls) != 0 {
		t.Fatalf("URLsFromFileContext returned %v after cancellation, want no partial manifest", urls)
	}
	if ctx.calls.Load() < ctx.cancelAt {
		t.Fatalf("context Err calls=%d, want cancellation between lines", ctx.calls.Load())
	}
}

func TestURLsFromFileRejectsInvalidSource(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sources.txt")
	input := "# comment\nhttps://example.com/list.txt\nhttps://user:pass@example.com/private.txt\n"
	if err := os.WriteFile(path, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := URLsFromFileContext(context.Background(), path)
	if err == nil || !strings.Contains(err.Error(), "line 3") {
		t.Fatalf("expected line-numbered validation error, got %v", err)
	}
}

func TestURLsFromFileRejectsNonRegularManifest(t *testing.T) {
	dir := t.TempDir()
	if _, err := URLsFromFileContext(context.Background(), dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("URLsFromFile error=%v, want non-regular manifest rejection", err)
	}
}

func TestURLsFromFileRejectsInvalidPorts(t *testing.T) {
	for _, sourceURL := range []string{
		"https://example.com:0/list.txt",
		"https://example.com:65536/list.txt",
		"https://example.com:/list.txt",
	} {
		t.Run(sourceURL, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "sources.txt")
			if err := os.WriteFile(path, []byte(sourceURL+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := URLsFromFileContext(context.Background(), path); err == nil || !strings.Contains(err.Error(), "line 1") || !strings.Contains(err.Error(), "port must be between 1 and 65535") {
				t.Fatalf("URLsFromFile error=%v, want line-numbered invalid-port error", err)
			}
		})
	}
}

func TestURLsFromFileRejectsWhitespace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sources.txt")
	if err := os.WriteFile(path, []byte(" https://example.com/list.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := URLsFromFileContext(context.Background(), path); err == nil || !strings.Contains(err.Error(), "whitespace") {
		t.Fatalf("expected whitespace validation error, got %v", err)
	}
}

func TestURLsFromFileCanonicalizesHostCase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sources.txt")
	input := "https://EXAMPLE.com/list.txt\nhttps://example.com/list.txt\nHTTPS://example.com/list.txt\n"
	if err := os.WriteFile(path, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}
	urls, err := URLsFromFileContext(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if len(urls) != 1 || urls[0] != "https://example.com/list.txt" {
		t.Fatalf("urls=%v, want one canonical URL", urls)
	}
}

func TestURLsFromFileAcceptsBOMOnlyAtFileStart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sources.txt")
	if err := os.WriteFile(path, []byte("\uFEFFhttps://first.example/list.txt\n\uFEFFhttps://second.example/list.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := URLsFromFileContext(context.Background(), path); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatalf("URLsFromFile error=%v, want line-2 rejection for an interior BOM", err)
	}

	if err := os.WriteFile(path, []byte("\uFEFFhttps://first.example/list.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	urls, err := URLsFromFileContext(context.Background(), path)
	if err != nil {
		t.Fatalf("leading BOM rejected: %v", err)
	}
	if len(urls) != 1 || urls[0] != "https://first.example/list.txt" {
		t.Fatalf("urls=%v, want one URL without the file-start BOM", urls)
	}
}

func TestURLsFromFileAllowsPercentEncodedHash(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sources.txt")
	const want = "https://example.com/list%23fragment.txt"
	if err := os.WriteFile(path, []byte(want+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	urls, err := URLsFromFileContext(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if len(urls) != 1 || urls[0] != want {
		t.Fatalf("urls=%v, want [%q]", urls, want)
	}
}

func TestURLsFromFileRejectsLiteralFragmentDelimiter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sources.txt")
	if err := os.WriteFile(path, []byte("https://example.com/list.txt#fragment\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := URLsFromFileContext(context.Background(), path); err == nil || !strings.Contains(err.Error(), "URL fragments are not allowed") {
		t.Fatalf("expected a fragment validation error, got %v", err)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, time.September, 25, 13, 0, 0, 0, time.UTC)
	if got := parseRetryAfter("3", now); got != 3*time.Second {
		t.Fatalf("delta retry-after=%s, want 3s", got)
	}
	if got := parseRetryAfter("999999", now); got != MaxRetryAfter {
		t.Fatalf("large retry-after=%s, want cap %s", got, MaxRetryAfter)
	}
	if got := parseRetryAfter("invalid", now); got != 0 {
		t.Fatalf("invalid retry-after=%s, want 0", got)
	}
	future := now.Add(5 * time.Second).Format(http.TimeFormat)
	if got := parseRetryAfter(future, now); got != 5*time.Second {
		t.Fatalf("date retry-after=%s, want 5s", got)
	}
}

func TestClientRedirectGuardsHTTPSSources(t *testing.T) {
	t.Run("downgrade", func(t *testing.T) {
		var target string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" {
				http.Redirect(w, r, target, http.StatusFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		target = "http://example.com/plain.txt"

		c := newClient(5 * time.Second)
		c.Transport = srv.Client().Transport
		_, err := c.Get(srv.URL + "/")
		if err == nil || !strings.Contains(err.Error(), "HTTPS downgrade") {
			t.Fatalf("redirect error=%v, want HTTPS downgrade rejection", err)
		}
	})

	t.Run("credentials", func(t *testing.T) {
		var target string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" {
				http.Redirect(w, r, target, http.StatusFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		target = srv.URL + "/private.txt"
		u, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword("user", "pass")
		target = u.String()

		c := newClient(5 * time.Second)
		c.Transport = srv.Client().Transport
		_, err = c.Get(srv.URL + "/")
		if err == nil || !strings.Contains(err.Error(), "embedded credentials") {
			t.Fatalf("redirect error=%v, want embedded-credentials rejection", err)
		}
	})
}

func TestAllDownloadsAndRetries(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("||example.com^\n"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	res, err := AllWithCache(context.Background(), []string{srv.URL + "/ok", srv.URL + "/missing"}, dir, "", 2, 0, 5*time.Second)
	if err == nil || len(res) != 2 || calls.Load() != 2 {
		t.Fatalf("unexpected result err=%v results=%d calls=%d", err, len(res), calls.Load())
	}
	if res[0].URL != srv.URL+"/ok" || res[1].URL != srv.URL+"/missing" {
		t.Fatalf("results are not stable: %#v", res)
	}
	var okPath string
	for _, r := range res {
		if r.Err == nil {
			okPath = r.Path
		}
	}
	if okPath == "" {
		t.Fatal("successful download missing")
	}
	b, err := os.ReadFile(okPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(b)) != "||example.com^" {
		t.Fatalf("unexpected body %q", b)
	}
}

func TestPerRequestTimeoutIsRetried(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			time.Sleep(50 * time.Millisecond)
			return
		}
		_, _ = w.Write([]byte("||retry.example^\n"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	res, err := AllWithCache(context.Background(), []string{srv.URL}, dir, "", 1, 1, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("server calls=%d, want 2 after per-request timeout retry", calls.Load())
	}
	if res[0].Err != nil {
		t.Fatalf("result error=%v", res[0].Err)
	}
}

func TestGetSkipsRetryThatCannotFitRetryAfterAndRequestTimeout(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "120")
		http.Error(w, "temporarily unavailable", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	c := newClient(500 * time.Millisecond)
	defer c.CloseIdleConnections()

	_, _, err := get(ctx, c, srv.URL, t.TempDir(), 4, newByteBudget(MaxTotalBytes))
	if err == nil || !strings.Contains(err.Error(), "after 1 attempts") {
		t.Fatalf("get error=%v, want last HTTP error after one attempt", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("get error=%v, want retry skipped before deadline cancellation", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("server calls=%d, want exactly one request because Retry-After plus timeout cannot fit", got)
	}
}

func TestGetRechecksRemainingDeadlineAfterRequestTimeout(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3200*time.Millisecond)
	defer cancel()
	c := newClient(1500 * time.Millisecond)
	defer c.CloseIdleConnections()

	_, _, err := get(ctx, c, srv.URL, t.TempDir(), 4, newByteBudget(MaxTotalBytes))
	if err == nil || !strings.Contains(err.Error(), "after 1 attempts") {
		t.Fatalf("get error=%v, want last request error after one attempt", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("manifest context error=%v, want deadline still active when retry is skipped", ctx.Err())
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("server calls=%d, want one request because the remaining deadline cannot fit backoff plus another timeout", got)
	}
}

func TestRetryableConnectionReset(t *testing.T) {
	if !retryable(syscall.ECONNRESET) {
		t.Fatal("ECONNRESET should be retryable")
	}
}

func TestGetReportsActualAttemptsAndStatusOnce(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()

	_, _, err := get(context.Background(), newClient(time.Second), srv.URL, t.TempDir(), 4, newByteBudget(MaxTotalBytes))
	if err == nil {
		t.Fatal("expected HTTP error")
	}
	if !strings.Contains(err.Error(), "after 1 attempts") {
		t.Fatalf("error=%q, want actual attempt count", err)
	}
	if strings.Contains(err.Error(), "404 404 Not Found") {
		t.Fatalf("error=%q, status code duplicated", err)
	}
	if !strings.Contains(err.Error(), "404 Not Found") {
		t.Fatalf("error=%q, want HTTP status", err)
	}
}

func TestCachedBytesConsumeManifestBudget(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	dir := filepath.Join(root, "out")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	urls := make([]string, 0, 11)
	for i := 0; i < 11; i++ {
		u := fmt.Sprintf("https://cached-%d.example/list.txt", i)
		urls = append(urls, u)
		sum := sha256.Sum256([]byte(u))
		path := filepath.Join(cacheDir, hex.EncodeToString(sum[:])+".txt")
		file, err := os.Create(path)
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
	_, err := AllWithCache(context.Background(), urls, dir, cacheDir, 1, 0, time.Second)
	if err == nil || !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err=%v, want cached bytes to exceed manifest budget", err)
	}
}

func TestBudgetReaderAllowsExactEOF(t *testing.T) {
	budget := newByteBudget(3)
	reader := &budgetReader{r: strings.NewReader("abc"), budget: budget}
	buf := make([]byte, 8)
	n, err := reader.Read(buf)
	if n != 3 || err != nil {
		t.Fatalf("first read: n=%d err=%v, want n=3 err=nil", n, err)
	}
	n, err = reader.Read(buf)
	if n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("exact-boundary EOF: n=%d err=%v, want n=0 EOF", n, err)
	}
}

func TestBudgetReaderRejectsBytePastLimit(t *testing.T) {
	budget := newByteBudget(3)
	reader := &budgetReader{r: strings.NewReader("abcd"), budget: budget}
	buf := make([]byte, 8)
	n, err := reader.Read(buf)
	if n != 3 || err != nil {
		t.Fatalf("first read: n=%d err=%v, want n=3 err=nil", n, err)
	}
	n, err = reader.Read(buf)
	if n != 0 || !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over-limit read: n=%d err=%v, want n=0 ErrTooLarge", n, err)
	}
}

func TestAllWithCacheReusesSource(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte("||cached.example^\n"))
	}))
	defer srv.Close()

	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	firstDir := filepath.Join(root, "first")
	secondDir := filepath.Join(root, "second")
	urls := []string{srv.URL + "/list.txt"}

	first, err := AllWithCache(context.Background(), urls, firstDir, cacheDir, 1, 0, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 || first[0].Err != nil || first[0].Cached {
		t.Fatalf("first result=%#v, want fresh download", first)
	}
	second, err := AllWithCache(context.Background(), urls, secondDir, cacheDir, 1, 0, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 1 || second[0].Err != nil || !second[0].Cached {
		t.Fatalf("second result=%#v, want cache hit", second)
	}
	if calls.Load() != 1 {
		t.Fatalf("server calls=%d, want exactly 1", calls.Load())
	}
}

// When cached sources already exceed the manifest budget, sources that were
// never fetched must come back marked failed. A zero-valued Result with a nil
// Err would otherwise be counted as a successful download by callers running
// a partial (--allow-partial) build.
func TestCachedBudgetOverflowMarksUnfetchedSourcesFailed(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	urls := make([]string, 0, 12)
	for i := 0; i < 11; i++ {
		u := fmt.Sprintf("https://cached-%d.example/list.txt", i)
		urls = append(urls, u)
		sum := sha256.Sum256([]byte(u))
		file, err := os.Create(filepath.Join(cacheDir, hex.EncodeToString(sum[:])+".txt"))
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
	uncached := "https://uncached.example/list.txt"
	urls = append(urls, uncached)

	results, err := AllWithCache(context.Background(), urls, filepath.Join(root, "out"), cacheDir, 1, 0, time.Second)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err=%v, want ErrTooLarge", err)
	}
	last := results[len(results)-1]
	if last.URL != uncached || last.Err == nil {
		t.Fatalf("unfetched result = %+v, want URL set and Err non-nil", last)
	}
}

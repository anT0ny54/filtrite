package download

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"filtrite/internal/pathutil"
)

const (
	DefaultWorkers       = 8
	DefaultRetries       = 4
	DefaultTimeout       = 2 * time.Minute
	MaxSourceBytes int64 = 50 << 20
	MaxTotalBytes  int64 = 500 << 20
	MaxSources           = 100
	MaxRedirects         = 4
	MaxRetryAfter        = 2 * time.Minute
)

// Version is the release version sent in the User-Agent header.
const Version = "4.3"

var ErrTooLarge = errors.New("download too large")

type Result struct {
	URL    string
	Path   string
	Bytes  int64
	Err    error
	Cached bool
}

func newClient(timeout time.Duration) *http.Client {
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment, MaxIdleConns: 32, MaxIdleConnsPerHost: 8, MaxConnsPerHost: 8, IdleConnTimeout: 30 * time.Second, TLSHandshakeTimeout: 15 * time.Second, ResponseHeaderTimeout: 30 * time.Second, ForceAttemptHTTP2: true}
	return &http.Client{
		Transport: tr, Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// via always holds at least the original request, followed by every hop
			// already taken, so len(via) numbers the hop being requested (1-based) and
			// via[len(via)-1] is the previous request.
			if len(via) > MaxRedirects {
				return fmt.Errorf("too many redirects")
			}
			if req.URL.User != nil {
				return fmt.Errorf("refusing redirect with embedded credentials")
			}
			if strings.EqualFold(via[len(via)-1].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return fmt.Errorf("refusing HTTPS downgrade")
			}
			return nil
		},
	}
}

// URLsFromFileContext parses a source manifest and checks ctx between lines,
// so a canceled build does not have to finish scanning a large comment-heavy
// manifest before it can stop.
func URLsFromFileContext(ctx context.Context, path string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read source list canceled: %w", err)
	}
	// Inspect before opening: opening a named pipe for reading can block until
	// another process connects, but a source manifest must be a regular file.
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("open source list: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("source list %q is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open source list: %w", err)
	}
	defer f.Close()

	seen := make(map[string]struct{})
	urls := make([]string, 0, 32)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 16<<10), 1<<20)
	for lineNo := 1; ; lineNo++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("read source list canceled: %w", err)
		}
		if !sc.Scan() {
			break
		}
		// A UTF-8 BOM is valid only at the start of the file. ScanLines already
		// strips a trailing CR from CRLF input; don't silently erase hidden
		// characters from the beginning of later manifest entries.
		rawLine := sc.Text()
		if lineNo == 1 {
			rawLine = strings.TrimPrefix(rawLine, "\uFEFF")
		}
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if rawLine != trimmed {
			return nil, fmt.Errorf("source list line %d: leading/trailing whitespace is not allowed", lineNo)
		}
		// A literal '#' starts a URL fragment, which is not sent in an HTTP
		// request. ParseRequestURI treats it as request-path/query data instead
		// of a fragment, so reject it explicitly; encode a literal hash as %23.
		if strings.Contains(rawLine, "#") {
			return nil, fmt.Errorf("source list line %d: URL fragments are not allowed; percent-encode a literal '#' as %%23", lineNo)
		}

		u, err := url.ParseRequestURI(rawLine)
		if err != nil || u.Hostname() == "" || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
			if err == nil {
				err = fmt.Errorf("must be an HTTPS URL without embedded credentials")
			}
			return nil, fmt.Errorf("source list line %d: %q: %w", lineNo, rawLine, err)
		}
		if strings.HasSuffix(u.Host, ":") {
			return nil, fmt.Errorf("source list line %d: %q: port must be between 1 and 65535", lineNo, rawLine)
		}
		if port := u.Port(); port != "" {
			n, portErr := strconv.Atoi(port)
			if portErr != nil || n < 1 || n > 65535 {
				return nil, fmt.Errorf("source list line %d: %q: port must be between 1 and 65535", lineNo, rawLine)
			}
		}
		// URL schemes and DNS hostnames are case-insensitive. Canonicalizing
		// both avoids duplicate downloads/cache entries for equivalent URLs.
		u.Scheme = strings.ToLower(u.Scheme)
		u.Host = strings.ToLower(u.Host)
		canonical := u.String()
		if _, exists := seen[canonical]; exists {
			continue
		}
		seen[canonical] = struct{}{}
		urls = append(urls, canonical)
		if len(urls) > MaxSources {
			return nil, fmt.Errorf("more than %d sources", MaxSources)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("read source list canceled: %w", err)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read source list: %w", err)
	}
	if len(urls) == 0 {
		return nil, fmt.Errorf("no HTTPS sources configured")
	}
	return urls, nil
}

// AllWithCache shares successfully downloaded sources across multiple list
// manifests. The cache is deliberately keyed by the canonical URL and uses
// atomic replacement, so a later manifest in the same build can reuse a
// source without downloading it again.
func AllWithCache(ctx context.Context, urls []string, dir, cacheDir string, workers, retries int, timeout time.Duration) ([]Result, error) {
	// Honor cancellation and expired deadlines up front so behavior does not
	// depend on whether the sources happen to be cached.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if workers <= 0 {
		workers = DefaultWorkers
	}
	if retries < 0 {
		retries = 0
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	// Reject invalid input before creating any directory.
	if len(urls) == 0 {
		return nil, fmt.Errorf("no URLs")
	}
	if len(urls) > MaxSources {
		return nil, fmt.Errorf("too many sources")
	}
	// Downloads go straight into the shared cache when one is configured, so
	// the per-caller staging directory is only created without a cache;
	// creating it unconditionally would resurrect directories such as
	// build/work/<name>/raw/ that cache-enabled builds never use.
	destination := dir
	if cacheDir != "" {
		destination = cacheDir
	}
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return nil, fmt.Errorf("create download directory: %w", err)
	}
	type job struct {
		index int
		url   string
	}
	results := make([]Result, len(urls))
	budget := newByteBudget(MaxTotalBytes)

	// Cached files count toward the manifest budget just like fresh downloads.
	missing := make([]job, 0, len(urls))
	overflow := -1 // index of the first cached source that busts the budget
	for i, rawURL := range urls {
		if err := ctx.Err(); err != nil {
			markResultsFailed(results, urls, err)
			return results, err
		}
		if cacheDir != "" {
			path, n, ok, err := cachedFileContext(ctx, cacheDir, rawURL)
			if err != nil {
				markResultsFailed(results, urls, err)
				return results, err
			}
			if ok {
				// Cache accounting is single-threaded here; worker goroutines
				// are started only after this scan completes.
				results[i] = Result{URL: rawURL, Path: path, Bytes: n, Cached: true}
				if budget.chargeCached(n) < 0 {
					results[i].Err = ErrTooLarge
					if overflow < 0 {
						overflow = i
					}
				}
				continue
			}
		}
		missing = append(missing, job{index: i, url: rawURL})
	}
	// Cancellation during a cache validation must abort before either returning
	// a budget error or starting workers for sources that were not cached.
	if err := ctx.Err(); err != nil {
		markResultsFailed(results, urls, err)
		return results, err
	}
	if overflow >= 0 {
		// Entries that were not cached are never fetched on this path; mark
		// them failed so a caller using a partial build cannot count the
		// zero-valued results as successes.
		for i := range results {
			if results[i].Err == nil && results[i].Path == "" {
				results[i].URL = urls[i]
				results[i].Err = fmt.Errorf("not downloaded: manifest byte budget exhausted by cached sources")
			}
		}
		return results, fmt.Errorf("%s: %w", results[overflow].URL, ErrTooLarge)
	}
	if len(missing) == 0 {
		// Every source was a cache hit. The context was already checked after
		// the cache scan above, so no second check is needed here.
		return results, nil
	}
	// Only builds that actually download need an HTTP client; constructing
	// the transport before this point wasted one on every all-cached run.
	c := newClient(timeout)
	defer c.CloseIdleConnections()

	// The channel holds every job, so dispatch never blocks; workers check
	// the context before each job instead, which makes cancellation
	// deterministic (no random select between a ready send and Done).
	jobs := make(chan job, len(missing))
	for _, j := range missing {
		jobs <- j
	}
	close(jobs)
	// Never start more workers than there are downloads left to do.
	if workers > len(missing) {
		workers = len(missing)
	}
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for j := range jobs {
				if err := ctx.Err(); err != nil {
					// Never dispatched: fail it so callers cannot count a
					// zero-valued Result as a successful download.
					results[j.index] = Result{URL: j.url, Err: err}
					continue
				}
				path, n, err := get(ctx, c, j.url, destination, retries, budget)
				results[j.index] = Result{URL: j.url, Path: path, Bytes: n, Err: err}
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		// Context cancellation/deadline failure aborts the whole manifest,
		// including cache hits discovered before the workers started. Keep the
		// per-source results consistent with the all-cached cancellation path.
		markResultsFailed(results, urls, err)
		return results, err
	}

	var errs []error
	for _, result := range results {
		if result.Err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", result.URL, result.Err))
		}
	}
	if len(errs) > 0 {
		return results, errors.Join(errs...)
	}
	return results, nil
}

func cachedFileContext(ctx context.Context, cacheDir, rawURL string) (string, int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, false, err
	}
	path := filepath.Join(cacheDir, SourceName(rawURL)+".txt")
	// Cache entries are created as regular files via atomic rename. Use Lstat
	// so a pre-existing symlink is never followed outside the configured cache.
	info, err := os.Lstat(path)
	if err != nil {
		if cancelErr := ctx.Err(); cancelErr != nil {
			return "", 0, false, cancelErr
		}
		if errors.Is(err, os.ErrNotExist) {
			return "", 0, false, nil
		}
		return "", 0, false, fmt.Errorf("inspect cached source %q: %w", path, err)
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > MaxSourceBytes {
		if cancelErr := ctx.Err(); cancelErr != nil {
			return "", 0, false, cancelErr
		}
		// Cache names are owned files. Remove invalid objects recursively so
		// a stale non-empty directory at a cache filename cannot block the
		// fresh download's atomic rename. RemoveAll removes symlinks itself
		// rather than following their targets.
		if err := os.RemoveAll(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", 0, false, fmt.Errorf("remove invalid cached source %q: %w", path, err)
		}
		return "", 0, false, nil
	}
	isHTML, err := htmlErrorContext(ctx, path)
	if err != nil {
		return "", 0, false, err
	}
	if isHTML {
		if err := ctx.Err(); err != nil {
			return "", 0, false, err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", 0, false, fmt.Errorf("remove HTML cached source %q: %w", path, err)
		}
		return "", 0, false, nil
	}
	return path, info.Size(), true, nil
}

func markResultsFailed(results []Result, urls []string, err error) {
	for i := range results {
		if results[i].URL == "" {
			results[i].URL = urls[i]
		}
		results[i].Err = err
	}
}

// attemptWindowOpen reports whether ctx still has more than window of time left
// before its deadline. A context without a deadline always has room. A canceled
// context or an expired deadline is returned as an error so the caller reports
// it, rather than treating the situation as a retry that merely does not fit.
func attemptWindowOpen(ctx context.Context, window time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		return true, nil
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false, context.DeadlineExceeded
	}
	return remaining > window, nil
}

func get(ctx context.Context, c *http.Client, rawURL, dir string, retries int, budget *byteBudget) (string, int64, error) {
	var last error
	// attempts counts the requests actually issued: a non-retryable failure
	// (e.g. 404) or context cancellation can end the loop long before
	// retries+1, and callers surface this count in error messages.
	attempts := 0
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt > 0 {
			delay := time.Duration(500*(1<<min(attempt-1, 5))) * time.Millisecond
			var status *statusError
			if errors.As(last, &status) && status.RetryAfter > delay {
				delay = status.RetryAfter
			}
			// Check the live deadline for every source/retry. A single retry
			// budget computed before workers start becomes stale while earlier
			// jobs run, and it must include Retry-After as well as the next
			// request timeout. Do not start an attempt that cannot fit; return
			// the last request error instead of turning it into a deadline
			// cancellation during backoff or the next request.
			fit, err := attemptWindowOpen(ctx, delay+c.Timeout)
			if err != nil {
				return "", 0, err
			}
			if !fit {
				break
			}
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return "", 0, ctx.Err()
			}
			// Scheduler delays can consume part of the reserved request window.
			// Recheck after backoff so a retry is not launched with less than one
			// full per-request timeout left before the manifest deadline.
			fit, err = attemptWindowOpen(ctx, c.Timeout)
			if err != nil {
				return "", 0, err
			}
			if !fit {
				break
			}
		}
		p, n, e := getOnce(ctx, c, rawURL, dir, budget)
		attempts++
		if e == nil {
			return p, n, nil
		}
		last = e
		// Only the caller's context cancellation/deadline is fatal. A
		// per-request Client.Timeout also wraps DeadlineExceeded, but is a
		// transient mirror/network failure and must remain retryable.
		if ctx.Err() != nil {
			return "", 0, ctx.Err()
		}
		if !retryable(e) {
			break
		}
	}
	// Report the attempts actually issued; the loop may have exited early on
	// a non-retryable error or a canceled context.
	return "", 0, fmt.Errorf("after %d attempts: %w", attempts, last)
}

func getOnce(ctx context.Context, c *http.Client, rawURL, dir string, budget *byteBudget) (string, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Accept", "text/plain, text/*;q=0.9, */*;q=0.1")
	req.Header.Set("User-Agent", "filtrite/"+Version+" (legacy-subresource-filter-builder)")
	resp, err := c.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	// A filter snapshot must be complete. Accepting every 2xx response would
	// also accept 206 Partial Content, which can publish and cache only a slice
	// of a source as though it were the complete list. The source contract is
	// an ordinary full GET, so require HTTP 200 explicitly.
	if resp.StatusCode != http.StatusOK {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		drainBody(resp)
		return "", 0, &statusError{Code: resp.StatusCode, Status: resp.Status, RetryAfter: retryAfter}
	}
	if resp.ContentLength > MaxSourceBytes {
		drainBody(resp)
		return "", 0, ErrTooLarge
	}
	name := SourceName(rawURL) + ".txt"
	final := filepath.Join(dir, name)
	tmp, err := os.CreateTemp(dir, "."+name+".tmp-*")
	if err != nil {
		return "", 0, err
	}
	tmpPath := tmp.Name()
	// Remove the temporary file on every failure path. After a successful rename
	// it no longer exists under tmpPath, so the removal is skipped rather than
	// issuing a second syscall against a path that was already published.
	published := false
	defer func() {
		_ = tmp.Close()
		if !published {
			_ = os.Remove(tmpPath)
		}
	}()
	tmpInfo, err := tmp.Stat()
	if err != nil {
		return "", 0, fmt.Errorf("inspect download temporary file: %w", err)
	}
	reader := &budgetReader{r: io.LimitReader(resp.Body, MaxSourceBytes+1), budget: budget}
	n, err := io.Copy(tmp, reader)
	// Refund every byte read from the response when this attempt is discarded.
	// io.Copy's returned count is bytes written, which can be smaller than the
	// bytes already read when the destination reports a short write/error.
	refund := func() { budget.refund(reader.bytesRead) }
	if err != nil {
		refund()
		return "", 0, err
	}
	if n > MaxSourceBytes {
		refund()
		return "", n, ErrTooLarge
	}
	if n == 0 {
		return "", 0, fmt.Errorf("empty response")
	}
	// Validate through the still-open descriptor rather than reopening tmpPath:
	// another process must not be able to redirect validation through a swapped
	// symlink or hard link while this response is being published.
	isHTML, err := htmlErrorFileContext(ctx, tmp, tmpPath)
	if err != nil {
		refund()
		return "", 0, err
	}
	if isHTML {
		refund()
		return "", 0, fmt.Errorf("HTML error page")
	}
	if err := tmp.Close(); err != nil {
		refund()
		return "", n, err
	}
	if err := ctx.Err(); err != nil {
		refund()
		return "", 0, err
	}
	// Rename atomically replaces the cache entry; PublishTemp verifies that the
	// temporary pathname still names the regular file created above first.
	if err := pathutil.PublishTemp("download temporary path", tmpPath, final, tmpInfo); err != nil {
		refund()
		return "", n, err
	}
	published = true
	return final, n, nil
}

// byteBudget coordinates reservations for concurrent source readers. Reserving
// before an underlying Read prevents concurrent streams from exceeding the
// aggregate limit; waiting when reservations are temporarily in flight avoids
// treating a temporary zero balance as a definitive over-limit result.
type byteBudget struct {
	mu          sync.Mutex
	cond        *sync.Cond
	remaining   int64
	activeReads int
}

func newByteBudget(limit int64) *byteBudget {
	b := &byteBudget{remaining: limit}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func (b *byteBudget) chargeCached(n int64) int64 {
	// Cache accounting is single-threaded and completes before any worker
	// goroutine starts (see AllWithCache), so no reserve waiter can exist
	// here and waking the condition variable would be dead work.
	b.mu.Lock()
	b.remaining -= n
	remaining := b.remaining
	b.mu.Unlock()
	return remaining
}

func (b *byteBudget) refund(n int64) {
	b.mu.Lock()
	b.remaining += n
	b.cond.Broadcast()
	b.mu.Unlock()
}

// reserve waits only while another underlying Read is actively holding bytes
// out of the shared budget. The read's result either consumes those bytes or
// refunds its unused reservation and wakes waiters.
func (b *byteBudget) reserve(size int64) int64 {
	b.mu.Lock()
	for {
		if b.remaining > 0 {
			want := size
			if want > b.remaining {
				want = b.remaining
			}
			b.remaining -= want
			b.activeReads++
			b.mu.Unlock()
			return want
		}
		if b.activeReads == 0 {
			b.mu.Unlock()
			return 0
		}
		b.cond.Wait()
	}
}

func (b *byteBudget) settle(want, n int64) {
	b.mu.Lock()
	b.remaining += want - n
	b.activeReads--
	b.cond.Broadcast()
	b.mu.Unlock()
}

const maxConsecutiveEmptyReads = 100

type budgetReader struct {
	r            io.Reader
	budget       *byteBudget
	stalledReads int
	bytesRead    int64
}

// noteReadProgress bounds consecutive (0, nil) results. A Reader that never
// makes progress can otherwise keep io.Copy in a tight loop indefinitely,
// even while budget remains available.
func (r *budgetReader) noteReadProgress(n int, err error) error {
	if n > 0 || err != nil {
		r.stalledReads = 0
		return err
	}
	r.stalledReads++
	if r.stalledReads >= maxConsecutiveEmptyReads {
		return fmt.Errorf("download stalled: %w", io.ErrNoProgress)
	}
	return nil
}

func (r *budgetReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	want := r.budget.reserve(int64(len(p)))
	if want <= 0 {
		// We may have consumed the final permitted byte exactly. Probe the
		// underlying reader so an actual EOF is accepted, while any additional
		// source byte still fails the global budget. A reader that keeps
		// returning (0, nil) without progress is treated as stalled instead of
		// spinning forever.
		var probe [1]byte
		n, err := r.r.Read(probe[:])
		if n > 0 {
			r.stalledReads = 0
			return 0, ErrTooLarge
		}
		// Return (0, nil) to the caller when the probe makes no progress;
		// io.Copy retries, and noteReadProgress bounds the consecutive retries.
		return 0, r.noteReadProgress(n, err)
	}

	n, err := r.r.Read(p[:want])
	r.budget.settle(want, int64(n))
	r.bytesRead += int64(n)
	if progressErr := r.noteReadProgress(n, err); progressErr != nil {
		return n, progressErr
	}
	return n, err
}

// htmlErrorPrefixes are the lower-case tags that mark an HTML error page.
var htmlErrorPrefixes = [...][]byte{[]byte("<!doctype html"), []byte("<html"), []byte("<head"), []byte("<body")}

func htmlErrorContext(ctx context.Context, path string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	f, err := os.Open(path)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, fmt.Errorf("open %q for HTML validation: %w", path, err)
	}
	defer f.Close()
	return htmlErrorFileContext(ctx, f, path)
}

// htmlErrorFileContext validates an already-open file descriptor. Callers that
// are about to publish a temporary file can thereby validate the file they
// created, even if its directory entry is replaced concurrently.
func htmlErrorFileContext(ctx context.Context, f *os.File, path string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, fmt.Errorf("seek %q for HTML validation: %w", path, err)
	}

	// Skip a file-start BOM and leading Unicode whitespace incrementally.
	// Unlike a fixed-size prefix buffer, this still detects an HTML error
	// page padded with more than 4 KiB of whitespace, without reading or
	// allocating the rest of a potentially large filter list. Poll the context
	// periodically so a canceled cache or response check does not walk a full
	// 50 MiB entry.
	reader := bufio.NewReaderSize(f, 4096)
	firstRune := true
	var first byte
	for scanned := 0; ; scanned++ {
		if scanned%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		r, _, err := reader.ReadRune()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, ctxErr
			}
			if errors.Is(err, io.EOF) {
				return false, nil
			}
			return false, fmt.Errorf("read %q for HTML validation: %w", path, err)
		}
		if firstRune && r == '\uFEFF' {
			firstRune = false
			continue
		}
		firstRune = false
		if unicode.IsSpace(r) {
			continue
		}
		if r > unicode.MaxASCII {
			return false, ctx.Err()
		}
		first = byte(r)
		break
	}

	if err := ctx.Err(); err != nil {
		return false, err
	}
	var prefix [len("<!doctype html")]byte
	prefix[0] = first
	n := 1
	for n < len(prefix) {
		r, _, err := reader.ReadRune()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, ctxErr
			}
			return false, fmt.Errorf("read %q for HTML validation: %w", path, err)
		}
		if r > unicode.MaxASCII {
			break
		}
		prefix[n] = byte(r)
		n++
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for _, tag := range htmlErrorPrefixes {
		if n >= len(tag) && bytes.EqualFold(prefix[:len(tag)], tag) {
			return true, nil
		}
	}
	return false, nil
}

// drainBody discards a bounded prefix of resp.Body so the underlying
// connection can return to the transport pool instead of being closed when
// this request is retried or fails.
func drainBody(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
}

type statusError struct {
	Code       int
	Status     string
	RetryAfter time.Duration
}

func (e *statusError) Error() string {
	return "unexpected HTTP status: " + e.Status
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		if seconds > int64(MaxRetryAfter/time.Second) {
			return MaxRetryAfter
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil && when.After(now) {
		delay := when.Sub(now)
		if delay > MaxRetryAfter {
			return MaxRetryAfter
		}
		return delay
	}
	return 0
}

func retryable(err error) bool {
	if errors.Is(err, ErrTooLarge) {
		return false
	}
	var s *statusError
	if errors.As(err, &s) {
		return s.Code == 408 || s.Code == 429 || s.Code == 500 || s.Code == 502 || s.Code == 503 || s.Code == 504
	}
	// A body cut off mid-transfer is a transient network failure.
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	// Server closed the connection before/without a response.
	if errors.Is(err, io.EOF) {
		return true
	}
	// Connection resets are transient and commonly happen with overloaded
	// mirrors or reused connections.
	if errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// SourceName returns the stable file name stem (full SHA-256 hex of the URL)
// used for source-cache entries. Callers that only need a short prefix may
// slice the returned string; this is the single URL-hashing implementation,
// shared with cmd/legacy-filter-builder.
func SourceName(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

package drive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fastRangeRetry(t *testing.T) {
	t.Helper()
	old := rangeRoundRetryDelay
	rangeRoundRetryDelay = 0
	t.Cleanup(func() { rangeRoundRetryDelay = old })
}

func fastRangeReactivation(t *testing.T) {
	t.Helper()
	oldPoll, oldTimeout := rangeReactivationPollDelay, rangeReactivationTimeout
	rangeReactivationPollDelay = time.Millisecond
	rangeReactivationTimeout = 2 * time.Second
	t.Cleanup(func() {
		rangeReactivationPollDelay, rangeReactivationTimeout = oldPoll, oldTimeout
	})
}

// coldEmptyRange mimics a PikPak archive answer: valid 206 headers announce
// bytes, but the body is empty until a Range-less GET has woken the object.
func coldEmptyRange(r *http.Request, total int64, withHeader bool) (*http.Response, error) {
	var start, end int64
	if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || err != nil {
		return nil, fmt.Errorf("bad Range header %q: %w", r.Header.Get("Range"), err)
	}
	if start < 0 || end < start || end >= total {
		return &http.Response{Request: r, StatusCode: http.StatusRequestedRangeNotSatisfiable, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	header := make(http.Header)
	header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
	if withHeader {
		header.Set("X-Xos-Err-Desc", "netdiscfilearchived")
	}
	return &http.Response{
		Request: r, StatusCode: http.StatusPartialContent, Header: header,
		Body: io.NopCloser(strings.NewReader("")), ContentLength: end - start + 1,
	}, nil
}

func rangeFetcher(transport http.RoundTripper) func(context.Context) (*http.Request, *http.Client, error) {
	return func(context.Context) (*http.Request, *http.Client, error) {
		req, _ := http.NewRequest(http.MethodGet, "https://cdn.invalid/file?signature=PRIVATE", nil)
		return req, &http.Client{Transport: transport}, nil
	}
}

func testRangeResponse(content []byte, r *http.Request) (*http.Response, error) {
	var start, end int64
	if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || err != nil {
		return nil, fmt.Errorf("bad Range header %q: %w", r.Header.Get("Range"), err)
	}
	if start < 0 || end < start || end >= int64(len(content)) {
		return &http.Response{Request: r, StatusCode: http.StatusRequestedRangeNotSatisfiable, Body: io.NopCloser(strings.NewReader(""))}, nil
	}
	body := append([]byte(nil), content[start:end+1]...)
	header := make(http.Header)
	header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(content)))
	return &http.Response{Request: r, StatusCode: http.StatusPartialContent, Header: header, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body))}, nil
}

func TestReportBaselineFallsBackToReport(t *testing.T) {
	var reports, baselines []int64
	ctx := WithProgress(t.Context(), 10, func(n int64) { reports = append(reports, n) })
	ReportBaseline(ctx, 4)
	Report(ctx, 7)
	if len(reports) != 2 || reports[0] != 4 || reports[1] != 7 || len(baselines) != 0 {
		t.Fatalf("fallback reports=%v baselines=%v, want reports=[4 7]", reports, baselines)
	}

	reports = nil
	ctx = WithProgress(t.Context(), 10, func(n int64) { reports = append(reports, n) })
	ctx = WithProgressBaseline(ctx, func(n int64) { baselines = append(baselines, n) })
	ReportBaseline(ctx, 4)
	Report(ctx, 7)
	if len(baselines) != 1 || baselines[0] != 4 || len(reports) != 1 || reports[0] != 7 {
		t.Fatalf("baseline reports=%v baselines=%v, want baselines=[4] reports=[7]", reports, baselines)
	}
}

func TestFetchConcurrentCompletePrefixReportsBaseline(t *testing.T) {
	total := int64(1 << 20)
	content := make([]byte, total)
	local := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(local, content, 0600); err != nil {
		t.Fatal(err)
	}
	var opens atomic.Int32
	var reports, baselines []int64
	ctx := WithProgress(t.Context(), total, func(n int64) { reports = append(reports, n) })
	ctx = WithProgressBaseline(ctx, func(n int64) { baselines = append(baselines, n) })
	err := FetchConcurrent(ctx, func(context.Context) (*http.Request, *http.Client, error) {
		opens.Add(1)
		return nil, nil, errors.New("unexpected network request")
	}, local, total)
	if err != nil {
		t.Fatal(err)
	}
	if got := opens.Load(); got != 0 {
		t.Fatalf("open calls = %d, want 0 for a complete target", got)
	}
	if len(baselines) != 1 || baselines[0] != total {
		t.Fatalf("baselines = %v, want [%d]", baselines, total)
	}
	if len(reports) != 0 {
		t.Fatalf("complete prefix produced payload reports %v", reports)
	}
}

func TestFetchConcurrentBaselineOnceAcrossRetry(t *testing.T) {
	fastRangeRetry(t)
	block := int64(rangeBlockSize)
	content := make([]byte, block*4+123)
	for i := range content {
		content[i] = byte(i*17 + 3)
	}
	total := int64(len(content))
	prefix := block * 2
	local := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(local, content[:prefix], 0600); err != nil {
		t.Fatal(err)
	}
	var failed atomic.Bool
	transport := mockTransport(func(r *http.Request) (*http.Response, error) {
		var start, end int64
		if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || err != nil {
			return nil, fmt.Errorf("bad Range header %q: %w", r.Header.Get("Range"), err)
		}
		if start == 3*block && failed.CompareAndSwap(false, true) {
			return &http.Response{Request: r, StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), ContentLength: 0}, nil
		}
		return testRangeResponse(content, r)
	})
	var reports, baselines []int64
	ctx := WithProgress(t.Context(), total, func(n int64) { reports = append(reports, n) })
	ctx = WithProgressBaseline(ctx, func(n int64) { baselines = append(baselines, n) })
	if err := FetchConcurrent(ctx, rangeFetcher(transport), local, total); err != nil {
		t.Fatal(err)
	}
	if !failed.Load() {
		t.Fatal("test did not inject a retry")
	}
	if len(baselines) != 1 || baselines[0] != prefix {
		t.Fatalf("baselines = %v, want exactly [%d] once", baselines, prefix)
	}
	if len(reports) == 0 || reports[0] != prefix+block {
		t.Fatalf("payload reports = %v, want first at %d", reports, prefix+block)
	}
	for i, n := range reports {
		if n <= prefix || n > total || (i > 0 && n <= reports[i-1]) {
			t.Fatalf("payload reports = %v, must grow from above %d to %d", reports, prefix, total)
		}
	}
	if reports[len(reports)-1] != total {
		t.Fatalf("last report = %d, want %d", reports[len(reports)-1], total)
	}
}

func TestFetchConcurrentUsesOrderedRangeWindow(t *testing.T) {
	const total = int64(2<<20 + 512<<10 + 123)
	content := make([]byte, total)
	for i := range content {
		content[i] = byte(i*31 + i>>8)
	}
	var mu sync.Mutex
	active, maxActive := 0, 0
	var requested []string
	ready := make(chan struct{})
	var readyOnce sync.Once
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseAll()

	transport := mockTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Errorf("Accept-Encoding = %q", r.Header.Get("Accept-Encoding"))
		}
		rng := r.Header.Get("Range")
		var start, end int64
		if n, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); n != 2 || err != nil {
			t.Errorf("bad Range header %q: %v", rng, err)
			return nil, errors.New("bad range")
		}
		mu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		if active == 4 {
			readyOnce.Do(func() { close(ready) })
		}
		requested = append(requested, rng)
		mu.Unlock()
		select {
		case <-release:
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
		mu.Lock()
		active--
		mu.Unlock()
		if start < 0 || end < start || end >= total {
			return &http.Response{Request: r, StatusCode: http.StatusRequestedRangeNotSatisfiable, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		body := append([]byte(nil), content[start:end+1]...)
		header := make(http.Header)
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		return &http.Response{Request: r, StatusCode: http.StatusPartialContent, Header: header, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body))}, nil
	})

	var previous int64
	reports := 0
	ctx := WithProgress(t.Context(), total, func(n int64) {
		if n <= previous || n > total {
			t.Errorf("progress %d after %d", n, previous)
		}
		previous = n
		reports++
	})
	local := filepath.Join(t.TempDir(), "file")
	done := make(chan error, 1)
	go func() {
		done <- FetchConcurrent(ctx, func(context.Context) (*http.Request, *http.Client, error) {
			req, _ := http.NewRequest(http.MethodGet, "https://cdn.invalid/?signature=PRIVATE", nil)
			return req, &http.Client{Transport: transport}, nil
		}, local, total)
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("four Range requests were not issued together")
	}
	releaseAll()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if maxActive != 4 {
		t.Fatalf("max concurrent requests = %d", maxActive)
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, content) {
		t.Fatal("content mismatch", err)
	}
	if previous != total || reports < 5 {
		t.Fatalf("progress last=%d reports=%d", previous, reports)
	}

	mu.Lock()
	ranges := append([]string(nil), requested...)
	mu.Unlock()
	sort.Slice(ranges, func(i, j int) bool {
		var a, b int64
		_, _ = fmt.Sscanf(ranges[i], "bytes=%d-", &a)
		_, _ = fmt.Sscanf(ranges[j], "bytes=%d-", &b)
		return a < b
	})
	if len(ranges) < 5 {
		t.Fatalf("requests = %v", ranges)
	}
	var covered int64 = -1
	for _, rng := range ranges {
		var start, end int64
		if n, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); n != 2 || err != nil {
			t.Fatal(rng, err)
		}
		if end-start+1 > int64(rangeBlockSize) {
			t.Fatalf("range %s exceeds capped block size %d", rng, rangeBlockSize)
		}
		if start != covered+1 || end < start || end >= total {
			t.Fatalf("non-contiguous range %s after %d", rng, covered)
		}
		covered = end
	}
	if covered != total-1 {
		t.Fatalf("range coverage ended at %d, want %d", covered, total-1)
	}
}

func TestFetchConcurrentRangeFailures(t *testing.T) {
	fastRangeRetry(t)
	for _, tc := range []struct {
		name      string
		status    int
		header    string
		body      string
		length    int64
		wantErr   error
		wantOpens int32
	}{
		{"ignored-range", http.StatusOK, "", "0123456789", 10, nil, 1},
		{"wrong-range", http.StatusPartialContent, "bytes 0-4/10", "0123456789", 10, nil, 1},
		{"wrong-total", http.StatusPartialContent, "bytes 0-9/11", "0123456789", 10, nil, 1},
		{"short-body", http.StatusPartialContent, "bytes 0-9/10", "01234", 10, ErrTemporary, rangeMaxRoundFailures},
		{"forbidden", http.StatusForbidden, "", "", 0, ErrAuth, 1},
		{"unavailable", http.StatusServiceUnavailable, "", "", 0, ErrTemporary, rangeMaxRoundFailures},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := mockTransport(func(r *http.Request) (*http.Response, error) {
				header := make(http.Header)
				if tc.header != "" {
					header.Set("Content-Range", tc.header)
				}
				return &http.Response{Request: r, StatusCode: tc.status, Header: header, Body: io.NopCloser(strings.NewReader(tc.body)), ContentLength: tc.length}, nil
			})
			local := filepath.Join(t.TempDir(), "file")
			var opens atomic.Int32
			err := FetchConcurrent(t.Context(), func(context.Context) (*http.Request, *http.Client, error) {
				opens.Add(1)
				req, _ := http.NewRequest(http.MethodGet, "https://cdn.invalid/?signature=PRIVATE", nil)
				return req, &http.Client{Transport: transport}, nil
			}, local, 10)
			if err == nil || strings.Contains(err.Error(), "PRIVATE") {
				t.Fatal(err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("want %v, got %v", tc.wantErr, err)
			}
			if got := opens.Load(); got != tc.wantOpens {
				t.Fatalf("open calls = %d, want %d", got, tc.wantOpens)
			}
			// A failed round keeps the target for a later resume, but a head
			// failure must never leave unverified bytes in it.
			st, statErr := os.Stat(local)
			if statErr != nil || st.Size() != 0 {
				t.Fatal("partial file is not an empty prefix", statErr)
			}
		})
	}
}

func TestFetchConcurrentValidation(t *testing.T) {
	local := filepath.Join(t.TempDir(), "file")
	if FetchConcurrent(t.Context(), nil, local, 1) == nil {
		t.Fatal("nil opener accepted")
	}
	if FetchConcurrent(t.Context(), func(context.Context) (*http.Request, *http.Client, error) {
		req, _ := http.NewRequest(http.MethodGet, "http://cdn.invalid/file", nil)
		return req, &http.Client{}, nil
	}, local, 1) == nil {
		t.Fatal("plain HTTP accepted")
	}
	if _, err := os.Stat(local); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created file for invalid request")
	}
}

func TestFetchConcurrentResumesExistingPrefix(t *testing.T) {
	fastRangeRetry(t)
	block := int64(rangeBlockSize)
	content := make([]byte, block*4+123)
	for i := range content {
		content[i] = byte(i*17 + 3)
	}
	total := int64(len(content))
	prefix := block * 2
	local := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(local, content[:prefix], 0600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var ranges [][2]int64
	transport := mockTransport(func(r *http.Request) (*http.Response, error) {
		var start, end int64
		if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || err != nil {
			return nil, fmt.Errorf("bad Range header %q: %w", r.Header.Get("Range"), err)
		}
		mu.Lock()
		ranges = append(ranges, [2]int64{start, end})
		mu.Unlock()
		return testRangeResponse(content, r)
	})

	var previous int64
	var reports []int64
	ctx := WithProgress(t.Context(), total, func(n int64) {
		if n <= previous || n > total {
			t.Errorf("progress %d after %d", n, previous)
		}
		previous = n
		reports = append(reports, n)
	})
	if err := FetchConcurrent(ctx, rangeFetcher(transport), local, total); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, content) {
		t.Fatal("content mismatch", err)
	}
	if len(reports) == 0 || reports[0] != prefix || previous != total {
		t.Fatalf("progress first=%v last=%d", reports, previous)
	}
	mu.Lock()
	gotRanges := append([][2]int64(nil), ranges...)
	mu.Unlock()
	sort.Slice(gotRanges, func(i, j int) bool { return gotRanges[i][0] < gotRanges[j][0] })
	if len(gotRanges) == 0 || gotRanges[0][0] != prefix {
		t.Fatalf("resume began at %v, want %d", gotRanges, prefix)
	}
	covered := prefix - 1
	for _, rng := range gotRanges {
		if rng[0] != covered+1 || rng[1] < rng[0] || rng[1] >= total {
			t.Fatalf("non-contiguous resumed range %v after %d", rng, covered)
		}
		covered = rng[1]
	}
	if covered != total-1 {
		t.Fatalf("resumed coverage ended at %d, want %d", covered, total-1)
	}
}

func TestFetchConcurrentDiscardsOversizedTarget(t *testing.T) {
	fastRangeRetry(t)
	block := int64(rangeBlockSize)
	content := make([]byte, block*2+7)
	for i := range content {
		content[i] = byte(i*29 + 5)
	}
	total := int64(len(content))
	local := filepath.Join(t.TempDir(), "file")
	oversized := append(append([]byte(nil), content...), make([]byte, 500)...)
	if err := os.WriteFile(local, oversized, 0600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var starts []int64
	transport := mockTransport(func(r *http.Request) (*http.Response, error) {
		var start, end int64
		if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || err != nil {
			return nil, fmt.Errorf("bad Range header %q: %w", r.Header.Get("Range"), err)
		}
		mu.Lock()
		starts = append(starts, start)
		mu.Unlock()
		return testRangeResponse(content, r)
	})
	if err := FetchConcurrent(t.Context(), rangeFetcher(transport), local, total); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, content) {
		t.Fatal("content mismatch", err)
	}
	mu.Lock()
	gotStarts := append([]int64(nil), starts...)
	mu.Unlock()
	sort.Slice(gotStarts, func(i, j int) bool { return gotStarts[i] < gotStarts[j] })
	if len(gotStarts) == 0 || gotStarts[0] != 0 {
		t.Fatalf("oversized target was not refetched from zero: %v", gotStarts)
	}
}

func TestFetchConcurrentZeroSizeReplacesExistingTarget(t *testing.T) {
	fastRangeRetry(t)
	local := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(local, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	var ranged atomic.Bool
	transport := mockTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") != "" {
			ranged.Store(true)
		}
		return &http.Response{Request: r, StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), ContentLength: 0}, nil
	})
	if err := FetchConcurrent(t.Context(), rangeFetcher(transport), local, 0); err != nil {
		t.Fatal(err)
	}
	if ranged.Load() {
		t.Fatal("zero-byte file used a Range request")
	}
	if st, err := os.Stat(local); err != nil || st.Size() != 0 {
		t.Fatal("zero-byte target not replaced", err)
	}
}

func TestFetchConcurrentRetriesRoundWithFreshRequest(t *testing.T) {
	fastRangeRetry(t)
	block := int64(rangeBlockSize)
	content := make([]byte, block*4+123)
	for i := range content {
		content[i] = byte(i*11 + 7)
	}
	total := int64(len(content))
	local := filepath.Join(t.TempDir(), "file")
	var failed atomic.Bool
	var opens atomic.Int32
	var mu sync.Mutex
	startsByRound := map[string][]int64{}
	transport := mockTransport(func(r *http.Request) (*http.Response, error) {
		var start, end int64
		if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || err != nil {
			return nil, fmt.Errorf("bad Range header %q: %w", r.Header.Get("Range"), err)
		}
		round := r.Header.Get("X-Open-Round")
		mu.Lock()
		startsByRound[round] = append(startsByRound[round], start)
		mu.Unlock()
		if start == 2*block && failed.CompareAndSwap(false, true) {
			return &http.Response{Request: r, StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), ContentLength: 0}, nil
		}
		return testRangeResponse(content, r)
	})
	open := func(context.Context) (*http.Request, *http.Client, error) {
		round := opens.Add(1)
		req, _ := http.NewRequest(http.MethodGet, "https://cdn.invalid/file?signature=PRIVATE", nil)
		req.Header.Set("X-Open-Round", fmt.Sprintf("%d", round))
		return req, &http.Client{Transport: transport}, nil
	}
	if err := FetchConcurrent(t.Context(), open, local, total); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, content) {
		t.Fatal("content mismatch", err)
	}
	if !failed.Load() {
		t.Fatal("test did not inject a failure")
	}
	if got := opens.Load(); got != 2 {
		t.Fatalf("open calls = %d, want 2", got)
	}
	mu.Lock()
	second := append([]int64(nil), startsByRound["2"]...)
	mu.Unlock()
	if len(second) == 0 {
		t.Fatal("retry round issued no Range requests")
	}
	for _, start := range second {
		if start < 2*block {
			t.Fatalf("retry refetched at %d, prefix was %d", start, 2*block)
		}
	}
}

func TestFetchConcurrentReactivatesColdArchive(t *testing.T) {
	fastRangeRetry(t)
	fastRangeReactivation(t)
	block := int64(rangeBlockSize)
	content := make([]byte, block*2+100)
	for i := range content {
		content[i] = byte(i*17 + 3)
	}
	total := int64(len(content))

	for _, tc := range []struct {
		name       string
		coldHeader bool
	}{
		{"cold-header", true},
		{"empty-body", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local := filepath.Join(t.TempDir(), "file")
			var mu sync.Mutex
			awake := false
			probes, wakes := 0, 0
			var wakesWithRange []string
			var wakeUAs, probeUAs []string
			transport := mockTransport(func(r *http.Request) (*http.Response, error) {
				rng := r.Header.Get("Range")
				if rng == "" {
					mu.Lock()
					wakes++
					wakesWithRange = append(wakesWithRange, rng)
					wakeUAs = append(wakeUAs, r.Header.Get("User-Agent"))
					mu.Unlock()
					return &http.Response{Request: r, StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
				}
				if rng == "bytes=0-0" {
					mu.Lock()
					probes++
					probeUAs = append(probeUAs, r.Header.Get("User-Agent"))
					ready := probes >= 3
					if ready {
						awake = true
					}
					mu.Unlock()
					if ready {
						header := make(http.Header)
						header.Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", total))
						return &http.Response{
							Request: r, StatusCode: http.StatusPartialContent, Header: header,
							Body: io.NopCloser(bytes.NewReader(content[:1])), ContentLength: 1,
						}, nil
					}
					return coldEmptyRange(r, total, tc.coldHeader)
				}
				mu.Lock()
				readyNow := awake
				mu.Unlock()
				if !readyNow {
					return coldEmptyRange(r, total, tc.coldHeader)
				}
				return testRangeResponse(content, r)
			})
			var logsMu sync.Mutex
			var logs []string
			ctx := WithLog(t.Context(), func(format string, args ...any) {
				logsMu.Lock()
				logs = append(logs, fmt.Sprintf(format, args...))
				logsMu.Unlock()
			})
			var opens atomic.Int32
			err := FetchConcurrent(ctx, func(context.Context) (*http.Request, *http.Client, error) {
				opens.Add(1)
				req, _ := http.NewRequest(http.MethodGet, "https://cdn.invalid/file?signature=PRIVATE", nil)
				req.Header.Set("User-Agent", "test-agent")
				return req, &http.Client{Transport: transport}, nil
			}, local, total)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, content) {
				t.Fatal("content mismatch", err)
			}
			mu.Lock()
			gotWakes, gotProbes := wakes, probes
			gotWakeRanges := append([]string(nil), wakesWithRange...)
			gotWakeUAs := append([]string(nil), wakeUAs...)
			gotProbeUAs := append([]string(nil), probeUAs...)
			mu.Unlock()
			if gotWakes != 1 || gotProbes != 3 {
				t.Fatalf("wakes=%d probes=%d, want 1 and 3", gotWakes, gotProbes)
			}
			if len(gotWakeRanges) != 1 || gotWakeRanges[0] != "" {
				t.Fatalf("wake requests carried Range: %q", gotWakeRanges)
			}
			for _, ua := range append(gotWakeUAs, gotProbeUAs...) {
				if ua != "test-agent" {
					t.Fatalf("reactivation request User-Agent = %q", ua)
				}
			}
			if got := opens.Load(); got != 2 {
				t.Fatalf("open calls = %d, want 2", got)
			}
			logsMu.Lock()
			joined := strings.Join(logs, "\n")
			logsMu.Unlock()
			for _, part := range []string{"检测到网盘冷归档", "冷归档唤醒完成"} {
				if !strings.Contains(joined, part) {
					t.Fatalf("logs lack %q: %s", part, joined)
				}
			}
			if strings.Contains(joined, "PRIVATE") {
				t.Fatal("signed URL leaked in log")
			}
		})
	}
}

func TestFetchConcurrentColdArchiveTimeout(t *testing.T) {
	fastRangeRetry(t)
	fastRangeReactivation(t)
	rangeReactivationPollDelay = 5 * time.Millisecond
	rangeReactivationTimeout = 40 * time.Millisecond
	const total = int64(rangeBlockSize * 2)
	transport := mockTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Range") == "" {
			return &http.Response{Request: r, StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return coldEmptyRange(r, total, false)
	})
	ctx := WithLog(t.Context(), func(string, ...any) {})
	local := filepath.Join(t.TempDir(), "file")
	err := FetchConcurrent(ctx, rangeFetcher(transport), local, total)
	if err == nil || !strings.Contains(err.Error(), "冷归档") || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("want cold-archive timeout, got %v", err)
	}
	if strings.Contains(err.Error(), "PRIVATE") {
		t.Fatal("signed URL leaked in error")
	}
}

func TestFetchConcurrentCancellationLeavesWholePrefix(t *testing.T) {
	fastRangeRetry(t)
	block := int64(rangeBlockSize)
	content := make([]byte, block*6)
	for i := range content {
		content[i] = byte(i*13 + 9)
	}
	total := int64(len(content))
	local := filepath.Join(t.TempDir(), "file")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var cancelOnce sync.Once
	pctx := WithProgress(ctx, total, func(n int64) {
		if n >= 4*block {
			cancelOnce.Do(cancel)
		}
	})
	transport := mockTransport(func(r *http.Request) (*http.Response, error) {
		var start, end int64
		if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || err != nil {
			return nil, fmt.Errorf("bad Range header %q: %w", r.Header.Get("Range"), err)
		}
		if start >= 4*block {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return testRangeResponse(content, r)
	})
	err := FetchConcurrent(pctx, rangeFetcher(transport), local, total)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	st, err := os.Stat(local)
	if err != nil || st.Size() != 4*block {
		t.Fatalf("partial size = %v, want %d", st, 4*block)
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, content[:4*block]) {
		t.Fatal("partial is not a prefix of the remote file", err)
	}

	var mu sync.Mutex
	var ranges [][2]int64
	transport = mockTransport(func(r *http.Request) (*http.Response, error) {
		var start, end int64
		if n, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &start, &end); n != 2 || err != nil {
			return nil, fmt.Errorf("bad Range header %q: %w", r.Header.Get("Range"), err)
		}
		mu.Lock()
		ranges = append(ranges, [2]int64{start, end})
		mu.Unlock()
		return testRangeResponse(content, r)
	})
	if err := FetchConcurrent(t.Context(), rangeFetcher(transport), local, total); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(local); err != nil || !bytes.Equal(got, content) {
		t.Fatal("content mismatch after resume", err)
	}
	mu.Lock()
	gotRanges := append([][2]int64(nil), ranges...)
	mu.Unlock()
	sort.Slice(gotRanges, func(i, j int) bool { return gotRanges[i][0] < gotRanges[j][0] })
	covered := 4*block - 1
	for _, rng := range gotRanges {
		if rng[0] != covered+1 || rng[1] < rng[0] || rng[1] >= total {
			t.Fatalf("non-contiguous resumed range %v after %d", rng, covered)
		}
		covered = rng[1]
	}
	if covered != total-1 {
		t.Fatalf("resumed coverage ended at %d, want %d", covered, total-1)
	}
}

func TestFetchConcurrentLogsRoundFailureAndCause(t *testing.T) {
	fastRangeRetry(t)
	transport := mockTransport(func(r *http.Request) (*http.Response, error) {
		header := make(http.Header)
		header.Set("Content-Range", "bytes 0-9/10")
		return &http.Response{
			Request: r, StatusCode: http.StatusPartialContent, Header: header,
			Body: io.NopCloser(strings.NewReader("01234")), ContentLength: 10,
		}, nil
	})
	var logs []string
	ctx := WithLog(t.Context(), func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})
	local := filepath.Join(t.TempDir(), "file")
	err := FetchConcurrent(ctx, rangeFetcher(transport), local, 10)
	if err == nil || !errors.Is(err, ErrTemporary) {
		t.Fatalf("want temporary error, got %v", err)
	}
	for _, part := range []string{"已写入 0/10 字节", "已读 5/10", "unexpected EOF"} {
		if !strings.Contains(err.Error(), part) {
			t.Fatalf("error lacks %q: %v", part, err)
		}
	}
	if strings.Contains(err.Error(), "PRIVATE") {
		t.Fatal("signed URL leaked in error")
	}
	if len(logs) != 2 || !strings.Contains(logs[0], "连续失败 1 次") ||
		!strings.Contains(logs[1], "连续失败 2 次") {
		t.Fatalf("retry logs = %q", logs)
	}
	if joined := strings.Join(logs, "\n"); strings.Contains(joined, "PRIVATE") {
		t.Fatal("signed URL leaked in log")
	}
}

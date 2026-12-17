package drive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Whole-file Range downloads follow the sliding window and append-only resume
// in Piko's pikpak-kotlin RangeSource.downloadTo (MIT, Copyright (c) 2026
// nihildigit): four requests stay in flight and blocks are appended strictly
// in order, so the file length remains the download's progress. An existing
// target is treated as a complete prefix and only its missing tail is fetched.
// The block is capped at 256 KiB: PikPak's limited or congested edge nodes
// only sustain a short initial burst (about 128-256 KiB) per Range request,
// and larger spans can be throttled or disconnected mid-body.
const (
	rangeBlockSize        = 256 << 10
	rangeConnections      = 4
	rangeMaxRoundFailures = 3
)

var (
	rangeRoundRetryDelay       = 3 * time.Second
	rangeReactivationPollDelay = 5 * time.Second
	rangeReactivationTimeout   = 5 * time.Minute
)

const (
	rangeMaxReactivations      = 3
	rangeReactivationMaxPoll   = 60 * time.Second
	rangeReactivationErrorText = "网盘文件位于冷归档"
)

// errRangeColdArchive marks a Range response that announces bytes but delivers
// none. PikPak's archive tier answers a 206 with valid headers and an empty
// body until the file is woken by a plain GET without Range.
var errRangeColdArchive = errors.New(rangeReactivationErrorText)

var errRangeLinkExpired = errors.New("下载链接已过期")

type rangeResult struct {
	data []byte
	err  error
}

// FetchConcurrent downloads size bytes using Range requests issued by open.
// open resolves one fresh signed request for each round; all requests in a
// round clone it. The target is published only after every byte has been
// written and synced. A CDN that ignores Range is rejected rather than mistaken
// for a full file.
//
// local may already exist and contain a prefix of the remote file. It must not
// be longer than size: an oversized target is discarded and refetched from the
// start. Pass the local path exclusively; no other writer may append to it.
func FetchConcurrent(ctx context.Context, open func(context.Context) (*http.Request, *http.Client, error), local string, size int64) error {
	if open == nil || size < 0 {
		return errors.New("网盘下载请求无效")
	}
	prefix, existed, err := rangePrefixSize(local, size)
	if err != nil {
		return err
	}
	if size == 0 {
		req, client, err := openRangeRequest(ctx, open)
		if err != nil {
			return err
		}
		// A zero-byte object has no Range to resume; start from a clean target.
		if existed {
			if err := os.Remove(local); err != nil {
				return err
			}
		}
		return Fetch(ctx, req, client, local)
	}
	if prefix == size {
		// The whole target was already on disk; nothing was downloaded now.
		ReportBaseline(ctx, size)
		return nil
	}
	return fetchConcurrentToFile(ctx, open, local, size, prefix)
}

func rangePrefixSize(local string, total int64) (int64, bool, error) {
	st, err := os.Lstat(local)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if !st.Mode().IsRegular() {
		return 0, true, errors.New("下载目标不是普通文件")
	}
	size := st.Size()
	if size == total {
		return size, true, nil
	}
	if size > total {
		// Keep the file for now; openRangeTarget truncates it after the request
		// has been validated, so an invalid request never destroys data.
		return 0, true, nil
	}
	return size, true, nil
}

func openRangeRequest(ctx context.Context, open func(context.Context) (*http.Request, *http.Client, error)) (*http.Request, *http.Client, error) {
	req, client, err := open(ctx)
	if err != nil {
		return nil, nil, err
	}
	if req == nil || req.Method != http.MethodGet || req.URL == nil ||
		req.URL.Scheme != "https" || req.URL.Hostname() == "" || req.URL.User != nil || client == nil {
		return nil, nil, errors.New("网盘下载请求无效")
	}
	return req, client, nil
}

func openRangeTarget(local string, total int64) (*os.File, int64, error) {
	f, err := os.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, errors.New("下载目标不是普通文件")
	}
	size := st.Size()
	if size > total {
		if err := f.Truncate(0); err != nil {
			_ = f.Close()
			return nil, 0, err
		}
		size = 0
	}
	return f, size, nil
}

func fetchConcurrentToFile(ctx context.Context, open func(context.Context) (*http.Request, *http.Client, error), local string, size, prefix int64) (err error) {
	written := prefix
	opened := false
	failures := 0
	reactivations := 0
	if prefix > 0 {
		Logf(ctx, "分段下载续传：已有 %d/%d 字节（块 %d KiB，并发 %d）", prefix, size, rangeBlockSize>>10, rangeConnections)
	}
	var f *os.File
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()

	for {
		started := written
		req, client, openErr := openRangeRequest(ctx, open)
		if openErr == nil && f == nil {
			f, written, openErr = openRangeTarget(local, size)
			if openErr == nil {
				// The on-disk prefix is a starting point, not a payload
				// sample. Announce it only once so retries cannot restart
				// the meter at the same byte count.
				if !opened {
					opened = true
					if written > 0 {
						ReportBaseline(ctx, written)
					}
				}
				if written == size {
					break
				}
			}
		}
		if openErr == nil {
			openErr = fetchRangeRound(ctx, client, req, f, &written, size)
		}
		if openErr == nil {
			break
		}
		if f != nil {
			_ = f.Close()
			f = nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(openErr, errRangeColdArchive) {
			if reactivations >= rangeMaxReactivations {
				return fmt.Errorf("冷归档多次唤醒后仍无法下载（已写入 %d/%d 字节）", written, size)
			}
			reactivations++
			Logf(ctx, "检测到网盘冷归档（%v），开始请求唤醒并等待文件可读（最长等待 %v）", openErr, rangeReactivationTimeout)
			if err := awaitRangeReactivation(ctx, open, req, client); err != nil {
				return err
			}
			failures = 0
			continue
		}
		if written > started {
			failures = 0
		}
		failures++
		// Disk and integrity errors must not be hidden behind network retries.
		// A fresh round reopens the signed request, which is exactly what allows
		// a long download to outlive one signed URL.
		if !rangeRetryable(openErr) || failures >= rangeMaxRoundFailures {
			return fmt.Errorf("%w（已写入 %d/%d 字节）", openErr, written, size)
		}
		Logf(ctx, "分段下载中断（连续失败 %d 次，已写入 %d/%d 字节）：%v；%v 后重试", failures, written, size, openErr, rangeRoundRetryDelay)
		if waitErr := waitRangeRetry(ctx); waitErr != nil {
			return waitErr
		}
	}
	if written != size {
		return errors.New("文件长度不符")
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	f = nil
	return nil
}

func fetchRangeRound(ctx context.Context, client *http.Client, base *http.Request, f *os.File, written *int64, size int64) error {
	windowCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()

	type pending struct {
		done   chan rangeResult
		length int64
	}
	queue := make([]pending, 0, rangeConnections)
	blockSize := int64(rangeBlockSize)
	nextOffset := *written

	issue := func() {
		if nextOffset >= size {
			return
		}
		length := min(blockSize, size-nextOffset)
		start := nextOffset
		nextOffset += length
		done := make(chan rangeResult, 1)
		queue = append(queue, pending{done, length})
		wg.Add(1)
		go func() {
			defer wg.Done()
			data, fetchErr := fetchRangeBlock(windowCtx, client, base, start, length, size)
			done <- rangeResult{data: data, err: fetchErr}
		}()
	}
	for range rangeConnections {
		issue()
	}

	for len(queue) > 0 {
		head := queue[0]
		queue = queue[1:]
		result := <-head.done
		if result.err != nil {
			return result.err
		}
		n, writeErr := f.Write(result.data)
		if writeErr != nil {
			return writeErr
		}
		if int64(n) != head.length {
			return io.ErrShortWrite
		}
		*written += head.length
		Report(ctx, *written)
		issue()
	}
	if *written != size {
		return errors.New("文件长度不符")
	}
	return nil
}

// rangeRetryable limits a round retry to transport and service failures.
// Auth errors, a server that ignores Range, malformed ranges and local write
// errors are reported without retrying.
func rangeRetryable(err error) bool {
	return errors.Is(err, ErrTemporary) || errors.Is(err, context.DeadlineExceeded)
}

func waitRangeRetry(ctx context.Context) error {
	if rangeRoundRetryDelay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(rangeRoundRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func fetchRangeBlock(ctx context.Context, client *http.Client, base *http.Request, start, length, total int64) ([]byte, error) {
	req := base.Clone(ctx)
	req.Header = base.Header.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+length-1))
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("下载连接失败（字节 %d-%d）：%w（%s）", start, start+length-1, ErrTemporary, rangeNetCause(err))
	}
	defer res.Body.Close()
	if reason := coldArchiveHeaderReason(res.Header); reason != "" {
		return nil, fmt.Errorf("%w（%s）", errRangeColdArchive, reason)
	}
	if res.StatusCode != http.StatusPartialContent {
		if res.StatusCode == http.StatusOK {
			return nil, errors.New("下载服务不支持分段下载")
		}
		if class := HTTPClass(res.StatusCode); class != nil {
			return nil, fmt.Errorf("下载服务 HTTP %d：%w", res.StatusCode, class)
		}
		return nil, fmt.Errorf("下载服务返回 HTTP %d", res.StatusCode)
	}
	if res.ContentLength == 0 && length > 0 {
		return nil, fmt.Errorf("%w（分段响应正文长度为 0）", errRangeColdArchive)
	}
	if res.ContentLength >= 0 && res.ContentLength != length {
		return nil, errors.New("下载响应长度不符")
	}
	if err := validateContentRange(res.Header.Get("Content-Range"), start, length, total); err != nil {
		return nil, err
	}
	data := make([]byte, length)
	n, err := io.ReadFull(res.Body, data)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if n == 0 && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
			return nil, fmt.Errorf("%w（分段响应正文为空）", errRangeColdArchive)
		}
		return nil, fmt.Errorf("下载中断（字节 %d-%d，已读 %d/%d）：%w（%v）", start, start+length-1, n, length, ErrTemporary, err)
	}
	return data, nil
}

// coldArchiveHeaderReason reports the fixed PikPak cold-archive response
// headers. Only known values are echoed; arbitrary server text stays out of logs.
func coldArchiveHeaderReason(h http.Header) string {
	desc := strings.ToLower(strings.TrimSpace(h.Get("X-Xos-Err-Desc")))
	switch desc {
	case "5", "netdiscfilearchived", "netdiscfilethawtime":
		return "X-Xos-Err-Desc=" + desc
	}
	if strings.EqualFold(strings.TrimSpace(h.Get("X-Xos-Storage-Class")), "archive") {
		return "X-Xos-Storage-Class=archive"
	}
	return ""
}

func rangeReactivationDelay(attempt int) time.Duration {
	delay := rangeReactivationPollDelay
	for i := 0; i < attempt && delay < rangeReactivationMaxPoll; i++ {
		delay *= 2
		if delay > rangeReactivationMaxPoll {
			delay = rangeReactivationMaxPoll
		}
	}
	return delay
}

// awaitRangeReactivation wakes a cold-archive object with a plain GET (no
// Range) and then probes a single byte until the object is readable. The
// signature is refreshed through open whenever the CDN reports it expired.
func awaitRangeReactivation(ctx context.Context, open func(context.Context) (*http.Request, *http.Client, error), req *http.Request, client *http.Client) error {
	waitCtx, cancel := context.WithTimeout(ctx, rangeReactivationTimeout)
	defer cancel()
	started := time.Now()
	elapsed := func() time.Duration {
		return time.Since(started).Round(time.Second)
	}
	currentReq, currentClient := req, client

	for {
		err := wakeRangeArchive(waitCtx, currentReq, currentClient)
		if err == nil {
			break
		}
		if !errors.Is(err, errRangeLinkExpired) {
			return rangeActivationError(ctx, waitCtx, elapsed(), err)
		}
		nextReq, nextClient, openErr := openRangeRequest(waitCtx, open)
		if openErr != nil {
			return rangeActivationError(ctx, waitCtx, elapsed(), fmt.Errorf("刷新下载链接失败：%w", openErr))
		}
		currentReq, currentClient = nextReq, nextClient
		Logf(ctx, "冷归档等待期间下载链接已刷新")
	}

	for attempt := 0; ; attempt++ {
		delay := rangeReactivationDelay(attempt)
		timer := time.NewTimer(delay)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return rangeActivationError(ctx, waitCtx, elapsed(), nil)
		case <-timer.C:
		}
		ready, expired, err := probeRangeReady(waitCtx, currentReq, currentClient)
		if err != nil {
			return rangeActivationError(ctx, waitCtx, elapsed(), err)
		}
		if ready {
			Logf(ctx, "冷归档唤醒完成，文件已可读（已等待 %v），继续下载", elapsed())
			return nil
		}
		if expired {
			nextReq, nextClient, openErr := openRangeRequest(waitCtx, open)
			if openErr != nil {
				return rangeActivationError(ctx, waitCtx, elapsed(), fmt.Errorf("刷新下载链接失败：%w", openErr))
			}
			currentReq, currentClient = nextReq, nextClient
			Logf(ctx, "冷归档等待期间下载链接已刷新")
			continue
		}
		Logf(ctx, "冷归档仍在唤醒（已等待 %v，已探测 %d 次），继续等待", elapsed(), attempt+1)
	}
}

func rangeActivationError(parent, waitCtx context.Context, elapsed time.Duration, cause error) error {
	if parent.Err() != nil {
		return parent.Err()
	}
	if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
		if cause != nil {
			return fmt.Errorf("网盘冷归档唤醒超时（已等待 %v）：%v", elapsed, cause)
		}
		return fmt.Errorf("网盘冷归档唤醒超时（已等待 %v）", elapsed)
	}
	if cause != nil {
		return fmt.Errorf("网盘冷归档唤醒失败：%w", cause)
	}
	return waitCtx.Err()
}

// wakeRangeArchive sends the Range-less GET that asks an archive tier to
// start thawing the object. The body is closed immediately; only the outcome
// of the request headers matters.
func wakeRangeArchive(ctx context.Context, base *http.Request, client *http.Client) error {
	req := base.Clone(ctx)
	req.Header = base.Header.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Del("Range")
	req.Header.Set("Accept-Encoding", "identity")
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if isRangeBodyEOF(err) {
			return nil
		}
		return fmt.Errorf("连接失败（%s）", rangeNetCause(err))
	}
	defer res.Body.Close()
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return nil
	}
	if coldArchiveHeaderReason(res.Header) != "" {
		return nil
	}
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusGone {
		return errRangeLinkExpired
	}
	return fmt.Errorf("HTTP %d", res.StatusCode)
}

// probeRangeReady asks for the first byte only; the body is closed after one
// successful read so a server that ignores Range cannot stream the whole file.
func probeRangeReady(ctx context.Context, base *http.Request, client *http.Client) (ready, expired bool, err error) {
	req := base.Clone(ctx)
	req.Header = base.Header.Clone()
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", "bytes=0-0")
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		if isRangeBodyEOF(err) {
			return false, false, nil
		}
		return false, false, fmt.Errorf("探测文件可读性失败（%s）", rangeNetCause(err))
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusGone {
		return false, true, nil
	}
	if coldArchiveHeaderReason(res.Header) != "" {
		return false, false, nil
	}
	if res.StatusCode != http.StatusPartialContent && res.StatusCode != http.StatusOK {
		if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests {
			return false, false, nil
		}
		return false, false, fmt.Errorf("探测文件可读性失败：HTTP %d", res.StatusCode)
	}
	var one [1]byte
	n, readErr := res.Body.Read(one[:])
	if n > 0 {
		return true, false, nil
	}
	if readErr != nil && ctx.Err() != nil {
		return false, false, ctx.Err()
	}
	return false, false, nil
}

func isRangeBodyEOF(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "eof") || strings.Contains(msg, "unexpected end of stream") || strings.Contains(msg, "prematurely")
}

// rangeNetCause classifies a failed connection without echoing the signed URL
// that net/http includes in *url.Error messages.
func rangeNetCause(err error) string {
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "已取消"
	case errors.Is(err, context.DeadlineExceeded):
		return "连接超时"
	case errors.As(err, &netErr) && netErr.Timeout():
		return "连接超时"
	case errors.Is(err, net.ErrClosed):
		return "连接已关闭"
	default:
		return "连接异常"
	}
}

func validateContentRange(value string, start, length, total int64) error {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "bytes ") {
		return errors.New("下载响应缺少范围信息")
	}
	span, totalText, ok := strings.Cut(strings.TrimSpace(strings.TrimPrefix(value, "bytes ")), "/")
	if !ok {
		return errors.New("下载响应范围无效")
	}
	first, last, ok := strings.Cut(span, "-")
	if !ok {
		return errors.New("下载响应范围无效")
	}
	gotStart, startErr := strconv.ParseInt(first, 10, 64)
	gotEnd, endErr := strconv.ParseInt(last, 10, 64)
	gotTotal, totalErr := strconv.ParseInt(totalText, 10, 64)
	if startErr != nil || endErr != nil || totalErr != nil || gotStart != start || gotEnd != start+length-1 || gotTotal != total {
		return errors.New("下载响应范围不符")
	}
	return nil
}

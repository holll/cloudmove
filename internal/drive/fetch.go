package drive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
)

var errReadInterrupted = errors.New("文件读取中断")

type tracking struct {
	size   int64
	report func(int64)
}
type progressKey struct{}

// WithProgress scopes the expected length and byte counter to one file and phase.
func WithProgress(ctx context.Context, size int64, report func(int64)) context.Context {
	return context.WithValue(ctx, progressKey{}, tracking{size, report})
}

// Report receives absolute payload byte counts, never protocol or digest reads.
func Report(ctx context.Context, n int64) {
	if p, ok := ctx.Value(progressKey{}).(tracking); ok && p.report != nil {
		p.report(n)
	}
}

// Copy meters writes to disk, refusing oversized downloads even without a
// Content-Length. The metadata digest is verified separately before publication.
func Copy(ctx context.Context, dst io.Writer, src io.Reader) error {
	p, bounded := ctx.Value(progressKey{}).(tracking)
	var done int64
	buf := make([]byte, 128<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := src.Read(buf)
		if n > 0 {
			if bounded && int64(n) > p.size-done {
				return errors.New("文件超出预期大小")
			}
			count, e := dst.Write(buf[:n])
			if e != nil {
				return e
			}
			if count != n {
				return io.ErrShortWrite
			}
			done += int64(n)
			Report(ctx, done)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errReadInterrupted
		}
	}
	if bounded && done != p.size {
		return errors.New("文件长度不符")
	}
	return ctx.Err()
}

// Fetch executes an SDK-issued GET in CloudMove. Preserve the provider's
// redirect policy, authorization headers and account-specific proxy. Never
// return raw network errors: URLs and headers can contain bearer credentials.
func Fetch(ctx context.Context, req *http.Request, client *http.Client, local string) (err error) {
	if req == nil || req.Method != http.MethodGet || req.URL == nil || req.URL.Scheme != "https" || req.URL.Hostname() == "" || req.URL.User != nil || client == nil {
		return errors.New("网盘下载请求无效")
	}
	req = req.Clone(ctx)
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("下载连接失败：%w", ErrTemporary)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if class := HTTPClass(resp.StatusCode); class != nil {
			return fmt.Errorf("下载服务 HTTP %d：%w", resp.StatusCode, class)
		}
		return fmt.Errorf("下载服务返回 HTTP %d", resp.StatusCode)
	}
	if p, ok := ctx.Value(progressKey{}).(tracking); ok && resp.ContentLength >= 0 && resp.ContentLength != p.size {
		return errors.New("下载响应长度不符")
	}
	f, err := os.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(local)
		}
	}()
	err = Copy(ctx, f, resp.Body)
	if errors.Is(err, errReadInterrupted) {
		return errors.Join(fmt.Errorf("下载中断：%w", ErrTemporary), f.Close())
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

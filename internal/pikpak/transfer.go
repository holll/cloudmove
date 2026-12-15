package pikpak

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

func (c *Client) Original(ctx context.Context, p string) (File, error) {
	f, err := c.Resolve(ctx, p)
	if err != nil {
		return File{}, err
	}
	if f.IsDir() {
		return File{}, errors.New("请选择单个文件")
	}
	if f.Link == "" {
		f, err = c.Detail(ctx, f.ID)
		if err != nil {
			return File{}, err
		}
	}
	u, err := url.Parse(f.Link)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return File{}, errors.New("没有可用的 HTTPS 原文件直链")
	}
	return f, nil
}

// DownloadRequest resolves a fresh signed URL without fetching its contents.
// Use the returned client to preserve proxy and redirect policy. The URL is
// sensitive: do not log it or errors from client.Do, or persist it in jobs.
func (c *Client) DownloadRequest(ctx context.Context, p string) (*http.Request, *http.Client, error) {
	f, err := c.Original(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	return c.cdnRequest(ctx, f.Link)
}
func (c *Client) cdnRequest(ctx context.Context, link string) (*http.Request, *http.Client, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", link, nil)
	if err != nil {
		return nil, nil, errors.New("直链无效")
	}
	req.Header.Set("Accept-Encoding", "identity")
	// Do not forward API credentials to the CDN or echo signed URLs on errors.
	cdn := &http.Client{Transport: c.http.Transport, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 5 || r.URL.Scheme != "https" || r.URL.User != nil {
			return http.ErrUseLastResponse
		}
		r.Header.Del("Referer") // signed query parameters must not be forwarded
		return nil
	}}
	return req, cdn, nil
}

func (c *Client) Download(ctx context.Context, p, dest string) (string, error) {
	f, err := c.Original(ctx, p)
	if err != nil {
		return "", err
	}
	if info, e := os.Stat(dest); e == nil && info.IsDir() {
		if !filepath.IsLocal(f.Name) || filepath.Base(f.Name) != f.Name || strings.ContainsAny(f.Name, `\/:`) || !validName(f.Name) {
			return "", errors.New("远端文件名不安全，请明确指定本地文件名")
		}
		dest = filepath.Join(dest, f.Name)
	}
	if _, err = os.Lstat(dest); err == nil {
		return "", fmt.Errorf("目标已存在: %s", dest)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	req, cdn, err := c.cdnRequest(ctx, f.Link)
	if err != nil {
		return "", err
	}
	res, err := cdn.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("%w: 无法连接下载服务器", ErrNetwork)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return "", fmt.Errorf("下载 HTTP %d", res.StatusCode)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".pikpak-*.part")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, res.Body)
	closeErr := tmp.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if f.Size != "" && n != f.Bytes() {
		return "", fmt.Errorf("下载大小不符，期望 %s，收到 %d", f.Size, n)
	}
	// Creating a hard link publishes atomically without ever replacing a target.
	if err = os.Link(tmp.Name(), dest); err != nil {
		return "", fmt.Errorf("保存失败（需要支持硬链接的目录）: %w", err)
	}
	return dest, nil
}

// GCID is SHA-1 over the binary SHA-1 digests of size-dependent chunks.
func gcid(ctx context.Context, r io.Reader, size int64) (string, error) {
	block := int64(256 << 10)
	for size > 512*block && block < 2<<20 {
		block *= 2
	}
	sum := sha1.New()
	buf := make([]byte, block)
	for remaining := size; remaining > 0; {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		part := buf[:min(block, remaining)]
		if _, err := io.ReadFull(r, part); err != nil {
			return "", err
		}
		digest := sha1.Sum(part)
		sum.Write(digest[:])
		remaining -= int64(len(part))
	}
	return fmt.Sprintf("%X", sum.Sum(nil)), nil
}

type ossParams struct {
	KeyID    string `json:"access_key_id"`
	Secret   string `json:"access_key_secret"`
	Token    string `json:"security_token"`
	Bucket   string `json:"bucket"`
	Endpoint string `json:"endpoint"`
	Key      string `json:"key"`
}

func (p ossParams) endpoint() (string, error) {
	raw := p.Endpoint
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Host == "" || u.Port() != "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("OSS 端点无效")
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), p.Bucket+".")
	if strings.HasPrefix(host, "upload-") {
		_, domain, _ := strings.Cut(host, ".")
		if domain == "mypikpak.net" || domain == "mypikpak.com" {
			host = domain
		}
	}
	if host == "mypikpak.net" {
		host = "mypikpak.com"
	}
	if host != "mypikpak.com" && !strings.HasSuffix(host, ".aliyuncs.com") && !strings.HasSuffix(host, ".mypikpak.com") && !strings.HasSuffix(host, ".mypikpak.net") {
		return "", errors.New("未知 OSS 域名")
	}
	return "https://" + host, nil
}

// OSS reports bytes consumed per PUT, not per file. Only attach listeners to
// payload PUTs, never to GCID reads or multipart control requests.
type partProgress struct {
	start  int64
	report func(int64)
}

func (p partProgress) ProgressChanged(event *oss.ProgressEvent) {
	if p.report != nil && event.EventType == oss.TransferDataEvent {
		p.report(p.start + event.ConsumedBytes)
	}
}
func (c *Client) put(ctx context.Context, p ossParams, f *os.File, size int64, report func(int64)) error {
	endpoint, err := p.endpoint()
	if err != nil {
		return err
	}
	if p.KeyID == "" || p.Secret == "" || p.Token == "" || p.Bucket == "" || p.Key == "" {
		return errors.New("OSS 临时凭据不完整")
	}
	transport := &http.Client{Transport: c.http.Transport, Timeout: 30 * time.Minute, CheckRedirect: c.http.CheckRedirect}
	client, err := oss.New(endpoint, p.KeyID, p.Secret, oss.SecurityToken(p.Token), oss.HTTPClient(transport))
	if err != nil {
		return err
	}
	b, err := client.Bucket(p.Bucket)
	if err != nil {
		return err
	}
	opt := oss.WithContext(ctx)
	if size <= 10<<20 {
		return b.PutObject(p.Key, io.NewSectionReader(f, 0, size), opt, oss.ContentLength(size), oss.Progress(partProgress{0, report}))
	}
	partSize := max(int64(16<<20), (size-1)/10000+1)
	job, err := b.InitiateMultipartUpload(p.Key, opt)
	if err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_ = b.AbortMultipartUpload(job, oss.WithContext(cleanup))
		}
	}()
	var parts []oss.UploadPart
	for start := int64(0); start < size; start += partSize {
		n := min(partSize, size-start)
		part, err := b.UploadPart(job, io.NewSectionReader(f, start, n), n, len(parts)+1, opt, oss.Progress(partProgress{start, report}))
		if err != nil {
			return err
		}
		parts = append(parts, part)
	}
	_, err = b.CompleteMultipartUpload(job, parts, opt)
	done = err == nil
	return err
}

type Uploaded struct {
	Local string `json:"local"`
	ID    string `json:"file_id"`
	Rapid bool   `json:"rapid"`
}

func (c *Client) uploadFile(ctx context.Context, local, parent string, report func(int64)) (Uploaded, error) {
	f, err := os.Open(local)
	if err != nil {
		return Uploaded{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Uploaded{}, err
	}
	hash, err := gcid(ctx, f, st.Size())
	if err != nil {
		return Uploaded{}, err
	}
	var out struct {
		File      File `json:"file"`
		Resumable *struct {
			Params ossParams `json:"params"`
		} `json:"resumable"`
	}
	data := object{"kind": "drive#file", "name": st.Name(), "size": st.Size(), "hash": hash, "upload_type": "UPLOAD_TYPE_RESUMABLE", "objProvider": object{"provider": "UPLOAD_TYPE_UNKNOWN"}, "parent_id": parent, "folder_type": "NORMAL"}
	if err = c.call(ctx, "POST", files, nil, data, &out); err != nil {
		return Uploaded{}, fmt.Errorf("初始化上传 (POST /drive/v1/files): %w", err)
	}
	if out.Resumable != nil {
		if err = c.put(ctx, out.Resumable.Params, f, st.Size(), report); err != nil {
			return Uploaded{}, fmt.Errorf("OSS 上传失败: %w", err)
		}
	} else if out.File.ID == "" {
		return Uploaded{}, errors.New("未收到秒传结果或上传凭据")
	}
	return Uploaded{local, out.File.ID, out.Resumable == nil}, nil
}

// Upload stops at the first error. Completed files remain visible to callers.
func (c *Client) Upload(ctx context.Context, paths []string, dest string) ([]Uploaded, error) {
	return c.UploadWithProgress(ctx, paths, dest, nil)
}

// UploadWithProgress reports absolute bytes read by OSS for each local file
// (reset for each file). Instant uploads have no payload and emit no events.
// The callback runs on the request path; it must not block or use this Client.
// The final byte count does not guarantee server acceptance: check the error.
func (c *Client) UploadWithProgress(ctx context.Context, paths []string, dest string, report func(local string, n int64)) ([]Uploaded, error) {
	parent, err := c.Dir(ctx, dest)
	if err != nil {
		return nil, fmt.Errorf("解析上传目标目录: %w", err)
	}
	result := []Uploaded{}
	for _, local := range paths {
		root, err := filepath.Abs(local)
		if err != nil {
			return result, err
		}
		if filepath.Dir(root) == root {
			return result, errors.New("拒绝上传整个文件系统根目录")
		}
		dirs := map[string]string{filepath.Dir(root): parent}
		err = filepath.WalkDir(root, func(p string, d os.DirEntry, e error) error {
			if e != nil {
				return e
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			pid := dirs[filepath.Dir(p)]
			if d.IsDir() {
				id, e := c.ensureDir(ctx, pid, d.Name(), true, true)
				if e == nil {
					dirs[p] = id
				}
				return e
			}
			if !d.Type().IsRegular() {
				return fmt.Errorf("不上传符号链接或特殊文件: %s", p)
			}
			var progress func(int64)
			if report != nil {
				progress = func(n int64) { report(p, n) }
			}
			file, e := c.uploadFile(ctx, p, pid, progress)
			if e != nil {
				return fmt.Errorf("%s: %w", p, e)
			}
			result = append(result, file)
			return nil
		})
		if err != nil {
			return result, err
		}
	}
	return result, nil
}

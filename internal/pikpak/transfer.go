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

type downloadCandidate struct {
	label, url string
	limited    bool
}

func (f File) downloadCandidates() []downloadCandidate {
	rawURL := ""
	if m, ok := f.rawOriginalMedia(); ok {
		rawURL = m.Link.URL
	}
	var entries []downloadCandidate
	seen := map[string]bool{}
	add := func(label, raw string, allowLimited bool) {
		u, limited, ok := validDownloadURL(raw)
		if !ok || (limited && !allowLimited) || seen[u] {
			return
		}
		seen[u] = true
		entries = append(entries, downloadCandidate{label: label, url: u, limited: limited})
	}
	// PikPak can return several signed links for the same object. Prefer an
	// unrestricted original link and the raw octet-stream link over the legacy
	// web_content_link, then fall back to rate-limited links from a fresh detail.
	add("原始媒体链接", rawURL, false)
	add("原始文件直链", f.Links["application/octet-stream"].URL, true)
	add("网页文件直链", f.Link, true)
	add("原始媒体链接", rawURL, true)
	ordered := make([]downloadCandidate, 0, len(entries))
	for _, candidate := range entries {
		if !candidate.limited {
			ordered = append(ordered, candidate)
		}
	}
	for _, candidate := range entries {
		if candidate.limited {
			ordered = append(ordered, candidate)
		}
	}
	return ordered
}

func validDownloadURL(raw string) (string, bool, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return "", false, false
	}
	for _, value := range u.Query()["x_limited"] {
		if value == "1" || value == "101" {
			return raw, true, true
		}
	}
	return raw, false, true
}

func (f File) rawOriginalMedia() (MediaVariant, bool) {
	for _, media := range f.Medias {
		if f.isRawOriginalMedia(media) {
			return media, true
		}
	}
	return MediaVariant{}, false
}

func (f File) isRawOriginalMedia(media MediaVariant) bool {
	if !media.IsOrigin || strings.TrimSpace(media.Link.URL) == "" || strings.Contains(strings.ToLower(media.Category), "transcode") {
		return false
	}
	originPath := downloadObjectPath(media.Link.URL)
	if originPath != "" && originPath != downloadObjectPath(f.Links["application/octet-stream"].URL) {
		for _, other := range f.Medias {
			if !other.IsOrigin && downloadObjectPath(other.Link.URL) == originPath {
				return false
			}
		}
	}
	return true
}

func downloadObjectPath(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	trimmed := strings.Trim(u.Path, "/")
	if trimmed == "" || strings.EqualFold(trimmed, "download") {
		return ""
	}
	return u.Path
}

// DownloadTarget is one selected signed URL candidate for a file. URLs are
// sensitive: log only Label/Host, never Request.URL or client.Do errors.
type DownloadTarget struct {
	Label   string
	Host    string
	Limited bool
	Request *http.Request
	Client  *http.Client
}

func (c *Client) downloadFile(ctx context.Context, p string) (File, error) {
	f, err := c.Resolve(ctx, p)
	if err != nil {
		return File{}, err
	}
	if f.IsDir() {
		return File{}, errors.New("请选择单个文件")
	}
	if len(f.downloadCandidates()) == 0 {
		f, err = c.Detail(ctx, f.ID)
		if err != nil {
			return File{}, err
		}
	}
	if len(f.downloadCandidates()) == 0 {
		return File{}, errors.New("没有可用的 HTTPS 原文件直链")
	}
	return f, nil
}

func (c *Client) Original(ctx context.Context, p string) (File, error) {
	f, err := c.downloadFile(ctx, p)
	if err != nil {
		return File{}, err
	}
	f.Link = f.downloadCandidates()[0].url
	return f, nil
}

// DownloadTargets resolves fresh signed URLs in preference order without
// fetching their contents. Callers can rotate targets after failed rounds.
func (c *Client) DownloadTargets(ctx context.Context, p string) ([]DownloadTarget, error) {
	f, err := c.downloadFile(ctx, p)
	if err != nil {
		return nil, err
	}
	candidates := f.downloadCandidates()
	targets := make([]DownloadTarget, 0, len(candidates))
	for _, candidate := range candidates {
		req, client, err := c.cdnRequest(ctx, candidate.url)
		if err != nil {
			continue
		}
		u, err := url.Parse(candidate.url)
		if err != nil {
			continue
		}
		targets = append(targets, DownloadTarget{
			Label: candidate.label, Host: u.Hostname(), Limited: candidate.limited,
			Request: req, Client: client,
		})
	}
	if len(targets) == 0 {
		return nil, errors.New("没有可用的 HTTPS 原文件直链")
	}
	return targets, nil
}

// DownloadRequest resolves a fresh signed URL without fetching its contents.
// Use the returned client to preserve proxy and redirect policy. The URL is
// sensitive: do not log it or errors from client.Do, or persist it in jobs.
func (c *Client) DownloadRequest(ctx context.Context, p string) (*http.Request, *http.Client, error) {
	targets, err := c.DownloadTargets(ctx, p)
	if err != nil {
		return nil, nil, err
	}
	return targets[0].Request, targets[0].Client, nil
}
func (c *Client) cdnRequest(ctx context.Context, link string) (*http.Request, *http.Client, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", link, nil)
	if err != nil {
		return nil, nil, errors.New("直链无效")
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", androidUA)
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

// Package baidu adapts a Cookie-authenticated Baidu Netdisk client to CloudMove.
package baidu

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"

	sdk "github.com/holll/baidudriver/pkg/baidu"
	"github.com/holll/cloudmove/internal/drive"
)

type disk struct {
	*sdk.Client
	uk string
}

func newClient(cookie string, rt []http.RoundTripper) *sdk.Client {
	if len(rt) > 0 {
		return sdk.NewWithTransport(cookie, rt[0])
	}
	return sdk.New(cookie)
}
func Login(ctx context.Context, cookie string, rt ...http.RoundTripper) (drive.Driver, error) {
	client := newClient(cookie, rt)
	user, err := client.User(ctx)
	if err != nil {
		return nil, translate(err)
	}
	return &disk{Client: client, uk: user.UK.String()}, nil
}
func Open(cookie string, rt ...http.RoundTripper) drive.Driver {
	return &disk{Client: newClient(cookie, rt)}
}
func (d *disk) Identity() string { return d.uk }

func file(f sdk.File) drive.File {
	result := drive.File{ID: f.ID, Name: f.Name, Dir: f.Dir, Size: f.Size}
	if f.MD5 != "" {
		result.Hashes = map[string]string{"md5": f.MD5}
	}
	return result
}

// The cookie SDK returns sanitized text (no typed status) for network
// failures and HTTP statuses other than 401. Match its exact format only.
var apiStatus = regexp.MustCompile(`^百度网盘 [a-z0-9_]* HTTP ([0-9]{3})$`)

func translate(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sdk.ErrAuth) {
		return fmt.Errorf("%w：%w", sdk.ErrAuth, drive.ErrAuth)
	}
	if errors.Is(err, context.DeadlineExceeded) || err.Error() == "百度网盘网络请求失败" {
		return fmt.Errorf("百度网盘：%w", drive.ErrTemporary)
	}
	if m := apiStatus.FindStringSubmatch(err.Error()); m != nil {
		status, _ := strconv.Atoi(m[1])
		if class := drive.HTTPClass(status); class != nil {
			return fmt.Errorf("百度网盘 HTTP %d：%w", status, class)
		}
	}
	if errors.Is(err, sdk.ErrNotFound) {
		return drive.ErrNotFound
	}
	return err
}
func (d *disk) Stat(ctx context.Context, p string) (drive.File, error) {
	f, err := d.Client.Stat(ctx, p)
	return file(f), translate(err)
}
func (d *disk) List(ctx context.Context, p string) ([]drive.File, error) {
	files, err := d.Client.List(ctx, p)
	if err != nil {
		return nil, translate(err)
	}
	out := make([]drive.File, len(files))
	for i, f := range files {
		out[i] = file(f)
	}
	return out, nil
}

func (d *disk) Download(ctx context.Context, remote, local string) error {
	req, client, err := d.Client.DownloadRequest(ctx, remote)
	if err != nil {
		return translate(err)
	}
	return drive.Fetch(ctx, req, client, local)
}
func (d *disk) Upload(ctx context.Context, local, dir string) error {
	return translate(d.Client.UploadWithProgress(ctx, local, dir, func(n int64) { drive.Report(ctx, n) }))
}

func (d *disk) Mkdir(ctx context.Context, p string) error { return translate(d.Client.Mkdir(ctx, p)) }

// The pinned SDK has no recycle-by-ID operation. Never emulate that with a
// path-only delete: a replacement may have appeared since verification.
func (*disk) CanRemoveSource() bool { return false }
func (*disk) RemoveSource(context.Context, string, drive.File) error {
	return drive.ErrRemoveUnsupported
}

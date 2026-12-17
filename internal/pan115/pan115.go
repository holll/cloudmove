// Package pan115 adapts the 115 Go SDK. Paths are resolved by listing their
// parents: a first-match path lookup could silently select a duplicate name.
package pan115

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/go-resty/resty/v2"
	sdk "github.com/holll/115driver/pkg/driver"
	"github.com/holll/cloudmove/internal/drive"
)

type account struct {
	cr sdk.Credential
	id string
	rt http.RoundTripper
}

func (a *account) Identity() string { return a.id }

func Open(cookie string, rt ...http.RoundTripper) (drive.Driver, error) {
	bad := errors.New("请输入有效的 115 Cookie（UID、CID、SEID，KID 可选）")
	if strings.ContainsAny(cookie, "\r\n\x00") {
		return nil, bad
	}
	selected := []string{}
	seen := map[string]bool{}
	for _, item := range strings.Split(cookie, ";") {
		k, v, _ := strings.Cut(strings.TrimSpace(item), "=")
		k = strings.ToUpper(k)
		switch k {
		case "UID", "CID", "SEID", "KID":
			if seen[k] || (&http.Cookie{Name: k, Value: v}).Valid() != nil {
				return nil, bad
			}
			selected = append(selected, k+"="+v)
			seen[k] = true
		}
	}
	var cr sdk.Credential
	if cr.FromCookie(strings.Join(selected, ";")) != nil {
		return nil, bad
	}
	id, _, _ := strings.Cut(cr.UID, "_")
	uid, err := strconv.ParseInt(id, 10, 64)
	if err != nil || uid <= 0 {
		return nil, bad
	}
	tr := http.DefaultTransport
	if len(rt) > 0 {
		tr = rt[0]
	}
	return &account{cr: cr, id: strconv.FormatInt(uid, 10), rt: tr}, nil
}

func Login(ctx context.Context, cookie string, rt ...http.RoundTripper) (drive.Driver, error) {
	d, err := Open(cookie, rt...)
	if err != nil {
		return nil, err
	}
	a := d.(*account)
	// LoginCheck performs an SSO login that may invalidate other devices.
	user, err := a.client(ctx).GetUser()
	if err != nil || user == nil || strconv.FormatInt(user.UserID, 10) != a.id {
		return nil, failure(ctx, "账号验证", err)
	}
	return a, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// 115 hashes the whole file before deciding whether it can rapid-upload it.
// Report that scan as its own phase, then return to plain upload progress once
// the SDK starts sending bytes.
func uploadProgress(ctx context.Context) func(int64) {
	return func(n int64) {
		drive.SetPhase(ctx, "upload")
		drive.Report(ctx, n)
	}
}

func uploadHashProgress(ctx context.Context) *sdk.UploadMultipartProgressCallbacks {
	return &sdk.UploadMultipartProgressCallbacks{Hash: func(n int64) {
		drive.SetPhase(ctx, "verifyUpload")
		drive.Report(ctx, n)
	}}
}

// The SDK stores mutable request state. Use a client per operation and share
// only net/http's transport. Limit the SDK's range-verification loop.
func (a *account) client(ctx context.Context) *sdk.Pan115Client {
	c := sdk.New(sdk.WithClient(&http.Client{Transport: a.rt, Timeout: 45 * time.Second, CheckRedirect: noRedirect}), sdk.UA(sdk.UA115Browser), sdk.WithUpload(ctx, uploadProgress(ctx))).ImportCredential(&a.cr)
	// CheckErr in the SDK can return only the server's free-form error
	// text. Classify structured failures before it discards status and errno.
	c.Client.OnAfterResponse(func(_ *resty.Client, r *resty.Response) error {
		if class := drive.HTTPClass(r.StatusCode()); class != nil {
			return class
		}
		var v struct {
			Errno json.Number `json:"errno"`
			Code  json.Number `json:"code"`
		}
		if json.Unmarshal(r.Body(), &v) == nil {
			for _, code := range []json.Number{v.Errno, v.Code} {
				if n, e := code.Int64(); e == nil && isAuth(sdk.GetErr(int(n))) {
					return drive.ErrAuth
				}
			}
		}
		return nil
	})
	initCalls := 0
	c.Client.OnBeforeRequest(func(_ *resty.Client, r *resty.Request) error {
		if r.URL == sdk.ApiUploadInit {
			initCalls++
			if initCalls > 2 {
				return errors.New("115 重复校验，已停止")
			}
		}
		r.SetContext(ctx)
		return ctx.Err()
	})
	return c
}

func isAuth(err error) bool {
	for _, target := range []error{drive.ErrAuth, sdk.ErrNotLogin, sdk.ErrBadCookie, sdk.ErrLoginTwoStepVerify, sdk.ErrCredentialInvalid, sdk.ErrSessionExited, sdk.ErrFailedToLogin, sdk.ErrDoesLoggedOut, sdk.ErrRepeatLogin} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}
func failure(ctx context.Context, op string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var ne net.Error
	switch {
	case isAuth(err):
		return fmt.Errorf("115 %s失败：%w", op, drive.ErrAuth)
	case errors.Is(err, drive.ErrTemporary) || errors.As(err, &ne):
		return fmt.Errorf("115 %s失败：%w", op, drive.ErrTemporary)
	}
	return errors.New("115 " + op + "失败，请检查网络或登录状态")
}

type entry struct {
	drive.File
	pick string
}

func validName(n string) bool {
	return n != "" && n != "." && n != ".." && !strings.ContainsAny(n, "/\\\x00")
}

func children(ctx context.Context, c *sdk.Pan115Client, id string) ([]entry, error) {
	rows := []entry{}
	names := map[string]bool{}
	count := -1
	for {
		req := c.NewRequest().ForceContentType("application/json")
		page, err := sdk.GetFiles(req, id, sdk.WithOffset(int64(len(rows))), sdk.WithLimit(500))
		if err != nil || page == nil || !page.State || string(page.CategoryID) != id || page.Offset != len(rows) {
			return nil, failure(ctx, "读取目录", err)
		}
		if count == -1 {
			count = page.Count
		}
		if count != page.Count || len(rows)+len(page.Files) > count || len(page.Files) == 0 && len(rows) < count {
			return nil, errors.New("115 目录分页变化，请重新读取")
		}
		for _, f := range page.Files {
			item := entry{File: drive.File{ID: f.FileID, Name: f.Name, Size: int64(f.Size)}, pick: f.PickCode}
			parent := string(f.CategoryID)
			if item.ID == "" {
				item.ID = string(f.CategoryID)
				item.Dir = true
				parent = f.ParentID
			} else if f.Sha1 != "" {
				item.Hashes = map[string]string{"sha1": f.Sha1}
			}
			if !validName(item.Name) || item.ID == "" || item.ID == "0" || item.Size < 0 || parent != id {
				return nil, errors.New("115 目录项信息不完整")
			}
			if names[item.Name] {
				return nil, errors.New("115 目录中存在同名文件或目录")
			}
			names[item.Name] = true
			rows = append(rows, item)
		}
		if len(rows) == count {
			return rows, nil
		}
	}
}

func resolve(ctx context.Context, c *sdk.Pan115Client, p string, mkdir bool) (entry, error) {
	if err := ctx.Err(); err != nil {
		return entry{}, err
	}
	if !path.IsAbs(p) || path.Clean(p) != p || strings.ContainsAny(p, "\\\x00") {
		return entry{}, errors.New("115 路径无效")
	}
	current := entry{File: drive.File{ID: "0", Dir: true, Name: "/"}}
	if p == "/" {
		return current, nil
	}
	for _, name := range strings.Split(p[1:], "/") {
		if !current.Dir {
			return entry{}, errors.New("115 路径不是目录")
		}
		rows, err := children(ctx, c, current.ID)
		if err != nil {
			return entry{}, err
		}
		var next entry
		for _, row := range rows {
			if row.Name == name {
				next = row
				break
			}
		}
		if next.ID == "" {
			if !mkdir {
				return entry{}, drive.ErrNotFound
			}
			id, err := c.Mkdir(current.ID, name)
			if err != nil || id == "" || id == "0" {
				return entry{}, failure(ctx, "创建目录", err)
			}
			next = entry{File: drive.File{ID: id, Name: name, Dir: true}}
		}
		current = next
	}
	if mkdir && !current.Dir {
		return entry{}, errors.New("115 同名文件已存在")
	}
	return current, nil
}

func (a *account) Stat(ctx context.Context, p string) (drive.File, error) {
	item, err := resolve(ctx, a.client(ctx), p, false)
	return item.File, err
}
func (a *account) Mkdir(ctx context.Context, p string) error {
	_, err := resolve(ctx, a.client(ctx), p, true)
	return err
}
func (a *account) List(ctx context.Context, p string) ([]drive.File, error) {
	c := a.client(ctx)
	dir, err := resolve(ctx, c, p, false)
	if err != nil {
		return nil, err
	}
	if !dir.Dir {
		return nil, errors.New("115 路径不是目录")
	}
	rows, err := children(ctx, c, dir.ID)
	if err != nil {
		return nil, err
	}
	out := make([]drive.File, len(rows))
	for i, r := range rows {
		out[i] = r.File
	}
	return out, nil
}

func (a *account) Upload(ctx context.Context, local, dir string) error {
	st, err := os.Lstat(local)
	if err != nil || !st.Mode().IsRegular() || !validName(st.Name()) {
		return errors.New("115 本地文件无效")
	}
	c := a.client(ctx)
	dest, err := resolve(ctx, c, dir, false)
	if err != nil {
		return err
	}
	if !dest.Dir {
		return errors.New("115 上传目标不是目录")
	}
	rows, err := children(ctx, c, dest.ID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Name == st.Name() {
			return errors.New("115 目标已存在")
		}
	}
	f, err := os.Open(local)
	if err != nil {
		return errors.New("115 无法打开缓存文件")
	}
	defer f.Close()
	// The SDK consumes *os.File synchronously; never release the cache while it is uploading.
	if err := c.RapidUploadOrByMultipartWithCallbacks(dest.ID, st.Name(), st.Size(), f, uploadHashProgress(ctx), sdk.UploadMultipartWithThreadsNum(1)); err != nil {
		return failure(ctx, "上传", err)
	}
	return ctx.Err()
}

func (a *account) Download(ctx context.Context, remote, local string) error {
	if _, err := os.Lstat(local); !errors.Is(err, os.ErrNotExist) {
		return errors.New("下载目标已存在或不可访问")
	}
	c := a.client(ctx)
	item, err := resolve(ctx, c, remote, false)
	if err != nil {
		return err
	}
	if item.Dir || item.pick == "" || len(item.Hashes["sha1"]) != 40 {
		return errors.New("115 缺少下载标识或 SHA1")
	}
	info, err := c.DownloadWithUA(item.pick, sdk.UA115Browser)
	if err != nil || info == nil || !info.Url.Valid || int64(info.FileSize) != item.Size || info.FileName != item.Name || info.PickCode != "" && info.PickCode != item.pick {
		return failure(ctx, "确认下载信息", err)
	}
	return fetch(ctx, info, local, a.rt)
}

func fetch(ctx context.Context, info *sdk.DownloadInfo, local string, rt http.RoundTripper) error {
	u, err := url.Parse(info.Url.Url)
	if err != nil || u.User != nil || u.Port() != "" || u.Scheme != "https" && u.Scheme != "http" || !(strings.HasSuffix(u.Hostname(), ".115.com") || strings.HasSuffix(u.Hostname(), ".115cdn.com")) {
		return errors.New("115 下载地址不受信任")
	}
	u.Scheme = "https"
	req, err := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if err != nil {
		return errors.New("115 下载地址无效")
	}
	req.Header.Set("User-Agent", sdk.UA115Browser)
	req.Header.Set("Accept-Encoding", "identity")
	// SDK headers include the account's API cookies. Only pass the ephemeral
	// download ticket; never forward account credentials or follow redirects.
	for _, cookie := range (&http.Request{Header: info.Header}).Cookies() {
		switch strings.ToUpper(cookie.Name) {
		case "UID", "CID", "SEID", "KID", "PATH", "DOMAIN", "EXPIRES", "MAX-AGE", "SECURE", "HTTPONLY", "SAMESITE":
			continue
		}
		req.AddCookie(cookie)
	}
	return drive.Fetch(ctx, req, &http.Client{Transport: rt, CheckRedirect: noRedirect, Timeout: 24 * time.Hour}, local)
}

func (a *account) Rename(ctx context.Context, p, name string) error {
	if p == "/" || !validName(name) {
		return errors.New("115 路径或名称无效")
	}
	c := a.client(ctx)
	item, err := resolve(ctx, c, p, false)
	if err != nil {
		return err
	}
	if item.Name == name {
		return ctx.Err()
	}
	if err = c.Rename(item.ID, name); err != nil {
		return failure(ctx, "重命名", err)
	}
	return ctx.Err()
}

func (a *account) Delete(ctx context.Context, p string, expected drive.File) error {
	if p == "/" || expected.Dir {
		return errors.New("仅支持删除单个文件，不删除文件夹")
	}
	c := a.client(ctx)
	current, err := resolve(ctx, c, p, false)
	if err != nil {
		return err
	}
	if current.Dir || !drive.SameSource(p, expected, current.File, "sha1") {
		return drive.ErrSourceChanged
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = c.Delete(current.ID); err != nil {
		return failure(ctx, "删除文件", err)
	}
	return ctx.Err()
}

func (*account) CanRemoveSource() bool { return true }
func (a *account) RemoveSource(ctx context.Context, p string, expected drive.File) error {
	id, err := strconv.ParseUint(expected.ID, 10, 64)
	if !drive.SameSource(p, expected, expected, "sha1") || err != nil || id == 0 || strconv.FormatUint(id, 10) != expected.ID {
		return drive.ErrSourceChanged
	}
	c := a.client(ctx)
	current, err := resolve(ctx, c, p, false)
	if err != nil {
		return err
	}
	if !drive.SameSource(p, expected, current.File, "sha1") {
		return drive.ErrSourceChanged
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// Delete submits fid[0] to /rb/delete. Never call CleanRecycleBin.
	if err = c.Delete(current.ID); err != nil {
		return failure(ctx, "回收源文件", err)
	}
	return nil
}

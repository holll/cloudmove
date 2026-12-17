// Package pik adapts the PikPak Go SDK, without reading any CLI profiles.
package pik

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/holll/cloudmove/internal/drive"
	"github.com/holll/cloudmove/internal/pikpak"
)

type account struct {
	client *pikpak.Client
	id     string
}

func (a *account) Identity() string { return a.id }

func transport(rt []http.RoundTripper) http.RoundTripper {
	if len(rt) > 0 {
		return rt[0]
	}
	return nil
}

func Login(ctx context.Context, email, password, refresh string, save func(pikpak.Session) error, rt ...http.RoundTripper) (drive.Driver, error) {
	email, refresh = strings.TrimSpace(email), strings.TrimSpace(refresh)
	if refresh != "" && (email != "" || password != "") || refresh == "" && (!strings.Contains(email, "@") || password == "") {
		return nil, errors.New("请提供 PikPak 邮箱和密码，或仅提供刷新令牌")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Do not publish a partial session or refresh during initial authentication.
	s := pikpak.Session{Refresh: refresh}
	c := pikpak.NewWithTransport(s, func(next pikpak.Session) error { s = next; return nil }, transport(rt))
	c.NoRetry = true
	var err error
	if refresh != "" {
		err = c.Refresh(ctx)
	} else {
		err = c.SignIn(ctx, email, password)
	}
	if err != nil {
		return nil, safe(ctx, err, "登录")
	}
	if s.UserID == "" {
		me, err := c.Me(ctx)
		if err != nil {
			return nil, safe(ctx, err, "账号验证")
		}
		if me.ID == "" {
			return nil, errors.New("无法确认 PikPak 账号 ID")
		}
		s.UserID = me.ID
	}
	if save != nil && save(s) != nil {
		return nil, errors.New("PikPak 会话保存失败")
	}
	return Open(s, save, rt...), nil
}

func Open(s pikpak.Session, save func(pikpak.Session) error, rt ...http.RoundTripper) drive.Driver {
	a := &account{id: s.UserID}
	a.client = pikpak.NewWithTransport(s, func(next pikpak.Session) error {
		if next.UserID != a.id || next.UserID == "" {
			return fmt.Errorf("PikPak 刷新身份不一致：%w", drive.ErrAuth)
		}
		if save != nil {
			return save(next)
		}
		return nil
	}, transport(rt))
	return a
}

// The SDK keeps its apiError type private. Read only the fixed numeric
// prefix; never expose the provider's error name, body or signed URL.
var apiStatus = regexp.MustCompile(`PikPak HTTP ([0-9]{3})，错误码 ([0-9]+) `)

func safe(ctx context.Context, err error, op string) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var ne net.Error
	var class error
	switch {
	case errors.Is(err, drive.ErrAuth):
		class = drive.ErrAuth
	case errors.Is(err, pikpak.ErrNetwork) || errors.As(err, &ne):
		class = drive.ErrTemporary
	default:
		if m := apiStatus.FindStringSubmatch(err.Error()); m != nil {
			status, _ := strconv.Atoi(m[1])
			class = drive.HTTPClass(status)
			if m[2] == "9" || m[2] == "10" || m[2] == "4002" || m[2] == "4126" || strings.Contains(err.Error(), "操作频繁") {
				class = drive.ErrAuth
			}
		}
		if class == nil && errors.Is(err, pikpak.ErrAuth) {
			class = drive.ErrAuth
		}
	}
	if class != nil {
		return fmt.Errorf("PikPak %s失败：%w", op, class)
	}
	return errors.New("PikPak " + op + "失败")
}

func valid(p string) bool {
	return path.IsAbs(p) && path.Clean(p) == p && !strings.ContainsAny(p, "\\\x00")
}
func convert(f pikpak.File) (drive.File, error) {
	out := drive.File{ID: f.ID, Name: f.Name, Dir: f.IsDir()}
	if out.Dir {
		return out, nil
	}
	size, err := f.Size.Int64()
	if f.Kind != "drive#file" || size < 0 || err != nil {
		return drive.File{}, errors.New("PikPak 文件类型或大小无效")
	}
	out.Size = size
	if f.Hash != "" {
		out.Hashes = map[string]string{"gcid": f.Hash}
	}
	return out, nil
}
func (a *account) Stat(ctx context.Context, p string) (drive.File, error) {
	if !valid(p) {
		return drive.File{}, errors.New("PikPak 路径无效")
	}
	if err := ctx.Err(); err != nil {
		return drive.File{}, err
	}
	f, err := a.client.Resolve(ctx, p)
	// SDK lookup wraps only ErrNotFound after reading every page. An API
	// 404 also wraps the server error and is not proof the name is vacant.
	if errors.Unwrap(err) == pikpak.ErrNotFound {
		return drive.File{}, drive.ErrNotFound
	}
	if err != nil {
		return drive.File{}, safe(ctx, err, "解析路径（请检查同名项）")
	}
	return convert(f)
}
func (a *account) List(ctx context.Context, p string) ([]drive.File, error) {
	dir, err := a.Stat(ctx, p)
	if err != nil {
		return nil, err
	}
	if !dir.Dir {
		return nil, errors.New("PikPak 路径不是目录")
	}
	files := []drive.File{}
	seen := map[string]bool{}
	var invalid error
	err = a.client.ForEachChild(ctx, dir.ID, func(row pikpak.File) error {
		if err := ctx.Err(); err != nil {
			invalid = err
			return err
		}
		if row.Parent != dir.ID || seen[row.Name] || row.Name == "" || strings.ContainsAny(row.Name, "/\\\x00") || row.Name == "." || row.Name == ".." {
			invalid = errors.New("PikPak 目录含同名项或异常条目")
			return invalid
		}
		seen[row.Name] = true
		f, err := convert(row)
		if err != nil {
			invalid = err
			return err
		}
		files = append(files, f)
		return nil
	})
	if invalid != nil {
		return nil, invalid
	}
	if err != nil {
		return nil, safe(ctx, err, "读取目录")
	}
	drive.SortByName(files)
	return files, nil
}
func (a *account) Mkdir(ctx context.Context, p string) error {
	if !valid(p) {
		return errors.New("PikPak 路径无效")
	}
	if p == "/" {
		return ctx.Err()
	}
	_, err := a.client.Mkdir(ctx, p, true)
	return safe(ctx, err, "创建目录")
}
func (a *account) Download(ctx context.Context, remote, local string) error {
	if _, err := os.Lstat(local); !errors.Is(err, os.ErrNotExist) {
		return errors.New("下载目标已存在或不可访问")
	}
	return a.download(ctx, remote, local, false)
}

func (*account) CanResumeDownload() bool { return true }

func (a *account) DownloadResume(ctx context.Context, remote, local string) error {
	if st, err := os.Lstat(local); err == nil {
		if !st.Mode().IsRegular() {
			return errors.New("下载目标不是普通文件")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return errors.New("下载目标不可访问")
	}
	return a.download(ctx, remote, local, true)
}

func (a *account) download(ctx context.Context, remote, local string, resume bool) error {
	f, err := a.Stat(ctx, remote)
	if err != nil {
		return err
	}
	if f.Dir {
		return errors.New("请选择单个文件")
	}
	// Bind the download to the resolved object rather than resolving a mutable path twice.
	// PikPak's CDN supports Range; read it through parallel windows like Piko.
	// Each failed round asks for fresh signed URLs and rotates to the next link
	// candidate (unrestricted original/octet-stream links first).
	round := 0
	if err = drive.FetchConcurrent(ctx, func(c context.Context) (*http.Request, *http.Client, error) {
		targets, requestErr := a.client.DownloadTargets(c, "id:"+f.ID)
		if requestErr != nil {
			return nil, nil, safe(c, requestErr, "下载")
		}
		target := targets[round%len(targets)]
		round++
		label := target.Label
		if target.Limited {
			label += "（受限）"
		}
		drive.Logf(c, "PikPak 下载线路：%s（%s）", label, target.Host)
		return target.Request, target.Client, nil
	}, local, f.Size); err != nil {
		if !resume {
			_ = os.Remove(local)
		}
		return err
	}
	st, err := os.Lstat(local)
	if err != nil || !st.Mode().IsRegular() || st.Size() != f.Size {
		_ = os.Remove(local)
		return errors.New("PikPak 下载文件与源信息不符")
	}
	return nil
}
func (a *account) Upload(ctx context.Context, local, dir string) error {
	st, err := os.Lstat(local)
	if err != nil || !st.Mode().IsRegular() || !valid(dir) || strings.ContainsAny(st.Name(), "/\\") {
		return errors.New("无效上传路径或本地文件")
	}
	_, err = a.Stat(ctx, path.Join(dir, st.Name()))
	if err == nil {
		return errors.New("PikPak 目标已存在")
	}
	if !errors.Is(err, drive.ErrNotFound) {
		return err
	}
	uploaded, err := a.client.UploadWithProgress(ctx, []string{local}, dir, func(_ string, n int64) { drive.Report(ctx, n) })
	if err != nil {
		return safe(ctx, err, "上传")
	}
	if len(uploaded) != 1 {
		return errors.New("无法确认 PikPak 上传结果")
	}
	return nil
}

func validEntryName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00\r\n")
}

func (a *account) Rename(ctx context.Context, p, name string) error {
	if !valid(p) || p == "/" {
		return errors.New("PikPak 路径无效")
	}
	if !validEntryName(name) {
		return errors.New("请填写新的名称，而不是路径")
	}
	if path.Base(p) == name {
		return ctx.Err()
	}
	return safe(ctx, a.client.Change(ctx, "rename", p, name), "重命名")
}

func (a *account) Delete(ctx context.Context, p string, expected drive.File) error {
	if !valid(p) || p == "/" {
		return errors.New("PikPak 路径无效")
	}
	if expected.Dir {
		return errors.New("仅支持删除单个文件，不删除文件夹")
	}
	current, err := a.Stat(ctx, p)
	if err != nil {
		return err
	}
	if current.Dir {
		return errors.New("仅支持删除单个文件，不删除文件夹")
	}
	if !drive.SameSource(p, expected, current, "gcid") {
		return drive.ErrSourceChanged
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// Never let the SDK replay a destructive request.
	old := a.client.NoRetry
	a.client.NoRetry = true
	defer func() { a.client.NoRetry = old }()
	return safe(ctx, a.client.Trash(ctx, pikpak.File{ID: current.ID}), "删除文件")
}

func (*account) CanRemoveSource() bool { return true }
func (a *account) RemoveSource(ctx context.Context, p string, expected drive.File) error {
	if !drive.SameSource(p, expected, expected, "gcid") {
		return drive.ErrSourceChanged
	}
	// List checks every parent_id, rejects duplicates and collects all pages.
	rows, err := a.List(ctx, path.Dir(p))
	if err != nil {
		return err
	}
	for _, current := range rows {
		if current.Name != expected.Name {
			continue
		}
		if !drive.SameSource(p, expected, current, "gcid") {
			return drive.ErrSourceChanged
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		// Do not allow automatic SDK replays of the one-shot trash request.
		old := a.client.NoRetry
		a.client.NoRetry = true
		defer func() { a.client.NoRetry = old }()
		return safe(ctx, a.client.Trash(ctx, pikpak.File{ID: current.ID}), "回收源文件")
	}
	return drive.ErrNotFound
}

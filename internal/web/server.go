// Package web serves the embedded application and its same-origin API.
package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/holll/cloudmove/internal/accounts"
	"github.com/holll/cloudmove/internal/drive"
	"github.com/holll/cloudmove/internal/transfer"
)

//go:embed static/*
var pages embed.FS

type server struct {
	key, dir       string
	acc            *accounts.Store
	engine         *transfer.Engine
	localOnly      bool
	auth           sync.Mutex
	session        string
	expiry         time.Time
	sessionChanged chan struct{}
	shutdown       context.Context
	qr             pairing
	// Account removal and task submission must not race.
	change sync.Mutex
}
type obj map[string]any

const cookieName = "cloudmove_session"

// Option configures the management server.
type Option func(*server)

// WithShutdown ends active event streams before http.Server.Shutdown waits
// for handlers, without canceling regular requests in flight.
func WithShutdown(ctx context.Context) Option { return func(s *server) { s.shutdown = ctx } }

func New(key, dir string, store *accounts.Store, engine *transfer.Engine, localOnly bool, options ...Option) http.Handler {
	s := &server{key: key, dir: dir, acc: store, engine: engine, localOnly: localOnly, sessionChanged: make(chan struct{})}
	for _, option := range options {
		option(s)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/", s.api)
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("GET /login", s.loginPage)
	assets, _ := fs.Sub(pages, "static")
	mux.Handle("GET /", http.FileServerFS(assets))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; img-src 'self' data:")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if s.localOnly && !loopbackHost(r.Host) {
			http.Error(w, "仅允许本机访问", 403)
			return
		}
		// Authenticate before routing. The only public endpoints are the login
		// page, its assets, and the login submission itself.
		authed := s.authenticated(r)
		if !authed && !publicLoginRequest(r) {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				fail(w, 401, "请先登录 CloudMove")
				return
			}
			if wantsDocument(r) {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
				return
			}
			http.Error(w, "请先登录 CloudMove", http.StatusUnauthorized)
			return
		}
		if authed && r.URL.Path == "/login" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func loopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	} else {
		host = strings.Trim(host, "[]")
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func publicLoginRequest(r *http.Request) bool {
	if r.URL.Path == "/api/login" {
		return r.Method == http.MethodPost
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	switch r.URL.Path {
	case "/login", "/login.js", "/style.css":
		return true
	}
	return false
}

func wantsDocument(r *http.Request) bool {
	if r.URL.Path == "/" || r.URL.Path == "/index.html" {
		return true
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

func (s *server) loginPage(w http.ResponseWriter, r *http.Request) {
	data, err := pages.ReadFile("static/login.html")
	if err != nil {
		log.Printf("读取登录页失败：%v", err)
		http.Error(w, "登录页不可用", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(data)
}
func respond(w http.ResponseWriter, status int, x any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(x)
}
func fail(w http.ResponseWriter, status int, msg string) { respond(w, status, obj{"error": msg}) }
func decode[T any](r *http.Request) (T, error) {
	var v T
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(&v) != nil || d.Decode(new(any)) != io.EOF {
		return v, errors.New("请求格式错误")
	}
	return v, nil
}
func same(a, b string) bool { return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
func (s *server) authorized(token string) bool {
	s.auth.Lock()
	defer s.auth.Unlock()
	return same(s.session, token) && time.Now().Before(s.expiry)
}
func (s *server) sessionCookie(r *http.Request) (string, bool) {
	for _, c := range r.Cookies() {
		if c.Name == cookieName && s.authorized(c.Value) {
			return c.Value, true
		}
	}
	return "", false
}
func (s *server) authenticated(r *http.Request) bool {
	_, ok := s.sessionCookie(r)
	return ok
}
func (s *server) sign(w http.ResponseWriter, in bool) {
	s.auth.Lock()
	age := -1
	s.session = ""
	if in {
		age = 12 * 3600
		s.session = rand.Text()
		s.expiry = time.Now().Add(12 * time.Hour)
	}
	token := s.session
	close(s.sessionChanged)
	s.sessionChanged = make(chan struct{})
	s.auth.Unlock()
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: age})
	// Remove the cookie used by older builds under /api/ so it cannot shadow
	// the path-wide session cookie on API requests.
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/api/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: -1})
	respond(w, 200, obj{})
}
func (s *server) api(w http.ResponseWriter, r *http.Request) {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	origin := r.Header.Get("Origin")
	site := r.Header.Get("Sec-Fetch-Site")
	if media != "application/json" || r.Header.Get("X-CloudMove") != "1" || (origin != "" && origin != "http://"+r.Host) || (site != "" && site != "same-origin") {
		fail(w, 403, "仅允许同源请求")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	defer r.Body.Close()
	if r.URL.Path == "/api/login" {
		q, err := decode[struct{ Key string }](r)
		if err != nil || !same(s.key, q.Key) {
			fail(w, 401, "管理口令不正确")
			return
		}
		s.sign(w, true)
		return
	}
	token, ok := s.sessionCookie(r)
	if !ok {
		fail(w, 401, "请先登录 CloudMove")
		return
	}
	if r.URL.Path == "/api/logout" {
		s.sign(w, false)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	result, err := s.route(r.WithContext(ctx), token)
	if err != nil {
		log.Printf("API %s %s 失败：%v", r.Method, r.URL.Path, err)
		fail(w, 400, err.Error())
		return
	}
	respond(w, 200, result)
}
func valid(p string) bool {
	return strings.HasPrefix(p, "/") && path.Clean(p) == p && !strings.ContainsAny(p, "\x00\r\n\\")
}
func validEntryName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00\r\n")
}
func canRename(d drive.Driver) bool {
	c, ok := d.(interface{ CanRename() bool })
	return ok && c.CanRename()
}
func canDelete(d drive.Driver) bool {
	c, ok := d.(interface{ CanDelete() bool })
	return ok && c.CanDelete()
}

// guardFileMutation blocks renames and deletions while a transfer using the
// account is actively running. Queued tasks will detect source changes later.
func (s *server) guardFileMutation(name string) error {
	if s.engine == nil {
		return nil
	}
	tasks, err := s.engine.Tasks()
	if err != nil {
		log.Printf("读取任务状态失败：%v", err)
		return errors.New("无法判断任务状态")
	}
	for _, t := range tasks {
		if t.Src != name && t.Dst != name {
			continue
		}
		switch t.Status {
		case "running", "scanning", "pausing", "canceling":
			return errors.New("该网盘正在迁移文件，请先暂停相关任务，再重命名或删除文件")
		}
	}
	return nil
}
func (s *server) route(r *http.Request, session string) (any, error) {
	ctx := r.Context()
	switch r.URL.Path {
	case "/api/state":
		return s.state(ctx)
	case "/api/connect":
		q, err := decode[accounts.Login](r)
		if err != nil {
			return nil, err
		}
		return obj{}, s.acc.Connect(ctx, q)
	case "/api/disconnect":
		q, err := decode[struct{ Name string }](r)
		if err != nil {
			return nil, err
		}
		s.change.Lock()
		defer s.change.Unlock()
		tasks, err := s.engine.Tasks()
		if err != nil {
			return nil, errors.New("无法判断任务状态")
		}
		blocked, err := s.engine.AuthPaused()
		if err != nil {
			return nil, errors.New("无法判断队列状态")
		}
		for _, t := range tasks {
			if t.Src != q.Name && t.Dst != q.Name {
				continue
			}
			switch t.Status {
			case "running", "scanning", "pausing", "canceling":
				return nil, errors.New("请先暂停正在使用该账号的任务")
			case "queued", "retry", "disk":
				if !blocked {
					return nil, errors.New("请先暂停使用该账号的排队任务")
				}
			}
		}
		return obj{}, s.acc.Disconnect(q.Name)
	case "/api/qr/start":
		q, err := decode[struct{ Name, Proxy string }](r)
		if err != nil {
			return nil, err
		}
		if err = s.acc.Check(accounts.Info{Name: q.Name, Kind: "115"}); err != nil {
			return nil, err
		}
		rt, err := s.acc.Transport("115", q.Proxy)
		if err != nil {
			return nil, err
		}
		return s.qr.start(session, q.Name, q.Proxy, rt)
	case "/api/qr/poll":
		q, err := decode[struct{ ID string }](r)
		if err != nil {
			return nil, err
		}
		return s.qr.poll(ctx, s.acc, session, q.ID)
	case "/api/list":
		q, err := decode[struct{ Name, Path string }](r)
		if err != nil || !valid(q.Path) {
			return nil, errors.New("请使用 / 开头的有效路径")
		}
		d, err := s.acc.Lookup(q.Name)
		if err != nil {
			return nil, err
		}
		files, err := d.List(ctx, q.Path)
		if err != nil {
			log.Printf("读取目录失败（账号 %s，路径 %q）：%v", q.Name, q.Path, err)
			return nil, errors.New("无法读取目录，请检查会话、代理和目录路径")
		}
		drive.SortByName(files)
		if files == nil {
			files = []drive.File{}
		}
		caps := obj{"rename": canRename(d), "delete": canDelete(d)}
		return obj{"files": files, "capabilities": caps}, nil
	case "/api/mkdir":
		q, err := decode[struct{ Name, Path, Folder string }](r)
		if err != nil || !valid(q.Path) {
			return nil, errors.New("请使用 / 开头的有效目录路径")
		}
		folder := strings.TrimSpace(q.Folder)
		if !validEntryName(folder) {
			return nil, errors.New("请填写单个文件夹名称，不能包含路径分隔符")
		}
		target := path.Join(q.Path, folder)
		if target == q.Path {
			return nil, errors.New("请填写新的文件夹名称")
		}
		d, err := s.acc.Lookup(q.Name)
		if err != nil {
			return nil, err
		}
		if _, err = d.Stat(ctx, target); err == nil {
			return nil, errors.New("同名文件或文件夹已存在")
		} else if !errors.Is(err, drive.ErrNotFound) {
			return nil, fmt.Errorf("无法确认目录是否可用：%w", err)
		}
		if err = d.Mkdir(ctx, target); err != nil {
			return nil, err
		}
		return obj{"path": target}, nil
	case "/api/rename":
		q, err := decode[struct{ Name, Path, NewName string }](r)
		if err != nil || !valid(q.Path) || q.Path == "/" {
			return nil, errors.New("请选择要重命名的单个文件或文件夹")
		}
		newName := strings.TrimSpace(q.NewName)
		if !validEntryName(newName) {
			return nil, errors.New("请填写新的名称，不能包含路径分隔符")
		}
		target := path.Join(path.Dir(q.Path), newName)
		if target == q.Path {
			return nil, errors.New("名称没有变化")
		}
		d, err := s.acc.Lookup(q.Name)
		if err != nil {
			return nil, err
		}
		if err = s.guardFileMutation(q.Name); err != nil {
			return nil, err
		}
		if _, err = d.Stat(ctx, target); err == nil {
			return nil, errors.New("同名文件或文件夹已存在")
		} else if !errors.Is(err, drive.ErrNotFound) {
			return nil, fmt.Errorf("无法确认目标名称是否可用：%w", err)
		}
		rn, ok := d.(drive.Renamer)
		if !ok {
			return nil, drive.ErrRenameUnsupported
		}
		if err = rn.Rename(ctx, q.Path, newName); err != nil {
			return nil, err
		}
		return obj{"path": target}, nil
	case "/api/delete-file":
		q, err := decode[struct {
			Name, Path string
			ExpectedID string `json:"expectedID"`
		}](r)
		if err != nil || !valid(q.Path) || q.Path == "/" {
			return nil, errors.New("请选择要删除的单个文件")
		}
		if strings.TrimSpace(q.ExpectedID) == "" || strings.TrimSpace(q.ExpectedID) == "0" {
			return nil, errors.New("缺少待删除文件的 ID，请刷新目录后重新确认要删除的文件")
		}
		d, err := s.acc.Lookup(q.Name)
		if err != nil {
			return nil, err
		}
		if err = s.guardFileMutation(q.Name); err != nil {
			return nil, err
		}
		f, err := d.Stat(ctx, q.Path)
		if err != nil {
			if errors.Is(err, drive.ErrNotFound) {
				return nil, errors.New("文件已不存在或目录已变化，请刷新目录后重新确认要删除的文件")
			}
			return nil, err
		}
		if f.Dir {
			return nil, errors.New("仅支持删除单个文件，不删除文件夹")
		}
		if f.ID != q.ExpectedID {
			return nil, errors.New("当前文件与列表中的对象不一致，请刷新目录后重新确认要删除的文件")
		}
		del, ok := d.(drive.Deleter)
		if !ok {
			return nil, drive.ErrDeleteUnsupported
		}
		if err = del.Delete(ctx, q.Path, f); err != nil {
			return nil, err
		}
		return obj{}, nil
	case "/api/start":
		q, err := decode[struct {
			Src, SrcPath, Dst, DstDir, ConfirmSource string
			DeleteSource                             bool
		}](r)
		if err != nil || !valid(q.SrcPath) || !valid(q.DstDir) || q.Src == q.Dst {
			return nil, errors.New("请选择两个不同账号，并填写有效的绝对路径")
		}
		s.change.Lock()
		defer s.change.Unlock()
		if _, err = s.acc.Lookup(q.Src); err != nil {
			return nil, err
		}
		if _, err = s.acc.Lookup(q.Dst); err != nil {
			return nil, err
		}
		if q.DeleteSource && q.ConfirmSource != q.SrcPath {
			return nil, errors.New("请准确确认需要清理的源路径")
		}
		id, err := s.engine.Enqueue(q.Src, q.SrcPath, q.Dst, q.DstDir, q.DeleteSource)
		return obj{"id": id}, err
	case "/api/unblock":
		if _, err := decode[struct{}](r); err != nil {
			return nil, err
		}
		s.change.Lock()
		defer s.change.Unlock()
		return obj{}, s.engine.Unblock()
	case "/api/resume", "/api/pause", "/api/cancel", "/api/delete":
		q, err := decode[struct{ ID int64 }](r)
		if err != nil || q.ID <= 0 {
			return nil, errors.New("任务编号无效")
		}
		s.change.Lock()
		defer s.change.Unlock()
		return obj{}, s.engine.Control(q.ID, path.Base(r.URL.Path))
	}
	return nil, errors.New("未知操作")
}

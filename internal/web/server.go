// Package web serves the embedded application and its same-origin API.
package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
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
	key, dir string
	acc      *accounts.Store
	engine   *transfer.Engine
	auth     sync.Mutex
	session  string
	expiry   time.Time
	qr       pairing
	// Account removal and task submission must not race.
	change sync.Mutex
}
type obj map[string]any

const cookieName = "cloudmove_session"

func New(key, dir string, store *accounts.Store, engine *transfer.Engine) http.Handler {
	s := &server{key: key, dir: dir, acc: store, engine: engine}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/", s.api)
	assets, _ := fs.Sub(pages, "static")
	mux.Handle("GET /", http.FileServerFS(assets))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; img-src 'self' data:")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if host != "localhost" && host != "127.0.0.1" && host != "::1" {
			http.Error(w, "仅允许本机访问", 403)
			return
		}
		mux.ServeHTTP(w, r)
	})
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
func (s *server) sign(w http.ResponseWriter, in bool) {
	s.auth.Lock()
	defer s.auth.Unlock()
	age := -1
	s.session = ""
	if in {
		age = 12 * 3600
		s.session = rand.Text()
		s.expiry = time.Now().Add(12 * time.Hour)
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.session, Path: "/api/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: age})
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
	ck, err := r.Cookie(cookieName)
	if err != nil || !s.authorized(ck.Value) {
		fail(w, 401, "请先登录 CloudMove")
		return
	}
	if r.URL.Path == "/api/logout" {
		s.sign(w, false)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	result, err := s.route(r.WithContext(ctx), ck.Value)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	respond(w, 200, result)
}
func valid(p string) bool {
	return strings.HasPrefix(p, "/") && path.Clean(p) == p && !strings.ContainsAny(p, "\x00\r\n\\")
}
func (s *server) route(r *http.Request, session string) (any, error) {
	ctx := r.Context()
	switch r.URL.Path {
	case "/api/state":
		tasks, err := s.engine.Tasks()
		if err != nil {
			return nil, errors.New("无法读取任务记录")
		}
		if tasks == nil {
			tasks = []transfer.Task{}
		}
		blocked, err := s.engine.AuthPaused()
		if err != nil {
			return nil, errors.New("无法读取队列状态")
		}
		list := s.acc.List()
		removable := []string{}
		for _, a := range list {
			if d, err := s.acc.Lookup(a.Name); err == nil && transfer.CanRemove(d) {
				removable = append(removable, a.Name)
			}
		}
		return obj{"accounts": list, "authPaused": blocked, "removable": removable, "network": s.acc.Network(), "tasks": tasks, "freeBytes": freeBytes(s.dir)}, nil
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
			return nil, errors.New("无法读取目录，请检查会话、代理和目录路径")
		}
		if files == nil {
			files = []drive.File{}
		}
		return obj{"files": files}, nil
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

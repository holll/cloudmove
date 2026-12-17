package web

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holll/cloudmove/internal/accounts"
	"github.com/holll/cloudmove/internal/drive"
	"github.com/holll/cloudmove/internal/local"
	"github.com/holll/cloudmove/internal/transfer"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(body string) *http.Response {
	return &http.Response{Body: io.NopCloser(strings.NewReader(body)), StatusCode: 200, ContentLength: int64(len(body)), Header: make(http.Header)}
}
func request(h http.Handler, op string, body string, c *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "http://127.0.0.1:8787/api/"+op, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-CloudMove", "1")
	r.Header.Set("Origin", "http://127.0.0.1:8787")
	if c != nil {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func TestOriginAndSession(t *testing.T) {
	h := New("test-key", "", nil, nil, true)
	for _, host := range []string{"127.0.0.1:8787", "bad.example"} {
		r := httptest.NewRequest("POST", "http://"+host+"/api/login", strings.NewReader(`{"key":"test-key"}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "http://bad.example")
		r.Header.Set("X-CloudMove", "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatal(w.Code)
		}
	}
	if request(h, "state", "{}", nil).Code != 401 || request(h, "login", `{"key":"wrong"}`, nil).Code != 401 {
		t.Fatal("missing authorization check")
	}
	login := request(h, "login", `{"key":"test-key"}`, nil)
	c := login.Result().Cookies()[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Value == "test-key" {
		t.Fatal("cookie")
	}
	if request(h, "logout", "{}", c).Code != 200 || request(h, "state", "{}", c).Code != 401 {
		t.Fatal("logout")
	}
}
func TestOuterAuthGate(t *testing.T) {
	h := New("test-key", "", nil, nil, true)
	get := func(path, accept string, c *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "http://127.0.0.1:8787"+path, nil)
		if accept != "" {
			r.Header.Set("Accept", accept)
		}
		if c != nil {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := get("/", "text/html", nil); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Fatalf("unauthorized root: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := get("/login", "text/html", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `id="login"`) {
		t.Fatalf("login page: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"/login.js", "/style.css"} {
		if w := get(path, "*/*", nil); w.Code != 200 {
			t.Fatalf("public asset %s: %d", path, w.Code)
		}
	}
	if w := get("/app.js", "*/*", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized app asset: %d", w.Code)
	}
	if request(h, "state", "{}", nil).Code != http.StatusUnauthorized {
		t.Fatal("unauthorized API accepted")
	}

	login := request(h, "login", `{"key":"test-key"}`, nil)
	cookies := login.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Path != "/" || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].Value == "test-key" {
		t.Fatalf("session cookie: %+v", cookies)
	}
	legacyCleared := false
	for _, c := range cookies[1:] {
		if c.Name == cookieName && c.Path == "/api/" && c.MaxAge < 0 {
			legacyCleared = true
		}
	}
	if !legacyCleared {
		t.Fatalf("legacy cookie not cleared: %+v", cookies)
	}
	c := cookies[0]
	if w := get("/", "text/html", c); w.Code != 200 || !strings.Contains(w.Body.String(), `id="work"`) {
		t.Fatalf("authenticated root: %d", w.Code)
	}
	if w := get("/login", "text/html", c); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("authenticated login redirect: %d %q", w.Code, w.Header().Get("Location"))
	}
	if request(h, "logout", "{}", c).Code != 200 || request(h, "state", "{}", c).Code != http.StatusUnauthorized {
		t.Fatal("logout")
	}
	if w := get("/", "text/html", nil); w.Code != http.StatusSeeOther {
		t.Fatalf("root after logout: %d", w.Code)
	}
}

func TestExposedBindUsesOuterAuthInsteadOfLoopbackHost(t *testing.T) {
	h := New("test-key", "", nil, nil, false)
	get := func(host, path string, c *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "http://"+host+path, nil)
		r.Header.Set("Accept", "text/html")
		if c != nil {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := get("192.168.1.10:8787", "/", nil); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Fatalf("exposed root without session: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := get("192.168.1.10:8787", "/login", nil); w.Code != 200 {
		t.Fatalf("exposed login page: %d", w.Code)
	}
	r := httptest.NewRequest("POST", "http://192.168.1.10:8787/api/login", strings.NewReader(`{"key":"test-key"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-CloudMove", "1")
	r.Header.Set("Origin", "http://192.168.1.10:8787")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("exposed login: %d %s", w.Code, w.Body.String())
	}
	c := w.Result().Cookies()[0]
	if w := get("192.168.1.10:8787", "/", c); w.Code != 200 {
		t.Fatalf("exposed authenticated root: %d", w.Code)
	}

	loopbackOnly := New("test-key", "", nil, nil, true)
	r = httptest.NewRequest("POST", "http://bad.example/api/login", strings.NewReader(`{"key":"test-key"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-CloudMove", "1")
	r.Header.Set("Origin", "http://bad.example")
	w = httptest.NewRecorder()
	loopbackOnly.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("loopback host policy: %d", w.Code)
	}
}

func TestWebThroughBaiduSDKToLocal(t *testing.T) {
	const content = "CloudMove 本机样本\n"
	const token = "BDUSS=not-in-state-or-database; STOKEN=test"
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	var downloads atomic.Int32
	http.DefaultTransport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.String(), "access_token") || r.URL.Scheme != "https" {
			return nil, fmt.Errorf("unexpected auth")
		}
		cookie, _ := r.Cookie("BDUSS")
		if cookie == nil {
			return nil, fmt.Errorf("missing Cookie")
		}
		if cookie.Value == "other" {
			return response(`{"errno":0,"records":[{"uk":999}]}`), nil
		}
		if cookie.Value != "not-in-state-or-database" {
			return nil, fmt.Errorf("wrong cookie")
		}
		switch r.URL.Path {
		case "/api/user/getinfo":
			return response(`{"errno":0,"records":[{"uk":123}]}`), nil
		case "/api/list":
			return response(fmt.Sprintf(`{"errno":0,"list":[{"fs_id":23,"path":"/样本.txt","server_filename":"样本.txt","isdir":0,"size":%d,"md5":"%x"}]}`, len(content), md5.Sum([]byte(content)))), nil
		}
		if r.URL.Host == "pcs.baidu.com" && r.URL.Query().Get("method") == "download" {
			downloads.Add(1)
			return response(content), nil
		}
		return nil, fmt.Errorf("unexpected request")
	})
	data, dest := t.TempDir(), t.TempDir()
	l, err := local.Open(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	a, err := accounts.New(data, l)
	if err != nil {
		t.Fatal(err)
	}
	e, err := transfer.New(data, a.Lookup)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	h := New("test-key", data, a, e, true)
	c := request(h, "login", `{"key":"test-key"}`, nil).Result().Cookies()[0]
	post := func(op, body string) string {
		w := request(h, op, body, c)
		if w.Code != 200 || strings.Contains(w.Body.String(), token) {
			t.Fatalf("%s: %d %s", op, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	post("connect", `{"kind":"baidu","name":"工作盘","cookie":"`+token+`"}`)
	if request(h, "connect", `{"name":"另一个","kind":"baidu","token":"obsolete"}`, c).Code != 400 {
		t.Fatal("obsolete login accepted")
	}
	baiduList := post("list", `{"name":"工作盘","path":"/"}`)
	if !strings.Contains(baiduList, "样本.txt") {
		t.Fatal("missing file")
	}
	if !strings.Contains(baiduList, `"delete":false`) || !strings.Contains(baiduList, `"rename":false`) {
		t.Fatal("Baidu advertised unsupported management capabilities", baiduList)
	}
	if raw, err := os.ReadFile(filepath.Join(data, "accounts.enc")); err != nil || bytes.Contains(raw, []byte(token)) {
		t.Fatal("vault", err)
	}
	restored, err := accounts.New(data, nil)
	if err != nil || len(restored.List()) != 1 {
		t.Fatal("restore", err)
	}
	for _, input := range []string{
		`{"src":"本地","srcPath":"/样本.txt","dst":"工作盘","dstDir":"/备份","deleteSource":true}`,
		`{"src":"工作盘","srcPath":"/样本.txt","dst":"本地","dstDir":"/备份","deleteSource":true,"confirmSource":"/样本.txt"}`,
	} {
		if w := request(h, "start", input, c); w.Code != 400 {
			t.Fatalf("unsafe cleanup accepted: %s", w.Body.String())
		}
	}
	if w := request(h, "unblock", `{}`, nil); w.Code != 401 {
		t.Fatalf("unauthorized control: %d", w.Code)
	}
	post("start", `{"src":"工作盘","srcPath":"/样本.txt","dst":"本地","dstDir":"/备份"}`)
	for deadline := time.Now().Add(8 * time.Second); ; {
		var state struct{ Tasks []transfer.Task }
		if err = json.Unmarshal([]byte(post("state", "{}")), &state); err != nil || len(state.Tasks) != 1 {
			t.Fatal(state, err)
		}
		task := state.Tasks[0]
		if task.Status == "failed" || time.Now().After(deadline) {
			t.Fatal(task)
		}
		if task.Status == "done" {
			if task.Done != 1 || task.Bytes != int64(len(content)) {
				t.Fatal(task)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if b, e := os.ReadFile(filepath.Join(dest, "备份", "样本.txt")); e != nil || string(b) != content || downloads.Load() != 1 {
		t.Fatal("output", e, downloads.Load())
	}
	post("disconnect", `{"name":"工作盘"}`)
	if request(h, "connect", `{"kind":"baidu","name":"工作盘","cookie":"BDUSS=other; STOKEN=test"}`, c).Code != 400 {
		t.Fatal("rebound to wrong identity")
	}
	post("connect", `{"kind":"baidu","name":"工作盘","cookie":"`+token+`"}`)
}

func TestQRWebLoginOnce(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	calls := 0
	http.DefaultTransport = transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		var data string
		switch r.URL.Host + r.URL.Path {
		case "qrcodeapi.115.com/api/1.0/web/1.0/token":
			data = `{"state":1,"data":{"qrcode":"fake-test-code","uid":"test","time":123,"sign":"test"}}`
		case "qrcodeapi.115.com/get/status/":
			data = `{"state":1,"data":{"status":2}}`
		case "passportapi.115.com/app/1.0/web/1.0/login/qrcode":
			data = `{"state":1,"data":{"cookie":{"UID":"123_A1_4","CID":"test","SEID":"test"}}}`
		case "my.115.com/":
			data = `{"state":true,"data":{"user_id":123}}`
		default:
			return nil, fmt.Errorf("unexpected endpoint")
		}
		res := response(data)
		res.Header.Set("Content-Type", "application/json")
		return res, nil
	})
	dir := t.TempDir()
	a, err := accounts.New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := New("test-key", dir, a, nil, true)
	c := request(h, "login", `{"key":"test-key"}`, nil).Result().Cookies()[0]
	w := request(h, "qr/start", `{"name":"云盘"}`, c)
	var pair struct{ ID, Image string }
	if json.Unmarshal(w.Body.Bytes(), &pair) != nil || !strings.HasPrefix(pair.Image, "data:image/png;base64,") {
		t.Fatal(w.Body.String())
	}
	body := `{"id":"` + pair.ID + `"}`
	w = request(h, "qr/poll", body, c)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "done") || len(a.List()) != 1 {
		t.Fatal(w.Code, w.Body.String(), calls)
	}
	if request(h, "qr/poll", body, c).Code == 200 || calls != 4 {
		t.Fatal("replayed QR grant", calls)
	}
}

func TestWebFileManagementOnLocalAccount(t *testing.T) {
	data, root := t.TempDir(), t.TempDir()
	l, err := local.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	a, err := accounts.New(data, l)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "sample.txt"), []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	h := New("test-key", data, a, nil, true)
	c := request(h, "login", `{"key":"test-key"}`, nil).Result().Cookies()[0]
	post := func(op, body string) *httptest.ResponseRecorder {
		w := request(h, op, body, c)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", op, w.Code, w.Body.String())
		}
		return w
	}
	listIDs := func() map[string]string {
		w := post("list", `{"name":"本地","path":"/"}`)
		var out struct {
			Files []drive.File `json:"files"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		ids := map[string]string{}
		for _, f := range out.Files {
			ids[f.Name] = f.ID
		}
		return ids
	}
	list := post("list", `{"name":"本地","path":"/"}`)
	if !strings.Contains(list.Body.String(), `"sample.txt"`) || !strings.Contains(list.Body.String(), `"rename":true`) || !strings.Contains(list.Body.String(), `"delete":true`) {
		t.Fatal(list.Body.String())
	}
	post("mkdir", `{"name":"本地","path":"/","folder":"备份"}`)
	if fi, err := os.Stat(filepath.Join(root, "备份")); err != nil || !fi.IsDir() {
		t.Fatal("mkdir", err)
	}
	post("rename", `{"name":"本地","path":"/sample.txt","newName":"renamed.txt"}`)
	if _, err = os.Stat(filepath.Join(root, "renamed.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(root, "sample.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old name remains", err)
	}
	ids := listIDs()
	if ids["备份"] == "" || ids["renamed.txt"] == "" {
		t.Fatalf("listed IDs missing: %v", ids)
	}
	if w := request(h, "delete-file", fmt.Sprintf(`{"name":"本地","path":"/备份","expectedID":%q}`, ids["备份"]), c); w.Code != 400 || !strings.Contains(w.Body.String(), "仅支持删除单个文件") {
		t.Fatalf("directory deletion accepted: %d %s", w.Code, w.Body.String())
	}
	if _, err = os.Stat(filepath.Join(root, "备份")); err != nil {
		t.Fatal("rejected directory deletion changed disk", err)
	}
	if w := request(h, "mkdir", `{"name":"本地","path":"/","folder":"../escape"}`, c); w.Code != 400 {
		t.Fatalf("path traversal accepted: %d %s", w.Code, w.Body.String())
	}
	if w := request(h, "delete-file", `{"name":"本地","path":"/renamed.txt"}`, c); w.Code != 400 || !strings.Contains(w.Body.String(), "缺少") {
		t.Fatalf("missing ID accepted: %d %s", w.Code, w.Body.String())
	}
	if _, err = os.Stat(filepath.Join(root, "renamed.txt")); err != nil {
		t.Fatal("missing ID deletion changed disk", err)
	}
	post("delete-file", fmt.Sprintf(`{"name":"本地","path":"/renamed.txt","expectedID":%q}`, ids["renamed.txt"]))
	if _, err = os.Stat(filepath.Join(root, "renamed.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("file remains", err)
	}
	list = post("list", `{"name":"本地","path":"/"}`)
	if strings.Contains(list.Body.String(), `"renamed.txt"`) || !strings.Contains(list.Body.String(), `"备份"`) {
		t.Fatal(list.Body.String())
	}
}

type deleteProbe struct {
	*local.Disk
	stats, deletes int
}

func (d *deleteProbe) Stat(ctx context.Context, p string) (drive.File, error) {
	d.stats++
	return d.Disk.Stat(ctx, p)
}
func (d *deleteProbe) Delete(ctx context.Context, p string, expected drive.File) error {
	d.deletes++
	return d.Disk.Delete(ctx, p, expected)
}

func TestWebDeleteFileBindsListedID(t *testing.T) {
	data, root := t.TempDir(), t.TempDir()
	disk, err := local.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	probe := &deleteProbe{Disk: disk}
	if err = os.WriteFile(filepath.Join(root, "report.txt"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	a, err := accounts.New(data, probe)
	if err != nil {
		t.Fatal(err)
	}
	h := New("test-key", data, a, nil, true)
	c := request(h, "login", `{"key":"test-key"}`, nil).Result().Cookies()[0]
	post := func(op, body string) *httptest.ResponseRecorder {
		w := request(h, op, body, c)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", op, w.Code, w.Body.String())
		}
		return w
	}
	listedID := func(name string) string {
		w := post("list", `{"name":"本地","path":"/"}`)
		var out struct {
			Files []drive.File `json:"files"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		for _, f := range out.Files {
			if f.Name == name {
				return f.ID
			}
		}
		t.Fatalf("%q not listed: %s", name, w.Body.String())
		return ""
	}

	for _, body := range []string{
		`{"name":"本地","path":"/report.txt"}`,
		`{"name":"本地","path":"/report.txt","expectedID":"0"}`,
		`{"name":"本地","path":"/report.txt","expectedID":"   "}`,
	} {
		w := request(h, "delete-file", body, c)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "缺少") || probe.stats != 0 || probe.deletes != 0 {
			t.Fatalf("untrusted ID reached provider: %d %s stats=%d deletes=%d", w.Code, w.Body.String(), probe.stats, probe.deletes)
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "report.txt")); err != nil || string(b) != "old" {
		t.Fatal("missing ID deletion changed disk", b, err)
	}

	oldID := listedID("report.txt")
	if oldID == "" {
		t.Fatal("listed file ID is empty")
	}
	// Keep the listed object alive under another name, then atomically replace
	// the original name with a different file so the old ID cannot match.
	if err = os.Rename(filepath.Join(root, "report.txt"), filepath.Join(root, "old-report.txt")); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "replacement.tmp"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(filepath.Join(root, "replacement.tmp"), filepath.Join(root, "report.txt")); err != nil {
		t.Fatal(err)
	}
	beforeStats, beforeDeletes := probe.stats, probe.deletes
	w := request(h, "delete-file", fmt.Sprintf(`{"name":"本地","path":"/report.txt","expectedID":%q}`, oldID), c)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "刷新目录") || probe.stats != beforeStats+1 || probe.deletes != beforeDeletes {
		t.Fatalf("stale ID accepted: %d %s stats=%d deletes=%d", w.Code, w.Body.String(), probe.stats, probe.deletes)
	}
	if b, err := os.ReadFile(filepath.Join(root, "report.txt")); err != nil || string(b) != "new" {
		t.Fatal("rejected stale deletion changed replacement", b, err)
	}
	if _, err = os.Stat(filepath.Join(root, "old-report.txt")); err != nil {
		t.Fatal("rejected stale deletion changed the original object", err)
	}

	newID := listedID("report.txt")
	if newID == "" || newID == oldID {
		t.Fatalf("replacement ID not distinct: old=%q new=%q", oldID, newID)
	}
	post("delete-file", fmt.Sprintf(`{"name":"本地","path":"/report.txt","expectedID":%q}`, newID))
	if probe.deletes != beforeDeletes+1 {
		t.Fatalf("current ID did not reach deleter: deletes=%d", probe.deletes)
	}
	if _, err = os.Stat(filepath.Join(root, "report.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("current file remains", err)
	}
	if _, err = os.Stat(filepath.Join(root, "old-report.txt")); err != nil {
		t.Fatal("deleting replacement removed the original object", err)
	}
}

package web

import (
	"bytes"
	"crypto/md5"
	"encoding/json"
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
	h := New("test-key", "", nil, nil)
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
	h := New("test-key", data, a, e)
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
	if !strings.Contains(post("list", `{"name":"工作盘","path":"/"}`), "样本.txt") {
		t.Fatal("missing file")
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
	h := New("test-key", dir, a, nil)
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

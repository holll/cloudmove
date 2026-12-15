package pik

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holll/cloudmove/internal/drive"
	"github.com/holll/cloudmove/internal/pikpak"
)

type fake func(*http.Request) string

func (fn fake) RoundTrip(r *http.Request) (*http.Response, error) {
	data := fn(r)
	return &http.Response{Request: r, StatusCode: 200, Body: io.NopCloser(strings.NewReader(data)), ContentLength: int64(len(data))}, nil
}
func mock(t *testing.T, fn fake) {
	t.Helper()
	old := http.DefaultTransport
	http.DefaultTransport = fn
	t.Cleanup(func() { http.DefaultTransport = old })
}

func TestLoginAndFiles(t *testing.T) {
	ctx := t.Context()
	auths := 0
	mock(t, func(r *http.Request) string {
		switch r.URL.Path {
		case "/v1/auth/token":
			auths++
			return `{"sub":"user123","access_token":"neverlog","refresh_token":"new"}`
		case "/v1/shield/captcha/init":
			return `{"captcha_token":"token","expires_in":600}`
		case "/drive/v1/files":
			if r.Method != "GET" {
				t.Fatal("unexpected write")
			}
			if r.URL.Query().Get("page_token") == "" {
				return `{"files":[{"id":"dir1","kind":"drive#folder","name":"目录"}],"next_page_token":"2"}`
			}
			return `{"files":[{"id":"file1","kind":"drive#file","name":"文 件.txt","size":"3","hash":"GCID"}]}`
		case "/drive/v1/files/file1":
			return `{"id":"file1","kind":"drive#file","size":"3","name":"文 件.txt","web_content_link":"https://cdn.example/test"}`
		case "/test":
			if r.Header.Get("Authorization") != "" {
				t.Fatal("credentials forwarded")
			}
			return "abc"
		}
		t.Fatal("unexpected API")
		return ""
	})
	var saved pikpak.Session
	d, err := Login(ctx, "", "", "test-token", func(s pikpak.Session) error { saved = s; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if auths != 1 || d.(*account).Identity() != "user123" || saved.Refresh != "new" {
		t.Fatal("session")
	}
	files, err := d.List(ctx, "/")
	if err != nil || len(files) != 2 || !files[0].Dir || files[1].Hashes["gcid"] != "GCID" || files[1].Size != 3 {
		t.Fatal(err, files)
	}
	if _, err := d.Stat(ctx, "/absent"); !errors.Is(err, drive.ErrNotFound) {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "文 件.txt")
	if err = d.Download(ctx, "/文 件.txt", p); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != "abc" {
		t.Fatal(err)
	}
	if d.Download(ctx, "/文 件.txt", p) == nil || d.Upload(ctx, p, "/") == nil {
		t.Fatal("existing file accepted")
	}
	if auths != 1 {
		t.Fatal("repeated login")
	}
}
func TestRefusals(t *testing.T) {
	ctx := t.Context()
	calls := 0
	mock(t, func(r *http.Request) string {
		calls++
		if strings.HasSuffix(r.URL.Path, "/init") {
			return `{"url":"https://test.invalid/?token=neverlog"}`
		}
		if strings.HasSuffix(r.URL.Path, "/token") {
			return `{"sub":"other","access_token":"access","refresh_token":"new"}`
		}
		return `{"files":[{"id":"1","kind":"drive#file","name":"a","size":1},{"id":"2","kind":"drive#file","name":"a","size":2}]}`
	})
	if _, err := Login(ctx, "me@example.test", "neverlog", "token", nil); err == nil || calls != 0 {
		t.Fatal("mixed credentials")
	}
	if _, err := Login(ctx, "me@example.test", "neverlog", "", nil); err == nil || strings.Contains(err.Error(), "neverlog") || calls != 1 {
		t.Fatal("challenge reattempted or leaked")
	}
	d := Open(pikpak.Session{UserID: "me", Refresh: "token"}, func(pikpak.Session) error { t.Fatal("changed account persisted"); return nil })
	if _, err := d.List(ctx, "/"); err == nil || calls != 2 {
		t.Fatal("different account accepted")
	}
	d = Open(pikpak.Session{UserID: "me", Access: "token", Captcha: "x"}, nil)
	for _, p := range []string{"/a", "/a/../b", "id:ab"} {
		if _, err := d.Stat(ctx, p); err == nil || errors.Is(err, drive.ErrNotFound) {
			t.Fatal(err)
		}
	}
	if _, err := d.List(ctx, "/"); err == nil {
		t.Fatal("ambiguous listing accepted")
	}
}

func TestInjectedTransportAndProgress(t *testing.T) {
	// All requests, including the content URLs and OSS, must use this account's transport.
	mock(t, func(r *http.Request) string { t.Fatal("unexpected fallback to default transport"); return "" })
	content := strings.Repeat("a", 256<<10)
	rt := fake(func(r *http.Request) string {
		switch r.URL.Host + r.URL.Path {
		case "user.mypikpak.com/v1/auth/token":
			return `{"sub":"one","access_token":"access","refresh_token":"rotated"}`
		case "user.mypikpak.com/v1/shield/captcha/init":
			return `{"captcha_token":"captcha","expires_in":3600}`
		case "api-drive.mypikpak.com/drive/v1/files":
			if r.Method == "POST" {
				return `{"file":{"id":"new"},"resumable":{"params":{"access_key_id":"id","access_key_secret":"secret","security_token":"token","endpoint":"mypikpak.com","bucket":"bucket","key":"test"}}}`
			}
			return `{"files":[{"id":"old","name":"old","kind":"drive#file","size":262144}]}`
		case "api-drive.mypikpak.com/drive/v1/files/old":
			return `{"id":"old","name":"old","kind":"drive#file","size":262144,"web_content_link":"https://cdn.invalid/test"}`
		case "cdn.invalid/test":
			return content
		case "bucket.mypikpak.com/test":
			if b, err := io.ReadAll(r.Body); err != nil || string(b) != content {
				t.Fatal("invalid payload")
			}
			return ""
		default:
			t.Fatal("unexpected request", r.URL.Host, r.URL.Path)
			return ""
		}
	})
	d, err := Login(t.Context(), "", "", "refresh", nil, rt)
	if err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(t.TempDir(), "new")
	for _, stage := range []string{"download", "upload"} {
		var previous int64
		count := 0
		ctx := drive.WithProgress(t.Context(), int64(len(content)), func(n int64) {
			if n <= previous || n > int64(len(content)) {
				t.Fatal("unexpected byte count")
			}
			previous = n
			count++
		})
		if stage == "download" {
			err = d.Download(ctx, "/old", local)
		} else {
			err = d.Upload(ctx, local, "/")
		}
		if err != nil || count < 2 || previous != int64(len(content)) {
			t.Fatal(stage, err, count, previous)
		}
	}
}

func TestPasswordLoginUsesAndroidIdentity(t *testing.T) {
	ctx := t.Context()
	var steps []string
	mock(t, func(r *http.Request) string {
		steps = append(steps, r.Method+" "+r.URL.Host+r.URL.Path)
		if r.Header.Get("User-Agent") != "ANDROID-com.pikcloud.pikpak/1.21.0" ||
			r.Header.Get("X-Client-Id") != "YNxT9w7GMdWvEOKa" || r.Header.Get("X-Device-Id") == "" {
			t.Fatal("web client identity")
		}
		switch r.URL.Host + r.URL.Path {
		case "user.mypikpak.com/v1/shield/captcha/init":
			if r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" {
				t.Fatal("unsigned signin captcha expected")
			}
			return `{"captcha_token":"captcha"}`
		case "user.mypikpak.com/v1/auth/signin":
			return `{"sub":"user1","access_token":"access","refresh_token":"refresh"}`
		default:
			t.Fatal("unexpected request", r.URL)
			return ""
		}
	})
	var saved pikpak.Session
	d, err := Login(ctx, "me@example.test", "password", "", func(s pikpak.Session) error { saved = s; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if d.(*account).Identity() != "user1" || saved.Profile != "android-default" || saved.Captcha != "captcha" {
		t.Fatalf("wrong session: %+v", saved)
	}
	if strings.Join(steps, ",") != "POST user.mypikpak.com/v1/shield/captcha/init,POST user.mypikpak.com/v1/auth/signin" {
		t.Fatal(steps)
	}
}

package pik

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/holll/cloudmove/internal/drive"
	"github.com/holll/cloudmove/internal/pikpak"
)

type fake func(*http.Request) string

func (fn fake) RoundTrip(r *http.Request) (*http.Response, error) {
	data := fn(r)
	if rng := r.Header.Get("Range"); rng != "" {
		var start, end int
		if n, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); n != 2 || err != nil || start < 0 || end < start || end >= len(data) {
			return &http.Response{Request: r, StatusCode: http.StatusRequestedRangeNotSatisfiable, Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		chunk := data[start : end+1]
		header := make(http.Header)
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		return &http.Response{Request: r, StatusCode: http.StatusPartialContent, Header: header, Body: io.NopCloser(strings.NewReader(chunk)), ContentLength: int64(len(chunk))}, nil
	}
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
	if err != nil || len(files) != 2 || files[0].Dir || files[0].Name != "文 件.txt" || files[0].Hashes["gcid"] != "GCID" || files[0].Size != 3 || files[1].Name != "目录" || !files[1].Dir {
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
func TestListTraversesEveryPageOnce(t *testing.T) {
	const total, pageSize, pageCount = 1001, 100, 11
	entries := make([]string, total)
	for i := range entries {
		entries[i] = fmt.Sprintf(`{"id":"id-%04d","parent_id":"","kind":"drive#file","name":"entry-%04d.txt","size":1}`, i, total-1-i)
	}
	page := func(n int) string {
		var b strings.Builder
		b.WriteString(`{"files":[`)
		start := n * pageSize
		end := min(start+pageSize, total)
		for i := start; i < end; i++ {
			if i > start {
				b.WriteByte(',')
			}
			b.WriteString(entries[i])
		}
		b.WriteString(`]`)
		if n+1 < pageCount {
			fmt.Fprintf(&b, `,"next_page_token":"t%d"`, n+1)
		}
		b.WriteString(`}`)
		return b.String()
	}
	seen := map[string]int{}
	calls := 0
	mock(t, func(r *http.Request) string {
		calls++
		if r.Method != "GET" || r.URL.Path != "/drive/v1/files" || r.URL.Query().Get("parent_id") != "" || r.URL.Query().Get("limit") != "100" {
			t.Fatal("unexpected request", r.Method, r.URL.String())
		}
		token := r.URL.Query().Get("page_token")
		seen[token]++
		n := 0
		if token != "" {
			if _, err := fmt.Sscanf(token, "t%d", &n); err != nil || n < 1 || n >= pageCount {
				t.Fatal("unexpected page token", token)
			}
		}
		return page(n)
	})
	d := Open(pikpak.Session{UserID: "me", Access: "token", Captcha: "x"}, nil)
	files, err := d.List(t.Context(), "/")
	if err != nil || files == nil {
		t.Fatal(err, files)
	}
	if len(files) != total || calls != pageCount || len(seen) != pageCount {
		t.Fatalf("files=%d calls=%d tokens=%d", len(files), calls, len(seen))
	}
	for token, hits := range seen {
		if hits != 1 {
			t.Fatalf("token %q visited %d times", token, hits)
		}
	}
	for i, f := range files {
		if want := fmt.Sprintf("entry-%04d.txt", i); f.Name != want || f.Dir || f.Size != 1 {
			t.Fatalf("entry %d = %+v, want %q", i, f, want)
		}
	}
}

func TestListRejectsPageErrorsWithoutPartialResult(t *testing.T) {
	t.Run("repeated token", func(t *testing.T) {
		tokens := map[string]int{}
		mock(t, func(r *http.Request) string {
			token := r.URL.Query().Get("page_token")
			tokens[token]++
			switch token {
			case "":
				return `{"files":[{"id":"a","parent_id":"","kind":"drive#file","name":"a","size":1}],"next_page_token":"loop"}`
			case "loop":
				return `{"files":[{"id":"b","parent_id":"","kind":"drive#file","name":"b","size":1}],"next_page_token":"loop"}`
			}
			t.Fatal("unexpected page token", token)
			return ""
		})
		d := Open(pikpak.Session{UserID: "me", Access: "token", Captcha: "x"}, nil)
		files, err := d.List(t.Context(), "/")
		if err == nil || files != nil || tokens[""] != 1 || tokens["loop"] != 1 {
			t.Fatal(err, files, tokens)
		}
	})
	t.Run("cross-page duplicate name", func(t *testing.T) {
		tokens := map[string]int{}
		mock(t, func(r *http.Request) string {
			token := r.URL.Query().Get("page_token")
			tokens[token]++
			switch token {
			case "":
				return `{"files":[{"id":"a","parent_id":"","kind":"drive#file","name":"same","size":1}],"next_page_token":"p"}`
			case "p":
				return `{"files":[{"id":"b","parent_id":"","kind":"drive#file","name":"same","size":2}],"next_page_token":"q"}`
			case "q":
				t.Fatal("read a page after validation error")
			}
			t.Fatal("unexpected page token", token)
			return ""
		})
		d := Open(pikpak.Session{UserID: "me", Access: "token", Captcha: "x"}, nil)
		files, err := d.List(t.Context(), "/")
		if err == nil || files != nil || !strings.Contains(err.Error(), "同名") || tokens[""] != 1 || tokens["p"] != 1 || tokens["q"] != 0 {
			t.Fatal(err, files, tokens)
		}
	})
}

func TestListValidatesEntriesWithoutPartialResult(t *testing.T) {
	d := Open(pikpak.Session{UserID: "me", Access: "token", Captcha: "x"}, nil)
	cases := []struct {
		name string
		body string
		want string
	}{
		{"parent mismatch", `{"files":[{"id":"a","parent_id":"other","kind":"drive#file","name":"a","size":1}]}`, "同名项或异常条目"},
		{"illegal name", `{"files":[{"id":"a","parent_id":"","kind":"drive#file","name":"bad/name","size":1}]}`, "同名项或异常条目"},
		{"same page duplicate", `{"files":[{"id":"a","parent_id":"","kind":"drive#file","name":"same","size":1},{"id":"b","parent_id":"","kind":"drive#file","name":"same","size":2}]}`, "同名项或异常条目"},
		{"bad kind", `{"files":[{"id":"a","parent_id":"","kind":"drive#other","name":"a","size":1}]}`, "文件类型或大小无效"},
		{"bad size", `{"files":[{"id":"a","parent_id":"","kind":"drive#file","name":"a","size":-1}]}`, "文件类型或大小无效"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock(t, func(r *http.Request) string { return tc.body })
			files, err := d.List(t.Context(), "/")
			if files != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("files=%v err=%v want %q", files, err, tc.want)
			}
		})
	}
	t.Run("later page error", func(t *testing.T) {
		calls := 0
		mock(t, func(r *http.Request) string {
			calls++
			if r.URL.Query().Get("page_token") == "" {
				return `{"files":[{"id":"a","parent_id":"","kind":"drive#file","name":"a","size":1}],"next_page_token":"p"}`
			}
			return `{"unexpected":`
		})
		files, err := d.List(t.Context(), "/")
		if files != nil || err == nil || calls != 2 {
			t.Fatalf("files=%v err=%v calls=%d", files, err, calls)
		}
	})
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
	content := strings.Repeat("a", 1<<20)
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
			return `{"files":[{"id":"old","name":"old","kind":"drive#file","size":1048576}]}`
		case "api-drive.mypikpak.com/drive/v1/files/old":
			return `{"id":"old","name":"old","kind":"drive#file","size":1048576,"web_content_link":"https://cdn.invalid/test"}`
		case "cdn.invalid/test":
			if !strings.HasPrefix(r.Header.Get("Range"), "bytes=") {
				t.Fatal("PikPak download did not request byte ranges")
			}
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

func TestDownloadResumeUsesExistingPrefix(t *testing.T) {
	content := strings.Repeat("b", 1<<20+123)
	var mu sync.Mutex
	var starts []int64
	rt := fake(func(r *http.Request) string {
		switch r.URL.Host + r.URL.Path {
		case "api-drive.mypikpak.com/drive/v1/files":
			return fmt.Sprintf(`{"files":[{"id":"old","name":"old","kind":"drive#file","size":%d}]}`, len(content))
		case "api-drive.mypikpak.com/drive/v1/files/old":
			return fmt.Sprintf(`{"id":"old","name":"old","kind":"drive#file","size":%d,"web_content_link":"https://cdn.invalid/test"}`, len(content))
		case "cdn.invalid/test":
			rng := r.Header.Get("Range")
			var start, end int64
			if n, err := fmt.Sscanf(rng, "bytes=%d-%d", &start, &end); n != 2 || err != nil {
				t.Fatalf("bad Range header %q: %v", rng, err)
			}
			mu.Lock()
			starts = append(starts, start)
			mu.Unlock()
			return content
		default:
			t.Fatalf("unexpected request %s %s", r.Host, r.URL.Path)
			return ""
		}
	})
	d := Open(pikpak.Session{UserID: "me", Access: "access"}, nil, rt)
	resume, ok := d.(drive.ResumableDownloader)
	if !ok || !resume.CanResumeDownload() {
		t.Fatal("PikPak did not advertise resume support")
	}
	local := filepath.Join(t.TempDir(), "file")
	prefix := len(content) / 2
	if err := os.WriteFile(local, []byte(content[:prefix]), 0600); err != nil {
		t.Fatal(err)
	}
	if err := resume.DownloadResume(t.Context(), "/old", local); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(local); err != nil || string(got) != content {
		t.Fatalf("resumed content mismatch: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(starts) == 0 {
		t.Fatal("resume issued no Range requests")
	}
	for _, start := range starts {
		if start < int64(prefix) {
			t.Fatalf("resume refetched at %d, prefix was %d", start, prefix)
		}
	}
}

func TestRenameAndDelete(t *testing.T) {
	ctx := t.Context()
	name, renamed, trashed, patchBody, trashBody := "a", false, false, "", ""
	gcid := strings.Repeat("a", 40)
	mock(t, func(r *http.Request) string {
		switch {
		case r.URL.Path == "/v1/auth/token":
			return `{"sub":"user","access_token":"access","refresh_token":"refresh"}`
		case r.URL.Path == "/drive/v1/files" && r.Method == "GET":
			return fmt.Sprintf(`{"files":[{"id":"file1","kind":"drive#file","name":%q,"size":1,"hash":%q}]}`, name, gcid)
		case r.URL.Path == "/drive/v1/files/file1" && r.Method == "PATCH":
			b, _ := io.ReadAll(r.Body)
			patchBody = string(b)
			name, renamed = "b", true
			return `{}`
		case r.URL.Path == "/drive/v1/files:batchTrash" && r.Method == "POST":
			b, _ := io.ReadAll(r.Body)
			trashBody = string(b)
			trashed = true
			return `{}`
		default:
			t.Fatal("unexpected request", r.Method, r.URL.Path)
			return ""
		}
	})
	d, err := Login(ctx, "", "", "token", nil)
	if err != nil {
		t.Fatal(err)
	}
	renamer, ok := d.(drive.Renamer)
	if !ok {
		t.Fatal("driver is not a renamer")
	}
	deleter, ok := d.(drive.Deleter)
	if !ok {
		t.Fatal("driver is not a deleter")
	}
	if err = renamer.Rename(ctx, "/a", "b"); err != nil {
		t.Fatal(err)
	}
	if !renamed || !strings.Contains(patchBody, `"name":"b"`) {
		t.Fatal("rename request", patchBody)
	}
	f, err := d.Stat(ctx, "/b")
	if err != nil {
		t.Fatal(err)
	}
	if err = deleter.Delete(ctx, "/b", f); err != nil {
		t.Fatal(err)
	}
	if !trashed || !strings.Contains(trashBody, `"ids":["file1"]`) {
		t.Fatal("trash request", trashBody)
	}
	if err = deleter.Delete(ctx, "/b", drive.File{Dir: true}); err == nil {
		t.Fatal("deleted directory")
	}
	if err = renamer.Rename(ctx, "/", "x"); err == nil {
		t.Fatal("renamed root")
	}
	if err = renamer.Rename(ctx, "/b", "../escape"); err == nil {
		t.Fatal("invalid rename target accepted")
	}
}

var _ drive.Renamer = (*account)(nil)
var _ drive.Deleter = (*account)(nil)

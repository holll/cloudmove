package pan115

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/holll/115driver/pkg/driver"
	"github.com/holll/cloudmove/internal/drive"
)

const exampleCookie = "UID=123_A1; CID=demo; SEID=neverlog; ignored=value==;"

type transport func(*http.Request) string

func (fn transport) RoundTrip(r *http.Request) (*http.Response, error) {
	data := fn(r)
	return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(data)), ContentLength: int64(len(data))}, nil
}
func mock(t *testing.T, fn transport) {
	t.Helper()
	old := http.DefaultTransport
	http.DefaultTransport = fn
	t.Cleanup(func() { http.DefaultTransport = old })
}
func TestLoginAndList(t *testing.T) {
	ctx := t.Context()
	calls := 0
	mock(t, func(r *http.Request) string {
		calls++
		if r.URL.Scheme != "https" || !strings.Contains(r.Header.Get("Cookie"), "UID=123_A1") || strings.Contains(r.Header.Get("Cookie"), "ignored") {
			t.Fatal("bad cookie selection")
		}
		switch r.URL.Host {
		case "my.115.com":
			return `{"state":true,"data":{"user_id":123}}`
		case "webapi.115.com":
			switch r.URL.Query().Get("offset") {
			case "0":
				return `{"state":true,"count":2,"cid":"0","data":[{"cid":"15","n":"目录","pid":"0"}]}`
			case "1":
				return `{"state":true,"offset":1,"count":2,"cid":"0","data":[{"fid":"23","cid":"0","n":"文 件.txt","sha":"abc","s":"9"}]}`
			}
		}
		t.Fatal("unexpected request")
		return ""
	})
	d, err := Login(ctx, exampleCookie)
	if err != nil {
		t.Fatal(err)
	}
	if d.(*account).Identity() != "123" || calls != 1 {
		t.Fatal(calls)
	}
	files, err := d.List(ctx, "/")
	if err != nil || len(files) != 2 || !files[0].Dir || files[1].Size != 9 || files[1].Hashes["sha1"] != "abc" || calls != 3 {
		t.Fatal(files, calls, err)
	}
	if _, err = d.Stat(ctx, "/absent"); !errors.Is(err, drive.ErrNotFound) {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "文 件.txt")
	if err = os.WriteFile(p, []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = d.Upload(ctx, p, "/"); err == nil {
		t.Fatal("existing name accepted")
	}
	if err = d.Download(ctx, "/文 件.txt", p); err == nil {
		t.Fatal("existing file overwritten")
	}
}
func TestRefusals(t *testing.T) {
	ctx := t.Context()
	for _, cookie := range []string{"UID=1; CID=neverlog", exampleCookie + "UID=2", exampleCookie + "\n"} {
		if _, err := Open(cookie); err == nil || strings.Contains(err.Error(), "neverlog") {
			t.Fatal("bad credential error")
		}
	}
	body := `{"state":true,"data":{"user_id":456}}`
	mock(t, func(r *http.Request) string { return body })
	if _, err := Login(ctx, exampleCookie); err == nil {
		t.Fatal("identity mismatch")
	}
	d, _ := Open(exampleCookie)
	for _, body = range []string{`{"state":true,"cid":"0","count":2,"data":[{"fid":"1","cid":"0","n":"a"},{"fid":"2","cid":"0","n":"a"}]}`, `{"state":false,"error":"neverlog"}`, `{"state":true,"cid":"8","count":0}`, `{"state":true,"cid":"0","count":1}`} {
		if _, err := d.Stat(ctx, "/a"); err == nil || errors.Is(err, drive.ErrNotFound) || strings.Contains(err.Error(), "neverlog") {
			t.Fatal(err)
		}
	}
}
func TestFetch(t *testing.T) {
	ctx := t.Context()
	body := "hello"
	tr := transport(func(r *http.Request) string {
		if r.URL.Scheme != "https" || r.Header.Get("Cookie") != "ticket=temp" {
			t.Fatal("unexpected CDN headers")
		}
		return body
	})
	info := &sdk.DownloadInfo{Header: http.Header{"Cookie": {exampleCookie[:strings.Index(exampleCookie, "; ignored")] + "; ticket=temp; path=/"}}}
	var downloaded int64
	ctx = drive.WithProgress(ctx, 5, func(n int64) { downloaded = n })
	p := filepath.Join(t.TempDir(), "file.dat")
	info.Url.Url = "https://example.org/?token=neverlog"
	if err := fetch(ctx, info, p, tr); err == nil || strings.Contains(err.Error(), "neverlog") {
		t.Fatal("untrusted download URL")
	}
	info.Url.Url = "http://test.115.com/file"
	if err := fetch(ctx, info, p, tr); err != nil {
		t.Fatal(err)
	}
	if downloaded != 5 {
		t.Fatal("missing progress", downloaded)
	}
	body = "bad"
	if err := fetch(ctx, info, p, tr); err == nil {
		t.Fatal("existing file overwritten")
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != "hello" {
		t.Fatal(err)
	}
	if err := fetch(ctx, info, p+"2", tr); err == nil {
		t.Fatal("invalid size accepted")
	}
	if _, err := os.Stat(p + "2"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	d, _ := Open(exampleCookie)
	if _, err := d.Stat(canceled, "/"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestRenameAndDelete115(t *testing.T) {
	ctx := t.Context()
	name := "a"
	sha := strings.Repeat("a", 40)
	renamed, deleted := false, false
	var renameFID, renameName, deleteFID string
	mock(t, func(r *http.Request) string {
		switch {
		case r.URL.Host == "webapi.115.com" && r.URL.Path == "/files" && r.Method == "GET":
			if r.URL.Query().Get("offset") != "0" {
				t.Fatal("unexpected page", r.URL.RawQuery)
			}
			return fmt.Sprintf(`{"state":true,"count":1,"cid":"0","offset":0,"data":[{"fid":"23","cid":"0","n":%q,"sha":%q,"s":"9"}]}`, name, sha)
		case r.URL.Path == "/files/batch_rename" && r.Method == "POST":
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			renameFID, renameName = r.PostForm.Get("fid"), r.PostForm.Get("files_new_name[23]")
			renamed = true
			name = "b"
			return `{"state":true}`
		case r.URL.Path == "/rb/delete" && r.Method == "POST":
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			deleteFID = r.PostForm.Get("fid[0]")
			deleted = true
			return `{"state":true}`
		default:
			t.Fatal("unexpected request", r.Method, r.URL.String())
			return ""
		}
	})
	d, err := Open(exampleCookie)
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
	if !renamed || renameFID != "23" || renameName != "b" {
		t.Fatal("rename request", renameFID, renameName)
	}
	f, err := d.Stat(ctx, "/b")
	if err != nil {
		t.Fatal(err)
	}
	if err = deleter.Delete(ctx, "/b", f); err != nil {
		t.Fatal(err)
	}
	if !deleted || deleteFID != "23" {
		t.Fatal("delete request", deleteFID)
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

func TestUploadProgressPhases(t *testing.T) {
	var phases []string
	var bytes []int64
	ctx := drive.WithPhase(drive.WithProgress(t.Context(), 1024, func(n int64) {
		bytes = append(bytes, n)
	}), func(p string) {
		phases = append(phases, p)
	})
	uploadHashProgress(ctx).Hash(256)
	uploadProgress(ctx)(128)
	if len(phases) != 2 || phases[0] != "verifyUpload" || phases[1] != "upload" {
		t.Fatalf("upload phases = %v, want [verifyUpload upload]", phases)
	}
	if len(bytes) != 2 || bytes[0] != 256 || bytes[1] != 128 {
		t.Fatalf("upload progress = %v, want [256 128]", bytes)
	}
}

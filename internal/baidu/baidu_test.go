package baidu

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/holll/baidudriver/pkg/baidu"
	"github.com/holll/cloudmove/internal/drive"
)

func TestAdapter(t *testing.T) {
	if _, err := Login(t.Context(), " "); !errors.Is(err, sdk.ErrAuth) {
		t.Fatal(err)
	}
	if translate(sdk.ErrNotFound) != drive.ErrNotFound || !errors.Is(translate(sdk.ErrAuth), drive.ErrAuth) {
		t.Fatal("error class changed")
	}
	f := file(sdk.File{ID: "100", Name: "照片", Size: 24, MD5: "a"})
	if f.Hashes["md5"] != "a" || f.Name != "照片" || f.ID != "100" || f.Size != 24 {
		t.Fatal(f)
	}
	if Open("fake").(interface{ Identity() string }).Identity() != "" {
		t.Fatal("unvalidated cookie is not an identity")
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
func TestTransfer(t *testing.T) {
	const cookie = "BDUSS=test; STOKEN=abc"
	const content = "abc"
	rt := transport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Cookie") != cookie {
			t.Fatal("cookie missing")
		}
		var body string
		switch r.URL.Path {
		case "/api/user/getinfo":
			body = `{"errno":0,"records":[{"uk":123}]}`
		case "/rest/2.0/pcs/file":
			if r.URL.Query().Get("method") != "download" {
				t.Fatal("unexpected PCS call")
			}
			body = content
		case "/api/list":
			body = `{"errno":0,"list":[]}`
		case "/api/precreate":
			body = `{"errno":0,"uploadid":"1","return_type":1,"block_list":[0]}`
		case "/rest/2.0/pcs/superfile2":
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Fatal(err)
			}
			body = `{"md5":"900150983cd24fb0d6963f7d28e17f72"}`
		case "/api/create":
			body = `{"errno":0,"fs_id":1,"path":"/d/f","size":3,"isdir":0}`
		default:
			t.Fatal("unexpected endpoint", r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}, nil
	})
	d, err := Login(t.Context(), cookie, rt)
	if err != nil || d.(interface{ Identity() string }).Identity() != "123" {
		t.Fatal(err)
	}
	var n int64
	ctx := drive.WithProgress(t.Context(), 3, func(done int64) { n = done })
	local := filepath.Join(t.TempDir(), "f")
	if err = d.Download(ctx, "/f", local); err != nil || n != 3 {
		t.Fatal(err, n)
	}
	if b, e := os.ReadFile(local); e != nil || string(b) != content {
		t.Fatal(e)
	}
	n = 0
	if err = d.Upload(ctx, local, "/d"); err != nil || n != 3 {
		t.Fatal(err, n)
	}
}

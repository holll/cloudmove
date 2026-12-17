package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/holll/cloudmove/internal/accounts"
	"github.com/holll/cloudmove/internal/transfer"
)

// Verify state through the actual management API while payload reads are
// paused, including the transition from remote download to multipart upload.
func TestProgressBetweenAccounts(t *testing.T) {
	t.Setenv("CLOUDMOVE_BAIDU_PROXY", "")
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	data := t.TempDir()
	const object = `{"fs_id":33,"path":"/test","server_filename":"test","isdir":0,"size":5,"md5":"5d41402abc4b2a76b9719d911017c592"}`
	uploaded := false
	var h http.Handler
	var cookie *http.Cookie
	state := func() (transfer.Task, error) {
		w := request(h, "state", "{}", cookie)
		var result struct{ Tasks []transfer.Task }
		if w.Code != 200 || strings.Contains(w.Body.String(), "sensitive") || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Tasks) != 1 {
			return transfer.Task{}, fmt.Errorf("unexpected state or data leak")
		}
		return result.Tasks[0], nil
	}
	check := func(phase string, n int64) {
		task, err := state()
		p := task.Progress
		if err != nil || task.Done != 0 || task.Bytes != 0 || p == nil || p.Phase != phase || p.Bytes != n || p.Size != 5 {
			t.Errorf("%s: task=%+v progress=%+v err=%v", phase, task, p, err)
		}
	}
	http.DefaultTransport = transportFunc(func(r *http.Request) (*http.Response, error) {
		key, err := r.Cookie("BDUSS")
		if err != nil {
			return nil, err
		}
		src := key.Value == "sensitive1"
		switch r.URL.Path {
		case "/api/user/getinfo":
			if src {
				return response(`{"errno":0,"records":[{"uk":1}]}`), nil
			}
			return response(`{"errno":0,"records":[{"uk":2}]}`), nil
		case "/api/list":
			if !src && !uploaded {
				return response(`{"errno":0,"list":[]}`), nil
			}
			return response(`{"errno":0,"list":[` + object + `]}`), nil
		case "/rest/2.0/pcs/file":
			if !src || r.URL.Query().Get("method") != "download" {
				return nil, fmt.Errorf("wrong source")
			}
			v := response("hello")
			v.Body = io.NopCloser(io.MultiReader(strings.NewReader("he"), readOnce(func() { check("download", 2) }), strings.NewReader("llo")))
			return v, nil
		case "/api/precreate":
			if src {
				return nil, fmt.Errorf("wrote to source")
			}
			files, _ := filepath.Glob(filepath.Join(data, "cache", "*", "*", "test"))
			if len(files) != 1 {
				return nil, fmt.Errorf("missing staged file")
			}
			b, e := os.ReadFile(files[0])
			if e != nil || string(b) != "hello" {
				return nil, fmt.Errorf("incomplete cache")
			}
			return response(`{"errno":0,"return_type":1,"uploadid":"sensitive-id","block_list":[0]}`), nil
		case "/rest/2.0/pcs/superfile2":
			defer r.Body.Close()
			var all bytes.Buffer
			var one [1]byte
			for {
				n, err := r.Body.Read(one[:])
				all.Write(one[:n])
				if bytes.HasSuffix(all.Bytes(), []byte("\r\n\r\nhel")) {
					check("upload", 3)
				}
				if err == io.EOF {
					break
				}
				if err != nil {
					return nil, err
				}
			}
			if !strings.Contains(all.String(), "\r\n\r\nhello\r\n") {
				return nil, fmt.Errorf("unexpected upload body")
			}
			check("upload", 5)
			return response(`{"md5":"5d41402abc4b2a76b9719d911017c592"}`), nil
		case "/api/create":
			uploaded = true
			return response(`{"errno":0,` + object[1:]), nil
		}
		return nil, fmt.Errorf("unexpected request")
	})
	a, err := accounts.New(data, nil)
	if err != nil {
		t.Fatal(err)
	}
	e, err := transfer.New(data, a.Lookup)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	h = New("private", data, a, e, true)
	cookie = request(h, "login", `{"key":"private"}`, nil).Result().Cookies()[0]
	for i := 1; i <= 2; i++ {
		if w := request(h, "connect", fmt.Sprintf(`{"name":"d%d","kind":"baidu","cookie":"BDUSS=sensitive%d; STOKEN=test"}`, i, i), cookie); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	if w := request(h, "start", `{"src":"d1","dst":"d2","srcPath":"/test","dstDir":"/"}`, cookie); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		task, err := state()
		if err != nil || task.Status == "failed" || time.Now().After(deadline) {
			t.Fatal(task, err)
		}
		if task.Status == "done" {
			if task.Progress != nil || task.Bytes != 5 || task.Done != 1 {
				t.Fatal(task)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type readOnce func()

func (f readOnce) Read([]byte) (int, error) { f(); return 0, io.EOF }

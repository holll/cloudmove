package pikpak

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

type mock func(*http.Request) *http.Response

func (m mock) RoundTrip(r *http.Request) (*http.Response, error) {
	res := m(r)
	res.Request = r
	return res, nil
}
func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, ContentLength: int64(len(body))}
}
func ok(s string) *http.Response { return response(200, s) }
func stub(t *testing.T, m mock) *Client {
	t.Helper()
	return NewWithTransport(Session{Access: "old", Refresh: "refresh", Captcha: "challenge"}, nil, m)
}
func payload(t *testing.T, r *http.Request) object {
	t.Helper()
	var data object
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		t.Fatal(err)
	}
	return data
}
func TestRefreshAndRetry(t *testing.T) {
	var saved []Session
	var count int
	c := stub(t, func(r *http.Request) *http.Response {
		count++
		switch count {
		case 1:
			if r.Header.Get("Authorization") != "Bearer old" {
				t.Fatal("missing authorization")
			}
			return response(401, `{"error_code":4122}`)
		case 2:
			if r.URL.Path != "/v1/auth/token" || r.Header.Get("Authorization") != "" || payload(t, r)["refresh_token"] != "refresh" {
				t.Fatal("bad refresh")
			}
			return ok(`{"access_token":"new","refresh_token":"rotated","sub":"123"}`)
		case 3:
			if r.Header.Get("Authorization") != "Bearer new" || r.Header.Get("X-Captcha-Token") != "challenge" || len(saved) != 1 || saved[0].Refresh != "rotated" {
				t.Fatal("refresh state not applied")
			}
			return response(400, `{"error_code":9,"error":"captcha_invalid"}`)
		case 4:
			body := payload(t, r)
			if body["action"] != "GET:/drive/v1/files" || body["captcha_token"] != "challenge" || len(saved) != 1 {
				t.Fatal("wrong captcha refresh")
			}
			return ok(`{"captcha_token":"fresh"}`)
		case 5:
			if r.Header.Get("Authorization") != "Bearer new" || r.Header.Get("X-Captcha-Token") != "fresh" {
				t.Fatal("stale session")
			}
			return ok(`{"files":[]}`)
		default:
			t.Fatal("unbounded retry")
			return nil
		}
	})
	c.save = func(s Session) error { saved = append(saved, s); return nil }
	if _, _, err := c.List(t.Context(), "", 0, 1); err != nil || count != 5 || len(saved) != 2 {
		t.Fatalf("%v count=%d saved=%d", err, count, len(saved))
	}
}
func TestNoWriteReplayOrInfiniteRetry(t *testing.T) {
	for _, status := range []int{401, 500, 429} {
		calls := 0
		c := stub(t, func(r *http.Request) *http.Response {
			switch r.URL.Path {
			case "/v1/auth/token":
				return ok(`{"access_token":"new","refresh_token":"rotated"}`)
			case "/v1/shield/captcha/init":
				return ok(`{"captcha_token":"ok"}`)
			}
			calls++
			if calls > 2 {
				t.Fatal("replayed")
			}
			return response(status, `{"error":"test"}`)
		})
		err := c.Trash(t.Context(), File{ID: "x"})
		if err == nil || (status != 401 && calls != 1) || (status == 401 && calls != 2) {
			t.Fatalf("status=%d calls=%d err=%v", status, calls, err)
		}
	}
}
func TestPathAndPagination(t *testing.T) {
	c := stub(t, func(r *http.Request) *http.Response {
		q := r.URL.Query()
		if q.Get("parent_id") == "folder" {
			return ok(`{"files":[{"id":"item","name":"中文.txt","kind":"drive#file","size":"5"}]}`)
		}
		if q.Get("page_token") == "" {
			return ok(`{"files":[{"id":"a","kind":"drive#file","name":"dup"}],"next_page_token":"p"}`)
		}
		return ok(`{"files":[{"id":"folder","name":"docs","kind":"drive#folder"},{"id":"b","kind":"drive#file","name":"dup"}]}`)
	})
	ctx := t.Context()
	f, err := c.Resolve(ctx, "/docs/中文.txt")
	if err != nil || f.ID != "item" || f.Bytes() != 5 {
		t.Fatal(f, err)
	}
	if _, err = c.Resolve(ctx, "dup"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatal("ambiguous path")
	}
	if _, err = c.Resolve(ctx, "/missing"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if _, err = c.Resolve(ctx, "/docs/../"); err == nil {
		t.Fatal("traversal")
	}
	files, more, err := c.List(ctx, "", 1, 1)
	if err != nil || !more || len(files) != 1 || files[0].ID != "folder" {
		t.Fatal(files, more, err)
	}
	files, more, err = c.List(ctx, "", 1, 2)
	if err != nil || more || len(files) != 2 {
		t.Fatal(files, more, err)
	}
	if hits, cut, err := c.Search(ctx, "/", "TXT", 5, 3); err != nil || cut || len(hits) != 1 || hits[0].Path != "/docs/中文.txt" {
		t.Fatal(hits, cut, err)
	}
}
func TestRepeatToken(t *testing.T) {
	c := stub(t, func(*http.Request) *http.Response { return ok(`{"next_page_token":"a"}`) })
	if _, _, err := c.List(t.Context(), "", 0, 1); err == nil {
		t.Fatal("no error")
	}
}
func TestMkdirAndChange(t *testing.T) {
	var writes []string
	c := stub(t, func(r *http.Request) *http.Response {
		if r.Method == "GET" {
			return ok(`{"files":[{"id":"f","name":"old","kind":"drive#file"}]}`)
		}
		writes = append(writes, r.Method+" "+r.URL.Path)
		data := payload(t, r)
		if r.URL.Path == "/drive/v1/files" {
			if data["name"] == "b" && data["parent_id"] != "a" {
				t.Fatal(data)
			}
			return ok(`{"file":{"id":"a"}}`)
		}
		if r.Method == "PATCH" && data["name"] != "new" {
			t.Fatal(data)
		}
		return response(204, "")
	})
	ctx := t.Context()
	if _, err := c.Mkdir(ctx, "/a/b", true); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"mv", "cp", "rename"} {
		target := "/"
		if op == "rename" {
			target = "new"
		}
		if err := c.Change(ctx, op, "old", target); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Trash(ctx, File{}); err == nil {
		t.Fatal("root")
	}
	if got := strings.Join(writes, "|"); got != "POST /drive/v1/files|POST /drive/v1/files|POST /drive/v1/files:batchMove|POST /drive/v1/files:batchCopy|PATCH /drive/v1/files/f" {
		t.Fatal(got)
	}
}
func TestOffline(t *testing.T) {
	c := stub(t, func(r *http.Request) *http.Response {
		switch r.Method {
		case "POST":
			data := payload(t, r)
			if data["upload_type"] != "UPLOAD_TYPE_URL" || data["parent_id"] != "" {
				t.Fatal(data)
			}
			return ok(`{"task":{"id":"t1"}}`)
		case "DELETE":
			if r.URL.Query().Get("delete_files") != "false" || r.URL.Query().Get("task_ids") != "t1" {
				t.Fatal(r.URL)
			}
			return response(204, "")
		default:
			if r.URL.Query().Get("page_token") == "" {
				return ok(`{"tasks":[{"id":"t1"}],"next_page_token":"p2"}`)
			}
			return ok(`{"tasks":[{"id":"t2"}]}`)
		}
	})
	ctx := context.Background()
	if task, err := c.AddTask(ctx, "https://example.org/data", "/", ""); err != nil || task.ID != "t1" {
		t.Fatal(task, err)
	}
	if tasks, err := c.Tasks(ctx); err != nil || len(tasks) != 2 {
		t.Fatal(tasks, err)
	}
	if err := c.RemoveTask(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
}

func TestNoRetry(t *testing.T) {
	for _, code := range []int{9, 10, 16, 4121, 4122, 4126, 0} {
		count := 0
		c := stub(t, func(r *http.Request) *http.Response {
			count++
			if r.URL.Path != "/drive/v1/files" {
				t.Fatal("unexpected auth request")
			}
			return response(401, `{"error_code":`+strconv.Itoa(code)+`}`)
		})
		c.NoRetry = true
		if _, _, err := c.List(t.Context(), "", 0, 1); err == nil || count != 1 {
			t.Fatalf("code=%d requests=%d err=%v", code, count, err)
		}
		c.session.Access = ""
		if _, _, err := c.List(t.Context(), "", 0, 1); !errors.Is(err, ErrAuth) || count != 1 {
			t.Fatal("empty token must not trigger refresh")
		}
	}
}

func TestVIP(t *testing.T) {
	c := stub(t, func(r *http.Request) *http.Response {
		if r.Method != "GET" || r.URL.Path != "/drive/v1/privilege/vip" {
			t.Fatal(r.URL.Path)
		}
		return ok(`{"data":{"type":"premium","status":"ok","expire":"2030-01-01","other":"hidden"}}`)
	})
	v, err := c.VIP(t.Context())
	if err != nil || v.Type != "premium" || v.Status != "ok" || v.Expire != "2030-01-01" {
		t.Fatal(v, err)
	}
}

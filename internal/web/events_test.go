package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/holll/cloudmove/internal/accounts"
	"github.com/holll/cloudmove/internal/drive"
	"github.com/holll/cloudmove/internal/transfer"
)

func eventsFixture(t *testing.T, lookup func(string) (drive.Driver, error)) (*httptest.Server, http.Handler, *transfer.Engine, context.CancelFunc) {
	t.Helper()
	dir := t.TempDir()
	a, err := accounts.New(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if lookup == nil {
		lookup = a.Lookup
	}
	e, err := transfer.New(dir, lookup)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	ctx, shutdown := context.WithCancel(context.Background())
	h := New("private", dir, a, e, true, WithShutdown(ctx))
	s := httptest.NewUnstartedServer(h)
	// Ordinary responses still have a write deadline. The events handler must
	// use stream-specific deadlines or its delayed progress frame will fail.
	s.Config.WriteTimeout = 300 * time.Millisecond
	s.Start()
	t.Cleanup(s.Close)
	t.Cleanup(shutdown)
	return s, h, e, shutdown
}

func eventRequest(t *testing.T, s *httptest.Server, cookie *http.Cookie) *http.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Accept", "text/event-stream")
	if cookie != nil {
		r.AddCookie(cookie)
	}
	resp, err := s.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func openEvents(t *testing.T, s *httptest.Server, cookie *http.Cookie) *bufio.Reader {
	t.Helper()
	resp := eventRequest(t, s, cookie)
	media, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode != 200 || media != "text/event-stream" || resp.Header.Get("X-Accel-Buffering") != "no" || !strings.Contains(resp.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("unexpected stream response: %s %v", resp.Status, resp.Header)
	}
	return bufio.NewReader(resp.Body)
}

func readFrame(r *bufio.Reader) (name, data string, err error) {
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return "", "", err
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimPrefix(strings.TrimPrefix(line, "event:"), " ")
		case strings.HasPrefix(line, "data:"):
			data += strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ") + "\n"
		case line == "" && data != "":
			return name, strings.TrimSuffix(data, "\n"), nil
		}
	}
}

func nextFrame(t *testing.T, r *bufio.Reader) (string, string) {
	t.Helper()
	name, data, err := readFrame(r)
	if err != nil || !json.Valid([]byte(data)) {
		t.Fatalf("invalid frame: %q %q (%v)", name, data, err)
	}
	return name, data
}

func expectFrame(t *testing.T, r *bufio.Reader, want string) string {
	t.Helper()
	name, data := nextFrame(t, r)
	if name != want {
		t.Fatalf("expected %q, got %q: %s", want, name, data)
	}
	return data
}

func expectStreamEnd(t *testing.T, r *bufio.Reader) {
	t.Helper()
	if name, data, err := readFrame(r); !errors.Is(err, io.EOF) {
		t.Fatalf("stream did not close cleanly: %q %q %v", name, data, err)
	}
}

func eventCookie(t *testing.T, h http.Handler) *http.Cookie {
	t.Helper()
	w := request(h, "login", `{"key":"private"}`, nil)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	return w.Result().Cookies()[0]
}

func TestEventsSessionAndShutdown(t *testing.T) {
	s, h, _, shutdown := eventsFixture(t, nil)
	if r := eventRequest(t, s, nil); r.StatusCode != 401 {
		t.Fatal(r.Status)
	}
	c := eventCookie(t, h)
	for _, tc := range []struct {
		method, site, origin string
		status               int
	}{
		{method: http.MethodHead, status: 405},
		{method: http.MethodGet, site: "same-site", status: 403},
		{method: http.MethodGet, origin: "https://other.example", status: 403},
	} {
		r := httptest.NewRequest(tc.method, s.URL+"/api/events", nil)
		r.AddCookie(c)
		r.Header.Set("Sec-Fetch-Site", tc.site)
		r.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%+v returned %d", tc, w.Code)
		}
	}
	first := openEvents(t, s, c)
	second := openEvents(t, s, c)
	for _, stream := range []*bufio.Reader{first, second} {
		snapshot := expectFrame(t, stream, "snapshot")
		var fields map[string]json.RawMessage
		_ = json.Unmarshal([]byte(snapshot), &fields)
		for _, field := range []string{"tasks", "accounts", "authPaused", "removable", "network", "freeBytes"} {
			if _, ok := fields[field]; !ok {
				t.Errorf("snapshot lacks %q: %s", field, snapshot)
			}
		}
		if strings.Contains(snapshot, c.Value) || strings.Contains(snapshot, "private") {
			t.Fatal("stream leaked credentials")
		}
	}

	rotated := eventCookie(t, h)
	for _, stream := range []*bufio.Reader{first, second} {
		expectFrame(t, stream, "session")
		expectStreamEnd(t, stream)
	}
	if r := eventRequest(t, s, c); r.StatusCode != 401 {
		t.Fatal(r.Status)
	}
	loggedOut := openEvents(t, s, rotated)
	expectFrame(t, loggedOut, "snapshot")
	if w := request(h, "logout", `{}`, rotated); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	expectFrame(t, loggedOut, "session")
	expectStreamEnd(t, loggedOut)

	stopping := openEvents(t, s, eventCookie(t, h))
	expectFrame(t, stopping, "snapshot")
	shutdown()
	expectStreamEnd(t, stopping)
}

type eventsDrive struct {
	file       drive.File
	source     bool
	uploaded   bool // the transfer worker is the only reader and writer
	download   func(context.Context, string) error
	uploadGate <-chan struct{}
}

func (d *eventsDrive) Stat(_ context.Context, path string) (drive.File, error) {
	if path == "/" {
		return drive.File{Dir: true}, nil
	}
	if path == "/test" && (d.source || d.uploaded) {
		return d.file, nil
	}
	return drive.File{}, drive.ErrNotFound
}
func (d *eventsDrive) List(context.Context, string) ([]drive.File, error) { return nil, nil }
func (d *eventsDrive) Mkdir(context.Context, string) error                { return nil }
func (d *eventsDrive) Download(ctx context.Context, _, local string) error {
	return d.download(ctx, local)
}
func (d *eventsDrive) Upload(ctx context.Context, _, _ string) error {
	select {
	case <-d.uploadGate:
		d.uploaded = true
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestEventsProgressAndReconnect(t *testing.T) {
	bytesGate, downloadGate, uploadGate := make(chan struct{}), make(chan struct{}), make(chan struct{})
	file := drive.File{ID: "object", Name: "test", Size: 5, Hashes: map[string]string{"md5": "5d41402abc4b2a76b9719d911017c592"}}
	src := &eventsDrive{file: file, source: true, download: func(ctx context.Context, local string) error {
		select {
		case <-bytesGate:
		case <-ctx.Done():
			return ctx.Err()
		}
		drive.Report(ctx, 2)
		drive.Report(ctx, 3)
		select {
		case <-downloadGate:
			return os.WriteFile(local, []byte("hello"), 0600)
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	dst := &eventsDrive{file: file, uploadGate: uploadGate}
	s, h, e, _ := eventsFixture(t, func(name string) (drive.Driver, error) {
		if name == "src" {
			return src, nil
		}
		return dst, nil
	})
	c := eventCookie(t, h)
	stream := openEvents(t, s, c)
	expectFrame(t, stream, "snapshot")
	id, err := e.Enqueue("src", "/test", "dst", "/", false)
	if err != nil {
		t.Fatal(err)
	}
	var durable transfer.Task
	acceptTask := func(data string) {
		var v struct{ Tasks []transfer.Task }
		if err := json.Unmarshal([]byte(data), &v); err != nil {
			t.Fatal(err)
		}
		for _, task := range v.Tasks {
			if task.ID == id {
				durable = task
			}
		}
	}
	awaitProgress := func(phase string, n int64) {
		t.Helper()
		for {
			name, data := nextFrame(t, stream)
			switch name {
			case "state":
				acceptTask(data)
				// A durable patch can capture the initial phase before the
				// in-memory phase notification reaches this connection.
				if n == 0 && durable.Status == "running" && durable.Current == "/test" && durable.Progress != nil && durable.Progress.Phase == phase && durable.Progress.Bytes == 0 {
					return
				}
			case "progress":
				var p struct {
					ID       int64
					Current  string
					Progress *transfer.Progress
				}
				if err := json.Unmarshal([]byte(data), &p); err != nil || p.ID != id {
					t.Fatalf("invalid progress: %s (%v)", data, err)
				}
				if p.Progress != nil && p.Progress.Phase == phase && p.Progress.Bytes == n {
					if p.Progress.Size != 5 || p.Current != "/test" || durable.Status != "running" || durable.Current != "/test" || durable.Done != 0 || durable.Bytes != 0 {
						t.Fatalf("progress did not follow its durable running task: %+v %+v", p, durable)
					}
					return
				}
			}
		}
	}
	awaitProgress("download", 0)
	close(bytesGate)
	awaitProgress("download", 3)
	close(downloadGate)
	awaitProgress("upload", 0)
	close(uploadGate)
	for durable.Status != "done" {
		if name, data := nextFrame(t, stream); name == "state" {
			acceptTask(data)
		}
	}
	if durable.Bytes != 5 || durable.Done != 1 || durable.Progress != nil {
		t.Fatalf("unexpected completion: %+v", durable)
	}
	durable = transfer.Task{}
	reconnect := openEvents(t, s, c)
	acceptTask(expectFrame(t, reconnect, "snapshot"))
	if durable.ID != id || durable.Status != "done" || durable.Bytes != 5 || durable.Done != 1 || durable.Progress != nil {
		t.Fatalf("reconnect did not reconcile the task: %+v", durable)
	}
}

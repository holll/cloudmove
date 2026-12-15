package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type mock func(*http.Request) (*http.Response, error)

func (m mock) RoundTrip(r *http.Request) (*http.Response, error) { return m(r) }

func TestMeowProtocol(t *testing.T) {
	for _, tc := range []struct {
		status         int
		body, expected string
	}{
		{200, `{"status":200,"data":true}`, ""},
		{200, `{"status":200,"data":false}`, "200"},
		{200, `{"status":429,"data":false,"msg":"secret"}`, "429"},
		{200, "secret", "格式"}, {500, "secret", "500"}, {0, "secret", "网络"},
	} {
		calls := 0
		client := &http.Client{Transport: mock(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.URL.String() != "https://api.chuckfang.com/a%20%23b?msgType=text" || r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
				t.Fatal("request mismatch")
			}
			var payload map[string]string
			if json.NewDecoder(r.Body).Decode(&payload) != nil || payload["title"] != "CloudMove" || payload["msg"] != "测试 secret" || len(payload) != 2 {
				t.Fatal("payload mismatch")
			}
			if tc.status == 0 {
				return nil, errors.New("secret")
			}
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})}
		err := post(t.Context(), client, "a #b", "测试 secret")
		if calls != 1 || (err == nil) != (tc.expected == "") || (err != nil && (!strings.Contains(err.Error(), tc.expected) || strings.Contains(err.Error(), "secret"))) {
			t.Fatal(calls, err)
		}
	}
}

func TestEnv(t *testing.T) {
	t.Setenv("CLOUDMOVE_MEOW", "")
	t.Setenv("CLOUDMOVE_NOTIFY_SCRIPT", "")
	n, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	n.Send("nothing")
	n.Close()
	n.Close()
	t.Setenv("CLOUDMOVE_MEOW", "bad/name")
	if _, err := FromEnv(); err == nil {
		t.Fatal("nickname accepted")
	}
	t.Setenv("CLOUDMOVE_MEOW", "")
	t.Setenv("CLOUDMOVE_NOTIFY_SCRIPT", "not/absolute")
	if _, err := FromEnv(); err == nil {
		t.Fatal("relative path accepted")
	}
}

func TestScript(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux script permissions")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "notify script")
	body := `#!/bin/sh
[ "$#" = 0 ] && [ -z "$TEST_SECRET" ] || exit 22
cat > "$0.result"
echo secret >&2
exit 1
`
	if err := os.WriteFile(script, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUDMOVE_NOTIFY_SCRIPT", script)
	t.Setenv("CLOUDMOVE_MEOW", "")
	t.Setenv("TEST_SECRET", "secret")
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	n, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	msg := "secret $(exit 1)\nsecond line"
	n.Send(msg)
	n.Close()
	n.Send("unexpected")
	got, err := os.ReadFile(script + ".result")
	if err != nil || string(got) != msg+"\n" {
		t.Fatal("bad stdin", err)
	}
	if text := buf.String(); strings.Contains(text, "secret") || strings.Contains(text, dir) || !strings.Contains(text, "运行失败") {
		t.Fatal(text)
	}
	if err = os.Chmod(script, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err = FromEnv(); err == nil {
		t.Fatal("unsafe mode accepted")
	}
	if err = os.Chmod(script, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(script, script+".link"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUDMOVE_NOTIFY_SCRIPT", script+".link")
	if _, err = FromEnv(); err == nil {
		t.Fatal("symlink accepted")
	}
}
func TestBoundedAndConcurrentClose(t *testing.T) {
	entered := make(chan struct{})
	s := &sink{name: "mock", send: func(ctx context.Context, _ string) error { close(entered); <-ctx.Done(); return nil }}
	n := start([]*sink{s})
	n.Send("first")
	<-entered
	sent := make(chan struct{})
	go func() {
		for range queueSize + 5 {
			n.Send("queued")
		}
		close(sent)
	}()
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Fatal("blocked sender")
	}
	if s.dropped.Load() != 5 {
		t.Fatal("not bounded")
	}
	startTime := time.Now()
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(n.Close)
		wg.Go(func() { n.Send("race") })
	}
	wg.Wait()
	select {
	case <-n.done:
	case <-time.After(time.Second):
		t.Fatal("worker not stopped")
	}
	if time.Since(startTime) > 4*time.Second {
		t.Fatal("unbounded close")
	}
}

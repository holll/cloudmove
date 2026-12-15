// Package notify sends best-effort, non-durable task summaries. The caller
// supplies safe text only: never pass raw provider responses or signed URLs.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

const queueSize = 16

type sink struct {
	name    string
	send    func(context.Context, string) error
	queue   chan string
	dropped atomic.Uint64
}

type Notifier struct {
	mu     sync.Mutex
	sinks  []*sink
	closed bool
	cancel context.CancelFunc
	done   chan struct{}
}

// FromEnv validates deployment settings without sending a test message.
// Each enabled destination has a separate worker and a bounded queue.
func FromEnv() (*Notifier, error) {
	nick := strings.TrimSpace(os.Getenv("CLOUDMOVE_MEOW"))
	script := os.Getenv("CLOUDMOVE_NOTIFY_SCRIPT")
	var sinks []*sink
	if nick != "" {
		if nick == "." || nick == ".." || strings.ContainsAny(nick, `/\`) || strings.IndexFunc(nick, unicode.IsControl) >= 0 {
			return nil, errors.New("CLOUDMOVE_MEOW 需要有效的 MeoW 昵称")
		}
		client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		// One worker owns next. Space distinct messages, never retry a POST.
		var next time.Time
		sinks = append(sinks, &sink{name: "MeoW", send: func(ctx context.Context, msg string) error {
			if wait := time.Until(next); wait > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(wait):
				}
			}
			next = time.Now().Add(3 * time.Second)
			return post(ctx, client, nick, msg)
		}})
	}
	if script != "" {
		if !executable(script) {
			return nil, errors.New("CLOUDMOVE_NOTIFY_SCRIPT 必须是可信可执行文件的绝对路径，不能是符号链接或允许组、其他用户写入")
		}
		sinks = append(sinks, &sink{name: "脚本", send: func(ctx context.Context, msg string) error {
			if !executable(script) {
				return errors.New("脚本不可用")
			}
			cmd := exec.CommandContext(ctx, script)
			cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
			cmd.Stdin = strings.NewReader(msg + "\n")
			cmd.WaitDelay = 250 * time.Millisecond
			if err := cmd.Run(); err != nil {
				return errors.New("运行失败或超时")
			}
			return nil
		}})
	}
	return start(sinks), nil
}

func executable(path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Ext(path), ".exe")
	}
	return info.Mode()&0111 != 0 && info.Mode()&0022 == 0
}

func start(sinks []*sink) *Notifier {
	ctx, cancel := context.WithCancel(context.Background())
	n := &Notifier{sinks: sinks, cancel: cancel, done: make(chan struct{})}
	var wg sync.WaitGroup
	for _, s := range sinks {
		s.queue = make(chan string, queueSize)
		wg.Go(func() {
			for message := range s.queue {
				if ctx.Err() != nil {
					return
				}
				if count := s.dropped.Swap(0); count > 0 {
					log.Printf("%s 通知队列已满，跳过 %d 条", s.name, count)
				}
				op, stop := context.WithTimeout(ctx, 10*time.Second)
				err := s.send(op, message)
				stop()
				// send implementations only return constant or numeric diagnostics.
				if err != nil {
					log.Printf("%s 通知未确认：%v", s.name, err)
				}
			}
		})
	}
	go func() { wg.Wait(); close(n.done) }()
	return n
}

// Send never waits on a remote service, subprocess, or queue capacity.
func (n *Notifier) Send(message string) {
	if n == nil || strings.TrimSpace(message) == "" {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return
	}
	for _, s := range n.sinks {
		select {
		case s.queue <- message:
		default:
			s.dropped.Add(1)
		}
	}
}

// Close allows a short drain, then cancels outstanding deliveries. Repeated
// calls are harmless, and further events are ignored.
func (n *Notifier) Close() {
	if n == nil || n.done == nil {
		return
	}
	n.mu.Lock()
	if !n.closed {
		n.closed = true
		for _, s := range n.sinks {
			close(s.queue)
		}
	}
	n.mu.Unlock()
	defer n.cancel()
	select {
	case <-n.done:
	case <-time.After(2 * time.Second):
	}
}

func post(ctx context.Context, client *http.Client, nick, msg string) error {
	payload, _ := json.Marshal(map[string]string{"title": "CloudMove", "msg": msg})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.chuckfang.com/"+url.PathEscape(nick)+"?msgType=text", bytes.NewReader(payload))
	if err != nil {
		return errors.New("请求无效")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("网络异常或超时")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var result struct {
		Status int  `json:"status"`
		Data   bool `json:"data"`
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil || json.Unmarshal(b, &result) != nil {
		return errors.New("响应格式异常")
	}
	if result.Status != 200 || !result.Data {
		return fmt.Errorf("业务状态 %d，未确认接受", result.Status)
	}
	return nil
}

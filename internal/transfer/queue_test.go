package transfer

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/holll/cloudmove/internal/drive"
)

func statusOf(t *testing.T, e *Engine, id int64, want string) Task {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		jobs, err := e.Tasks()
		if err != nil {
			t.Fatal(err)
		}
		for _, job := range jobs {
			if job.ID == id && job.Status == want {
				return job
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("task #%d want %s, got %+v", id, want, jobs)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
func startJob(t *testing.T, e *Engine, dir string) int64 {
	t.Helper()
	id, err := e.Start("src", "/文件.txt", "dst", dir)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
func controlJob(t *testing.T, e *Engine, id int64, action string) {
	t.Helper()
	if err := e.Control(id, action); err != nil {
		t.Fatal(err)
	}
}

type gatedSource struct {
	*fake
	began   chan struct{}
	release chan struct{}
}

func (s gatedSource) Download(ctx context.Context, p, l string) error {
	select {
	case <-s.release:
		return s.fake.Download(ctx, p, l)
	default:
	}
	select {
	case s.began <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-s.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return s.fake.Download(ctx, p, l)
}
func TestQueuePauseCancelDeleteAndSerialOrder(t *testing.T) {
	src, dst := pair()
	began, release := make(chan struct{}, 1), make(chan struct{})
	e, err := New(t.TempDir(), func(n string) (drive.Driver, error) {
		if n == "src" {
			return gatedSource{src, began, release}, nil
		}
		return dst, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	first := startJob(t, e, "/first")
	select {
	case <-began:
	case <-time.After(4 * time.Second):
		t.Fatal("not started")
	}
	second := startJob(t, e, "/second")
	third := startJob(t, e, "/third")
	statusOf(t, e, second, "queued")
	statusOf(t, e, third, "queued")
	controlJob(t, e, third, "cancel")
	controlJob(t, e, third, "delete")
	controlJob(t, e, first, "pause")
	statusOf(t, e, first, "paused")
	statusOf(t, e, second, "running")
	select {
	case <-began:
	case <-time.After(4 * time.Second):
		t.Fatal("second not started")
	}
	close(release)
	statusOf(t, e, second, "done")
	controlJob(t, e, first, "resume")
	statusOf(t, e, first, "done")
	fourth := startJob(t, e, "/fourth")
	if fourth <= third {
		t.Fatal("reused deleted ID")
	}
	statusOf(t, e, fourth, "done")
}

type failingSource struct {
	*fake
	failure func() error
	calls   atomic.Int32
}

func (s *failingSource) Download(ctx context.Context, p, l string) error {
	s.calls.Add(1)
	if err := s.failure(); err != nil {
		return err
	}
	return s.fake.Download(ctx, p, l)
}
func TestAuthenticationHoldsQueueAcrossRestart(t *testing.T) {
	src, dst := pair()
	var allow atomic.Bool
	f := &failingSource{fake: src, failure: func() error {
		if !allow.Load() {
			return drive.ErrAuth
		}
		return nil
	}}
	lookup := func(n string) (drive.Driver, error) {
		if n == "src" {
			return f, nil
		}
		return dst, nil
	}
	dir := t.TempDir()
	e, err := New(dir, lookup)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	first, second := startJob(t, e, "/one"), startJob(t, e, "/two")
	statusOf(t, e, first, "auth")
	statusOf(t, e, second, "queued")
	if err = e.Close(); err != nil {
		t.Fatal(err)
	}
	e, err = New(dir, lookup)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if held, err := e.AuthPaused(); err != nil || !held || f.calls.Load() != 1 {
		t.Fatal(held, err, f.calls.Load())
	}
	allow.Store(true)
	if err = e.Unblock(); err != nil {
		t.Fatal(err)
	}
	statusOf(t, e, first, "done")
	statusOf(t, e, second, "done")
	if f.calls.Load() != 3 {
		t.Fatal(f.calls.Load())
	}
}
func TestDiskSaveReserveAndAutomaticRecovery(t *testing.T) {
	src, dst := pair()
	var free atomic.Uint64
	free.Store(80)
	e, err := New(t.TempDir(), func(name string) (drive.Driver, error) {
		if name == "src" {
			return src, nil
		}
		return dst, nil
	}, func(e *Engine) {
		e.space = spacePolicy{100, 200, 10 * time.Millisecond, func(string) (uint64, uint64, error) { return free.Load(), 1 << 40, nil }}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	id := startJob(t, e, "/")
	statusOf(t, e, id, "disk")
	free.Store(204)
	statusOf(t, e, id, "disk")
	free.Store(205)
	statusOf(t, e, id, "done")
}
func TestTemporaryFailureBackoffBound(t *testing.T) {
	src, dst := pair()
	var elapsed atomic.Int64
	now := time.Now().Truncate(time.Second)
	f := &failingSource{fake: src, failure: func() error { return drive.ErrTemporary }}
	e, err := New(t.TempDir(), func(name string) (drive.Driver, error) {
		if name == "src" {
			return f, nil
		}
		return dst, nil
	}, func(e *Engine) {
		e.now = func() time.Time { return now.Add(time.Duration(elapsed.Load()) * time.Second) }
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	id := startJob(t, e, "/")
	for i, delay := range []int64{5, 10, 20} {
		for deadline := time.Now().Add(4 * time.Second); ; {
			j := statusOf(t, e, id, "retry")
			if j.Attempts == i+1 {
				if j.RetryAt != now.Unix()+elapsed.Load()+delay {
					t.Fatal(j)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatal(j)
			}
			time.Sleep(5 * time.Millisecond)
		}
		elapsed.Add(delay)
		e.mu.Lock()
		e.signal()
		e.mu.Unlock()
	}
	statusOf(t, e, id, "failed")
	if f.calls.Load() != 4 {
		t.Fatal(f.calls.Load())
	}
}

type removableSource struct {
	*fake
	result     error
	sideEffect bool
	calls      atomic.Int32
}

func (*removableSource) CanRemoveSource() bool { return true }
func (s *removableSource) RemoveSource(_ context.Context, p string, _ drive.File) error {
	s.calls.Add(1)
	if s.sideEffect {
		delete(s.files, p)
	}
	return s.result
}
func TestRemoveVerifiedAndNeverReplay(t *testing.T) {
	for _, tc := range []struct {
		name, dstMode, status, after string
		result                       error
		removed                      bool
		calls                        int32
	}{
		{"verified", "md5", "done", "", nil, true, 1},
		{"no digest", "unknown", "failed", "", nil, false, 0},
		{"lost response after deletion", "md5", "failed", "done", errors.New("lost"), true, 1},
		{"lost response without deletion", "md5", "failed", "failed", errors.New("lost"), false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := pair()
			dst.mode = tc.dstMode
			r := &removableSource{fake: src, result: tc.result, sideEffect: tc.removed}
			e, err := New(t.TempDir(), func(n string) (drive.Driver, error) {
				if n == "src" {
					return r, nil
				}
				return dst, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			if _, err = e.Enqueue("src", "/", "dst", "/", true); err == nil {
				t.Fatal("root removal allowed")
			}
			id, err := e.Enqueue("src", "/文件.txt", "dst", "/", true)
			if err != nil {
				t.Fatal(err)
			}
			statusOf(t, e, id, tc.status)
			if tc.after != "" {
				controlJob(t, e, id, "resume")
				statusOf(t, e, id, tc.after)
			}
			if r.calls.Load() != tc.calls {
				t.Fatal(r.calls.Load())
			}
			if _, present := src.files["/文件.txt"]; present == tc.removed {
				t.Fatal("unexpected source state")
			}
		})
	}
}

func TestLegacyTaskIsNotAutomaticallyRestarted(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "transfer.db"))
	if err != nil {
		t.Fatal(err)
	}
	old, _, _ := strings.Cut(schema, "CREATE TABLE IF NOT EXISTS queue")
	_, err = db.Exec(old + `INSERT INTO tasks(id,src,src_path,dst,dst_dir,status) VALUES (12,'src','/文件.txt','dst','/old','running');`)
	if e := db.Close(); err != nil || e != nil {
		t.Fatal(err, e)
	}
	src, dst := pair()
	e := openPair(t, dir, src, dst)
	statusOf(t, e, 12, "interrupted")
	if id := startJob(t, e, "/new"); id != 13 {
		t.Fatal(id)
	}
	statusOf(t, e, 13, "done")
	statusOf(t, e, 12, "interrupted")
}

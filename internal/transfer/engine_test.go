package transfer

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/holll/cloudmove/internal/drive"
)

// In memory drives; directories are marked by nil data. List deliberately
// omits the digest, and the two providers expose different algorithms.
type fake struct {
	files              map[string][]byte
	downloads, uploads int
	mode               string
	blocked            chan struct{}
}

func (f *fake) Stat(ctx context.Context, p string) (drive.File, error) {
	b, ok := f.files[p]
	if !ok {
		return drive.File{}, drive.ErrNotFound
	}
	x := drive.File{ID: p, Name: path.Base(p), Dir: b == nil, Size: int64(len(b))}
	if !x.Dir {
		x.Hashes = map[string]string{"sha1": fmt.Sprintf("%X", sha1.Sum(b))}
		switch f.mode {
		case "md5":
			x.Hashes = map[string]string{"md5": fmt.Sprintf("%x", md5.Sum(b))}
		case "unknown":
			x.Hashes = nil
		}
	}
	return x, nil
}
func (f *fake) List(ctx context.Context, p string) ([]drive.File, error) {
	var items []drive.File
	for k := range f.files {
		if k != p && path.Dir(k) == p {
			v, _ := f.Stat(ctx, k)
			v.Hashes = nil
			items = append(items, v)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	if f.mode == "bad-name" {
		items = append(items, drive.File{Name: "../escape"})
	}
	return items, nil
}
func (f *fake) Mkdir(_ context.Context, p string) error { f.files[p] = nil; return nil }
func (f *fake) Download(ctx context.Context, remote, local string) error {
	f.downloads++
	if f.blocked != nil {
		close(f.blocked)
		<-ctx.Done()
		return ctx.Err()
	}
	if _, err := os.Lstat(local); !errors.Is(err, os.ErrNotExist) {
		return errors.New("not exclusive")
	}
	return os.WriteFile(local, f.files[remote], 0600)
}
func (f *fake) Upload(ctx context.Context, local, dir string) error {
	f.uploads++
	if f.mode == "fail" {
		return errors.New("failed")
	}
	p := path.Join(dir, filepath.Base(local))
	if _, ok := f.files[p]; ok {
		return errors.New("unexpected overwrite")
	}
	b, err := os.ReadFile(local)
	if err != nil {
		return err
	}
	f.files[p] = b
	if f.mode == "lost" {
		return errors.New("lost response")
	}
	return nil
}
func pair() (*fake, *fake) {
	return &fake{files: map[string][]byte{"/": nil, "/文件.txt": []byte("hello")}}, &fake{mode: "md5", files: map[string][]byte{"/": nil}}
}
func openPair(t *testing.T, dir string, src, dst *fake) *Engine {
	t.Helper()
	e, err := New(dir, func(name string) (drive.Driver, error) {
		if name == "src" {
			return src, nil
		}
		return dst, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}
func waitTask(t *testing.T, e *Engine, status string) Task {
	t.Helper()
	e.wg.Wait()
	tasks, err := e.Tasks()
	if err != nil || len(tasks) == 0 || tasks[0].Status != status {
		t.Fatalf("want %s, got %+v, %v", status, tasks, err)
	}
	return tasks[0]
}
func TestTree(t *testing.T) {
	src, dst := pair()
	src.files["/目录"] = nil
	src.files["/目录/空"] = nil
	src.files["/目录/.download.part"] = []byte("a")
	e := openPair(t, t.TempDir(), src, dst)
	id, err := e.Start("src", "/", "dst", "/目标")
	if err != nil {
		t.Fatal(err)
	}
	job := waitTask(t, e, "done")
	if job.ID != id || job.Total != 2 || job.Done != 2 || job.Bytes != 6 || dst.uploads != 2 {
		t.Fatal(job)
	}
	if _, ok := dst.files["/目标/目录/空"]; !ok || string(dst.files["/目标/文件.txt"]) != "hello" || string(dst.files["/目标/目录/.download.part"]) != "a" {
		t.Fatal(dst.files)
	}
	if files, err := os.ReadDir(e.cache); err != nil || len(files) > 0 {
		t.Fatal(files, err)
	}
	if err = e.Resume(id); err == nil {
		t.Fatal("resumed done")
	}
}
func TestResume(t *testing.T) {
	for _, mode := range []string{"fail", "lost", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			src, dst := pair()
			dst.mode = mode
			dir := t.TempDir()
			e := openPair(t, dir, src, dst)
			id, err := e.Start("src", "/文件.txt", "dst", "/")
			if err != nil {
				t.Fatal(err)
			}
			waitTask(t, e, "failed")
			if p, err := filepath.Glob(filepath.Join(dir, "cache", "*", "*", "文件.txt")); err != nil || len(p) != 1 {
				t.Fatal("missing cache", p, err)
			}
			if err = e.Close(); err != nil {
				t.Fatal(err)
			}
			e = openPair(t, dir, src, dst)
			dst.mode = "md5"
			if err = e.Resume(id); err != nil {
				t.Fatal(err)
			}
			waitTask(t, e, "done")
			expected := 1
			if mode == "fail" {
				expected++
			}
			if src.downloads != 1 || dst.uploads != expected {
				t.Fatalf("download %d upload %d", src.downloads, dst.uploads)
			}
		})
	}
}
func TestReject(t *testing.T) {
	src, dst := pair()
	e := openPair(t, t.TempDir(), src, dst)
	for _, p := range []string{"/../bad", "//bad", "relative", "/a/../b", "/c:\\a"} {
		if _, err := e.Start("src", p, "dst", "/"); err == nil {
			t.Fatal(p)
		}
	}
	if _, err := e.Start("src", "/a", "src", "/a/b"); err == nil {
		t.Fatal("overlap")
	}
	src.mode = "bad-name"
	e.Start("src", "/", "dst", "/new")
	waitTask(t, e, "failed")
	if len(dst.files) != 1 {
		t.Fatal("wrote before scan")
	}
	src.mode = "unknown"
	e.Start("src", "/文件.txt", "dst", "/")
	waitTask(t, e, "failed")
	src.mode = ""
	dst.mode = ""
	dst.files["/文件.txt"] = []byte("world")
	e.Start("src", "/文件.txt", "dst", "/")
	waitTask(t, e, "failed")
	if src.downloads != 0 || dst.uploads != 0 {
		t.Fatal("transfer on invalid input")
	}
}
func TestInterrupted(t *testing.T) {
	src, dst := pair()
	dir := t.TempDir()
	src.blocked = make(chan struct{})
	e := openPair(t, dir, src, dst)
	id, err := e.Start("src", "/文件.txt", "dst", "/")
	if err != nil {
		t.Fatal(err)
	}
	<-src.blocked
	next, err := e.Start("src", "/", "dst", "/two")
	if err != nil || next <= id {
		t.Fatal(next, err)
	}
	if err = e.Close(); err != nil {
		t.Fatal(err)
	}
	src.blocked = nil
	e = openPair(t, dir, src, dst)
	waitTask(t, e, "done")
	if dst.uploads != 2 || src.downloads != 3 {
		t.Fatal(dst.uploads, src.downloads)
	}
}
func TestDigests(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sample")
	b := []byte(strings.Repeat("x", 256<<10) + "y")
	if err := os.WriteFile(p, b, 0600); err != nil {
		t.Fatal(err)
	}
	x, y := sha1.Sum(b[:len(b)-1]), sha1.Sum(b[len(b)-1:])
	sums, err := digest(t.Context(), p, int64(len(b)))
	if err != nil || sums["gcid"] != fmt.Sprintf("%x", sha1.Sum(append(x[:], y[:]...))) || sums["sha1"] != fmt.Sprintf("%x", sha1.Sum(b)) || sums["md5"] != fmt.Sprintf("%x", md5.Sum(b)) {
		t.Fatal(sums, err)
	}
	if (spacePolicy{free: diskFree}).check(t.TempDir(), 1<<62, false, false) == nil {
		t.Fatal("disk guard")
	}
}

func TestExistingIdentical(t *testing.T) {
	src, dst := pair()
	dst.mode = ""
	dst.files["/文件.txt"] = []byte("hello")
	e := openPair(t, t.TempDir(), src, dst)
	if _, err := e.Start("src", "/文件.txt", "dst", "/"); err != nil {
		t.Fatal(err)
	}
	waitTask(t, e, "done")
	if src.downloads != 0 || dst.uploads != 0 {
		t.Fatal("identical object transferred again")
	}
}

// Pause while payload bytes are in flight. Verified counters must not advance yet.
type paused struct {
	*fake
	sent   chan string
	resume chan struct{}
}

func (p paused) pause(ctx context.Context, s string) {
	drive.Report(ctx, 2)
	drive.Report(ctx, 1)
	drive.Report(ctx, 99)
	select {
	case p.sent <- s:
	case <-ctx.Done():
		return
	}
	select {
	case <-p.resume:
	case <-ctx.Done():
	}
}
func (p paused) Download(ctx context.Context, r, l string) error {
	p.pause(ctx, "download")
	return p.fake.Download(ctx, r, l)
}
func (p paused) Upload(ctx context.Context, l, r string) error {
	p.pause(ctx, "upload")
	return p.fake.Upload(ctx, l, r)
}
func TestLivePhases(t *testing.T) {
	src, dst := pair()
	sent := make(chan string)
	resume := make(chan struct{})
	e, err := New(t.TempDir(), func(name string) (drive.Driver, error) {
		if name == "src" {
			return paused{src, sent, resume}, nil
		}
		return paused{dst, sent, resume}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, err = e.Start("src", "/文件.txt", "dst", "/"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"download", "upload"} {
		select {
		case got := <-sent:
			if got != want {
				t.Fatal(got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing phase", want)
		}
		tasks, err := e.Tasks()
		if err != nil || len(tasks) != 1 {
			t.Fatal(tasks, err)
		}
		a := tasks[0]
		if a.Progress == nil || *a.Progress != (Progress{want, 2, 5}) || a.Bytes != 0 || a.Done != 0 {
			t.Fatal(a)
		}
		resume <- struct{}{}
	}
	if job := waitTask(t, e, "done"); job.Progress != nil || job.Bytes != 5 || job.Done != 1 {
		t.Fatal(job)
	}
}

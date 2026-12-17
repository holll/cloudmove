package transfer

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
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
func TestTotalBytesBackfill(t *testing.T) {
	src, dst := pair()
	dir := t.TempDir()
	e := openPair(t, dir, src, dst)
	id, err := e.Start("src", "/", "dst", "/")
	if err != nil {
		t.Fatal(err)
	}
	if job := waitTask(t, e, "done"); job.TotalBytes == nil || *job.TotalBytes != 5 {
		t.Fatal(job)
	}
	if _, err = e.db.Exec(`UPDATE tasks SET total_bytes=NULL WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if err = e.Close(); err != nil {
		t.Fatal(err)
	}
	e = openPair(t, dir, src, dst)
	tasks, err := e.Tasks()
	if err != nil || len(tasks) != 1 || tasks[0].TotalBytes == nil || *tasks[0].TotalBytes != 5 {
		t.Fatalf("backfilled task: %+v, %v", tasks, err)
	}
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
	if job.ID != id || job.Total != 2 || job.Done != 2 || job.Bytes != 6 || job.TotalBytes == nil || *job.TotalBytes != 6 || dst.uploads != 2 {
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
	if (spacePolicy{stat: diskUsage}).check(t.TempDir(), 1<<62, false, false) == nil {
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
		if a.Progress == nil || a.Progress.Phase != want || a.Progress.Bytes != 2 || a.Progress.Size != 5 || a.Progress.Speed < 0 || a.Bytes != 0 || a.Done != 0 {
			t.Fatal(a)
		}
		resume <- struct{}{}
	}
	if job := waitTask(t, e, "done"); job.Progress != nil || job.Bytes != 5 || job.Done != 1 {
		t.Fatal(job)
	}
}

func TestCapacityFailureIsPermanent(t *testing.T) {
	src, dst := pair()
	e, err := New(t.TempDir(), func(name string) (drive.Driver, error) {
		if name == "src" {
			return src, nil
		}
		return dst, nil
	}, func(e *Engine) {
		e.space = spacePolicy{100, 200, 10 * time.Millisecond, func(string) (uint64, uint64, error) { return 4, 4, nil }}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	startJob(t, e, "/文件.txt")
	job := waitTask(t, e, "failed")
	if !strings.Contains(job.Error, "超过缓存盘总容量") || src.downloads != 0 {
		t.Fatalf("job %+v downloads %d", job, src.downloads)
	}
}

func TestSpaceSkipLargeCacheFileAndResume(t *testing.T) {
	src, dst := pair()
	large := bytes.Repeat([]byte("L"), 500)
	src.files = map[string][]byte{
		"/src":             nil,
		"/src/a-large.bin": large,
		"/src/b-small.txt": []byte("small"),
	}
	removable := &removableSource{fake: src, sideEffect: true}
	var free atomic.Uint64
	free.Store(150) // Above the 100 byte reserve, but 500+100 does not fit.
	e, err := New(t.TempDir(), func(name string) (drive.Driver, error) {
		if name == "src" {
			return removable, nil
		}
		return dst, nil
	}, func(e *Engine) {
		e.space = spacePolicy{100, 200, 10 * time.Millisecond, func(string) (uint64, uint64, error) { return free.Load(), 1 << 40, nil }}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	id, err := e.Enqueue("src", "/src", "dst", "/out", true)
	if err != nil {
		t.Fatal(err)
	}
	job := statusOf(t, e, id, "failed")
	if job.ID != id || job.Total != 2 || job.Done != 1 || job.Bytes != 5 || job.Attempts != 0 {
		t.Fatalf("job = %+v", job)
	}
	for _, want := range []string{"1 个文件失败（已跳过）", "a-large.bin", "当前缓存空间放不下该文件，已跳过"} {
		if !strings.Contains(job.Error, want) {
			t.Fatalf("job error missing %q: %q", want, job.Error)
		}
	}
	if src.downloads != 1 || dst.uploads != 1 || removable.calls.Load() != 1 {
		t.Fatalf("first run downloads=%d uploads=%d removals=%d", src.downloads, dst.uploads, removable.calls.Load())
	}
	if _, ok := dst.files["/out/a-large.bin"]; ok {
		t.Fatal("skipped file unexpectedly exists at destination")
	}
	if string(dst.files["/out/b-small.txt"]) != "small" {
		t.Fatalf("later file not copied: %v", dst.files)
	}
	if _, ok := src.files["/src/a-large.bin"]; !ok {
		t.Fatal("skipped source was removed")
	}
	if _, ok := src.files["/src/b-small.txt"]; ok {
		t.Fatal("completed source was not removed")
	}
	var done int
	var stored string
	if err = e.db.QueryRow(`SELECT done,error FROM files WHERE task=? AND rel='a-large.bin'`, id).Scan(&done, &stored); err != nil {
		t.Fatal(err)
	}
	if done != 0 || !strings.Contains(stored, "当前缓存空间放不下该文件，已跳过") {
		t.Fatalf("skipped file state done=%d error=%q", done, stored)
	}
	if err = e.db.QueryRow(`SELECT done,error FROM files WHERE task=? AND rel='b-small.txt'`, id).Scan(&done, &stored); err != nil || done != 1 || stored != "" {
		t.Fatalf("completed file state done=%d error=%q err=%v", done, stored, err)
	}
	if paths, err := filepath.Glob(filepath.Join(e.cache, fmt.Sprint(id), "*", "a-large.bin")); err != nil || len(paths) != 0 {
		t.Fatalf("skipped file left cache: %v, %v", paths, err)
	}
	if paths, err := filepath.Glob(filepath.Join(e.cache, fmt.Sprint(id), "*", ".download.part")); err != nil || len(paths) != 0 {
		t.Fatalf("skipped file left partial cache: %v, %v", paths, err)
	}

	free.Store(600) // 500 + 100 reserve fits exactly.
	if err = e.Resume(id); err != nil {
		t.Fatal(err)
	}
	job = statusOf(t, e, id, "done")
	if job.ID != id || job.Total != 2 || job.Done != 2 || job.Bytes != 505 {
		t.Fatalf("resumed job = %+v", job)
	}
	if !bytes.Equal(dst.files["/out/a-large.bin"], large) {
		t.Fatal("large file not uploaded after freeing cache")
	}
	if _, ok := src.files["/src/a-large.bin"]; ok {
		t.Fatal("verified source was not removed after resume")
	}
	if src.downloads != 2 || dst.uploads != 2 || removable.calls.Load() != 2 {
		t.Fatalf("resume downloads=%d uploads=%d removals=%d", src.downloads, dst.uploads, removable.calls.Load())
	}
	for _, rel := range []string{"a-large.bin", "b-small.txt"} {
		if err = e.db.QueryRow(`SELECT done,error FROM files WHERE task=? AND rel=?`, id, rel).Scan(&done, &stored); err != nil || done != 1 || stored != "" {
			t.Fatalf("resumed file %q state done=%d error=%q err=%v", rel, done, stored, err)
		}
	}
}

type resumableFake struct {
	*fake
	calls     int
	failFirst bool
	corrupt   bool
}

func (r *resumableFake) CanResumeDownload() bool { return true }
func (r *resumableFake) DownloadResume(ctx context.Context, remote, local string) error {
	r.calls++
	data := r.files[remote]
	if r.corrupt {
		data = []byte("HELLO")
	}
	if r.failFirst && r.calls == 1 {
		if err := os.WriteFile(local, data[:len(data)/2], 0600); err != nil {
			return err
		}
		return drive.ErrTemporary
	}
	var prefix []byte
	if b, err := os.ReadFile(local); err == nil {
		prefix = b
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !bytes.HasPrefix(data, prefix) {
		return errors.New("resume prefix does not match")
	}
	f, err := os.OpenFile(local, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(data[len(prefix):])
	return err
}

func stageEngine(t *testing.T, src drive.Driver) *Engine {
	t.Helper()
	e, err := New(t.TempDir(), func(string) (drive.Driver, error) { return src, nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

func TestStageResumesPartialAfterDownloadFailure(t *testing.T) {
	src := &resumableFake{fake: &fake{files: map[string][]byte{"/": nil, "/data": []byte("hello world")}}, failFirst: true}
	e := stageEngine(t, src)
	f, err := src.Stat(t.Context(), "/data")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "cache", "1", "src")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(dir, "file")
	tmp := filepath.Join(dir, ".download.part")
	phase := func(string) context.Context { return t.Context() }
	if _, err := e.stage(t.Context(), src, "/data", local, f, phase); err == nil {
		t.Fatal("first download unexpectedly succeeded")
	}
	if st, err := os.Stat(tmp); err != nil || st.Size() != 5 {
		t.Fatalf("partial cache = %v, %v", st, err)
	}
	if _, err := os.Lstat(local); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published local before completion: %v", err)
	}
	if src.calls != 1 {
		t.Fatalf("resume calls = %d", src.calls)
	}
	sums, err := e.stage(t.Context(), src, "/data", local, f, phase)
	if err != nil {
		t.Fatal(err)
	}
	if len(sums) == 0 || src.calls != 2 {
		t.Fatalf("sums=%v calls=%d", sums, src.calls)
	}
	if got, err := os.ReadFile(local); err != nil || string(got) != "hello world" {
		t.Fatalf("published content = %q, %v", got, err)
	}
	if _, err := os.Lstat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial cache left after publish: %v", err)
	}
}

func TestStageRemovesCorruptPartial(t *testing.T) {
	src := &resumableFake{fake: &fake{files: map[string][]byte{"/": nil, "/data": []byte("hello")}}, corrupt: true}
	e := stageEngine(t, src)
	f, err := src.Stat(t.Context(), "/data")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "cache", "1", "src")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(dir, "file")
	tmp := filepath.Join(dir, ".download.part")
	phase := func(string) context.Context { return t.Context() }
	if _, err := e.stage(t.Context(), src, "/data", local, f, phase); err == nil || !strings.Contains(err.Error(), "源摘要与下载文件不一致") {
		t.Fatalf("corrupt download error = %v", err)
	}
	if _, err := os.Lstat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt partial survived: %v", err)
	}
	if _, err := os.Lstat(local); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt file published: %v", err)
	}
}

func TestFailureLogIncludesCause(t *testing.T) {
	src, dst := pair()
	dst.mode = "fail"
	e := openPair(t, t.TempDir(), src, dst)
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	if _, err := e.Start("src", "/", "dst", "/"); err != nil {
		t.Fatal(err)
	}
	waitTask(t, e, "failed")
	out := buf.String()
	for _, want := range []string{"任务 #1 开始扫描来源", "任务 #1 扫描完成：1 个文件", "任务 #1 文件", "上传：failed", "任务 #1 失败", "/文件.txt"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log missing %q:\n%s", want, out)
		}
	}
}

type partialFailureSource struct {
	*fake
	failures map[string]error
}

func (s *partialFailureSource) Download(ctx context.Context, remote, local string) error {
	if err := s.failures[remote]; err != nil {
		return err
	}
	return s.fake.Download(ctx, remote, local)
}

func TestFileFailureContinuesRemainingFilesAndResume(t *testing.T) {
	src, dst := pair()
	src.files = map[string][]byte{"/": nil, "/a.txt": []byte("alpha"), "/b.txt": []byte("bravo")}
	bad := errors.New("坏文件")
	driver := &partialFailureSource{fake: src, failures: map[string]error{"/a.txt": bad}}
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	e, err := New(t.TempDir(), func(name string) (drive.Driver, error) {
		if name == "src" {
			return driver, nil
		}
		return dst, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	id, err := e.Start("src", "/", "dst", "/out")
	if err != nil {
		t.Fatal(err)
	}
	job := waitTask(t, e, "failed")
	if job.ID != id || job.Total != 2 || job.Done != 1 || job.Bytes != 5 || job.TotalBytes == nil || *job.TotalBytes != 10 {
		t.Fatalf("job = %+v", job)
	}
	for _, want := range []string{"1 个文件失败", "/a.txt", "坏文件"} {
		if !strings.Contains(job.Error, want) {
			t.Fatalf("job error missing %q: %q", want, job.Error)
		}
	}
	if string(dst.files["/out/b.txt"]) != "bravo" {
		t.Fatalf("later file not copied: %v", dst.files)
	}
	if _, ok := dst.files["/out/a.txt"]; ok {
		t.Fatal("failed file unexpectedly exists at destination")
	}
	if src.downloads != 1 || dst.uploads != 1 {
		t.Fatalf("first run downloads=%d uploads=%d", src.downloads, dst.uploads)
	}
	var done int
	var stored string
	if err = e.db.QueryRow(`SELECT done,error FROM files WHERE task=? AND rel='a.txt'`, id).Scan(&done, &stored); err != nil {
		t.Fatal(err)
	}
	if done != 0 || !strings.Contains(stored, "坏文件") {
		t.Fatalf("failed file state done=%d error=%q", done, stored)
	}
	if err = e.db.QueryRow(`SELECT done,error FROM files WHERE task=? AND rel='b.txt'`, id).Scan(&done, &stored); err != nil {
		t.Fatal(err)
	}
	if done != 1 || stored != "" {
		t.Fatalf("completed file state done=%d error=%q", done, stored)
	}
	out := buf.String()
	if !strings.Contains(out, "失败（已跳过，继续处理后续文件）") || !strings.Contains(out, "/a.txt") {
		t.Fatalf("missing file failure log:\n%s", out)
	}

	delete(driver.failures, "/a.txt")
	if err = e.Resume(id); err != nil {
		t.Fatal(err)
	}
	job = waitTask(t, e, "done")
	if job.Done != 2 || job.Bytes != 10 || string(dst.files["/out/a.txt"]) != "alpha" {
		t.Fatalf("resumed job = %+v, dst = %v", job, dst.files)
	}
	// b.txt was already done and must not be downloaded or uploaded again.
	if src.downloads != 2 || dst.uploads != 2 {
		t.Fatalf("resume downloads=%d uploads=%d", src.downloads, dst.uploads)
	}
}

func TestWaitingRetryDoesNotBlockQueuedTask(t *testing.T) {
	src, dst := pair()
	failing := &failingSource{fake: src, failure: func() error { return drive.ErrTemporary }}
	ok, _ := pair()
	e, err := New(t.TempDir(), func(name string) (drive.Driver, error) {
		switch name {
		case "src":
			return failing, nil
		case "ok":
			return ok, nil
		default:
			return dst, nil
		}
	}, func(e *Engine) {
		e.now = func() time.Time { return time.Unix(1000, 0) }
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	first, err := e.Start("src", "/文件.txt", "dst", "/")
	if err != nil {
		t.Fatal(err)
	}
	statusOf(t, e, first, "retry")
	second, err := e.Start("ok", "/文件.txt", "dst", "/")
	if err != nil {
		t.Fatal(err)
	}
	statusOf(t, e, second, "done")
	statusOf(t, e, first, "retry")
	if failing.calls.Load() != 1 {
		t.Fatalf("waiting retry ran unexpectedly: calls=%d", failing.calls.Load())
	}
}

type unorderedSource struct{ *fake }

func (s *unorderedSource) List(ctx context.Context, p string) ([]drive.File, error) {
	items, err := s.fake.List(ctx, p)
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
	return items, nil
}

func TestScanSortsFilesByName(t *testing.T) {
	src, dst := pair()
	src.files = map[string][]byte{
		"/": nil, "/b.txt": []byte("b"), "/a.txt": []byte("a"), "/c.txt": []byte("c"),
		"/dir": nil, "/dir/z.txt": []byte("z"), "/dir/a.txt": []byte("x"),
	}
	e, err := New(t.TempDir(), func(name string) (drive.Driver, error) {
		if name == "src" {
			return &unorderedSource{src}, nil
		}
		return dst, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	id, err := e.Start("src", "/", "dst", "/")
	if err != nil {
		t.Fatal(err)
	}
	waitTask(t, e, "done")
	rows, err := e.db.Query(`SELECT rel FROM files WHERE task=? ORDER BY id`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var rels []string
	for rows.Next() {
		var rel string
		if err = rows.Scan(&rel); err != nil {
			t.Fatal(err)
		}
		rels = append(rels, rel)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(rels, "|")
	want := "|a.txt|b.txt|c.txt|dir|dir/a.txt|dir/z.txt"
	if got != want {
		t.Fatalf("download order = %q, want %q", got, want)
	}
}

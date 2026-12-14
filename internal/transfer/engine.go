// Package transfer copies complete files through a private local cache. It never removes source files.
package transfer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/holll/cloudmove/internal/drive"
	_ "modernc.org/sqlite"
)

type Task struct {
	Progress *Progress `json:"progress,omitempty"`
	ID       int64     `json:"id"`
	Src      string    `json:"src"`
	SrcPath  string    `json:"srcPath"`
	Dst      string    `json:"dst"`
	DstDir   string    `json:"dstDir"`
	Status   string    `json:"status"`
	Current  string    `json:"current"`
	Error    string    `json:"error"`
	Done     int       `json:"done"`
	Total    int       `json:"total"`
	Bytes    int64     `json:"bytes"`
}

type Engine struct {
	live   live
	db     *sql.DB
	cache  string
	lookup func(string) (drive.Driver, error)
	mu     sync.Mutex
	active context.CancelFunc
	closed bool
	wg     sync.WaitGroup
}

// Keep one connection in exclusive mode: a second process must not mark the
// live process's job interrupted and start uploading the same files.
const schema = `PRAGMA locking_mode=EXCLUSIVE;
CREATE TABLE IF NOT EXISTS tasks (
 id INTEGER PRIMARY KEY,src TEXT,src_path TEXT,dst TEXT,dst_dir TEXT,
 status TEXT,current TEXT DEFAULT '',error TEXT DEFAULT '',planned INTEGER DEFAULT 0,
 done INTEGER DEFAULT 0,total INTEGER DEFAULT 0,bytes INTEGER DEFAULT 0);
CREATE TABLE IF NOT EXISTS files (
 id INTEGER PRIMARY KEY,task INTEGER NOT NULL,rel TEXT NOT NULL,metadata BLOB NOT NULL,
 done INTEGER DEFAULT 0,UNIQUE(task,rel));
CREATE INDEX IF NOT EXISTS files_next ON files(task,done,id);
UPDATE tasks SET status='interrupted' WHERE status IN ('running','scanning');`

func New(dir string, lookup func(string) (drive.Driver, error)) (*Engine, error) {
	if lookup == nil || dir == "" {
		return nil, errors.New("缺少数据目录或驱动")
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	cache := filepath.Join(root, "cache")
	if err = privateDir(cache); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", filepath.Join(root, "transfer.db"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &Engine{db: db, cache: cache, lookup: lookup}, nil
}

func privateDir(p string) error {
	if err := os.MkdirAll(p, 0700); err != nil {
		return err
	}
	fi, err := os.Lstat(p)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return errors.New("缓存目录不安全")
	}
	return nil
}

func validName(s string) bool {
	return utf8.ValidString(s) && filepath.IsLocal(s) && s != "." && s != ".." && !strings.ContainsAny(s, "/\\:\x00")
}
func validPath(p string) bool {
	if p == "/" {
		return true
	}
	if !path.IsAbs(p) || path.Clean(p) != p {
		return false
	}
	for _, s := range strings.Split(p[1:], "/") {
		if !validName(s) {
			return false
		}
	}
	return true
}

func (e *Engine) Start(src, srcPath, dst, dstDir string) (int64, error) {
	if strings.TrimSpace(src) == "" || strings.TrimSpace(dst) == "" || !validPath(srcPath) || !validPath(dstDir) {
		return 0, errors.New("请选择账号并填写有效绝对路径")
	}
	if src == dst && (srcPath == "/" || dstDir == "/" || dstDir == srcPath || strings.HasPrefix(dstDir, srcPath+"/") || strings.HasPrefix(srcPath, dstDir+"/")) {
		return 0, errors.New("同一账号的源路径和目标目录不能重叠")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.active != nil {
		return 0, errors.New("迁移引擎已关闭或有任务执行中")
	}
	res, err := e.db.Exec(`INSERT INTO tasks(src,src_path,dst,dst_dir,status) VALUES(?,?,?,?,'scanning')`, src, srcPath, dst, dstDir)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	e.launch(Task{ID: id, Src: src, SrcPath: srcPath, Dst: dst, DstDir: dstDir, Status: "scanning"})
	return id, nil
}

func (e *Engine) Resume(id int64) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.active != nil {
		return errors.New("迁移引擎已关闭或有任务执行中")
	}
	t := Task{ID: id}
	err := e.db.QueryRow(`UPDATE tasks SET status=CASE planned WHEN 1 THEN 'running' ELSE 'scanning' END,error='' WHERE id=? AND status IN ('failed','interrupted') RETURNING src,src_path,dst,dst_dir,status`, id).Scan(&t.Src, &t.SrcPath, &t.Dst, &t.DstDir, &t.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("找不到可恢复的任务")
	}
	if err != nil {
		return err
	}
	e.launch(t)
	return nil
}

// launch runs under mu; no new jobs can be registered after Close starts.
func (e *Engine) launch(t Task) {
	ctx, cancel := context.WithCancel(context.Background())
	e.active = cancel
	e.wg.Go(func() {
		defer cancel()
		err := e.run(ctx, t)
		e.live.clear()
		status, message := "done", ""
		if err != nil {
			status, message = "failed", err.Error()
			if ctx.Err() != nil {
				status, message = "interrupted", ""
			}
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		_, _ = e.db.Exec(`UPDATE tasks SET status=?,error=?,current=CASE WHEN ?='done' THEN '' ELSE current END WHERE id=?`, status, message, status, t.ID)
		e.active = nil
	})
}

func (e *Engine) Tasks() ([]Task, error) {
	rows, err := e.db.Query(`SELECT id,src,src_path,dst,dst_dir,status,current,error,done,total,bytes FROM tasks ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.Src, &t.SrcPath, &t.Dst, &t.DstDir, &t.Status, &t.Current, &t.Error, &t.Done, &t.Total, &t.Bytes); err != nil {
			return nil, err
		}
		e.live.attach(&t)
		out = append(out, t)
	}
	return out, rows.Err()
}
func (e *Engine) Close() error {
	e.mu.Lock()
	e.closed = true
	if e.active != nil {
		e.active()
	}
	e.mu.Unlock()
	e.wg.Wait()
	return e.db.Close()
}

func (e *Engine) run(ctx context.Context, t Task) error {
	src, err := e.lookup(t.Src)
	if err != nil {
		return fmt.Errorf("源账号：%w", err)
	}
	dst, err := e.lookup(t.Dst)
	if err != nil {
		return fmt.Errorf("目标账号：%w", err)
	}
	if t.Status == "scanning" {
		if err = e.scan(ctx, src, t); err != nil {
			return fmt.Errorf("扫描：%w", err)
		}
	}
	return e.copyFiles(ctx, src, dst, t)
}

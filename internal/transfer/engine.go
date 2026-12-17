// Package transfer copies complete files through a private local cache.
package transfer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/holll/cloudmove/internal/drive"
	_ "modernc.org/sqlite"
)

type Task struct {
	DeleteSource bool      `json:"deleteSource"`
	Attempts     int       `json:"attempts"`
	RetryAt      int64     `json:"retryAt"`
	Progress     *Progress `json:"progress,omitempty"`
	ID           int64     `json:"id"`
	Src          string    `json:"src"`
	SrcPath      string    `json:"srcPath"`
	Dst          string    `json:"dst"`
	DstDir       string    `json:"dstDir"`
	Status       string    `json:"status"`
	Current      string    `json:"current"`
	Error        string    `json:"error"`
	Done         int       `json:"done"`
	Total        int       `json:"total"`
	Bytes        int64     `json:"bytes"`
	TotalBytes   *int64    `json:"totalBytes,omitempty"`
}

type Engine struct {
	live    live
	changes changes
	db      *sql.DB
	cache   string
	lookup  func(string) (drive.Driver, error)
	mu      sync.Mutex
	active  context.CancelFunc
	wake    chan struct{}
	worker  bool
	fault   error
	notify  func(string)
	space   spacePolicy
	now     func() time.Time
	closed  bool
	wg      sync.WaitGroup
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
CREATE TABLE IF NOT EXISTS queue (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), last_id INTEGER NOT NULL, blocked INTEGER DEFAULT 0);
INSERT OR IGNORE INTO queue(singleton,last_id) SELECT 1,coalesce(max(id),0) FROM tasks;`

// Upgrade v0.1 without automatically running old interrupted transfers. DDL
// and version advance are one transaction, even on power loss.
func migrate(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err = tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		_, err = tx.Exec(`ALTER TABLE tasks ADD COLUMN delete_source INTEGER NOT NULL DEFAULT 0;
 ALTER TABLE tasks ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0;
 ALTER TABLE tasks ADD COLUMN retry_at INTEGER NOT NULL DEFAULT 0;
 ALTER TABLE tasks ADD COLUMN disk_need INTEGER NOT NULL DEFAULT 0;
 ALTER TABLE tasks ADD COLUMN disk_dest INTEGER NOT NULL DEFAULT 0;
 ALTER TABLE files ADD COLUMN removing INTEGER NOT NULL DEFAULT 0;
 UPDATE tasks SET status='interrupted' WHERE status IN ('running','scanning');
 PRAGMA user_version=1;`)
	case 1:
		_, err = tx.Exec(`UPDATE tasks SET status=CASE status WHEN 'pausing' THEN 'paused' WHEN 'canceling' THEN 'canceled' ELSE 'queued' END WHERE status IN ('scanning','running','pausing','canceling')`)
	case 2, 3:
	default:
		return errors.New("任务数据库版本过高，请升级 CloudMove")
	}
	if err != nil {
		return err
	}
	if version < 2 {
		// A planned task's completed file sizes are durable, so pre-v0.3
		// databases can recover the total without touching the network.
		_, err = tx.Exec(`ALTER TABLE tasks ADD COLUMN total_bytes INTEGER; PRAGMA user_version=2;`)
		if err != nil {
			return err
		}
	}
	if version < 3 {
		// A failed file records its reason and keeps done=0 so Resume retries
		// just that file without touching files that already completed.
		_, err = tx.Exec(`ALTER TABLE files ADD COLUMN error TEXT NOT NULL DEFAULT ''; PRAGMA user_version=3;`)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func New(dir string, lookup func(string) (drive.Driver, error), options ...Option) (*Engine, error) {
	if lookup == nil || dir == "" {
		return nil, errors.New("缺少数据目录或驱动")
	}
	policy, err := readPolicy()
	if err != nil {
		return nil, err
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
	if err = migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	if err = backfillTotalBytes(db); err != nil {
		db.Close()
		return nil, err
	}
	e := &Engine{db: db, cache: cache, lookup: lookup, space: policy, now: time.Now, wake: make(chan struct{}, 1)}
	e.live.now = func() time.Time { return e.now() }
	for _, option := range options {
		option(e)
	}
	e.mu.Lock()
	e.signal()
	e.mu.Unlock()
	return e, nil
}

// backfillTotalBytes fills total_bytes for tasks planned before the column
// existed. Only completed task histories are left behind; queued tasks scan
// again and get their total from the live file list.
func backfillTotalBytes(db *sql.DB) error {
	rows, err := db.Query(`SELECT id FROM tasks WHERE planned=1 AND total_bytes IS NULL`)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(ids) == 0 {
		return nil
	}
	totals := make(map[int64]int64, len(ids))
	for _, id := range ids {
		totals[id] = 0
	}
	rows, err = db.Query(`SELECT f.task, f.metadata FROM files f JOIN tasks t ON t.id=f.task WHERE t.planned=1 AND t.total_bytes IS NULL`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var task int64
		var raw []byte
		if err = rows.Scan(&task, &raw); err != nil {
			rows.Close()
			return err
		}
		if _, ok := totals[task]; !ok {
			continue
		}
		var it item
		if err = json.Unmarshal(raw, &it); err != nil {
			rows.Close()
			return fmt.Errorf("回填任务总字节：%w", err)
		}
		if !it.File.Dir {
			totals[task] += it.File.Size
		}
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, id := range ids {
		if _, err = db.Exec(`UPDATE tasks SET total_bytes=? WHERE id=? AND total_bytes IS NULL`, totals[id], id); err != nil {
			return err
		}
	}
	return nil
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

func (e *Engine) Tasks() ([]Task, error) {
	return e.tasks(context.Background(), e.db)
}

// QueueState reads the task list and queue gate from one durable DB snapshot.
func (e *Engine) QueueState(ctx context.Context) ([]Task, bool, error) {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	var blocked bool
	if err = tx.QueryRowContext(ctx, `SELECT blocked FROM queue`).Scan(&blocked); err != nil {
		return nil, false, err
	}
	tasks, err := e.tasks(ctx, tx)
	return tasks, blocked, err
}

func (e *Engine) tasks(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) ([]Task, error) {
	rows, err := q.QueryContext(ctx, `SELECT id,src,src_path,dst,dst_dir,status,current,error,done,total,bytes,delete_source,attempts,retry_at,total_bytes FROM tasks ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		var t Task
		var totalBytes sql.NullInt64
		if err := rows.Scan(&t.ID, &t.Src, &t.SrcPath, &t.Dst, &t.DstDir, &t.Status, &t.Current, &t.Error, &t.Done, &t.Total, &t.Bytes, &t.DeleteSource, &t.Attempts, &t.RetryAt, &totalBytes); err != nil {
			return nil, err
		}
		if totalBytes.Valid {
			v := totalBytes.Int64
			t.TotalBytes = &v
		}
		e.live.attach(&t)
		out = append(out, t)
	}
	return out, rows.Err()
}
func (e *Engine) Close() error {
	e.mu.Lock()
	e.closed = true
	select {
	case e.wake <- struct{}{}:
	default:
	}
	if e.active != nil {
		e.active()
	}
	e.mu.Unlock()
	e.wg.Wait()
	return errors.Join(e.fault, e.db.Close())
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
	if t.DeleteSource && (t.Src == t.Dst || t.SrcPath == "/" || !CanRemove(src)) {
		return drive.ErrRemoveUnsupported
	}
	if t.Status == "scanning" {
		if err = e.scan(ctx, src, t); err != nil {
			return fmt.Errorf("扫描：%w", err)
		}
	}
	return e.copyFiles(ctx, src, dst, t)
}

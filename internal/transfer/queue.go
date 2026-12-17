package transfer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/holll/cloudmove/internal/drive"
)

type Option func(*Engine)

// WithNotify expects a nonblocking sink. Never forward paths, URLs, account
// names or provider error strings outside the authenticated management API.
func WithNotify(send func(string)) Option { return func(e *Engine) { e.notify = send } }
func (e *Engine) event(id int64, status string) {
	if e.notify == nil {
		return
	}
	label := map[string]string{"failed": "迁移失败，请检查任务详情", "done": "迁移完成", "canceled": "任务已取消", "auth": "认证异常，队列已暂停", "disk": "磁盘空间不足，等待恢复"}[status]
	if label != "" {
		e.notify(fmt.Sprintf("CloudMove #%d · %s", id, label))
	}
}
func CanRemove(d drive.Driver) bool { r, ok := d.(drive.Remover); return ok && r.CanRemoveSource() }
func (e *Engine) Start(src, srcPath, dst, dstDir string) (int64, error) {
	return e.Enqueue(src, srcPath, dst, dstDir, false)
}
func (e *Engine) Enqueue(src, srcPath, dst, dstDir string, remove bool) (int64, error) {
	if strings.TrimSpace(src) == "" || strings.TrimSpace(dst) == "" || src == dst || !validPath(srcPath) || !validPath(dstDir) {
		return 0, errors.New("请选择不同账号并填写有效绝对路径")
	}
	if remove {
		if srcPath == "/" {
			return 0, errors.New("不能对整个网盘启用源文件清理")
		}
		d, err := e.lookup(src)
		if err != nil {
			return 0, err
		}
		if !CanRemove(d) {
			return 0, drive.ErrRemoveUnsupported
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.available(); err != nil {
		return 0, err
	}
	// Never reuse deleted rowids: stale tabs and old caches must not target a new job.
	tx, err := e.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var id int64
	if err = tx.QueryRow(`UPDATE queue SET last_id=last_id+1 RETURNING last_id`).Scan(&id); err != nil {
		return 0, err
	}
	if _, err = tx.Exec(`INSERT INTO tasks(id,src,src_path,dst,dst_dir,delete_source,status) VALUES(?,?,?,?,?,?,'queued')`, id, src, srcPath, dst, dstDir, remove); err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	mode := "复制"
	if remove {
		mode = "复制并清理源"
	}
	log.Printf("任务 #%d 已加入队列（%s）：%s %q → %s %q", id, mode, src, srcPath, dst, dstDir)
	e.changes.notify()
	e.signal()
	return id, nil
}
func (e *Engine) available() error {
	if e.closed || e.fault != nil {
		return errors.New("调度器已停止，请检查数据目录并重启服务")
	}
	return nil
}
func (e *Engine) AuthPaused() (bool, error) {
	var blocked bool
	err := e.db.QueryRow(`SELECT blocked FROM queue`).Scan(&blocked)
	return blocked, err
}
func (e *Engine) Unblock() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.available(); err != nil {
		return err
	}
	tx, err := e.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE queue SET blocked=0; UPDATE tasks SET status='queued',error='' WHERE status='auth'`); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	log.Print("队列已恢复：认证暂停已解除")
	e.changes.notify()
	e.signal()
	return nil
}
func (e *Engine) Resume(id int64) error { return e.Control(id, "resume") }
func (e *Engine) Control(id int64, action string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.available(); err != nil {
		return err
	}
	var status string
	if id <= 0 || e.db.QueryRow(`SELECT status FROM tasks WHERE id=?`, id).Scan(&status) != nil {
		return errors.New("找不到任务")
	}
	active := status == "scanning" || status == "running"
	var next string
	switch action {
	case "delete":
		switch status {
		case "done", "failed", "interrupted", "canceled":
			return e.deleteRecord(id)
		}
	case "resume":
		switch status {
		case "paused", "failed", "interrupted", "retry":
			next = "queued"
		}
	case "pause":
		switch status {
		case "queued", "disk", "retry":
			next = "paused"
		case "scanning", "running":
			next = "pausing"
		}
	case "cancel":
		switch status {
		case "queued", "disk", "retry", "paused", "auth", "failed", "interrupted":
			next = "canceled"
		case "scanning", "running":
			next = "canceling"
		}
	}
	if next == "" {
		return errors.New("当前任务状态不允许此操作，请刷新后再试")
	}
	// Scanning may switch to running concurrently; both accept the same controls.
	if _, err := e.db.Exec(`UPDATE tasks SET status=?,retry_at=0,error='',attempts=CASE WHEN ?='queued' THEN 0 ELSE attempts END WHERE id=?`, next, next, id); err != nil {
		return err
	}
	switch action {
	case "pause":
		log.Printf("任务 #%d 请求暂停：%s → %s", id, status, next)
	case "resume":
		log.Printf("任务 #%d 请求继续：%s → %s", id, status, next)
	case "cancel":
		log.Printf("任务 #%d 请求取消：%s → %s", id, status, next)
	}
	e.changes.notify()
	if active {
		e.active()
	}
	e.event(id, next)
	e.signal()
	return nil
}
func (e *Engine) deleteRecord(id int64) error {
	// The only removable directory is a positive decimal task ID under cache.
	root, err := os.OpenRoot(e.cache)
	if err != nil {
		return err
	}
	defer root.Close()
	if err = root.RemoveAll(strconv.FormatInt(id, 10)); err != nil {
		return errors.New("无法清理该任务的缓存，已保留记录")
	}
	tx, err := e.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`DELETE FROM files WHERE task=?`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`DELETE FROM tasks WHERE id=?`, id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	log.Printf("任务 #%d 已删除记录和缓存", id)
	e.changes.notify()
	return nil
}

// signal is called with mu held. There is one worker and at most one timer;
// a buffered wake prevents missing a control between selection and waiting.
func (e *Engine) signal() {
	if e.worker {
		select {
		case e.wake <- struct{}{}:
		default:
		}
		return
	}
	e.worker = true
	e.wg.Go(e.loop)
}
func (e *Engine) loop() {
	e.mu.Lock()
	defer func() {
		e.worker = false
		if e.fault != nil {
			log.Printf("任务状态写入或读取失败，已停止调度：%v", e.fault)
		}
		e.mu.Unlock()
	}()
	for !e.closed {
		t, delay, err := e.next()
		if err != nil {
			e.fault = err
			return
		}
		if delay > 0 {
			e.mu.Unlock()
			timer := time.NewTimer(delay)
			select {
			case <-timer.C:
			case <-e.wake:
			}
			timer.Stop()
			e.mu.Lock()
			continue
		}
		if t.ID == 0 {
			return
		}
		if t.Status == "scanning" {
			log.Printf("任务 #%d 开始扫描来源：%s %q", t.ID, t.Src, t.SrcPath)
		} else {
			log.Printf("任务 #%d 开始执行：%s %q → %s %q", t.ID, t.Src, t.SrcPath, t.Dst, t.DstDir)
		}
		ctx, cancel := context.WithCancel(context.Background())
		e.active = cancel
		e.mu.Unlock()
		err = e.run(ctx, t)
		cancel()
		e.live.clear()
		e.mu.Lock()
		e.active = nil
		if err = e.finish(t, err); err != nil {
			e.fault = err
			return
		}
	}
}
func (e *Engine) next() (Task, time.Duration, error) {
	type candidate struct {
		t    Task
		need int64
		dest bool
	}
	rows, err := e.db.Query(`SELECT id,src,src_path,dst,dst_dir,status,delete_source,retry_at,disk_need,disk_dest FROM tasks
 WHERE status IN ('queued','disk','retry') AND (SELECT blocked FROM queue)=0 ORDER BY id`)
	if err != nil {
		return Task{}, 0, err
	}
	var chosen *candidate
	var wait time.Duration
	waiting := false
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.t.ID, &c.t.Src, &c.t.SrcPath, &c.t.Dst, &c.t.DstDir, &c.t.Status, &c.t.DeleteSource, &c.t.RetryAt, &c.need, &c.dest); err != nil {
			rows.Close()
			return Task{}, 0, err
		}
		if c.t.Status == "retry" {
			if delay := time.Unix(c.t.RetryAt, 0).Sub(e.now()); delay > 0 {
				if !waiting || delay < wait {
					wait, waiting = delay, true
				}
				// A retry waiting for backoff must not stall tasks behind it.
				continue
			}
		}
		if c.t.Status == "disk" {
			dir := e.cache
			if c.dest {
				d, _ := e.lookup(c.t.Dst)
				dir = localRoot(d)
			}
			if dir != "" && errors.Is(e.space.check(dir, c.need, true, c.dest), errSpace) {
				rows.Close()
				return c.t, e.space.poll, nil
			}
		}
		chosen = &c
		break
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return Task{}, 0, err
	}
	if err = rows.Close(); err != nil {
		return Task{}, 0, err
	}
	if chosen == nil {
		if waiting {
			return Task{}, wait, nil
		}
		return Task{}, 0, nil
	}
	t := chosen.t
	err = e.db.QueryRow(`UPDATE tasks SET status=CASE planned WHEN 1 THEN 'running' ELSE 'scanning' END,error='',retry_at=0 WHERE id=? RETURNING status`, t.ID).Scan(&t.Status)
	if err == nil {
		e.changes.notify()
	}
	return t, 0, err
}
func (e *Engine) finish(t Task, runErr error) error {
	tx, err := e.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var prior, current string
	var attempts, done, total int
	var bytes int64
	if err = tx.QueryRow(`SELECT status,attempts,current,done,total,bytes FROM tasks WHERE id=?`, t.ID).Scan(&prior, &attempts, &current, &done, &total, &bytes); err != nil {
		return err
	}
	status, message := "done", ""
	var retryAt, need int64
	var dest bool
	var space *spaceError
	auth := errors.Is(runErr, drive.ErrAuth)
	if auth {
		if _, err = tx.Exec(`UPDATE queue SET blocked=1`); err != nil {
			return err
		}
	}
	switch {
	case prior == "pausing":
		status = "paused"
	case prior == "canceling":
		status = "canceled"
	case runErr == nil:
	case auth:
		status, message = "auth", "认证失效或需要验证，处理账号后请手动恢复队列"
	case e.closed:
		status = "queued"
	case errors.As(runErr, &space):
		status, message, need, dest = "disk", space.Error(), space.need, space.dest
	case attempts < 3 && (errors.Is(runErr, drive.ErrTemporary) || errors.Is(runErr, context.DeadlineExceeded)):
		retryAt = e.now().Unix() + (5 << attempts)
		attempts++
		status, message = "retry", "网络或服务暂时异常，等待重试"
	default:
		status, message = "failed", runErr.Error()
	}
	if _, err = tx.Exec(`UPDATE tasks SET status=?,error=?,current=CASE WHEN ?='done' THEN '' ELSE current END,attempts=?,retry_at=?,disk_need=?,disk_dest=? WHERE id=?`, status, message, status, attempts, retryAt, need, dest, t.ID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	e.changes.notify()
	e.event(t.ID, status)
	if auth && status != "auth" {
		e.event(t.ID, "auth")
	}
	where := fmt.Sprintf("%s %q → %s %q", t.Src, t.SrcPath, t.Dst, t.DstDir)
	file := ""
	if current != "" {
		file = fmt.Sprintf("，文件 %q", current)
	}
	switch status {
	case "done":
		log.Printf("任务 #%d 完成：%s（%d/%d 个文件，%d 字节）", t.ID, where, done, total, bytes)
	case "queued":
		log.Printf("任务 #%d 未完成，已重新排队：%s%s", t.ID, where, file)
	case "paused":
		log.Printf("任务 #%d 已暂停：%s%s", t.ID, where, file)
	case "canceled":
		log.Printf("任务 #%d 已取消：%s%s", t.ID, where, file)
	case "retry":
		wait := retryAt - e.now().Unix()
		if wait < 0 {
			wait = 0
		}
		log.Printf("任务 #%d 暂时失败（第 %d 次，%d 秒后重试）：%s%s：%v", t.ID, attempts, wait, where, file, runErr)
	case "auth":
		log.Printf("任务 #%d 认证失败，队列已暂停：%s%s：%v", t.ID, where, file, runErr)
	case "disk":
		log.Printf("任务 #%d 等待磁盘空间：%s%s：%v", t.ID, where, file, runErr)
	default:
		log.Printf("任务 #%d 失败：%s%s：%v", t.ID, where, file, runErr)
	}
	return nil
}

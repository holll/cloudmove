package transfer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/holll/cloudmove/internal/drive"
)

type item struct {
	Remote   string
	File     drive.File
	Verified map[string]string `json:",omitempty"`
	TargetID string            `json:",omitempty"`
}

// A partial scan has no destination side effects and is discarded on retry.
// Once planned, the file list and completed positions survive a restart.
func (e *Engine) scan(ctx context.Context, src drive.Driver, t Task) error {
	if _, err := e.db.Exec(`DELETE FROM files WHERE task=?`, t.ID); err != nil {
		return err
	}
	root, err := src.Stat(ctx, t.SrcPath)
	if err != nil {
		return err
	}
	start := ""
	if !root.Dir {
		start = path.Base(t.SrcPath)
		if !validName(start) || root.Name != start {
			return errors.New("源文件名不匹配")
		}
	}
	total := 0
	var totalBytes int64
	var walk func(string, string, drive.File, int) error
	walk = func(remote, rel string, f drive.File, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > 256 {
			return errors.New("目录嵌套过深")
		}
		raw, err := json.Marshal(item{Remote: remote, File: f})
		if err != nil {
			return err
		}
		if _, err = e.db.Exec(`INSERT INTO files(task,rel,metadata) VALUES(?,?,?)`, t.ID, rel, raw); err != nil {
			return err
		}
		if !f.Dir {
			total++
			totalBytes += f.Size
			return nil
		}
		entries, err := src.List(ctx, remote)
		if err != nil {
			return err
		}
		drive.SortByName(entries)
		seen := map[string]bool{}
		for _, child := range entries {
			if !validName(child.Name) || seen[child.Name] {
				return errors.New("源目录有非法路径或同名项")
			}
			seen[child.Name] = true
			if err = walk(path.Join(remote, child.Name), path.Join(rel, child.Name), child, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	if err = walk(t.SrcPath, start, root, 0); err != nil {
		return err
	}
	_, err = e.db.Exec(`UPDATE tasks SET status='running',total=?,total_bytes=?,planned=1 WHERE id=? AND status='scanning'`, total, totalBytes, t.ID)
	if err == nil {
		e.changes.notify()
		log.Printf("任务 #%d 扫描完成：%d 个文件，共 %d 字节", t.ID, total, totalBytes)
	}
	return err
}

func (e *Engine) copyFiles(ctx context.Context, src, dst drive.Driver, t Task) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ensureDir(ctx, dst, t.DstDir); err != nil {
		return err
	}
	if _, err := e.db.Exec(`UPDATE files SET error='' WHERE task=? AND error<>''`, t.ID); err != nil {
		return err
	}
	failed := 0
	retryable := true
	var firstErr error
	var firstRemote string
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var id int64
		var rel string
		var raw []byte
		var removing bool
		err := e.db.QueryRow(`SELECT id,rel,metadata,removing FROM files WHERE task=? AND done=0 AND error='' ORDER BY id LIMIT 1`, t.ID).Scan(&id, &rel, &raw, &removing)
		if errors.Is(err, sql.ErrNoRows) {
			if failed == 0 {
				return nil
			}
			if retryable {
				return fmt.Errorf("%d 个文件失败（已跳过），继续处理其余文件；首个失败文件 %q：%w", failed, firstRemote, firstErr)
			}
			return fmt.Errorf("%d 个文件失败（已跳过），继续处理其余文件；首个失败文件 %q：%v", failed, firstRemote, firstErr)
		}
		if err != nil {
			return err
		}
		var it item
		if err = json.Unmarshal(raw, &it); err != nil {
			return err
		}
		if !validPath(it.Remote) || rel != "" && !validPath("/"+rel) {
			return errors.New("记录路径非法")
		}
		if _, err = e.db.Exec(`UPDATE tasks SET current=? WHERE id=?`, it.Remote, t.ID); err != nil {
			return err
		}
		e.changes.notify()
		target := path.Join(t.DstDir, rel)
		var n int
		var size int64
		if it.File.Dir {
			if rel != "" {
				if err = ensureDir(ctx, dst, target); err != nil {
					return err
				}
			}
			if err = e.markDone(t.ID, id, 0, 0); err != nil {
				return err
			}
			continue
		}
		if !validName(it.File.Name) || path.Base(it.Remote) != it.File.Name || path.Base(target) != it.File.Name || (it.Remote != t.SrcPath && it.Remote != path.Join(t.SrcPath, rel)) {
			err = errors.New("清单文件路径不匹配")
		} else if t.Src == t.Dst && it.Remote == target {
			err = errors.New("源与目标相同")
		} else {
			n, size = 1, it.File.Size
			log.Printf("任务 #%d 文件 %q → %q（%d 字节）", t.ID, it.Remote, target, size)
			if removing {
				err = e.reconcile(ctx, src, dst, it, target, t.ID, id)
			} else {
				err = e.copyOne(ctx, src, dst, it, target, t.ID, id, t.DeleteSource)
			}
			e.live.clear()
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Authentication and disk-space failures affect every file, so
			// they still pause or stop the queue through finish(). Everything
			// else is isolated to this file and the loop continues.
			if errors.Is(err, drive.ErrAuth) {
				return err
			}
			var space *spaceError
			if errors.As(err, &space) {
				return err
			}
			failed++
			if firstErr == nil {
				firstErr = err
				firstRemote = it.Remote
			}
			if !(errors.Is(err, drive.ErrTemporary) || errors.Is(err, context.DeadlineExceeded)) {
				retryable = false
			}
			if _, dbErr := e.db.Exec(`UPDATE files SET error=? WHERE id=?`, err.Error(), id); dbErr != nil {
				return dbErr
			}
			log.Printf("任务 #%d 文件 %q 失败（已跳过，继续处理后续文件）：%v", t.ID, it.Remote, err)
			e.changes.notify()
			continue
		}
		if err = e.markDone(t.ID, id, n, size); err != nil {
			return err
		}
	}
}

func ensureDir(ctx context.Context, d drive.Driver, p string) error {
	f, err := d.Stat(ctx, p)
	if errors.Is(err, drive.ErrNotFound) {
		return d.Mkdir(ctx, p)
	}
	if err != nil {
		return err
	}
	if !f.Dir {
		return errors.New("目标目录位置存在同名文件")
	}
	return nil
}

func (e *Engine) markDone(task, id int64, n int, size int64) error {
	tx, err := e.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE files SET done=1,error='' WHERE id=?`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE tasks SET attempts=0,done=done+?,bytes=bytes+? WHERE id=?`, n, size, task); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	e.changes.notify()
	return nil
}

func (e *Engine) copyOne(ctx context.Context, src, dst drive.Driver, it item, target string, task, id int64, remove bool) error {
	f, err := src.Stat(ctx, it.Remote)
	if err != nil {
		return fmt.Errorf("源文件：%w", err)
	}
	// Before v0.2 local files used absolute virtual paths as IDs. Keep
	// non-destructive manifests resumable and retain any persisted digest.
	legacyPath := !remove && localRoot(src) != "" && it.File.ID == it.Remote
	if f.Dir || f.Size < 0 || f.Name != path.Base(target) || f.Size != it.File.Size || (!legacyPath && it.File.ID != "" && f.ID != it.File.ID) {
		return errors.New("源文件已变化，请重新扫描")
	}
	for alg, h := range it.File.Hashes {
		if h != "" && !strings.EqualFold(f.Hashes[alg], h) {
			return errors.New("源摘要已变化，请重新扫描")
		}
	}
	if !hasHash(f) {
		return errors.New("缺少可信源文件摘要，无法校验")
	}
	if remove && (it.File.ID == "" || f.ID == "") {
		return errors.New("源文件没有稳定标识，不能清理")
	}
	parent := filepath.Join(e.cache, strconv.FormatInt(task, 10))
	dir := filepath.Join(parent, strconv.FormatInt(id, 10))
	local := filepath.Join(dir, f.Name)
	found, err := dst.Stat(ctx, target)
	if err == nil {
		if found.Dir || found.Name != f.Name || found.Size != f.Size || !hasHash(found) {
			return errors.New("目标已存在且无法确认内容相同")
		}
		same := false
		for alg, h := range found.Hashes {
			if h != "" && f.Hashes[alg] != "" && !strings.EqualFold(f.Hashes[alg], h) {
				return errors.New("目标已存在且内容不同")
			}
			if validHash(alg, h) && strings.EqualFold(f.Hashes[alg], h) {
				same = true
			}
		}
		// If no cache remains to reconcile, a common verified digest is sufficient.
		if _, statErr := os.Lstat(local); !remove && same && errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
	} else if !errors.Is(err, drive.ErrNotFound) {
		return fmt.Errorf("检查目标：%w", err)
	}
	// Persist the strong source identity even when the original listing had no digest.
	raw, err := json.Marshal(item{Remote: it.Remote, File: f})
	if err != nil {
		return err
	}
	if _, err = e.db.Exec(`UPDATE files SET metadata=? WHERE id=?`, raw, id); err != nil {
		return err
	}
	if err = privateDir(parent); err != nil {
		return err
	}
	if err = privateDir(dir); err != nil {
		return err
	}
	phase := func(name string) context.Context { return e.live.phase(ctx, task, it.Remote, name, f.Size) }
	sums, err := e.stage(ctx, src, it.Remote, local, f, phase)
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// Check again immediately before writing. An earlier attempt may have
	// succeeded remotely even if the connection failed before its response.
	out, err := dst.Stat(ctx, target)
	if errors.Is(err, drive.ErrNotFound) {
		if err = e.space.write(phase("upload"), localRoot(dst), f.Size, true, func(c context.Context) error { return dst.Upload(c, local, path.Dir(target)) }); err != nil {
			return fmt.Errorf("上传：%w", err)
		}
		phase("verifyTarget")
		out, err = dst.Stat(ctx, target)
	}
	if err != nil {
		return fmt.Errorf("检查上传结果：%w", err)
	}
	if out.Name != f.Name || out.Dir || out.Size != f.Size || !matches(out, sums) {
		return errors.New("目标文件名、大小或摘要不匹配，已保留缓存，未覆盖目标")
	}
	if remove {
		if err = e.removeVerified(ctx, src, dst, item{Remote: it.Remote, File: f, Verified: sums, TargetID: out.ID}, target, task, id); err != nil {
			return err
		}
	}
	return clearCache(local)
}
func clearCache(local string) error {
	dir := filepath.Dir(local)
	parent := filepath.Dir(dir)
	if err := os.Remove(local); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("清理缓存：%w", err)
	}
	_ = os.Remove(dir)
	_ = os.Remove(parent)
	return nil
}

func (e *Engine) stage(ctx context.Context, src drive.Driver, remote, local string, f drive.File, phase func(string) context.Context) (map[string]string, error) {
	_, err := os.Lstat(local)
	if errors.Is(err, os.ErrNotExist) {
		dir := filepath.Dir(local)
		tmp := filepath.Join(dir, ".download.part")
		if strings.EqualFold(tmp, local) {
			tmp = filepath.Join(dir, ".other.part")
		}
		var download func(context.Context) error
		resumable := false
		if r, ok := src.(drive.ResumableDownloader); ok && r.CanResumeDownload() {
			resumable = true
			download = func(c context.Context) error { return r.DownloadResume(c, remote, tmp) }
		} else {
			if err = os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			download = func(c context.Context) error { return src.Download(c, remote, tmp) }
		}
		existing := int64(0)
		if resumable {
			if st, statErr := os.Lstat(tmp); statErr == nil {
				if !st.Mode().IsRegular() {
					return nil, errors.New("下载部分文件不是普通文件")
				}
				existing = st.Size()
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return nil, statErr
			}
		}
		if err = e.space.writeWithExisting(phase("download"), dir, f.Size, existing, false, download); err != nil {
			if !resumable {
				_ = os.Remove(tmp)
			}
			return nil, fmt.Errorf("下载：%w", err)
		}
		phase("verifySource")
		sums, err := digest(ctx, tmp, f.Size)
		if err != nil {
			if ctx.Err() == nil {
				_ = os.Remove(tmp)
			}
			return nil, err
		}
		if !matches(f, sums) {
			_ = os.Remove(tmp)
			return nil, errors.New("源摘要与下载文件不一致")
		}
		if err = os.Rename(tmp, local); err != nil {
			return nil, err
		}
		return sums, nil
	}
	if err != nil {
		return nil, err
	}
	phase("verifyCache")
	sums, err := digest(ctx, local, f.Size)
	if err != nil {
		return nil, err
	}
	if !matches(f, sums) {
		return nil, errors.New("缓存与源摘要不匹配，请核对本地缓存")
	}
	return sums, nil
}

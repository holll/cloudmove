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
	"strconv"
	"strings"

	"github.com/holll/cloudmove/internal/drive"
)

type item struct {
	Remote string
	File   drive.File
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
	var walk func(string, string, drive.File, int) error
	walk = func(remote, rel string, f drive.File, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > 256 {
			return errors.New("目录嵌套过深")
		}
		raw, err := json.Marshal(item{remote, f})
		if err != nil {
			return err
		}
		if _, err = e.db.Exec(`INSERT INTO files(task,rel,metadata) VALUES(?,?,?)`, t.ID, rel, raw); err != nil {
			return err
		}
		if !f.Dir {
			total++
			return nil
		}
		entries, err := src.List(ctx, remote)
		if err != nil {
			return err
		}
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
	_, err = e.db.Exec(`UPDATE tasks SET status='running',total=?,planned=1 WHERE id=?`, total, t.ID)
	return err
}

func (e *Engine) copyFiles(ctx context.Context, src, dst drive.Driver, t Task) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ensureDir(ctx, dst, t.DstDir); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var id int64
		var rel string
		var raw []byte
		err := e.db.QueryRow(`SELECT id,rel,metadata FROM files WHERE task=? AND done=0 ORDER BY id LIMIT 1`, t.ID).Scan(&id, &rel, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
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
		target := path.Join(t.DstDir, rel)
		var n int
		var size int64
		if it.File.Dir {
			if rel != "" {
				err = ensureDir(ctx, dst, target)
			}
		} else {
			if t.Src == t.Dst && it.Remote == target {
				return errors.New("源与目标相同")
			}
			n, size = 1, it.File.Size
			err = e.copyOne(ctx, src, dst, it, target, t.ID, id)
			e.live.clear()
		}
		if err != nil {
			return err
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
	if _, err = tx.Exec(`UPDATE files SET done=1 WHERE id=?`, id); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE tasks SET done=done+?,bytes=bytes+? WHERE id=?`, n, size, task); err != nil {
		return err
	}
	return tx.Commit()
}

func (e *Engine) copyOne(ctx context.Context, src, dst drive.Driver, it item, target string, task, id int64) error {
	f, err := src.Stat(ctx, it.Remote)
	if err != nil {
		return fmt.Errorf("源文件：%w", err)
	}
	if f.Dir || f.Size < 0 || f.Name != path.Base(target) || f.Size != it.File.Size || (it.File.ID != "" && f.ID != it.File.ID) {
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
		if _, statErr := os.Lstat(local); same && errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
	} else if !errors.Is(err, drive.ErrNotFound) {
		return fmt.Errorf("检查目标：%w", err)
	}
	// Persist the strong source identity even when the original listing had no digest.
	raw, err := json.Marshal(item{it.Remote, f})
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
	sums, err := stage(ctx, src, it.Remote, local, f, phase)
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
		if err = dst.Upload(phase("upload"), local, path.Dir(target)); err != nil {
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
	if err = os.Remove(local); err != nil {
		return fmt.Errorf("清理缓存：%w", err)
	}
	_ = os.Remove(dir)
	_ = os.Remove(parent)
	return nil
}

func stage(ctx context.Context, src drive.Driver, remote, local string, f drive.File, phase func(string) context.Context) (map[string]string, error) {
	_, err := os.Lstat(local)
	if errors.Is(err, os.ErrNotExist) {
		dir := filepath.Dir(local)
		tmp := filepath.Join(dir, ".download.part")
		if strings.EqualFold(tmp, local) {
			tmp = filepath.Join(dir, ".other.part")
		}
		if err = os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if err = checkSpace(dir, f.Size); err != nil {
			return nil, err
		}
		if err = src.Download(phase("download"), remote, tmp); err != nil {
			return nil, fmt.Errorf("下载：%w", err)
		}
		defer os.Remove(tmp)
		phase("verifySource")
		sums, err := digest(ctx, tmp, f.Size)
		if err != nil {
			return nil, err
		}
		if !matches(f, sums) {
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

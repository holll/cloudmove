package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"

	"github.com/holll/cloudmove/internal/drive"
)

// Both providers must still refer to exactly the objects that were checked.
// The three locally computed digests bridge providers using disjoint hashes.
func (it item) verifyTarget(ctx context.Context, dst drive.Driver, target string) error {
	if it.TargetID == "" || it.File.ID == "" || it.File.Dir || len(it.Verified) != 3 || !matches(it.File, it.Verified) {
		return errors.New("缺少校验证据，已停止源文件清理")
	}
	out, err := dst.Stat(ctx, target)
	if err != nil {
		return err
	}
	if out.Dir || out.ID != it.TargetID || out.Name != it.File.Name || out.Size != it.File.Size || !matches(out, it.Verified) {
		return errors.New("目标文件已变化，已停止源文件清理")
	}
	return nil
}
func (e *Engine) removeVerified(ctx context.Context, src, dst drive.Driver, it item, target string, task, id int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := it.verifyTarget(ctx, dst, target); err != nil {
		return err
	}
	f, err := src.Stat(ctx, it.Remote)
	if err != nil {
		return err
	}
	if f.Dir || f.Name != it.File.Name || f.Size != it.File.Size || f.ID != it.File.ID || !matches(f, it.Verified) {
		return drive.ErrSourceChanged
	}
	raw, err := json.Marshal(it)
	if err != nil {
		return err
	}
	// Commit intent BEFORE sending the mutation. Never automatically replay it,
	// even if a connection drops between the provider commit and its response.
	if err = ctx.Err(); err != nil {
		return err
	}
	res, err := e.db.Exec(`UPDATE files SET removing=1,metadata=? WHERE task=? AND id=? AND removing=0 AND done=0 AND EXISTS (SELECT 1 FROM tasks WHERE id=? AND status='running' AND delete_source=1)`, raw, task, id, task)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("任务已停止，未执行源文件清理")
	}
	if err = src.(drive.Remover).RemoveSource(ctx, it.Remote, f); err != nil {
		if errors.Is(err, drive.ErrAuth) {
			return drive.ErrAuth
		}
		return errors.New("源文件清理未确认，已保留缓存；请核实两端，继续时不会再次删除")
	}
	return nil
}
func (e *Engine) reconcile(ctx context.Context, src, dst drive.Driver, it item, target string, task, id int64) error {
	if err := it.verifyTarget(ctx, dst, target); err != nil {
		return err
	}
	_, err := src.Stat(ctx, it.Remote)
	if err == nil {
		return errors.New("源路径仍存在文件，拒绝再次删除；请手动核对后重新创建任务")
	}
	if !errors.Is(err, drive.ErrNotFound) {
		return err
	}
	return clearCache(filepath.Join(e.cache, strconv.FormatInt(task, 10), strconv.FormatInt(id, 10), it.File.Name))
}

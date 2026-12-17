package local

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"

	"github.com/holll/cloudmove/internal/drive"
)

func validEntryName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00\r\n")
}

func (d *Disk) Rename(ctx context.Context, p, newName string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p == "/" || !validEntryName(newName) {
		return errors.New("本地路径或名称无效")
	}
	old, err := relative(p)
	if err != nil {
		return err
	}
	info, err := d.root.Lstat(old)
	if err != nil {
		return err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return errors.New("不支持链接和特殊文件")
	}
	dst, err := relative(path.Join(path.Dir(p), newName))
	if err != nil {
		return err
	}
	if _, err := d.root.Lstat(dst); err == nil {
		return errors.New("同名文件或文件夹已存在")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return d.root.Rename(old, dst)
}

func (d *Disk) Delete(ctx context.Context, p string, expected drive.File) error {
	if expected.Dir {
		return errors.New("仅支持删除单个文件，不删除文件夹")
	}
	return d.RemoveSource(ctx, p, expected)
}

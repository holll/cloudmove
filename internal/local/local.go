// Package local exposes one explicitly configured directory, never the host filesystem.
package local

import (
	"context"
	"crypto/rand"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/holll/cloudmove/internal/drive"
)

type Disk struct{ root *os.Root }

func Open(dir string) (*Disk, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	return &Disk{r}, nil
}
func (d *Disk) LocalRoot() string { return d.root.Name() }
func (d *Disk) Close() error      { return d.root.Close() }
func relative(p string) (string, error) {
	if p == "/" {
		return ".", nil
	}
	s, ok := strings.CutPrefix(p, "/")
	if !ok || s == "." || !fs.ValidPath(s) || strings.ContainsAny(s, "\\:\x00") {
		return "", errors.New("无效的本地路径")
	}
	return filepath.Localize(s)
}
func metadata(root *os.Root, name, p string, i os.FileInfo) (drive.File, error) {
	v := drive.File{ID: p, Name: path.Base(p), Dir: i.IsDir(), Size: i.Size()}
	if i.Mode().IsRegular() {
		id, err := fileID(root, name, i)
		if err != nil {
			return drive.File{}, err
		}
		v.ID = id
	}
	return v, nil
}
func (d *Disk) Stat(c context.Context, p string) (drive.File, error) {
	s, err := relative(p)
	if err != nil {
		return drive.File{}, err
	}
	return stat(c, d.root, s, p)
}
func stat(c context.Context, root *os.Root, s, p string) (drive.File, error) {
	i, err := root.Lstat(s)
	if errors.Is(err, fs.ErrNotExist) {
		return drive.File{}, drive.ErrNotFound
	}
	if err != nil {
		return drive.File{}, err
	}
	v, err := metadata(root, s, p, i)
	if err != nil {
		return drive.File{}, err
	}
	if !i.IsDir() {
		if !i.Mode().IsRegular() {
			return drive.File{}, errors.New("不支持链接和特殊文件")
		}
		f, err := root.Open(s)
		if err != nil {
			return drive.File{}, err
		}
		defer f.Close()
		before, e := f.Stat()
		if e != nil || !os.SameFile(i, before) {
			return drive.File{}, drive.ErrSourceChanged
		}
		h := sha1.New()
		if _, err = io.Copy(h, reader{c, f}); err != nil {
			return drive.File{}, err
		}
		after, e := f.Stat()
		if e != nil || !after.ModTime().Equal(i.ModTime()) || after.Size() != i.Size() {
			return drive.File{}, drive.ErrSourceChanged
		}
		v.Hashes = map[string]string{"sha1": fmt.Sprintf("%x", h.Sum(nil))}
	}
	return v, nil
}
func (d *Disk) List(c context.Context, p string) ([]drive.File, error) {
	s, e := relative(p)
	if e != nil {
		return nil, e
	}
	items, e := fs.ReadDir(d.root.FS(), filepath.ToSlash(s))
	if e != nil {
		return nil, e
	}
	out := []drive.File{}
	for _, item := range items {
		if e = c.Err(); e != nil {
			return nil, e
		}
		i, e := item.Info()
		if e != nil {
			return nil, e
		}
		if !i.IsDir() && !i.Mode().IsRegular() {
			continue
		}
		v, err := metadata(d.root, filepath.Join(s, i.Name()), path.Join(p, i.Name()), i)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}
func (d *Disk) Mkdir(c context.Context, p string) error {
	s, e := relative(p)
	if e != nil {
		return e
	}
	return d.root.MkdirAll(s, 0700)
}

type reader struct {
	ctx context.Context
	f   *os.File
}

func (r reader) Read(b []byte) (int, error) {
	if e := r.ctx.Err(); e != nil {
		return 0, e
	}
	return r.f.Read(b)
}
func stream(c context.Context, src, dst *os.File) error {
	err := drive.Copy(c, dst, src)
	if err == nil {
		err = dst.Sync()
	}
	return errors.Join(err, dst.Close())
}
func (d *Disk) Download(c context.Context, p, l string) error {
	s, e := relative(p)
	if e != nil {
		return e
	}
	f, e := d.root.Open(s)
	if e != nil {
		return e
	}
	defer f.Close()
	i, e := f.Stat()
	if e != nil || !i.Mode().IsRegular() {
		return errors.New("不是普通文件")
	}
	out, e := os.OpenFile(l, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	if e = stream(c, f, out); e != nil {
		os.Remove(l)
	}
	return e
}
func (d *Disk) Upload(c context.Context, l, p string) error {
	dir, e := relative(p)
	if e != nil {
		return e
	}
	name := filepath.Base(l)
	if _, e = relative("/" + name); e != nil {
		return e
	}
	f, e := os.Open(l)
	if e != nil {
		return e
	}
	defer f.Close()
	tmp := filepath.Join(dir, ".cloudmove-"+rand.Text())
	out, e := d.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	defer d.root.Remove(tmp)
	if e = stream(c, f, out); e != nil {
		return e
	}
	return d.root.Link(tmp, filepath.Join(dir, name))
}

package local

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/holll/cloudmove/internal/drive"
)

func (*Disk) CanRemoveSource() bool { return true }

// Pin each parent separately. os.Root intentionally follows symlinks into its
// own tree, which is acceptable for confinement but not for selecting a victim.
func parentOf(root *os.Root, name string) (*os.Root, error) {
	parent, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(filepath.Dir(name), string(filepath.Separator)) {
		if part == "." {
			continue
		}
		i, e := parent.Lstat(part)
		if e != nil || !i.IsDir() {
			parent.Close()
			return nil, drive.ErrSourceChanged
		}
		next, e := parent.OpenRoot(part)
		parent.Close()
		if e != nil {
			return nil, e
		}
		j, e := next.Stat(".")
		if e != nil || !os.SameFile(i, j) {
			next.Close()
			return nil, drive.ErrSourceChanged
		}
		parent = next
	}
	return parent, nil
}

func (d *Disk) RemoveSource(ctx context.Context, p string, expected drive.File) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !drive.SameSource(p, expected, expected, "sha1") {
		return drive.ErrSourceChanged
	}
	s, err := relative(p)
	if err != nil {
		return err
	}
	root, err := parentOf(d.root, s)
	if err != nil {
		return err
	}
	defer root.Close()
	name := filepath.Base(s)
	current, err := stat(ctx, root, name, p)
	if err != nil {
		return err
	}
	if !drive.SameSource(p, expected, current, "sha1") {
		return drive.ErrSourceChanged
	}
	// Rename once into a fresh private directory. Never unlink the original
	// name: even an identical replacement at that name must be left alone.
	stage := ".cloudmove-remove-" + rand.Text()
	if err = root.Mkdir(stage, 0700); err != nil {
		return err
	}
	defer root.Remove(stage) // only the empty staging directory, never recursive
	isolated, err := root.OpenRoot(stage)
	if err != nil {
		return err
	}
	defer isolated.Close()
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = root.Rename(name, filepath.Join(stage, name)); err != nil {
		return err
	}
	// A racing rename or link swap must not cause deletion of an unexpected
	// object. Leave it isolated for inspection rather than overwriting a new file.
	moved, err := stat(ctx, isolated, name, p)
	if err == nil && drive.SameSource(p, expected, moved, "sha1") {
		if err = ctx.Err(); err == nil {
			if err = isolated.Remove(name); err == nil {
				return nil
			}
		}
	}
	return fmt.Errorf("隔离后无法安全删除，请手动检查源文件同级目录 %s", stage)
}

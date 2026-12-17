package local

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/holll/cloudmove/internal/drive"
)

func TestRenameAndDeleteLocalEntry(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "item"), []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	d, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx := t.Context()

	if err = d.Rename(ctx, "/item", "renamed"); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(root, "renamed")); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(root, "item")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old name still exists", err)
	}
	if err = os.WriteFile(filepath.Join(root, "other"), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = d.Rename(ctx, "/renamed", "other"); err == nil {
		t.Fatal("overwrote existing name")
	}
	if _, err = d.Stat(ctx, "/renamed"); err != nil {
		t.Fatal("source lost after rejected rename", err)
	}
	if err = d.Rename(ctx, "/", "x"); err == nil {
		t.Fatal("renamed root")
	}
	if err = d.Rename(ctx, "/renamed", "../escape"); err == nil {
		t.Fatal("renamed outside root")
	}
	f, err := d.Stat(ctx, "/renamed")
	if err != nil {
		t.Fatal(err)
	}
	if err = d.Delete(ctx, "/renamed", f); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(root, "renamed")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("deleted entry still exists", err)
	}

	if err = d.Mkdir(ctx, "/folder"); err != nil {
		t.Fatal(err)
	}
	if err = d.Rename(ctx, "/folder", "folder2"); err != nil {
		t.Fatal(err)
	}
	dir, err := d.Stat(ctx, "/folder2")
	if err != nil {
		t.Fatal(err)
	}
	if err = d.Delete(ctx, "/folder2", dir); err == nil {
		t.Fatal("deleted directory")
	}
}

var _ drive.Renamer = (*Disk)(nil)
var _ drive.Deleter = (*Disk)(nil)

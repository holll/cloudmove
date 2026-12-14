package local

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRootAndExclusivePublication(t *testing.T) {
	root, external := t.TempDir(), t.TempDir()
	d, e := Open(root)
	if e != nil {
		t.Fatal(e)
	}
	defer d.Close()
	src := filepath.Join(external, "item")
	if err := os.WriteFile(src, []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.Upload(t.Context(), src, "/"); err != nil {
		t.Fatal(err)
	}
	if err := d.Upload(t.Context(), src, "/"); err == nil {
		t.Fatal("overwritten")
	}
	if err := d.Download(t.Context(), "/item", src); err == nil {
		t.Fatal("overwritten")
	}
	for _, p := range []string{"/../item", "relative", "//item", "/a/./item"} {
		if _, e := d.Stat(t.Context(), p); e == nil {
			t.Fatal(p)
		}
	}
	if os.Symlink(external, filepath.Join(root, "outside")) == nil {
		if _, err := d.Stat(t.Context(), "/outside/item"); err == nil {
			t.Fatal("escaped")
		}
	}
}

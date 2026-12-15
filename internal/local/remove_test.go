package local

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/holll/cloudmove/internal/drive"
)

func TestRemoveOnlyExactLocalSource(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "sample")
	replacement := filepath.Join(dir, "new")
	if err := os.WriteFile(name, []byte("same"), 0600); err != nil {
		t.Fatal(err)
	}
	d, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	f, err := d.Stat(t.Context(), "/sample")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(replacement, []byte("same"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(replacement, name); err != nil {
		t.Fatal(err)
	}
	if err = d.RemoveSource(t.Context(), "/sample", f); !errors.Is(err, drive.ErrSourceChanged) {
		t.Fatal(err)
	}
	f, err = d.Stat(t.Context(), "/sample")
	if err != nil {
		t.Fatal(err)
	}
	if err = d.RemoveSource(t.Context(), "/sample", f); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

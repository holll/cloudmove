//go:build unix

package local

import (
	"fmt"
	"os"
	"syscall"

	"github.com/holll/cloudmove/internal/drive"
)

func fileID(_ *os.Root, _ string, i os.FileInfo) (string, error) {
	st, ok := i.Sys().(*syscall.Stat_t)
	if !ok || st.Ino == 0 {
		return "", drive.ErrSourceChanged
	}
	return fmt.Sprintf("unix:%x:%x:%x", st.Dev, st.Ino, i.ModTime().UnixNano()), nil
}

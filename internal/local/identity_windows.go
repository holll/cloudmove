package local

import (
	"fmt"
	"os"

	"github.com/holll/cloudmove/internal/drive"
	"golang.org/x/sys/windows"
)

// FileInfo.Sys omits the volume and file index on Windows. Obtain both from
// the handle pinned inside the configured root and reject path replacements.
func fileID(root *os.Root, name string, i os.FileInfo) (string, error) {
	f, err := root.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !os.SameFile(fi, i) {
		return "", drive.ErrSourceChanged
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return "", err
	}
	if info.FileIndexHigh == 0 && info.FileIndexLow == 0 {
		return "", drive.ErrSourceChanged
	}
	return fmt.Sprintf("win:%x:%08x%08x:%x", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow, i.ModTime().UnixNano()), nil
}

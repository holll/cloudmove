// Package drive defines the common path-based provider contract.
package drive

import (
	"context"
	"errors"
	"sort"
)

var (
	ErrNotFound          = errors.New("路径不存在")
	ErrAuth              = errors.New("需要重新登录或完成网盘验证")
	ErrTemporary         = errors.New("网盘网络或服务暂时不可用")
	ErrRemoveUnsupported = errors.New("此网盘不支持安全回收源文件")
	ErrSourceChanged     = errors.New("源文件身份或摘要已变化，未回收")
	ErrRenameUnsupported = errors.New("此网盘不支持重命名")
	ErrDeleteUnsupported = errors.New("此网盘不支持删除文件")
)

// Remover is optional. A caller must verify the destination before invoking
// RemoveSource with the exact source identity and digest from verification.
type Remover interface {
	CanRemoveSource() bool
	RemoveSource(context.Context, string, File) error
}

// Renamer and Deleter are optional management capabilities. Paths are absolute
// POSIX paths. Delete must verify the exact File identity; remote providers
// should move the item to their recycle bin, while a local drive deletes it.
type Renamer interface {
	Rename(context.Context, string, string) error
}
type Deleter interface {
	Delete(context.Context, string, File) error
}

// ResumableDownloader is optional. DownloadResume may find local already
// holding a prefix of remote and must append only the missing range. The
// caller still verifies the completed file against the source digest before
// publishing it. Download remains the exclusive-destination entry point.
type ResumableDownloader interface {
	CanResumeDownload() bool
	DownloadResume(ctx context.Context, remote, local string) error
}

// SortByName orders directory entries by name ascending. Providers may return
// API-native order, so download plans and browser listings normalize it here.
func SortByName(files []File) {
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
}

type File struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Dir    bool              `json:"dir"`
	Size   int64             `json:"size"`
	Hashes map[string]string `json:"hashes,omitempty"` // lower-case algorithm: sha1, gcid or md5
}

// All paths are absolute POSIX paths. List returns every page. Stat must not
// treat auth/network errors or ambiguous paths as ErrNotFound.
type Driver interface {
	Stat(context.Context, string) (File, error)
	List(context.Context, string) ([]File, error)
	Mkdir(context.Context, string) error                       // mkdir -p
	Download(ctx context.Context, remote, local string) error  // exclusive destination
	Upload(ctx context.Context, local, remoteDir string) error // basename preserved
}

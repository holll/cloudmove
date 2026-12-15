// Package drive defines the common path-based provider contract.
package drive

import (
	"context"
	"errors"
)

var (
	ErrNotFound          = errors.New("路径不存在")
	ErrAuth              = errors.New("需要重新登录或完成网盘验证")
	ErrTemporary         = errors.New("网盘网络或服务暂时不可用")
	ErrRemoveUnsupported = errors.New("此网盘不支持安全回收源文件")
	ErrSourceChanged     = errors.New("源文件身份或摘要已变化，未回收")
)

// Remover is optional. A caller must verify the destination before invoking
// RemoveSource with the exact source identity and digest from verification.
type Remover interface {
	CanRemoveSource() bool
	RemoveSource(context.Context, string, File) error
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

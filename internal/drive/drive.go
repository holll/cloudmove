// Package drive defines the common path-based provider contract. No provider deletes remote data.
package drive

import (
	"context"
	"errors"
)

var ErrNotFound = errors.New("路径不存在")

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

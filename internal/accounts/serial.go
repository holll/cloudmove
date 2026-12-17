package accounts

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/holll/cloudmove/internal/drive"
)

// The web browser and worker share mutable SDK sessions. Never overlap calls
// to a single session. Even a handle retained after disconnect must fail closed.
type serial struct {
	mu           sync.Mutex
	d            drive.Driver // immutable; optional capabilities must not wait for large transfers
	disconnected atomic.Bool
}

func (a *serial) run(c context.Context, f func(drive.Driver) error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.d == nil || a.disconnected.Load() {
		return fmt.Errorf("该账号已断开: %w", drive.ErrAuth)
	}
	if err := c.Err(); err != nil {
		return err
	}
	return f(a.d)
}
func (a *serial) Stat(c context.Context, p string) (v drive.File, err error) {
	err = a.run(c, func(d drive.Driver) error { var e error; v, e = d.Stat(c, p); return e })
	return
}
func (a *serial) List(c context.Context, p string) (v []drive.File, err error) {
	err = a.run(c, func(d drive.Driver) error { var e error; v, e = d.List(c, p); return e })
	return
}
func (a *serial) Mkdir(c context.Context, p string) error {
	return a.run(c, func(d drive.Driver) error { return d.Mkdir(c, p) })
}
func (a *serial) Download(c context.Context, r, l string) error {
	return a.run(c, func(d drive.Driver) error { return d.Download(c, r, l) })
}
func (a *serial) Upload(c context.Context, l, r string) error {
	return a.run(c, func(d drive.Driver) error { return d.Upload(c, l, r) })
}

func (a *serial) CanRemoveSource() bool {
	r, ok := a.d.(drive.Remover)
	return ok && !a.disconnected.Load() && r.CanRemoveSource()
}
func (a *serial) RemoveSource(ctx context.Context, p string, expected drive.File) error {
	return a.run(ctx, func(d drive.Driver) error {
		r, ok := d.(drive.Remover)
		if !ok || !r.CanRemoveSource() {
			return drive.ErrRemoveUnsupported
		}
		return r.RemoveSource(ctx, p, expected)
	})
}

func (a *serial) CanRename() bool {
	_, ok := a.d.(drive.Renamer)
	return ok && !a.disconnected.Load()
}
func (a *serial) Rename(ctx context.Context, p, newName string) error {
	return a.run(ctx, func(d drive.Driver) error {
		r, ok := d.(drive.Renamer)
		if !ok {
			return drive.ErrRenameUnsupported
		}
		return r.Rename(ctx, p, newName)
	})
}

func (a *serial) CanDelete() bool {
	_, ok := a.d.(drive.Deleter)
	return ok && !a.disconnected.Load()
}
func (a *serial) Delete(ctx context.Context, p string, expected drive.File) error {
	return a.run(ctx, func(d drive.Driver) error {
		r, ok := d.(drive.Deleter)
		if !ok {
			return drive.ErrDeleteUnsupported
		}
		return r.Delete(ctx, p, expected)
	})
}

func (a *serial) CanResumeDownload() bool {
	// This is a local capability check: a disconnected account still supports
	// resume, so a failed auth attempt keeps the already-downloaded prefix.
	r, ok := a.d.(drive.ResumableDownloader)
	return ok && r.CanResumeDownload()
}
func (a *serial) DownloadResume(c context.Context, r, l string) error {
	return a.run(c, func(d drive.Driver) error {
		resume, ok := d.(drive.ResumableDownloader)
		if !ok || !resume.CanResumeDownload() {
			return fmt.Errorf("该网盘不支持断点续传")
		}
		return resume.DownloadResume(c, r, l)
	})
}

func (a *serial) LocalRoot() string {
	if d, ok := a.d.(interface{ LocalRoot() string }); ok && !a.disconnected.Load() {
		return d.LocalRoot()
	}
	return ""
}

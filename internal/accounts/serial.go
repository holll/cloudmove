package accounts

import (
	"context"
	"errors"
	"github.com/holll/cloudmove/internal/drive"
	"sync"
)

// The web browser and worker share mutable SDK sessions. Never overlap calls
// to a single session. Even a handle retained after disconnect must fail closed.
type serial struct {
	mu sync.Mutex
	d  drive.Driver
}

func (a *serial) run(c context.Context, f func(drive.Driver) error) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.d == nil {
		return errors.New("该账号已断开")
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

package transfer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/holll/cloudmove/internal/drive"
)

var errSpace = errors.New("磁盘可用空间不足")

type spaceError struct {
	need    int64
	dest    bool
	reserve uint64
}

func (s *spaceError) Unwrap() error { return errSpace }
func (s *spaceError) Error() string {
	name := "缓存"
	if s.dest {
		name = "本地目标"
	}
	return fmt.Sprintf("%s空间不足，至少需 %d MiB（含恢复预留），释放后自动继续", name, (uint64(s.need)+s.reserve+(1<<20)-1)>>20)
}

type spacePolicy struct {
	low, high uint64
	poll      time.Duration
	free      func(string) (uint64, error)
}

func readPolicy() (spacePolicy, error) {
	p := spacePolicy{256 << 20, 512 << 20, 5 * time.Second, diskFree}
	for key, dst := range map[string]*uint64{"CLOUDMOVE_MIN_FREE_MIB": &p.low, "CLOUDMOVE_RESUME_FREE_MIB": &p.high} {
		if value := os.Getenv(key); value != "" {
			n, err := strconv.ParseUint(value, 10, 32)
			if err != nil || n == 0 {
				return p, fmt.Errorf("%s 必须是正整数", key)
			}
			*dst = n << 20
		}
	}
	if p.high < p.low {
		return p, errors.New("磁盘恢复阈值不能低于预留阈值")
	}
	return p, nil
}
func localRoot(d drive.Driver) string {
	if l, ok := d.(interface{ LocalRoot() string }); ok {
		return l.LocalRoot()
	}
	return ""
}
func (p spacePolicy) check(dir string, size int64, resuming, dest bool) error {
	free, err := p.free(dir)
	if err != nil {
		return errors.New("无法检查磁盘可用空间")
	}
	reserve := p.low
	if resuming {
		reserve = p.high
	}
	if free < uint64(size)+reserve {
		return &spaceError{size, dest, p.high}
	}
	return nil
}

// Only monitor writes. A cloud upload may be the very thing that will free
// the cache. A canceled partial write is discarded and restarted as a file.
func (p spacePolicy) write(ctx context.Context, dir string, size int64, dest bool, fn func(context.Context) error) error {
	if dir == "" {
		return fn(ctx)
	}
	if err := p.check(dir, size, false, dest); err != nil {
		return err
	}
	child, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(min(p.poll, time.Second))
		defer ticker.Stop()
		for {
			select {
			case <-child.Done():
				return
			case <-ticker.C:
				if err := p.check(dir, 0, false, dest); err != nil {
					if errors.Is(err, errSpace) {
						err = &spaceError{size, dest, p.high}
					}
					cancel(err)
					return
				}
			}
		}
	}()
	err := fn(child)
	cancel(nil)
	<-done
	if err != nil && ctx.Err() == nil {
		if cause := context.Cause(child); !errors.Is(cause, context.Canceled) {
			return cause
		}
		if errors.Is(err, syscall.ENOSPC) {
			return &spaceError{size, dest, p.high}
		}
	}
	return err
}

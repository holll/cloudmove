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

type capacityError struct {
	need, total, reserve uint64
	dest                 bool
}

func (e *capacityError) Error() string {
	name := "缓存盘"
	if e.dest {
		name = "本地目标盘"
	}
	if e.need > e.total {
		return fmt.Sprintf("单文件大小 %.1f MiB 超过%s总容量 %.1f MiB，无法迁移", float64(e.need)/(1<<20), name, float64(e.total)/(1<<20))
	}
	return fmt.Sprintf("单文件大小 %.1f MiB 加恢复预留 %.1f MiB 超过%s总容量 %.1f MiB，无法迁移（可降低 CLOUDMOVE_MIN_FREE_MIB / CLOUDMOVE_RESUME_FREE_MIB 后重试）", float64(e.need)/(1<<20), float64(e.reserve)/(1<<20), name, float64(e.total)/(1<<20))
}

// cacheSkipError marks a single file that does not fit in the cache while the
// cache is still above its safety reserve. The file is skipped and the rest of
// the task continues; unlike spaceError it must not pause the queue or retry.
type cacheSkipError struct {
	need, free, reserve uint64
}

func (e *cacheSkipError) Error() string {
	writable := uint64(0)
	if e.free > e.reserve {
		writable = e.free - e.reserve
	}
	return fmt.Sprintf("当前缓存空间放不下该文件，已跳过（需写入 %.1f MiB，可写余量 %.1f MiB，需保留 %.1f MiB）；释放空间后可点“继续”重试", float64(e.need)/(1<<20), float64(writable)/(1<<20), float64(e.reserve)/(1<<20))
}

type spacePolicy struct {
	low, high uint64
	poll      time.Duration
	stat      func(string) (free, total uint64, err error)
}

func readPolicy() (spacePolicy, error) {
	p := spacePolicy{256 << 20, 512 << 20, 5 * time.Second, diskUsage}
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
	free, total, err := p.stat(dir)
	if err != nil {
		return errors.New("无法检查磁盘可用空间")
	}
	reserve := p.low
	if resuming {
		reserve = p.high
	}
	need := uint64(0)
	if size > 0 {
		need = uint64(size)
	}
	// A file that cannot fit even on an empty disk would otherwise stay in
	// the disk-paused queue forever. Fail it with a clear explanation instead.
	if total > 0 && (need > total || reserve > total-need) {
		return &capacityError{need: need, total: total, reserve: reserve, dest: dest}
	}
	if free < need+reserve {
		return &spaceError{size, dest, p.high}
	}
	return nil
}

// Only monitor writes. A cloud upload may be the very thing that will free
// the cache. A canceled partial write is discarded and restarted as a file.
func (p spacePolicy) write(ctx context.Context, dir string, size int64, dest bool, fn func(context.Context) error) error {
	return p.writeWithExisting(ctx, dir, size, 0, dest, fn)
}

// writeWithExisting checks capacity against the whole file while counting an
// already-downloaded prefix as resident bytes. An oversized target is discarded
// by the downloader before it fetches again, so it counts as no prefix.
func (p spacePolicy) writeWithExisting(ctx context.Context, dir string, size, existing int64, dest bool, fn func(context.Context) error) error {
	if dir == "" {
		return fn(ctx)
	}
	if existing < 0 || existing > size {
		existing = 0
	}
	remaining := max(size-existing, 0)
	if err := p.checkExisting(dir, size, existing, dest); err != nil {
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
					var capacity *capacityError
					if errors.As(err, &capacity) {
						capacity.need = uint64(max(size, 0))
						capacity.reserve = p.low
						cancel(capacity)
						return
					}
					if errors.Is(err, errSpace) {
						err = &spaceError{remaining, dest, p.high}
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
			return &spaceError{remaining, dest, p.high}
		}
	}
	return err
}

// checkExisting validates both the whole-file capacity rule and the free space
// still needed for the missing tail. A complete prefix needs no new space.
func (p spacePolicy) checkExisting(dir string, size, existing int64, dest bool) error {
	free, total, err := p.stat(dir)
	if err != nil {
		return errors.New("无法检查磁盘可用空间")
	}
	need := uint64(0)
	if size > 0 {
		need = uint64(size)
	}
	// A file that cannot fit even on an empty disk would otherwise stay in
	// the disk-paused queue forever. Fail it with a clear explanation instead.
	if total > 0 && (need > total || p.low > total-need) {
		return &capacityError{need: need, total: total, reserve: p.low, dest: dest}
	}
	if existing < 0 || existing > size {
		existing = 0
	}
	remaining := need
	if existing > 0 {
		remaining = need - uint64(existing)
	}
	if remaining > 0 && free < remaining+p.low {
		// Above the safety reserve only this file is too large for the current
		// cache space: record a per-file failure and keep the rest of the task
		// moving. Below the reserve, or on a local destination, keep the
		// queue-level disk wait and its automatic recovery.
		if !dest && free >= p.low {
			return &cacheSkipError{need: remaining, free: free, reserve: p.low}
		}
		return &spaceError{int64(remaining), dest, p.high}
	}
	return nil
}

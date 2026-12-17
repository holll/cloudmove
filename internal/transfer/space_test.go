package transfer

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSpaceGuardCancelsInFlightWrite(t *testing.T) {
	var free atomic.Uint64
	free.Store(1000)
	p := spacePolicy{100, 200, 5 * time.Millisecond, func(string) (uint64, uint64, error) { return free.Load(), 1 << 40, nil }}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := p.write(ctx, "disk", 401, true, func(c context.Context) error { free.Store(90); <-c.Done(); return c.Err() })
	var shortage *spaceError
	if !errors.As(err, &shortage) || !shortage.dest || shortage.need != 401 || shortage.reserve != 200 {
		t.Fatal(err)
	}
}

func TestSpacePolicyRejectsImpossibleFile(t *testing.T) {
	var free atomic.Uint64
	free.Store(1000)
	p := spacePolicy{100, 200, time.Millisecond, func(string) (uint64, uint64, error) { return free.Load(), 1000, nil }}
	var capacity *capacityError
	if err := p.check("disk", 1001, false, false); !errors.As(err, &capacity) || capacity.need != 1001 || capacity.total != 1000 || errors.Is(err, errSpace) {
		t.Fatalf("oversized file: %v", err)
	}
	if err := p.check("disk", 950, false, false); !errors.As(err, &capacity) || capacity.need != 950 || capacity.reserve != 100 || capacity.total != 1000 {
		t.Fatalf("file plus reserve: %v", err)
	}
	if err := p.check("disk", 800, false, false); err != nil {
		t.Fatalf("file that fits: %v", err)
	}
	// A temporary shortage is still the retryable disk state, not capacity.
	free.Store(100)
	var shortage *spaceError
	if err := p.check("disk", 5, false, false); !errors.As(err, &shortage) || !errors.Is(err, errSpace) {
		t.Fatalf("temporary shortage: %v", err)
	}
}

func TestSpacePolicyAccountsForExistingPrefix(t *testing.T) {
	var free atomic.Uint64
	free.Store(200)
	p := spacePolicy{100, 200, time.Millisecond, func(string) (uint64, uint64, error) { return free.Load(), 1000, nil }}
	if err := p.checkExisting("disk", 800, 700, false); err != nil {
		t.Fatalf("tail plus reserve fits exactly: %v", err)
	}
	if err := p.checkExisting("disk", 800, 800, false); err != nil {
		t.Fatalf("complete prefix needs no new space: %v", err)
	}
	var capacity *capacityError
	if err := p.checkExisting("disk", 950, 700, false); !errors.As(err, &capacity) {
		t.Fatalf("whole file still has to fit: %v", err)
	}
	free.Store(150)
	var skip *cacheSkipError
	// Need 100 bytes for the tail; 150 free is above the 100 byte reserve but
	// not enough for the tail plus reserve. Only this cache file is skipped.
	if err := p.checkExisting("disk", 800, 700, false); !errors.As(err, &skip) || skip.need != 100 || skip.free != 150 || skip.reserve != 100 {
		t.Fatalf("tail skip: %v", err)
	}
	if err := p.checkExisting("disk", 800, 700, false); errors.Is(err, errSpace) || errors.As(err, new(*spaceError)) {
		t.Fatalf("cache skip must not match spaceError: %v", err)
	}
	if err := p.checkExisting("disk", 800, 700, false); !strings.Contains(err.Error(), "当前缓存空间放不下该文件，已跳过") || !strings.Contains(err.Error(), "可写余量") {
		t.Fatalf("cache skip message: %v", err)
	}
	free.Store(100)
	// An oversized cache is discarded and fully fetched again, not treated as a
	// complete prefix that needs no space.
	if err := p.checkExisting("disk", 800, 900, false); !errors.As(err, &skip) || skip.need != 800 {
		t.Fatalf("oversized prefix: %v", err)
	}
	// Below the safety reserve the queue still waits for disk space, even when
	// the remaining tail would fit in the free space.
	free.Store(90)
	var shortage *spaceError
	if err := p.checkExisting("disk", 800, 700, false); !errors.As(err, &shortage) || shortage.dest || shortage.need != 100 || !errors.Is(err, errSpace) {
		t.Fatalf("below reserve: %v", err)
	}
	if err := p.checkExisting("disk", 800, 700, false); errors.As(err, new(*cacheSkipError)) {
		t.Fatalf("below reserve must not skip: %v", err)
	}
	// A complete prefix needs no new space even below the reserve.
	if err := p.checkExisting("disk", 800, 800, false); err != nil {
		t.Fatalf("complete prefix below reserve: %v", err)
	}
	// A local destination shortage always remains the waiting disk state.
	free.Store(150)
	if err := p.checkExisting("disk", 800, 700, true); !errors.As(err, &shortage) || !shortage.dest || shortage.need != 100 || !errors.Is(err, errSpace) {
		t.Fatalf("destination shortage: %v", err)
	}
	if err := p.checkExisting("disk", 800, 700, true); errors.As(err, new(*cacheSkipError)) {
		t.Fatalf("destination shortage must not skip: %v", err)
	}
	// Skipping happens before any download starts.
	var called bool
	if err := p.writeWithExisting(t.Context(), "disk", 800, 700, false, func(c context.Context) error { called = true; return c.Err() }); err == nil || called || errors.Is(err, errSpace) {
		t.Fatalf("writeWithExisting skip: %v called=%v", err, called)
	}
	free.Store(200)
	if err := p.writeWithExisting(t.Context(), "disk", 800, 700, false, func(c context.Context) error { called = true; return c.Err() }); err != nil || !called {
		t.Fatalf("writeWithExisting: %v called=%v", err, called)
	}
}

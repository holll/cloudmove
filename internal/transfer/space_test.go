package transfer

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestSpaceGuardCancelsInFlightWrite(t *testing.T) {
	var free atomic.Uint64
	free.Store(1000)
	p := spacePolicy{100, 200, 5 * time.Millisecond, func(string) (uint64, error) { return free.Load(), nil }}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	err := p.write(ctx, "disk", 401, true, func(c context.Context) error { free.Store(90); <-c.Done(); return c.Err() })
	var shortage *spaceError
	if !errors.As(err, &shortage) || !shortage.dest || shortage.need != 401 || shortage.reserve != 200 {
		t.Fatal(err)
	}
}

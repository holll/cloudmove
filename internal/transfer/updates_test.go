package transfer

import (
	"testing"
	"time"

	"github.com/holll/cloudmove/internal/drive"
)

func assertChange(t *testing.T, ch <-chan struct{}, want bool) {
	t.Helper()
	ready := false
	select {
	case <-ch:
		ready = true
	default:
	}
	if ready != want {
		t.Fatalf("change channel ready=%t, want %t", ready, want)
	}
}

func TestLiveEventsSeparateByteSamplesFromDirtyState(t *testing.T) {
	var e Engine
	now := time.Unix(100, 0)
	e.live.now = func() time.Time { return now }
	queue, first, second := e.QueueChanges(), e.PhaseChanges(), e.PhaseChanges()
	ctx := e.live.phase(t.Context(), 7, "/a", "upload", 100)
	assertChange(t, first, true)
	assertChange(t, second, true)
	watch := e.PhaseChanges()
	for n := int64(1); n < 10; n++ {
		now = now.Add(time.Second)
		drive.Report(ctx, n)
	}
	assertChange(t, queue, false)
	assertChange(t, watch, false)
	id, current, sample := e.LiveProgress()
	if id != 7 || current != "/a" || sample.Phase != "upload" || sample.Bytes != 9 || sample.Speed != 1 {
		t.Fatalf("unexpected live sample: %d %q %+v", id, current, sample)
	}
	drive.SetPhase(ctx, "verifyUpload")
	assertChange(t, watch, true)
	_, _, latest := e.LiveProgress()
	if latest.Phase != "verifyUpload" || latest.Bytes != 0 || latest.Speed != 0 || sample.Phase != "upload" || sample.Bytes != 9 {
		t.Fatalf("phase transition changed an earlier sample: before=%+v after=%+v", sample, latest)
	}
	watch = e.PhaseChanges()
	e.live.clear()
	assertChange(t, watch, true)
	assertChange(t, queue, false)
	if _, _, p := e.LiveProgress(); p != nil {
		t.Fatalf("cleared progress returned %+v", p)
	}
}

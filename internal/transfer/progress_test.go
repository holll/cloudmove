package transfer

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/holll/cloudmove/internal/drive"
)

func snapshotLive(t *testing.T, l *live, current string) Progress {
	t.Helper()
	task := Task{ID: 7, Status: "running", Current: current}
	l.attach(&task)
	if task.Progress == nil {
		t.Fatal("running task has no live progress")
	}
	return *task.Progress
}

func TestLiveSpeed(t *testing.T) {
	now := time.Unix(100, 0)
	l := live{now: func() time.Time { return now }}
	download := l.phase(t.Context(), 7, "/movie.mkv", "download", 1<<20)
	now = now.Add(2 * time.Second)
	drive.Report(download, 512<<10)
	running := Task{ID: 7, Status: "running", Current: "/movie.mkv"}
	l.attach(&running)
	if running.Progress == nil || running.Progress.Phase != "download" || running.Progress.Bytes != 512<<10 || running.Progress.Speed != 256<<10 {
		t.Fatalf("running progress = %+v, want 256 KiB/s", running.Progress)
	}

	done := Task{ID: 7, Status: "done", Current: "/movie.mkv"}
	l.attach(&done)
	if done.Progress != nil {
		t.Fatalf("completed task kept progress: %+v", done.Progress)
	}

	now = now.Add(liveSpeedIdle + time.Second)
	stale := Task{ID: 7, Status: "running", Current: "/movie.mkv"}
	l.attach(&stale)
	if stale.Progress == nil || stale.Progress.Speed != 0 {
		t.Fatalf("idle progress = %+v, want zero speed", stale.Progress)
	}

	upload := l.phase(t.Context(), 7, "/movie.mkv", "upload", 1<<20)
	now = now.Add(time.Second)
	drive.Report(upload, 64<<10)
	drive.Report(download, 1<<20)
	up := Task{ID: 7, Status: "running", Current: "/movie.mkv"}
	l.attach(&up)
	if up.Progress == nil || up.Progress.Phase != "upload" || up.Progress.Bytes != 64<<10 || up.Progress.Speed != 64<<10 {
		t.Fatalf("upload progress = %+v, want 64 KiB/s and old phase ignored", up.Progress)
	}
}

func TestLivePhaseSwitch(t *testing.T) {
	now := time.Unix(100, 0)
	l := live{now: func() time.Time { return now }}
	ctx := l.phase(t.Context(), 7, "/movie.mkv", "upload", 1<<20)
	now = now.Add(time.Second)
	drive.Report(ctx, 64<<10)
	drive.SetPhase(ctx, "verifyUpload")
	now = now.Add(time.Second)
	drive.Report(ctx, 128<<10)
	check := Task{ID: 7, Status: "running", Current: "/movie.mkv"}
	l.attach(&check)
	if check.Progress == nil || check.Progress.Phase != "verifyUpload" || check.Progress.Bytes != 128<<10 || check.Progress.Speed != 128<<10 {
		t.Fatalf("hash progress = %+v, want verifyUpload at 128 KiB/s", check.Progress)
	}

	drive.SetPhase(ctx, "upload")
	now = now.Add(time.Second)
	drive.Report(ctx, 32<<10)
	up := Task{ID: 7, Status: "running", Current: "/movie.mkv"}
	l.attach(&up)
	if up.Progress == nil || up.Progress.Phase != "upload" || up.Progress.Bytes != 32<<10 || up.Progress.Speed != 32<<10 {
		t.Fatalf("upload progress = %+v, want upload at 32 KiB/s", up.Progress)
	}
}

func TestLiveSpeedStartupRequiresOneSecond(t *testing.T) {
	now := time.Unix(100, 0)
	l := live{now: func() time.Time { return now }}
	ctx := l.phase(t.Context(), 7, "/movie.mkv", "download", 1<<30)
	now = now.Add(500 * time.Millisecond)
	drive.Report(ctx, 15_000_000)
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Bytes != 15_000_000 || p.Speed != 0 {
		t.Fatalf("half-second progress = %+v, want bytes=15000000 speed=0", p)
	}
	now = now.Add(500 * time.Millisecond)
	drive.Report(ctx, 30_000_000)
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Bytes != 30_000_000 || p.Speed != 30_000_000 {
		t.Fatalf("one-second progress = %+v, want bytes=30000000 speed=30000000", p)
	}
}

func TestLiveSpeedBurstDoesNotSpike(t *testing.T) {
	now := time.Unix(100, 0)
	l := live{now: func() time.Time { return now }}
	ctx := l.phase(t.Context(), 7, "/movie.mkv", "download", 1<<30)
	now = now.Add(time.Second)
	drive.Report(ctx, 30_000_000)
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Speed != 30_000_000 {
		t.Fatalf("steady speed = %+v, want 30000000", p)
	}
	now = now.Add(time.Millisecond)
	drive.Report(ctx, 31_000_000)
	p := snapshotLive(t, &l, "/movie.mkv")
	if p.Bytes != 31_000_000 {
		t.Fatalf("bytes after burst = %d", p.Bytes)
	}
	// The extra 1 MB arrived over the 1.001s window, not over its 1ms delta.
	if p.Speed < 30_000_000 || p.Speed > 31_000_000 {
		t.Fatalf("speed after 1ms 1MB burst = %d, want about 30 MB/s, not an instantaneous spike", p.Speed)
	}
}

func TestLiveSpeedUsesOnlyRecentWindowAfterRingFills(t *testing.T) {
	now := time.Unix(100, 0)
	start := now
	l := live{now: func() time.Time { return now }}
	ctx := l.phase(t.Context(), 7, "/movie.mkv", "download", 1<<30)
	var bytes int64
	for i := 1; i <= 160; i++ {
		now = start.Add(time.Duration(i) * 100 * time.Millisecond)
		if now.Sub(start) <= 12*time.Second {
			bytes += 3_000_000 // 30 MB/s at ten reports per second
		} else {
			bytes += 300_000 // 3 MB/s after the step
		}
		drive.Report(ctx, bytes)
		var want int64
		switch i {
		case 120:
			want = 30_000_000
		case 130:
			want = 23_250_000 // 3s at 30 MB/s + 1s at 3 MB/s over 4s
		case 140:
			want = 16_500_000
		case 150:
			want = 9_750_000
		case 160:
			want = 3_000_000
		default:
			continue
		}
		p := snapshotLive(t, &l, "/movie.mkv")
		if p.Speed != want {
			t.Fatalf("at %v bytes=%d speed=%d, want %d", now.Sub(start), bytes, p.Speed, want)
		}
	}
}

func TestLiveSpeedIdleDecayAndRecovery(t *testing.T) {
	now := time.Unix(100, 0)
	start := now
	l := live{now: func() time.Time { return now }}
	ctx := l.phase(t.Context(), 7, "/movie.mkv", "download", 1<<30)
	now = start.Add(time.Second)
	drive.Report(ctx, 30_000_000)
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Speed != 30_000_000 {
		t.Fatalf("steady speed = %+v", p)
	}

	now = start.Add(4 * time.Second) // 3s without bytes: old bytes stay, rate decays
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Speed != 7_500_000 {
		t.Fatalf("speed after 3s stall = %+v, want 7500000", p)
	}
	now = start.Add(5 * time.Second) // 4s without bytes: idle
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Bytes != 30_000_000 || p.Speed != 0 {
		t.Fatalf("idle progress = %+v, want bytes=30000000 speed=0", p)
	}

	now = start.Add(6 * time.Second) // first recovery sample arrives after the stall
	drive.Report(ctx, 33_000_000)
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Bytes != 33_000_000 || p.Speed != 0 {
		t.Fatalf("first recovery sample = %+v, want bytes=33000000 speed=0", p)
	}
	for i := 1; i <= 10; i++ {
		now = start.Add(6*time.Second + time.Duration(i)*100*time.Millisecond)
		drive.Report(ctx, 33_000_000+int64(i)*3_000_000)
		p := snapshotLive(t, &l, "/movie.mkv")
		if i < 10 {
			if p.Speed != 0 {
				t.Fatalf("recovery speed at %dms = %d, want 0 before one second", i*100, p.Speed)
			}
			continue
		}
		if p.Speed < 30_000_000 || p.Speed > 30_000_000 {
			t.Fatalf("recovered steady speed = %+v, want 30000000", p)
		}
	}
}

func TestLiveSpeedSnapshotReadsAreSideEffectFree(t *testing.T) {
	now := time.Unix(100, 0)
	start := now
	l := live{now: func() time.Time { return now }}
	ctx := l.phase(t.Context(), 7, "/movie.mkv", "download", 1<<30)
	var bytes int64
	for i := 1; i <= 30; i++ {
		now = start.Add(time.Duration(i) * 100 * time.Millisecond)
		bytes += 3_000_000
		drive.Report(ctx, bytes)
		if i != 25 {
			continue
		}
		want := snapshotLive(t, &l, "/movie.mkv")
		if want.Bytes != 75_000_000 || want.Speed != 30_000_000 {
			t.Fatalf("progress at 2.5s = %+v", want)
		}
		for range 100 {
			if got := snapshotLive(t, &l, "/movie.mkv"); got != want {
				t.Fatalf("snapshot read changed progress: before=%+v after=%+v", want, got)
			}
		}
	}
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Bytes != 90_000_000 || p.Speed != 30_000_000 {
		t.Fatalf("progress at 3s = %+v", p)
	}
	now = start.Add(5500 * time.Millisecond)
	want := snapshotLive(t, &l, "/movie.mkv")
	if want.Speed != 13_333_333 {
		t.Fatalf("decayed speed at 5.5s = %+v, want 13333333", want)
	}
	for range 100 {
		if got := snapshotLive(t, &l, "/movie.mkv"); got != want {
			t.Fatalf("snapshot read changed decayed progress: before=%+v after=%+v", want, got)
		}
	}
	now = start.Add(7 * time.Second)
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Speed != 0 {
		t.Fatalf("idle progress = %+v, want speed=0", p)
	}
}

func TestLiveProgressBaselinePrefixSteadyRate(t *testing.T) {
	now := time.Unix(100, 0)
	start := now
	l := live{now: func() time.Time { return now }}
	const prefix = int64(1 << 30)
	const rate = int64(30_000_000)
	const size = prefix + 300_000_000
	ctx := l.phase(t.Context(), 7, "/big.iso", "download", size)
	drive.ReportBaseline(ctx, prefix)
	if p := snapshotLive(t, &l, "/big.iso"); p.Bytes != prefix || p.Size != size || p.Speed != 0 {
		t.Fatalf("baseline progress = %+v, want prefix at zero speed", p)
	}
	bytes := int64(prefix)
	for i := 1; i <= 50; i++ {
		now = start.Add(time.Duration(i) * 100 * time.Millisecond)
		bytes += rate / 10
		drive.Report(ctx, bytes)
		p := snapshotLive(t, &l, "/big.iso")
		if p.Bytes != bytes || p.Size != size {
			t.Fatalf("progress at %dms = %+v, want bytes=%d size=%d", i*100, p, bytes, size)
		}
		if i < 10 {
			if p.Speed != 0 {
				t.Fatalf("first-second speed at %dms = %d, want 0", i*100, p.Speed)
			}
			continue
		}
		if p.Speed < rate-rate/1000 || p.Speed > rate+rate/1000 {
			t.Fatalf("resumed speed at %dms = %d, want %d", i*100, p.Speed, rate)
		}
	}
}

func TestLiveProgressCompletePrefixBaselineHasNoSpeed(t *testing.T) {
	now := time.Unix(100, 0)
	l := live{now: func() time.Time { return now }}
	const size = int64(2 << 30)
	ctx := l.phase(t.Context(), 7, "/complete.iso", "download", size)
	drive.ReportBaseline(ctx, size)
	for i := 1; i <= 6; i++ {
		now = now.Add(time.Second)
		if p := snapshotLive(t, &l, "/complete.iso"); p.Phase != "download" || p.Bytes != size || p.Size != size || p.Speed != 0 {
			t.Fatalf("complete-prefix progress at %ds = %+v, want bytes=size speed=0", i, p)
		}
	}
}

func TestLiveProgressBaselineRejectsAndRetryDoesNotReset(t *testing.T) {
	now := time.Unix(100, 0)
	start := now
	l := live{now: func() time.Time { return now }}
	const size = int64(1 << 30)
	const prefix = int64(256 << 20)
	ctx := l.phase(t.Context(), 7, "/movie.mkv", "download", size)

	// Invalid baselines must not establish or move bytes.
	drive.ReportBaseline(ctx, 0)
	drive.ReportBaseline(ctx, -1)
	drive.ReportBaseline(ctx, size+1)
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Bytes != 0 || p.Speed != 0 {
		t.Fatalf("invalid baseline changed progress: %+v", p)
	}

	drive.ReportBaseline(ctx, prefix)
	now = start.Add(900 * time.Millisecond)
	// A repeated prefix event from an internal retry must not restart the window.
	drive.ReportBaseline(ctx, prefix)
	now = start.Add(time.Second)
	drive.Report(ctx, prefix+30_000_000)
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Bytes != prefix+30_000_000 || p.Speed < 30_000_000-1 || p.Speed > 30_000_000+1 {
		t.Fatalf("first payload after repeated baseline = %+v, want 30 MB/s from the original baseline", p)
	}

	// A late baseline after payload arrived must not reset or overwrite bytes.
	drive.ReportBaseline(ctx, prefix+200_000_000)
	now = start.Add(1100 * time.Millisecond)
	drive.Report(ctx, prefix+33_000_000)
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Bytes != prefix+33_000_000 {
		t.Fatalf("late baseline changed bytes: %+v", p)
	}
}

func TestLiveProgressOldContextIgnored(t *testing.T) {
	now := time.Unix(100, 0)
	l := live{now: func() time.Time { return now }}
	old := l.phase(t.Context(), 7, "/movie.mkv", "download", 1<<30)
	now = now.Add(time.Second)
	drive.Report(old, 30_000_000)
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Phase != "download" || p.Bytes != 30_000_000 || p.Speed != 30_000_000 {
		t.Fatalf("download progress = %+v, want 30 MB/s", p)
	}

	now = now.Add(time.Second)
	fresh := l.phase(t.Context(), 7, "/movie.mkv", "upload", 1<<30)
	drive.Report(old, 60_000_000)
	drive.ReportBaseline(old, 10_000_000)
	now = now.Add(time.Second)
	drive.Report(fresh, 5_000_000)
	if p := snapshotLive(t, &l, "/movie.mkv"); p.Phase != "upload" || p.Bytes != 5_000_000 || p.Size != 1<<30 || p.Speed != 5_000_000 {
		t.Fatalf("new phase progress = %+v, want upload bytes=5000000 speed=5000000", p)
	}
}

func TestDigestReportsProgress(t *testing.T) {
	data := bytes.Repeat([]byte("abcd"), 256<<10)
	p := filepath.Join(t.TempDir(), "data.bin")
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var last int64
	calls := 0
	ctx := drive.WithProgress(t.Context(), int64(len(data)), func(n int64) {
		last = n
		calls++
	})
	sums, err := digest(ctx, p, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if calls < 2 || last != int64(len(data)) {
		t.Fatalf("digest progress = %d calls, last=%d, want >=2 and %d", calls, last, len(data))
	}
	if sums["sha1"] == "" || sums["gcid"] == "" || sums["md5"] == "" {
		t.Fatalf("digest sums = %v", sums)
	}
}

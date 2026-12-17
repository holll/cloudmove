package transfer

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/holll/cloudmove/internal/drive"
)

// Live counters never enter SQLite. Only verified, completed files advance
// Task.Bytes and Task.Done. Old callbacks cannot affect a subsequent phase.
type Progress struct {
	Phase string `json:"phase"`
	Bytes int64  `json:"bytes"`
	Size  int64  `json:"size"`
	Speed int64  `json:"speed,omitempty"`
}

// Speed is measured from cumulative byte differences over real time. Samples
// are stored at most once per bucket, so the callback frequency of a burst
// cannot change how much weight a callback receives. Reads of the snapshot
// only inspect the stored samples.
const (
	liveSpeedWindow  = 4 * time.Second
	liveSpeedBucket  = time.Second
	liveSpeedIdle    = liveSpeedWindow
	liveSpeedSamples = 8
)

type liveSample struct {
	at    time.Time
	bytes int64
}

// liveMeter keeps a small fixed ring of cumulative byte observations. A read
// at time now compares the latest byte count with the oldest observation at
// or before now-liveSpeedWindow; the denominator is that full elapsed time,
// so stalls decay the rate instead of freezing the last burst.
type liveMeter struct {
	samples   [liveSpeedSamples]liveSample
	head      int
	count     int
	lastAt    time.Time
	lastBytes int64
}

func (m *liveMeter) reset(now time.Time, bytes int64) {
	m.head, m.count = 0, 1
	m.samples[0] = liveSample{now, bytes}
	m.lastAt, m.lastBytes = now, bytes
}

func (m *liveMeter) newest() liveSample {
	return m.samples[(m.head+m.count-1)%len(m.samples)]
}

func (m *liveMeter) push(now time.Time, bytes int64) {
	if m.count == len(m.samples) {
		m.samples[m.head] = liveSample{now, bytes}
		m.head = (m.head + 1) % len(m.samples)
		return
	}
	m.samples[(m.head+m.count)%len(m.samples)] = liveSample{now, bytes}
	m.count++
}

func (m *liveMeter) report(now time.Time, bytes int64) {
	// Bytes reported after a long gap belong to a new window. Keep the
	// cumulative total for progress but do not pull pre-stall history in.
	if m.count == 0 || m.lastAt.IsZero() || now.Sub(m.lastAt) >= liveSpeedIdle {
		m.reset(now, bytes)
		return
	}
	if now.Before(m.lastAt) {
		m.lastBytes = bytes
		return
	}
	if now.Sub(m.newest().at) >= liveSpeedBucket {
		m.push(now, bytes)
	}
	m.lastAt, m.lastBytes = now, bytes
}

func (m *liveMeter) speed(now time.Time) int64 {
	if m.count == 0 || m.lastAt.IsZero() || now.Sub(m.lastAt) >= liveSpeedIdle {
		return 0
	}
	if now.Before(m.lastAt) {
		now = m.lastAt
	}
	anchor := m.samples[m.head]
	target := now.Add(-liveSpeedWindow)
	// Pick the most recent observation at or before the window's start, so a
	// full ring uses the actual ~4s span instead of the oldest surviving slot.
	for i := m.count - 1; i >= 0; i-- {
		if s := m.samples[(m.head+i)%len(m.samples)]; !s.at.After(target) {
			anchor = s
			break
		}
	}
	elapsed := now.Sub(anchor.at)
	if elapsed < liveSpeedBucket {
		return 0
	}
	delta := m.lastBytes - anchor.bytes
	if delta <= 0 {
		return 0
	}
	return int64(float64(delta) / elapsed.Seconds())
}

type live struct {
	mu      sync.Mutex
	changes changes
	task    int64
	remote  string
	current *Progress
	meter   liveMeter
	now     func() time.Time
}

func (l *live) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}
func (l *live) currentSpeed(now time.Time) int64 {
	return l.meter.speed(now)
}
func (l *live) switchPhase(p *Progress, name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current != p || name == "" || p.Phase == name {
		return
	}
	p.Phase = name
	p.Bytes = 0
	p.Speed = 0
	l.meter.reset(l.clock(), 0)
	l.changes.notify()
}
func (l *live) phase(ctx context.Context, task int64, remote, phase string, size int64) context.Context {
	p := &Progress{Phase: phase, Size: size}
	now := l.clock()
	l.mu.Lock()
	l.task, l.remote, l.current = task, remote, p
	l.meter.reset(now, 0)
	l.changes.notify()
	l.mu.Unlock()
	ctx = drive.WithProgress(ctx, size, func(n int64) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.current != p || n <= p.Bytes || n > p.Size {
			return
		}
		now := l.clock()
		p.Bytes = n
		l.meter.report(now, n)
	})
	// An existing cache prefix says where this file starts, not how fast it
	// arrived. Only a first report before any payload may establish it.
	ctx = drive.WithProgressBaseline(ctx, func(n int64) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.current != p || n <= 0 || n > p.Size || p.Bytes != 0 {
			return
		}
		now := l.clock()
		p.Bytes = n
		p.Speed = 0
		l.meter.reset(now, n)
	})
	ctx = drive.WithLog(ctx, func(format string, args ...any) {
		log.Printf("任务 #%d 文件 %q：%s", task, remote, fmt.Sprintf(format, args...))
	})
	return drive.WithPhase(ctx, func(name string) { l.switchPhase(p, name) })
}
func (l *live) clear() {
	l.mu.Lock()
	if l.current != nil {
		l.current = nil
		l.meter.reset(time.Time{}, 0)
		l.changes.notify()
	}
	l.mu.Unlock()
}
func (l *live) attach(t *Task) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t.Status == "running" && l.current != nil && t.ID == l.task && t.Current == l.remote {
		p := *l.current
		p.Speed = l.currentSpeed(l.clock())
		t.Progress = &p
	}
}

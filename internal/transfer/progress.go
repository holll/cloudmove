package transfer

import (
	"context"
	"sync"

	"github.com/holll/cloudmove/internal/drive"
)

// Live counters never enter SQLite. Only verified, completed files advance
// Task.Bytes and Task.Done. Old callbacks cannot affect a subsequent phase.
type Progress struct {
	Phase string `json:"phase"`
	Bytes int64  `json:"bytes"`
	Size  int64  `json:"size"`
}
type live struct {
	mu      sync.Mutex
	task    int64
	remote  string
	current *Progress
}

func (l *live) phase(ctx context.Context, task int64, remote, phase string, size int64) context.Context {
	p := &Progress{Phase: phase, Size: size}
	l.mu.Lock()
	l.task, l.remote, l.current = task, remote, p
	l.mu.Unlock()
	return drive.WithProgress(ctx, size, func(n int64) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.current == p && n > p.Bytes && n <= p.Size {
			p.Bytes = n
		}
	})
}
func (l *live) clear() { l.mu.Lock(); l.current = nil; l.mu.Unlock() }
func (l *live) attach(t *Task) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t.Status == "running" && l.current != nil && t.ID == l.task && t.Current == l.remote {
		p := *l.current
		t.Progress = &p
	}
}

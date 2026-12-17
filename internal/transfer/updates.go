package transfer

import "sync"

// changes is a coalescing broadcast. Capture wait() before reading state;
// a closed channel means the read may need to be repeated. Neither the
// queue worker nor any progress callback waits for HTTP subscribers.
type changes struct {
	mu sync.Mutex
	ch chan struct{}
}

func (c *changes) wait() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ch == nil {
		c.ch = make(chan struct{})
	}
	return c.ch
}

func (c *changes) notify() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ch != nil {
		close(c.ch)
		c.ch = nil
	}
}

// QueueChanges closes when durable task or queue state changes.
func (e *Engine) QueueChanges() <-chan struct{} { return e.changes.wait() }

// PhaseChanges closes on live progress phase transitions, not byte updates.
func (e *Engine) PhaseChanges() <-chan struct{} { return e.live.changes.wait() }

// LiveProgress returns the latest in-memory counters and the task/file they
// describe. Receivers must match both against the last published queue state.
func (e *Engine) LiveProgress() (id int64, current string, p *Progress) {
	l := &e.live
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current == nil {
		return 0, "", nil
	}
	value := *l.current
	value.Speed = l.currentSpeed(l.clock())
	return l.task, l.remote, &value
}

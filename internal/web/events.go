package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/holll/cloudmove/internal/transfer"
)

const (
	eventSample       = time.Second
	eventHeartbeat    = 12 * time.Second
	eventWriteTimeout = 5 * time.Second
	eventQueryTimeout = 5 * time.Second
)

func (s *server) queueState(ctx context.Context, state obj) error {
	if s.engine == nil {
		return errors.New("无法读取任务记录")
	}
	tasks, blocked, err := s.engine.QueueState(ctx)
	if err != nil {
		log.Printf("读取队列状态失败：%v", err)
		return errors.New("无法读取队列状态")
	}
	state["tasks"], state["authPaused"] = tasks, blocked
	return nil
}

func (s *server) accountState(state obj) {
	list, removable := s.acc.State()
	state["accounts"], state["removable"], state["network"] = list, removable, s.acc.Network()
}

func (s *server) state(ctx context.Context) (obj, error) {
	state := obj{}
	if err := s.queueState(ctx, state); err != nil {
		return nil, err
	}
	s.accountState(state)
	state["freeBytes"] = freeBytes(s.dir)
	return state, nil
}

// EventSource uses a same-origin GET with the management cookie. Browsers
// normally omit Origin on this GET; when present, validate the actual origin,
// not a client-supplied forwarding header. Keep the POST rules separate.
func eventOrigin(r *http.Request) bool {
	site := r.Header.Get("Sec-Fetch-Site")
	if site != "" && site != "same-origin" {
		return false
	}
	scheme := "http://"
	if r.TLS != nil {
		scheme = "https://"
	}
	origin := r.Header.Get("Origin")
	return origin == "" || origin == scheme+r.Host
}

func (s *server) eventSession(r *http.Request) (<-chan struct{}, time.Time, bool) {
	s.auth.Lock()
	defer s.auth.Unlock()
	if time.Now().Before(s.expiry) {
		for _, c := range r.Cookies() {
			if c.Name == cookieName && same(s.session, c.Value) {
				return s.sessionChanged, s.expiry, true
			}
		}
	}
	return nil, time.Time{}, false
}

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func setRunningTask(current *transfer.Task, state obj) {
	*current = transfer.Task{}
	for _, task := range state["tasks"].([]transfer.Task) {
		if task.Status == "running" {
			*current = task
			return
		}
	}
}

// Copy and compare by value: memory sampled between durable reads may belong
// to a file that has not been announced in this stream's task list yet.
func progressEqual(a, b *transfer.Progress) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (s *server) events(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		fail(w, http.StatusMethodNotAllowed, "仅支持 GET")
		return
	}
	if !eventOrigin(r) {
		fail(w, http.StatusForbidden, "仅允许同源请求")
		return
	}
	session, expiry, ok := s.eventSession(r)
	if !ok {
		fail(w, http.StatusUnauthorized, "请先登录 CloudMove")
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if s.shutdown != nil {
		defer context.AfterFunc(s.shutdown, cancel)()
	}
	if s.engine == nil || s.acc == nil {
		fail(w, http.StatusServiceUnavailable, "无法读取状态")
		return
	}

	// Register before querying so any update racing the snapshot coalesces
	// into a subsequent durable read. Reconnects always start with a snapshot.
	queueChange, accountChange, phaseChange := s.engine.QueueChanges(), s.acc.Changes(), s.engine.PhaseChanges()
	initial, end := context.WithTimeout(ctx, eventQueryTimeout)
	state, err := s.state(initial)
	end()
	if err != nil {
		if ctx.Err() == nil {
			fail(w, http.StatusServiceUnavailable, err.Error())
		}
		return
	}
	if ctx.Err() != nil {
		return
	}
	if closed(session) || !time.Now().Before(expiry) {
		fail(w, http.StatusUnauthorized, "请先登录 CloudMove")
		return
	}

	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(eventWriteTimeout)); err != nil {
		fail(w, http.StatusServiceUnavailable, "无法发送事件流")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	empty := obj{}
	send := func(event string, value any) bool {
		data, err := json.Marshal(value)
		if err != nil || rc.SetWriteDeadline(time.Now().Add(eventWriteTimeout)) != nil {
			return false
		}
		if _, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil || rc.Flush() != nil {
			return false
		}
		// Override the main server's 150s absolute write timeout only for
		// this stream. Slow client writes still have a sliding bound above.
		return rc.SetWriteDeadline(time.Time{}) == nil
	}
	if !send("snapshot", state) {
		return
	}
	var running transfer.Task
	setRunningTask(&running, state)
	free := state["freeBytes"].(int64)
	sampler, heart := time.NewTicker(eventSample), time.NewTicker(eventHeartbeat)
	defer sampler.Stop()
	defer heart.Stop()
	expires := time.NewTimer(time.Until(expiry))
	defer expires.Stop()

	var heartbeatDue bool
	for {
		sample, sampleDisk := false, false
		select {
		case <-ctx.Done():
			return
		case <-session:
		case <-expires.C:
		case <-queueChange:
		case <-accountChange:
		case <-phaseChange:
		case <-sampler.C:
			sample = true
		case <-heart.C:
			heartbeatDue, sampleDisk = true, true
		}
		if ctx.Err() != nil {
			return
		}
		if closed(session) || !time.Now().Before(expiry) {
			send("session", empty)
			return
		}

		// Give durable updates precedence over live samples. A new file's
		// progress is never attached to the previously published task path.
		patch := obj{}
		if closed(queueChange) {
			sample = true
			queueChange = s.engine.QueueChanges()
			query, stop := context.WithTimeout(ctx, eventQueryTimeout)
			err := s.queueState(query, patch)
			stop()
			if err != nil {
				return
			}
			setRunningTask(&running, patch)
		}
		if closed(accountChange) {
			accountChange = s.acc.Changes()
			s.accountState(patch)
		}
		if sampleDisk {
			if now := freeBytes(s.dir); now != free {
				patch["freeBytes"], free = now, now
			}
		}
		if ctx.Err() != nil {
			return
		}
		if closed(session) || !time.Now().Before(expiry) {
			send("session", empty)
			return
		}
		if len(patch) != 0 && !send("state", patch) {
			return
		}

		if closed(phaseChange) {
			sample = true
			phaseChange = s.engine.PhaseChanges()
		}
		if sample && running.ID != 0 {
			id, current, p := s.engine.LiveProgress()
			if id != running.ID || current != running.Current {
				p = nil
			}
			if !closed(queueChange) && !progressEqual(running.Progress, p) {
				if closed(session) || !time.Now().Before(expiry) {
					send("session", empty)
					return
				}
				if !send("progress", obj{"id": running.ID, "current": running.Current, "progress": p}) {
					return
				}
				running.Progress = p
			}
		}
		if heartbeatDue && !closed(queueChange) && !closed(accountChange) {
			if closed(session) || !time.Now().Before(expiry) {
				send("session", empty)
				return
			}
			if !send("heartbeat", empty) {
				return
			}
			heartbeatDue = false
		}
	}
}

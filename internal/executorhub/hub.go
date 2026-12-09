// Package executorhub broadcasts task availability to SSE/WebSocket executors.
package executorhub

import "sync"

// Hub is a process-local notifier. The control plane is intentionally
// single-instance for MVP; polling executors still work across instances.
type Hub struct {
	mu   sync.Mutex
	subs map[int64]map[chan struct{}]struct{}
}

// New returns an empty hub.
func New() *Hub {
	return &Hub{subs: make(map[int64]map[chan struct{}]struct{})}
}

// Subscribe returns a channel that receives one value per Notify and a cancel
// function.
func (h *Hub) Subscribe(executorID int64) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	if h.subs[executorID] == nil {
		h.subs[executorID] = make(map[chan struct{}]struct{})
	}
	h.subs[executorID][ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		if set := h.subs[executorID]; set != nil {
			delete(set, ch)
			if len(set) == 0 {
				delete(h.subs, executorID)
			}
		}
		h.mu.Unlock()
	}
}

// Notify wakes every waiter for one executor.
func (h *Hub) Notify(executorID int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs[executorID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// NotifyAll wakes every executor waiter.
func (h *Hub) NotifyAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, set := range h.subs {
		for ch := range set {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
}

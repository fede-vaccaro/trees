package server

import (
	"encoding/json"
	"sync"

	"mdreview/internal/session"
)

// EventHub fans session notices out to SSE clients.
type EventHub struct {
	mu      sync.Mutex
	clients map[chan []byte]struct{}
}

// NewEventHub creates an EventHub.
func NewEventHub() *EventHub {
	return &EventHub{clients: map[chan []byte]struct{}{}}
}

// Publish broadcasts a notice as JSON. Slow clients may miss events; the UI
// treats the stream as a change signal and refetches state.
func (h *EventHub) Publish(n session.Notice) {
	b, err := json.Marshal(n)
	if err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.clients {
		select {
		case ch <- b:
		default:
		}
	}
}

// Subscribe registers an SSE client.
func (h *EventHub) Subscribe() (<-chan []byte, func()) {
	ch := make(chan []byte, 128)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.mu.Unlock()
	cancel := func() {
		h.mu.Lock()
		delete(h.clients, ch)
		h.mu.Unlock()
	}
	return ch, cancel
}

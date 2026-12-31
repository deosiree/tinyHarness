package harness

import (
	"sync"
	"time"
)

type Event struct {
	Type      string    `json:"type"`
	SessionID string    `json:"session_id"`
	Timestamp time.Time `json:"timestamp"`
	Payload   any       `json:"payload,omitempty"`
}

// EventHub broadcasts structured Harness events to SSE subscribers and keeps a short replay buffer.
type EventHub struct {
	mu      sync.RWMutex
	subs    map[string]map[chan Event]struct{}
	history map[string][]Event
}

func NewEventHub() *EventHub {
	return &EventHub{
		subs:    make(map[string]map[chan Event]struct{}),
		history: make(map[string][]Event),
	}
}

func (h *EventHub) Publish(ev Event) {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}
	h.mu.Lock()
	h.history[ev.SessionID] = append(h.history[ev.SessionID], ev)
	if len(h.history[ev.SessionID]) > 200 {
		h.history[ev.SessionID] = h.history[ev.SessionID][len(h.history[ev.SessionID])-200:]
	}
	subMap := h.subs[ev.SessionID]
	channels := make([]chan Event, 0, len(subMap))
	for ch := range subMap {
		channels = append(channels, ch)
	}
	h.mu.Unlock()

	for _, ch := range channels {
		select {
		case ch <- ev:
		default:
			// Drop slow subscriber event instead of blocking the agent runner.
		}
	}
}

func (h *EventHub) Subscribe(sessionID string) (<-chan Event, []Event, func()) {
	ch := make(chan Event, 64)
	h.mu.Lock()
	if h.subs[sessionID] == nil {
		h.subs[sessionID] = make(map[chan Event]struct{})
	}
	h.subs[sessionID][ch] = struct{}{}
	replay := make([]Event, len(h.history[sessionID]))
	copy(replay, h.history[sessionID])
	h.mu.Unlock()

	cancel := func() {
		h.mu.Lock()
		if subMap, ok := h.subs[sessionID]; ok {
			delete(subMap, ch)
			if len(subMap) == 0 {
				delete(h.subs, sessionID)
			}
		}
		h.mu.Unlock()
	}
	return ch, replay, cancel
}

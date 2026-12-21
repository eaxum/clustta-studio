// Package syncevents provides an in-process coalescing wake-up hub for
// post-commit project sync notifications.
package syncevents

import "sync"

// Hub fan-outs non-blocking wake-up signals keyed by project identity.
type Hub struct {
	mu   sync.Mutex
	subs map[string]map[chan struct{}]struct{}
}

// Default is the process-wide hub shared by HTTP handlers and internal writers.
var Default = NewHub()

// NewHub returns an initialized wake-up hub.
func NewHub() *Hub {
	return &Hub{subs: map[string]map[chan struct{}]struct{}{}}
}

// ScopedProjectKey formats a Cloud project identity key for subscriptions and notifications.
func ScopedProjectKey(scope, ownerID, projectID string) string {
	return scope + ":" + ownerID + ":" + projectID
}

// Subscribe registers a buffered wake-up channel for key on the default hub.
func Subscribe(key string) (chan struct{}, func()) {
	return Default.Subscribe(key)
}

// Notify wakes subscribers registered for key on the default hub.
func Notify(key string) {
	Default.Notify(key)
}

// Subscribe registers a buffered wake-up channel for key and returns an unsubscribe func.
func (h *Hub) Subscribe(key string) (chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	if h.subs[key] == nil {
		h.subs[key] = map[chan struct{}]struct{}{}
	}
	h.subs[key][ch] = struct{}{}
	h.mu.Unlock()

	return ch, func() {
		h.mu.Lock()
		if set := h.subs[key]; set != nil {
			delete(set, ch)
			if len(set) == 0 {
				delete(h.subs, key)
			}
		}
		h.mu.Unlock()
	}
}

// Notify sends a non-blocking wake-up signal to every subscriber for key.
func (h *Hub) Notify(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs[key] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// SubscriberCount returns the active subscriber count for key.
func (h *Hub) SubscriberCount(key string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs[key])
}

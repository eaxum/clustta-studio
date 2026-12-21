package syncevents

import (
	"testing"
	"time"
)

func TestHubCoalescesIsolatesAndUnsubscribes(t *testing.T) {
	hub := NewHub()
	key := ScopedProjectKey("studio", "s1", "p1")
	ch, unsub := hub.Subscribe(key)

	hub.Notify(key)
	hub.Notify(key)
	hub.Notify(ScopedProjectKey("studio", "other", "p2"))

	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("expected coalesced notification")
	}
	select {
	case <-ch:
		t.Fatal("expected burst notifications to coalesce to a single signal")
	default:
	}

	unsub()
	if got := hub.SubscriberCount(key); got != 0 {
		t.Fatalf("expected subscriber removed, got %d", got)
	}
}

package bus

import (
	"testing"
	"time"
)

func TestBusPubSubNonBlocking(t *testing.T) {
	b := New()
	defer b.Close()

	fastCh, cancelFast := b.Subscribe(8)
	defer cancelFast()

	// Slow subscriber with buffer 1 never drains.
	_, cancelSlow := b.Subscribe(1)
	defer cancelSlow()

	for i := 0; i < 5; i++ {
		done := make(chan struct{})
		go func(idx int) {
			b.Publish(Event{Type: "tick", Payload: idx})
			close(done)
		}(i)
		select {
		case <-done:
		case <-time.After(200 * time.Millisecond):
			t.Fatalf("Publish blocked on slow subscriber at %d", i)
		}
	}

	received := 0
	for i := 0; i < 5; i++ {
		select {
		case <-fastCh:
			received++
		case <-time.After(200 * time.Millisecond):
			t.Fatalf("fast subscriber missed event %d", i)
		}
	}
	if received != 5 {
		t.Fatalf("expected 5 events, got %d", received)
	}
}

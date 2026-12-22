package obs

import (
	"testing"
	"time"
)

// Own test O9: a full telemetry queue drops spans; it never blocks a request of the product.
func TestAddNeverBlocks(t *testing.T) {
	w := &Writer{ch: make(chan *Span, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Add(&Span{})
		w.Add(&Span{})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Add blocked on a full queue")
	}
	if w.Dropped() != 1 {
		t.Fatalf("dropped %d spans, want 1", w.Dropped())
	}
}

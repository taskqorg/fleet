package obs

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWriterDropsWhenFull(t *testing.T) {
	// A full queue must turn away spans without reporting an insert failure.
	w := &Writer{ch: make(chan *Span, 1)}
	w.Add(&Span{})
	before := time.Now()
	w.Add(&Span{})
	w.Add(&Span{})
	loss := w.Loss()
	if loss.QueueDropped != 2 || loss.InsertDropped != 0 || !loss.LastInsertFailureAt.IsZero() ||
		loss.LastQueueDropAt.Before(before) || loss.LastQueueDropAt.After(time.Now()) || w.Dropped() != 2 {
		t.Fatalf("full queue: %+v", loss)
	}
	// A failed flush adds the whole batch to the same total and keeps the earlier queue evidence.
	ch := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "invented private diagnostic text", http.StatusServiceUnavailable)
	}))
	defer ch.Close()
	w.CH, w.Fails = &ClickHouse{URL: ch.URL}, 3
	before = time.Now()
	w.flush(context.Background(), []*Span{{}, {}, {}})
	w.Discard(1)
	updated := w.Loss()
	if updated.QueueDropped != 2 || !updated.LastQueueDropAt.Equal(loss.LastQueueDropAt) ||
		updated.InsertDropped != 3 || updated.LastInsertBatchSize != 3 || updated.LastInsertErrorClass != "http_5xx" ||
		updated.LastInsertFailureAt.Before(before) || updated.LastInsertFailureAt.After(time.Now()) ||
		updated.Dropped() != 6 || w.Dropped() != 6 {
		t.Fatalf("failed insert and disabled discard: %+v", updated)
	}
}

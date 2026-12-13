package server

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jtarchie/topbanana/internal/events"
)

// TestStreamLiveEvents_StopsWhenAccessEnds: an open stream must not keep feeding a collaborator after removal.
func TestStreamLiveEvents_StopsWhenAccessEnds(t *testing.T) {
	t.Parallel()
	sub := make(chan events.Event, 4)
	var mu sync.Mutex
	allowed := true
	sub <- events.Event{Type: events.TypeFunction, Message: "before"}
	var out bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		streamLiveEvents(context.Background(), &out, sub, 0, func() {}, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return allowed
		})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(sub) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	allowed = false
	mu.Unlock()
	sub <- events.Event{Type: events.TypeFunction, Message: "after"}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stream kept running after access ended")
	}
	if strings.Contains(out.String(), "after") {
		t.Fatalf("frame delivered after removal:\n%s", out.String())
	}
}
